// Package claude drives Claude Code through "claude -p" with stream-json in
// both directions.
package claude

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentboard/harness"
)

// Harness runs Claude Code.
type Harness struct {
	// Command is the executable and any leading arguments. Default: claude.
	Command []string
	// PermissionMode is passed to Claude Code. Default: auto.
	PermissionMode string
}

func (h *Harness) Info() harness.Info {
	return harness.Info{Steering: true, Resume: true, ReportsReads: true}
}

func (h *Harness) args(opts harness.Options, sessionID string) []string {
	mode := h.PermissionMode
	if mode == "" {
		mode = "auto"
	}
	args := []string{
		"-p", "--verbose",
		"--input-format", "stream-json", "--output-format", "stream-json",
		"--replay-user-messages",
		"--permission-mode", mode,
		// Nobody can answer a prompt yet, so deny instead of hanging.
		"--permission-prompts", "none",
		"--allowedTools", "Bash(agentctl:*)",
	}
	if opts.ResumeID != "" {
		args = append(args, "--resume", sessionID)
	} else {
		args = append(args, "--session-id", sessionID)
	}
	if opts.Model != "" {
		args = append(args, "--model", opts.Model)
	}
	if opts.SystemPrompt != "" {
		// Without a snapshot, resumed sessions follow changed instructions.
		args = append(args, "--append-system-prompt", opts.SystemPrompt, "--system-prompt-snapshot", "off")
	}
	if opts.AutoCompactTokens > 0 {
		args = append(args, "--autocompact", strconv.FormatInt(opts.AutoCompactTokens, 10))
	}
	if opts.BudgetUSD > 0 {
		// Claude Code counts a resumed session's earlier cost too.
		args = append(args, "--max-budget-usd", strconv.FormatFloat(opts.PriorCostUSD+opts.BudgetUSD, 'f', 4, 64))
	}
	return args
}

// environment drops the markers of an enclosing Claude Code session.
func environment(extra map[string]string) []string {
	var env []string
	for _, entry := range os.Environ() {
		switch name, _, _ := strings.Cut(entry, "="); name {
		case "CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_SESSION_ID":
		default:
			env = append(env, entry)
		}
	}
	for name, value := range extra {
		env = append(env, name+"="+value)
	}
	return env
}

func (h *Harness) Start(_ context.Context, opts harness.Options) (harness.Session, error) {
	command := h.Command
	if len(command) == 0 {
		command = []string{"claude"}
	}
	sessionID := opts.ResumeID
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	s := &session{
		cmd:      exec.Command(command[0], append(command[1:len(command):len(command)], h.args(opts, sessionID)...)...),
		events:   make(chan harness.Event, 64),
		wake:     make(chan struct{}, 1),
		done:     make(chan struct{}),
		messages: map[string]string{},
		cost:     opts.PriorCostUSD,
	}
	s.cmd.Dir = opts.Cwd
	s.cmd.Env = environment(opts.Env)
	s.cmd.Stderr = &s.stderr
	s.cmd.WaitDelay = 2 * time.Second
	// Its own process group, so that Close also reaches the tools it runs.
	s.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := s.cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := s.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := s.cmd.Start(); err != nil {
		return nil, err
	}
	go s.write(stdin)
	go s.read(stdout)
	return s, nil
}

type session struct {
	cmd    *exec.Cmd
	stderr tail
	events chan harness.Event
	done   chan struct{} // closed after exit
	err    error         // set before done is closed

	mu       sync.Mutex
	outbox   [][]byte
	closing  bool
	wake     chan struct{}
	messages map[string]string // Claude's message UUID to ours

	// Used only by read.
	inTurn bool
	cost   float64
}

func (s *session) Events() <-chan harness.Event { return s.events }

func (s *session) Err() error {
	<-s.done
	return s.err
}

func (s *session) enqueue(v any) error {
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if s.closing {
		return errors.New("session is closed")
	}
	select {
	case <-s.done:
		return errors.New("claude has exited")
	default:
	}
	s.outbox = append(s.outbox, append(line, '\n'))
	s.signal()
	return nil
}

func (s *session) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *session) Send(id, text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ref := uuid.NewString()
	s.messages[ref] = id
	return s.enqueue(map[string]any{
		"type": "user", "uuid": ref,
		"message": map[string]any{"role": "user", "content": text},
	})
}

func (s *session) Interrupt() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enqueue(map[string]any{
		"type": "control_request", "request_id": uuid.NewString(),
		"request": map[string]any{"subtype": "interrupt"},
	})
}

func (s *session) Close(ctx context.Context) error {
	s.mu.Lock()
	s.closing = true
	s.signal()
	s.mu.Unlock()
	select {
	case <-s.done:
	case <-ctx.Done():
		syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
		<-s.done
	}
	return nil
}

// write feeds the outbox to the process, so that Send never blocks. Closing
// stdin tells Claude Code to finish and exit.
func (s *session) write(stdin io.WriteCloser) {
	defer stdin.Close()
	for {
		select {
		case <-s.wake:
		case <-s.done:
			return
		}
		s.mu.Lock()
		lines, closing := s.outbox, s.closing
		s.outbox = nil
		s.mu.Unlock()
		for _, line := range lines {
			if _, err := stdin.Write(line); err != nil {
				return
			}
		}
		if closing {
			return
		}
	}
}

