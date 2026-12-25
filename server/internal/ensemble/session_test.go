package ensemble

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

const at = `"processed_at":"2026-12-24T00:00:00Z"`

func idle(id, reason string) string {
	return fmt.Sprintf(`{"id":%q,"type":"session.status_idle",%s,"stop_reason":{"type":%q}}`, id, at, reason)
}

func askEvent(id string) string {
	return fmt.Sprintf(`{"id":%q,"type":"agent.tool_use",%s,"name":"bash","input":{"command":"rm -rf build"},"evaluated_permission":"ask"}`, id, at)
}

// fakeAPI plays the server. Each stream connection runs the next script.
type fakeAPI struct {
	t       *testing.T
	streams []func(emit func(string))
	sent    chan map[string]any // events that the client sent

	mu      sync.Mutex
	next    int
	history []string
	created map[string]any
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(body string) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, body)
	}
	switch path := r.URL.Path; {
	case r.Method == "POST" && path == "/v1/sessions":
		f.mu.Lock()
		defer f.mu.Unlock()
		if err := json.NewDecoder(r.Body).Decode(&f.created); err != nil {
			f.t.Error(err)
		}
		reply(`{"id":"sesn_1","type":"session"}`)
	case r.Method == "POST" && path == "/v1/sessions/sesn_1/events":
		var body struct{ Events []map[string]any }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Error(err)
		}
		for _, event := range body.Events {
			f.sent <- event
		}
		reply(`{"data":[]}`)
	case r.Method == "GET" && path == "/v1/sessions/sesn_1/events":
		f.mu.Lock()
		defer f.mu.Unlock()
		reply(`{"data":[` + strings.Join(f.history, ",") + `],"next_page":null}`)
	case r.Method == "GET" && strings.HasSuffix(path, "/stream"):
		f.mu.Lock()
		if f.next >= len(f.streams) {
			f.mu.Unlock()
			http.Error(w, `{"type":"error","error":{"type":"not_found_error","message":"no more streams"}}`, http.StatusNotFound)
			return
		}
		script := f.streams[f.next]
		f.next++
		f.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		script(func(event string) {
			f.mu.Lock()
			f.history = append(f.history, event)
			f.mu.Unlock()
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", event)
			w.(http.Flusher).Flush()
		})
	case r.Method == "GET" && path == "/v1/files":
		reply(`{"data":[{"id":"file_1","filename":"../../evil.patch","downloadable":true},{"id":"file_2","filename":"mounted","downloadable":false}],"has_more":false,"next_page":null}`)
	case r.Method == "GET" && path == "/v1/files/file_1/content":
		io.WriteString(w, "patch")
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, path)
		http.NotFound(w, r)
	}
}

func (f *fakeAPI) wait(eventType string) map[string]any {
	timeout := time.After(5 * time.Second)
	for {
		select {
		case event := <-f.sent:
			if event["type"] == eventType {
				return event
			}
		case <-timeout:
			f.t.Errorf("client never sent %s", eventType)
			return nil
		}
	}
}

type fakeUI struct {
	approve func(context.Context, Event) (bool, error)
	events  []string
}

func (u *fakeUI) OnEvent(event Event) { u.events = append(u.events, event.ID) }
func (u *fakeUI) Approve(ctx context.Context, event Event) (bool, error) {
	return u.approve(ctx, event)
}

