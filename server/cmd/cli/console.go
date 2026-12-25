package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode"

	"agent-ensemble/server/internal/ensemble"
)

var errInputClosed = errors.New("input closed")

// console prints the session and asks the user questions, one at a time.
type console struct {
	out io.Writer

	asking sync.Mutex // held while a question is on screen

	mu      sync.Mutex // guards the fields below and out
	waiting chan string
	closed  chan struct{}
	names   map[string]string // thread ID to agent name
}

func newConsole(in io.Reader, out io.Writer) *console {
	c := &console{out: out, closed: make(chan struct{}), names: map[string]string{}}
	go c.read(in)
	return c
}

// read hands each line to the question on screen. Lines typed when nothing was
// asked are dropped, so that they can't answer a later approval.
func (c *console) read(in io.Reader) {
	defer close(c.closed)
	scanner := bufio.NewScanner(in)
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		c.mu.Lock()
		if c.waiting != nil {
			c.waiting <- scanner.Text()
			c.waiting = nil
		} else {
			fmt.Fprintln(c.out, "（现在没有等待回答的问题，这行输入已忽略）")
		}
		c.mu.Unlock()
	}
}

func (c *console) ask(ctx context.Context, prompt string) (string, error) {
	c.asking.Lock()
	defer c.asking.Unlock()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	answer := make(chan string, 1)
	c.mu.Lock()
	fmt.Fprint(c.out, prompt)
	c.waiting = answer
	c.mu.Unlock()

	var err error
	select {
	case line := <-answer:
		return line, nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-c.closed:
		err = errInputClosed
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waiting = nil
	select {
	case line := <-answer: // the answer arrived at the same moment
		if ctx.Err() == nil {
			return line, nil
		}
	default:
	}
	fmt.Fprintln(c.out)
	return "", err
}

func (c *console) Approve(ctx context.Context, event ensemble.Event) (bool, error) {
	prompt := fmt.Sprintf("\n⚠ %s 请求批准：%s\n%s\n批准吗？[y/N] ",
		c.who(event.SessionThreadID), clean(event.Name), indent(describe(event.Input)))
	line, err := c.ask(ctx, prompt)
	if err != nil {
		return false, err
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes", nil
}

func (c *console) OnEvent(event ensemble.Event) {
	switch event.Type {
	case "session.thread_created":
		c.mu.Lock()
		c.names[event.SessionThreadID] = event.AgentName
		c.mu.Unlock()
		c.printf("＋ %s 加入", role(event.AgentName))
	case "session.thread_status_running":
		c.printf("● %s 工作中", role(event.AgentName))
	case "session.thread_status_idle":
		c.printf("○ %s 空闲", role(event.AgentName))
	case "session.thread_status_terminated":
		c.printf("× %s 已结束", role(event.AgentName))
	case "agent.thread_message_sent":
		c.printf("→ 组长 发给 %s：%s", role(event.ToAgentName), brief(contentText(event)))
	case "agent.thread_message_received":
		c.printf("← %s 汇报：%s", role(event.FromAgentName), brief(contentText(event)))
	case "agent.message":
		if text := contentText(event); text != "" {
			c.printf("\n组长：%s\n", clean(text))
		}
	case "agent.tool_use", "agent.mcp_tool_use":
		c.printf("· %s 使用 %s", c.who(event.SessionThreadID), clean(event.Name))
		if event.EvaluatedPermission == "deny" {
			c.printf("  已被系统自动拒绝")
		}
	case "session.error":
		c.printf("! 会话错误：%s", clean(event.Error.Message))
	case "session.usage":
		c.printf("累计花费（按标价）：%s", money(event.Usage.ListCost.Amount))
	}
}

func (c *console) printf(format string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fmt.Fprintf(c.out, format+"\n", args...)
}

func (c *console) who(threadID string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if name, ok := c.names[threadID]; ok {
		return role(name)
	}
	return "组长"
}

func role(name string) string {
	switch name {
	case "Lead":
		return "组长"
	case "Researcher":
		return "研究员"
	case "Engineer":
		return "工程师"
	case "Verifier":
		return "验证员"
	}
	return clean(name)
}

func contentText(event ensemble.Event) string {
	// Every content variant shares this shape, so read the text blocks directly.
	var body struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal([]byte(event.RawJSON()), &body); err != nil {
		return ""
	}
	var text strings.Builder
	for _, block := range body.Content {
		if block.Type == "text" {
			text.WriteString(block.Text)
		}
	}
	return text.String()
}

// describe shows a call's whole input: the user approves exactly this.
func describe(input any) string {
	fields, ok := input.(map[string]any)
	if command, isText := fields["command"].(string); ok && isText && len(fields) == 1 {
		return command
	}
	var text strings.Builder
	encoder := json.NewEncoder(&text)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(input); err != nil {
		return fmt.Sprint(input)
	}
	return strings.TrimSpace(text.String())
}

// clean makes hidden characters visible, because agent text could otherwise
// use terminal escapes to change what the user sees before approving.
func clean(text string) string {
	var out strings.Builder
	for _, r := range text {
		if r == '\n' || r == '\t' || !(unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
			out.WriteRune(r)
		} else {
			fmt.Fprintf(&out, "\\u%04x", r)
		}
	}
	return out.String()
}

func indent(text string) string {
	return "    " + strings.ReplaceAll(clean(text), "\n", "\n    ")
}

func brief(text string) string {
	runes := []rune(strings.Join(strings.Fields(clean(text)), " "))
	if len(runes) > 160 {
		return string(runes[:160]) + "…"
	}
	return string(runes)
}

// money formats an amount in cents, which the API sends as a string.
func money(cents string) string {
	for len(cents) < 3 {
		cents = "0" + cents
	}
	return "$" + cents[:len(cents)-2] + "." + cents[len(cents)-2:]
}