func (s *session) read(stdout io.Reader) {
	reader := bufio.NewReader(stdout)
	for {
		line, err := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			s.handle(line)
		}
		if err != nil {
			break
		}
	}
	if err := s.cmd.Wait(); err != nil {
		s.err = fmt.Errorf("claude: %w: %s", err, strings.TrimSpace(s.stderr.String()))
	}
	// Tools may outlive the CLI. Its process group is ours to clean up.
	syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
	close(s.done)
	close(s.events)
}

type line struct {
	Type            string  `json:"type"`
	Subtype         string  `json:"subtype"`
	SessionID       string  `json:"session_id"`
	UUID            string  `json:"uuid"`
	IsReplay        bool    `json:"isReplay"`
	ParentToolUseID *string `json:"parent_tool_use_id"`
	Message         struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`

	IsError      bool     `json:"is_error"`
	Result       string   `json:"result"`
	Errors       []string `json:"errors"`
	StopReason   string   `json:"stop_reason"`
	Terminal     string   `json:"terminal_reason"`
	TotalCostUSD float64  `json:"total_cost_usd"`
	Usage        struct {
		Input         int64 `json:"input_tokens"`
		CacheCreation int64 `json:"cache_creation_input_tokens"`
		CacheRead     int64 `json:"cache_read_input_tokens"`
		Output        int64 `json:"output_tokens"`
	} `json:"usage"`
}

type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     map[string]any  `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

func (s *session) handle(data []byte) {
	var l line
	if json.Unmarshal(data, &l) != nil {
		return // Not protocol output, such as a warning.
	}
	switch {
	case l.Type == "system" && l.Subtype == "init":
		s.events <- harness.SessionStarted{ID: l.SessionID}
		s.startTurn()
	case l.Type == "system" && l.Subtype == "compact_boundary":
		s.events <- harness.Compacted{}
	case l.IsReplay:
		s.mu.Lock()
		id, ok := s.messages[l.UUID]
		delete(s.messages, l.UUID)
		s.mu.Unlock()
		if ok {
			s.startTurn()
			s.events <- harness.MessageRead{ID: id}
		}
	case l.ParentToolUseID != nil:
		// Output of Claude Code's own subagents.
	case l.Type == "assistant" || l.Type == "user":
		s.content(l.Type, l.Message.Content)
	case l.Type == "result":
		s.endTurn(l)
	}
}

func (s *session) startTurn() {
	if !s.inTurn {
		s.inTurn = true
		s.events <- harness.TurnStarted{}
	}
}

func (s *session) content(role string, raw json.RawMessage) {
	var blocks []block
	if json.Unmarshal(raw, &blocks) != nil {
		return // Plain string content is a synthetic user message.
	}
	for _, b := range blocks {
		switch {
		case b.Type == "text" && role == "assistant":
			s.events <- harness.Text{Text: b.Text}
		case b.Type == "thinking" && b.Thinking != "":
			s.events <- harness.Thought{Text: b.Thinking}
		case b.Type == "tool_use":
			s.events <- harness.ToolCall{ID: b.ID, Title: b.Name, Input: b.Input}
		case b.Type == "tool_result":
			s.events <- harness.ToolResult{ID: b.ToolUseID, Output: resultText(b.Content), Failed: b.IsError}
		}
	}
}

// resultText flattens tool output, which is a string or a list of blocks.
func resultText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var blocks []block
	json.Unmarshal(raw, &blocks)
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func (s *session) endTurn(l line) {
	s.inTurn = false
	// The reported cost is the session's total, across resumes.
	delta := l.TotalCostUSD - s.cost
	if delta < 0 {
		delta = l.TotalCostUSD
	}
	s.cost = l.TotalCostUSD
	ended := harness.TurnEnded{
		Usage: &pb.Usage{
			InputTokens:  l.Usage.Input + l.Usage.CacheCreation + l.Usage.CacheRead,
			OutputTokens: l.Usage.Output,
			CostUsd:      delta,
		},
	}
	switch {
	case strings.HasPrefix(l.Terminal, "aborted"):
		ended.Reason = pb.StopReason_STOP_REASON_CANCELLED
	case l.Subtype == "error_max_turns":
		ended.Reason = pb.StopReason_STOP_REASON_MAX_TURN_REQUESTS
	case l.IsError || l.Subtype != "success":
		ended.Reason = pb.StopReason_STOP_REASON_ERROR
		ended.Error = strings.Join(append(l.Errors, l.Result), "\n")
		if strings.TrimSpace(ended.Error) == "" {
			ended.Error = l.Subtype
		}
	case l.StopReason == "refusal":
		ended.Reason = pb.StopReason_STOP_REASON_REFUSAL
	case l.StopReason == "max_tokens":
		ended.Reason = pb.StopReason_STOP_REASON_MAX_TOKENS
	default:
		ended.Reason = pb.StopReason_STOP_REASON_END_TURN
	}
	s.events <- ended
}

// tail keeps the end of what is written to it.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if extra := len(t.buf) - 4096; extra > 0 {
		t.buf = t.buf[extra:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