func start(t *testing.T, ui UI, streams ...func(func(string))) (*fakeAPI, *Session, context.Context) {
	t.Helper()
	api := &fakeAPI{t: t, streams: streams, sent: make(chan map[string]any, 100)}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	client := anthropic.NewClient(option.WithBaseURL(server.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
	session, err := Start(ctx, client, ui, Config{
		AgentID: "agent_1", EnvironmentID: "env_1", RepoURL: "https://github.com/a/b",
		Branch: "dev", GitHubToken: "token", BudgetCents: 500,
	})
	if err != nil {
		t.Fatal(err)
	}
	session.retryDelay = time.Millisecond
	return api, session, ctx
}

func TestStartSetsLimits(t *testing.T) {
	api, _, _ := start(t, &fakeUI{})
	got, _ := json.Marshal(api.created)
	for _, want := range []string{
		`"budget":{"max_list_cost":{"amount":"500","currency":"USD"},"type":"limit"}`,
		`"async_tools":{"type":"enabled"}`,
		`"checkout":{"name":"dev","type":"branch"}`,
		`"mount_path":"/workspace/repo"`,
	} {
		if !strings.Contains(string(got), want) {
			t.Errorf("create body misses %s\ngot %s", want, got)
		}
	}
}

func TestApproval(t *testing.T) {
	for _, test := range []struct {
		name  string
		allow bool
		err   error
		want  string
	}{
		{"yes", true, nil, "allow"},
		{"no", false, nil, "deny"},
		{"error is a deny", true, errors.New("input closed"), "deny"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ui := &fakeUI{approve: func(context.Context, Event) (bool, error) { return test.allow, test.err }}
			var api *fakeAPI
			ready := make(chan struct{})
			api, session, ctx := start(t, ui, func(emit func(string)) {
				<-ready
				emit(askEvent("call_1"))
				emit(idle("idle_1", "requires_action")) // must not end the turn
				got := api.wait("user.tool_confirmation")
				if got["result"] != test.want || got["tool_use_id"] != "call_1" {
					t.Errorf("confirmation = %v, want %s", got, test.want)
				}
				emit(idle("idle_2", "end_turn"))
			})
			close(ready)
			result, err := session.RunTurn(ctx, "go")
			if err != nil || result.StopReason != "end_turn" {
				t.Fatalf("got %+v, %v", result, err)
			}
		})
	}
}

func TestReconnectHandlesEachEventOnce(t *testing.T) {
	approvals := 0
	ui := &fakeUI{approve: func(context.Context, Event) (bool, error) { approvals++; return false, nil }}
	var api *fakeAPI
	ready := make(chan struct{})
	api, session, ctx := start(t, ui,
		func(emit func(string)) {
			<-ready
			emit(askEvent("call_1"))
			api.wait("user.tool_confirmation")
			// The final event happens while no stream is open.
			api.mu.Lock()
			api.history = append(api.history, idle("idle_1", "budget_reached"))
			api.mu.Unlock()
		},
		func(func(string)) {},
	)
	close(ready)
	result, err := session.RunTurn(ctx, "go")
	if err != nil || result.StopReason != "budget_reached" {
		t.Fatalf("got %+v, %v", result, err)
	}
	if got := strings.Join(ui.events, " "); got != "call_1 idle_1" || approvals != 1 {
		t.Errorf("events = %q, approvals = %d", got, approvals)
	}
}

func TestEarlierIdleDoesNotEndNextTurn(t *testing.T) {
	ui := &fakeUI{}
	_, session, ctx := start(t, ui,
		func(emit func(string)) { emit(idle("idle_1", "end_turn")) },
		func(emit func(string)) { emit(idle("idle_2", "end_turn")) },
	)
	for range 2 {
		if _, err := session.RunTurn(ctx, "go"); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(ui.events, " "); got != "idle_1 idle_2" {
		t.Errorf("events = %q", got)
	}
}

func TestClosedCallCancelsApproval(t *testing.T) {
	asked, cancelled := make(chan struct{}), make(chan struct{})
	ui := &fakeUI{approve: func(ctx context.Context, _ Event) (bool, error) {
		close(asked)
		<-ctx.Done()
		close(cancelled)
		return true, nil // too late: must not be sent
	}}
	api, session, ctx := start(t, ui, func(emit func(string)) {
		emit(askEvent("call_1"))
		<-asked
		emit(fmt.Sprintf(`{"id":"result_1","type":"agent.tool_result",%s,"tool_use_id":"call_1","content":[]}`, at))
		<-cancelled
		emit(idle("idle_1", "end_turn"))
	})
	if _, err := session.RunTurn(ctx, "go"); err != nil {
		t.Fatal(err)
	}
	close(api.sent)
	for event := range api.sent {
		if event["type"] == "user.tool_confirmation" {
			t.Errorf("sent a decision for a closed call: %v", event)
		}
	}
}

func TestPermanentErrorEndsTurn(t *testing.T) {
	_, session, ctx := start(t, &fakeUI{}) // every stream request gets a 404
	if _, err := session.RunTurn(ctx, "go"); err == nil || ctx.Err() != nil {
		t.Fatalf("err = %v", err)
	}
}

func TestSaveOutputsStaysInDirectory(t *testing.T) {
	_, session, ctx := start(t, &fakeUI{})
	dir := filepath.Join(t.TempDir(), "out")
	paths, err := session.SaveOutputs(ctx, dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, "file_1-evil.patch")
	if len(paths) != 1 || paths[0] != want {
		t.Fatalf("paths = %v, want %s", paths, want)
	}
	if data, err := os.ReadFile(want); err != nil || string(data) != "patch" {
		t.Errorf("content = %q, %v", data, err)
	}
}
