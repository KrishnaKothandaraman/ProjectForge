// Package claude drives Claude Code through "claude -p" with stream-json in
// both directions.
package claude

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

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
	return harness.Info{Steering: true, Resume: true, ReportsReads: true, Compaction: true}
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
		// This limits what the process spends. A resumed session's earlier cost,
		// though part of the reported total, does not count.
		args = append(args, "--max-budget-usd", strconv.FormatFloat(opts.BudgetUSD, 'f', -1, 64))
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
	s.askLimits()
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
	compact  string            // UUID of the last /compact

	// Used only by read.
	inTurn        bool
	command       *command // The /compact that is running.
	cost          float64
	sessionModel  string // May have a suffix that callModel lacks.
	callModel     string // Of the last model call.
	contextTokens int64  // As last reported.
	limitsAsked   time.Time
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

// command is a /compact, which Claude Code runs between turns, but reports much
// like a turn.
type command struct {
	compacted bool
	said      string // Its error message, if it failed.
}

func (s *session) Compact() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.compact = uuid.NewString()
	return s.enqueue(map[string]any{
		"type": "user", "uuid": s.compact,
		"message": map[string]any{"role": "user", "content": "/compact"},
	})
}

func (s *session) Interrupt() error { return s.control("interrupt") }

func (s *session) control(subtype string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enqueue(map[string]any{
		"type": "control_request", "request_id": uuid.NewString(),
		"request": map[string]any{"subtype": subtype},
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
	Model           string  `json:"model"`
	CommandUUID     string  `json:"command_uuid"`
	State           string  `json:"state"`
	Status          string  `json:"status"`
	CompactResult   string  `json:"compact_result"`
	CompactError    string  `json:"compact_error"`
	Message         struct {
		Model   string          `json:"model"`
		Content json.RawMessage `json:"content"`
		Usage   usage           `json:"usage"`
	} `json:"message"`
	Response struct {
		Response json.RawMessage `json:"response"`
	} `json:"response"`

	IsError      bool     `json:"is_error"`
	Result       string   `json:"result"`
	Errors       []string `json:"errors"`
	StopReason   string   `json:"stop_reason"`
	Terminal     string   `json:"terminal_reason"`
	TotalCostUSD float64  `json:"total_cost_usd"`
	Usage        usage    `json:"usage"`
	ModelUsage   map[string]struct {
		ContextWindow int64 `json:"contextWindow"`
	} `json:"modelUsage"`
}

type usage struct {
	Input         int64 `json:"input_tokens"`
	CacheCreation int64 `json:"cache_creation_input_tokens"`
	CacheRead     int64 `json:"cache_read_input_tokens"`
	Output        int64 `json:"output_tokens"`
}

// context is everything the model was given.
func (u usage) context() int64 { return u.Input + u.CacheCreation + u.CacheRead }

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
		s.sessionModel = l.Model
		s.events <- harness.SessionStarted{ID: l.SessionID}
		if s.command == nil {
			s.startTurn()
		}
	case l.Type == "command_lifecycle" && l.State == "started":
		s.mu.Lock()
		if l.CommandUUID == s.compact {
			s.command = &command{}
		}
		s.mu.Unlock()
	case l.Type == "system" && l.Subtype == "status" && l.Status == "compacting":
		s.events <- harness.CompactionStarted{}
	case l.Type == "system" && l.Subtype == "status" && l.CompactResult != "":
		switch {
		case s.command != nil: // Ends with a result.
			s.command.said = l.CompactError
		case l.CompactResult == "success":
			s.events <- harness.CompactionEnded{}
		default:
			s.events <- harness.CompactionEnded{Error: cmp.Or(l.CompactError, l.CompactResult)}
		}
	case l.Type == "system" && l.Subtype == "compact_boundary":
		s.contextTokens = 0
		if s.command != nil {
			s.command.compacted = true
		}
		s.events <- harness.Compacted{}
		s.control("get_context_usage")
	case l.Type == "control_response":
		if limits := parseLimits(l.Response.Response); limits != nil {
			s.events <- harness.LimitsReported{Limits: limits}
		}
		var context struct {
			TotalTokens int64 `json:"totalTokens"`
		}
		json.Unmarshal(l.Response.Response, &context)
		// A model call since then has given the exact size.
		if context.TotalTokens > 0 && s.contextTokens == 0 {
			s.contextTokens = context.TotalTokens
			s.events <- harness.ContextUsed{Tokens: context.TotalTokens}
		}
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
	case s.command != nil && l.Type == "assistant":
		var blocks []block
		json.Unmarshal(l.Message.Content, &blocks)
		for _, b := range blocks {
			s.command.said = cmp.Or(b.Text, s.command.said)
		}
	case s.command != nil && l.Type == "result":
		s.endCommand(l)
	case l.Type == "assistant" || l.Type == "user":
		s.called(l)
		s.content(l.Type, l.Message.Content)
	case l.Type == "result":
		s.endTurn(l)
	}
}

