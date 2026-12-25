package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-ensemble/server/internal/ensemble"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) waitFor(t *testing.T, text string) string {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		b.mu.Lock()
		got := b.buf.String()
		b.mu.Unlock()
		if strings.Contains(got, text) {
			return got
		}
	}
	t.Fatalf("never printed %q", text)
	return ""
}

func call(t *testing.T, command string) ensemble.Event {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{
		"id": "call_1", "type": "agent.tool_use", "name": "bash",
		"input": map[string]any{"command": command},
	})
	var event ensemble.Event
	if err := json.Unmarshal(raw, &event); err != nil {
		t.Fatal(err)
	}
	return event
}

func TestEarlyInputDoesNotApprove(t *testing.T) {
	in, typed := io.Pipe()
	out := &syncBuffer{}
	c := newConsole(in, out)
	io.WriteString(typed, "y\n")
	out.waitFor(t, "已忽略")

	decision := make(chan bool)
	go func() {
		ok, err := c.Approve(context.Background(), call(t, "make deploy\x1b[2K"))
		if err != nil {
			t.Error(err)
		}
		decision <- ok
	}()
	prompt := out.waitFor(t, "[y/N]")
	if !strings.Contains(prompt, `make deploy\u001b[2K`) {
		t.Errorf("prompt hides part of the command: %q", prompt)
	}
	io.WriteString(typed, "\n") // Enter alone is a no
	if <-decision {
		t.Error("approved without a yes")
	}
}

func TestApproveYes(t *testing.T) {
	in, typed := io.Pipe()
	out := &syncBuffer{}
	c := newConsole(in, out)
	go func() {
		out.waitFor(t, "[y/N]")
		io.WriteString(typed, "y\n")
	}()
	if ok, err := c.Approve(context.Background(), call(t, "ls")); !ok || err != nil {
		t.Errorf("got %v, %v", ok, err)
	}
}

func TestClosedInputIsAnError(t *testing.T) {
	c := newConsole(strings.NewReader(""), &syncBuffer{})
	if ok, err := c.Approve(context.Background(), call(t, "ls")); ok || !errors.Is(err, errInputClosed) {
		t.Errorf("got %v, %v", ok, err)
	}
}

func TestMoney(t *testing.T) {
	for cents, want := range map[string]string{"0": "$0.00", "7": "$0.07", "1234": "$12.34"} {
		if got := money(cents); got != want {
			t.Errorf("money(%q) = %s, want %s", cents, got, want)
		}
	}
}

func TestReadLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claude-lock.json")
	os.WriteFile(path, []byte(`{"resources":{"./agents/lead.md":{"id":"agent_1"},"./environments/cloud.yaml":{"id":"env_1"}}}`), 0o600)
	if agent, env, err := readLock(path); agent != "agent_1" || env != "env_1" || err != nil {
		t.Errorf("got %q, %q, %v", agent, env, err)
	}
	os.WriteFile(path, []byte(`{"resources":{}}`), 0o600)
	if _, _, err := readLock(path); err == nil {
		t.Error("missing resources must be an error")
	}
}
