// Package ensemble drives one Managed Agents session: it sends the user's
// messages, follows the event stream and answers tool approvals.
package ensemble

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// Event is one session event, as the SDK decodes it from the stream.
type Event = anthropic.BetaManagedAgentsStreamSessionEventsUnion

// UI receives what happens in a session. OnEvent is called from one goroutine
// at a time. Approve can run at the same time as OnEvent; its context is
// cancelled when the call no longer needs an answer.
type UI interface {
	OnEvent(Event)
	Approve(context.Context, Event) (bool, error)
}

type Config struct {
	AgentID       string
	EnvironmentID string
	Title         string
	RepoURL       string
	Branch        string // empty: the repository's default branch
	GitHubToken   string
	BudgetCents   int64
}

// RepoPath is where the repository is mounted in the sandbox.
const RepoPath = "/workspace/repo"

// maxFailures bounds consecutive failed attempts to follow the stream.
const maxFailures = 20

type Session struct {
	ID string

	client     anthropic.Client
	ui         UI
	retryDelay time.Duration
	seen       map[string]bool // event IDs already handled
}

// Result says why a turn ended.
type Result struct {
	StopReason string // end_turn, budget_reached, retries_exhausted or terminated
	Refused    bool
}

func Start(ctx context.Context, client anthropic.Client, ui UI, cfg Config) (*Session, error) {
	repo := &anthropic.BetaManagedAgentsGitHubRepositoryResourceParams{
		URL:                cfg.RepoURL,
		MountPath:          anthropic.String(RepoPath),
		AuthorizationToken: cfg.GitHubToken,
	}
	if cfg.Branch != "" {
		repo.Checkout.OfBranch = &anthropic.BetaManagedAgentsBranchCheckoutParam{Name: cfg.Branch}
	}
	created, err := client.Beta.Sessions.New(ctx, anthropic.BetaSessionNewParams{
		Agent:         anthropic.BetaSessionNewParamsAgentUnion{OfString: anthropic.String(cfg.AgentID)},
		EnvironmentID: cfg.EnvironmentID,
		Title:         anthropic.String(cfg.Title),
		AsyncTools: anthropic.BetaManagedAgentsSessionAsyncToolsParamsUnion{
			OfEnabled: &anthropic.BetaManagedAgentsSessionAsyncToolsEnabledParams{},
		},
		Budget: anthropic.BetaManagedAgentsBudgetLimitParam{
			MaxListCost: anthropic.BetaMonetaryAmountParam{
				Amount:   strconv.FormatInt(cfg.BudgetCents, 10),
				Currency: "USD",
			},
		},
		Resources: []anthropic.BetaSessionNewParamsResourceUnion{{OfGitHubRepository: repo}},
	})
	if err != nil {
		return nil, fmt.Errorf("create session: %w", err)
	}
	return &Session{
		ID:         created.ID,
		client:     client,
		ui:         ui,
		retryDelay: time.Second,
		seen:       map[string]bool{},
	}, nil
}

// Interrupt asks every agent in the session to stop. The running turn ends
// when the session goes idle.
func (s *Session) Interrupt(ctx context.Context) error {
	return s.send(ctx, anthropic.BetaManagedAgentsEventParamsUnion{
		OfUserInterrupt: &anthropic.BetaManagedAgentsUserInterruptEventParams{},
	})
}

// RunTurn sends one message and follows the session until the turn is over.
// Turns must not overlap.
func (s *Session) RunTurn(ctx context.Context, text string) (Result, error) {
	err := s.send(ctx, anthropic.BetaManagedAgentsEventParamsUnion{
		OfUserMessage: &anthropic.BetaManagedAgentsUserMessageEventParams{
			Content: []anthropic.BetaManagedAgentsUserMessageEventParamsContentUnion{{
				OfText: &anthropic.BetaManagedAgentsTextBlockParam{Text: text},
			}},
		},
	})
	if err != nil {
		return Result{}, fmt.Errorf("send message: %w", err)
	}

	turnCtx, cancel := context.WithCancel(ctx)
	t := &turn{session: s, ctx: turnCtx, open: map[string]context.CancelFunc{}, closed: map[string]bool{}}
	defer t.approvals.Wait()
	defer cancel()

	failures := 0
	for {
		result, progressed, err := t.follow()
		if result != nil {
			return *result, nil
		}
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		if progressed {
			failures = 0
		}
		if err != nil {
			failures++
			if permanent(err) || failures >= maxFailures {
				return Result{}, fmt.Errorf("follow session: %w", err)
			}
		}
		// The stream failed, or the server ended a quiet one: reconnect.
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-time.After(s.retryDelay):
		}
	}
}

func (s *Session) send(ctx context.Context, event anthropic.BetaManagedAgentsEventParamsUnion, opts ...option.RequestOption) error {
	_, err := s.client.Beta.Sessions.Events.Send(ctx, s.ID, anthropic.BetaSessionEventSendParams{
		Events: []anthropic.BetaManagedAgentsEventParamsUnion{event},
	}, opts...)
	return err
}

func permanent(err error) bool {
	var apiErr *anthropic.Error
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.StatusCode {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return true
	}
	return false
}

// turn is the state of one RunTurn call.
type turn struct {
	session   *Session
	ctx       context.Context
	approvals sync.WaitGroup

	// Only the goroutine that runs follow uses these.
	open   map[string]context.CancelFunc // approvals waiting for a person
	closed map[string]bool               // calls that no longer need an answer
}