// called notes the context size of a model call. Messages that Claude Code makes
// up itself have no usage.
func (s *session) called(l line) {
	tokens := l.Message.Usage.context()
	if tokens == 0 {
		return
	}
	s.callModel = l.Message.Model
	if tokens != s.contextTokens {
		s.contextTokens = tokens
		s.events <- harness.ContextUsed{Tokens: tokens}
	}
	if time.Since(s.limitsAsked) > limitsEvery {
		s.askLimits()
	}
}

// limitsEvery is how often to ask for the limits during a turn.
const limitsEvery = time.Minute

// askLimits requests the account's limits, which costs nothing. They are nice to
// have, so failures are ignored.
func (s *session) askLimits() {
	s.limitsAsked = time.Now()
	s.control("get_usage")
}

// usageLimit is a limit as Claude Code reports it. Some fields have two names,
// because answers come in two shapes.
type usageLimit struct {
	Percent            *float64   `json:"percent"`
	PercentPrecise     *float64   `json:"percent_precise"`
	Utilization        *float64   `json:"utilization"`
	UtilizationPrecise *float64   `json:"utilization_precise"`
	ResetsAt           *time.Time `json:"resets_at"`
}

// parseLimits returns nil if the answer has no limits, such as with an API key.
// The same version of Claude Code answers sometimes with a field for each limit,
// sometimes with a list, and sometimes with both.
func parseLimits(data json.RawMessage) *pb.AccountLimits {
	var answer struct {
		RateLimits struct {
			FiveHour    usageLimit `json:"five_hour"`
			SevenDay    usageLimit `json:"seven_day"`
			ModelScoped []struct {
				usageLimit
				DisplayName string `json:"display_name"`
			} `json:"model_scoped"`
			Limits []struct {
				usageLimit
				Kind  string `json:"kind"`
				Scope struct {
					Model struct {
						DisplayName string `json:"display_name"`
					} `json:"model"`
				} `json:"scope"`
			} `json:"limits"`
		} `json:"rate_limits"`
	}
	if json.Unmarshal(data, &answer) != nil {
		return nil
	}
	limits := &pb.AccountLimits{}
	// add keeps the first usable report of each limit.
	add := func(name string, l usageLimit) {
		percent := cmp.Or(l.UtilizationPrecise, l.Utilization, l.PercentPrecise, l.Percent)
		if percent == nil || slices.ContainsFunc(limits.Limits, func(have *pb.AccountLimit) bool { return have.Name == name }) {
			return
		}
		limit := &pb.AccountLimit{Name: name, UsedPercent: *percent}
		if l.ResetsAt != nil {
			limit.ResetTime = timestamppb.New(*l.ResetsAt)
		}
		limits.Limits = append(limits.Limits, limit)
	}
	listed := func(kind, name string) {
		for _, l := range answer.RateLimits.Limits {
			if l.Kind == kind {
				add(name, l.usageLimit)
			}
		}
	}
	add("5 hours", answer.RateLimits.FiveHour)
	listed("session", "5 hours")
	add("Weekly", answer.RateLimits.SevenDay)
	listed("weekly_all", "Weekly")
	for _, l := range answer.RateLimits.ModelScoped {
		if l.DisplayName != "" {
			add(l.DisplayName+" weekly", l.usageLimit)
		}
	}
	for _, l := range answer.RateLimits.Limits {
		if model := l.Scope.Model.DisplayName; l.Kind == "weekly_scoped" && model != "" {
			add(model+" weekly", l.usageLimit)
		}
	}
	if len(limits.Limits) == 0 {
		return nil
	}
	return limits
}

// window is the maximum context of the model that answered last. The usage also
// lists the models of subagents.
func (s *session) window(l line) int64 {
	if s.callModel != "" && strings.HasPrefix(s.sessionModel, s.callModel) {
		if u, ok := l.ModelUsage[s.sessionModel]; ok {
			return u.ContextWindow
		}
	}
	return l.ModelUsage[s.callModel].ContextWindow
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

func (s *session) endCommand(l line) {
	ended := harness.CompactionEnded{Usage: s.usage(l)}
	if !s.command.compacted {
		ended.Error = cmp.Or(strings.TrimPrefix(s.command.said, "Error: "), strings.Join(l.Errors, "\n"), l.Result, "Claude Code did not compact")
	}
	s.command = nil
	s.events <- ended
	s.askLimits()
}

// usage is what a turn or a command used.
func (s *session) usage(l line) *pb.Usage {
	// The reported cost is the session's total, across resumes.
	delta := l.TotalCostUSD - s.cost
	if delta < 0 {
		delta = l.TotalCostUSD
	}
	s.cost = l.TotalCostUSD
	return &pb.Usage{InputTokens: l.Usage.context(), OutputTokens: l.Usage.Output, CostUsd: delta}
}

func (s *session) endTurn(l line) {
	s.inTurn = false
	ended := harness.TurnEnded{
		Usage:       s.usage(l),
		BudgetSpent: l.Subtype == "error_max_budget_usd",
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
	if window := s.window(l); window > 0 {
		s.events <- harness.ContextUsed{Window: window}
	}
	s.events <- ended
	s.askLimits()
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