// follow reads the stream once. The stream carries only new events, so follow
// opens it first and then reads the history for whatever came earlier.
func (t *turn) follow() (result *Result, progressed bool, err error) {
	s := t.session
	stream := s.client.Beta.Sessions.Events.StreamEvents(t.ctx, s.ID, anthropic.BetaSessionEventStreamParams{})
	defer stream.Close()
	if err := stream.Err(); err != nil {
		return nil, false, err
	}

	var history []Event
	pages := s.client.Beta.Sessions.Events.ListAutoPaging(t.ctx, s.ID, anthropic.BetaSessionEventListParams{})
	for pages.Next() {
		var event Event
		if err := json.Unmarshal([]byte(pages.Current().RawJSON()), &event); err != nil {
			return nil, false, fmt.Errorf("decode event: %w", err)
		}
		if event.ProcessedAt.IsZero() {
			continue // still queued; the stream sends it once it is processed
		}
		t.close(event)
		history = append(history, event)
	}
	if err := pages.Err(); err != nil {
		return nil, false, err
	}
	for _, event := range history {
		if result := t.handle(event); result != nil {
			return result, true, nil
		}
	}

	for stream.Next() {
		progressed = true
		if result := t.handle(stream.Current()); result != nil {
			return result, true, nil
		}
	}
	return nil, progressed, stream.Err()
}

// close records that a call has its result or its decision.
func (t *turn) close(event Event) {
	var id string
	switch event.Type {
	case "agent.tool_result", "user.tool_result", "user.tool_confirmation":
		id = event.ToolUseID
	case "agent.mcp_tool_result":
		id = event.MCPToolUseID
	default:
		return
	}
	t.closed[id] = true
	if cancel, ok := t.open[id]; ok {
		cancel()
		delete(t.open, id)
	}
}

// handle returns a Result when the event ends the turn.
func (t *turn) handle(event Event) *Result {
	s := t.session
	if event.ID == "" || event.ProcessedAt.IsZero() || s.seen[event.ID] {
		return nil
	}
	s.seen[event.ID] = true
	t.close(event)
	s.ui.OnEvent(event)

	switch event.Type {
	case "agent.tool_use", "agent.mcp_tool_use":
		if event.EvaluatedPermission == anthropic.BetaManagedAgentsAgentEvaluatedPermissionAsk && !t.closed[event.ID] {
			t.ask(event)
		}
	case "session.status_idle":
		// requires_action: the session waits for an approval, so keep reading.
		if event.StopReason.Type != "requires_action" {
			return &Result{StopReason: event.StopReason.Type, Refused: event.StopDetails.Type == "refusal"}
		}
	case "session.status_terminated":
		return &Result{StopReason: "terminated"}
	}
	return nil
}

// ask gets a decision in the background, so that the stream keeps moving.
// Everything except an explicit yes is a deny.
func (t *turn) ask(event Event) {
	ctx, cancel := context.WithCancel(t.ctx)
	t.open[event.ID] = cancel
	t.approvals.Add(1)
	go func() {
		defer t.approvals.Done()
		defer cancel()
		allowed, err := t.session.ui.Approve(ctx, event)
		if ctx.Err() != nil {
			return // the call was closed or the turn ended
		}
		confirmation := &anthropic.BetaManagedAgentsUserToolConfirmationEventParams{
			ToolUseID: event.ID,
			Result:    anthropic.BetaManagedAgentsUserToolConfirmationEventParamsResultDeny,
		}
		if allowed && err == nil {
			confirmation.Result = anthropic.BetaManagedAgentsUserToolConfirmationEventParamsResultAllow
		} else {
			confirmation.DenyMessage = anthropic.String("The user did not approve this action. Do not try to reach the same result another way.")
		}
		// The call waits until it has an answer, so retry more than usual. A
		// failure here means that the server already closed the call, or that
		// the stream is failing too, which RunTurn reports.
		_ = t.session.send(ctx, anthropic.BetaManagedAgentsEventParamsUnion{OfUserToolConfirmation: confirmation}, option.WithMaxRetries(10))
	}()
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// SaveOutputs downloads the files that the agents wrote to
// /mnt/session/outputs and returns their local paths. It waits up to wait for
// the first file, because files are listed a little after the session is idle.
func (s *Session) SaveOutputs(ctx context.Context, dir string, wait time.Duration) ([]string, error) {
	deadline := time.Now().Add(wait)
	for {
		paths, err := s.saveOutputs(ctx, dir)
		if err != nil || len(paths) > 0 || time.Now().After(deadline) {
			return paths, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(s.retryDelay):
		}
	}
}

func (s *Session) saveOutputs(ctx context.Context, dir string) ([]string, error) {
	var paths []string
	files := s.client.Beta.Files.ListAutoPaging(ctx, anthropic.BetaFileListParams{
		ScopeID: anthropic.String(s.ID),
		Betas:   []anthropic.AnthropicBeta{anthropic.AnthropicBetaManagedAgents2026_04_01},
	})
	for files.Next() {
		file := files.Current()
		if !file.Downloadable {
			continue
		}
		// An agent chose the filename: keep it inside dir, and keep it unique.
		name := unsafeName.ReplaceAllString(file.ID+"-"+filepath.Base(file.Filename), "_")
		path := filepath.Join(dir, name)
		if err := s.download(ctx, file.ID, path); err != nil {
			return paths, fmt.Errorf("download %s: %w", file.ID, err)
		}
		paths = append(paths, path)
	}
	return paths, files.Err()
}

func (s *Session) download(ctx context.Context, fileID, path string) error {
	resp, err := s.client.Files.Download(ctx, fileID, anthropic.FileDownloadParams{})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	out, err := os.Create(path)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, resp.Body); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
