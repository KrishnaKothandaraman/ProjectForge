package claude

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentboard/harness"
)

func TestArgs(t *testing.T) {
	h := &Harness{}
	args := strings.Join(h.args(harness.Options{
		Model: "haiku", SystemPrompt: "be nice", AutoCompactTokens: 100_000, PriorCostUSD: 2, BudgetUSD: 18, ResumeID: "id",
	}, "id"), " ")
	for _, want := range []string{"--permission-mode auto", "--resume id", "--model haiku", "--append-system-prompt be nice --system-prompt-snapshot off", "--autocompact 100000", "--max-budget-usd 20.0000"} {
		if !strings.Contains(args, want) {
			t.Errorf("%q is missing from %s", want, args)
		}
	}
	args = strings.Join((&Harness{PermissionMode: "plan"}).args(harness.Options{}, "new"), " ")
	if !strings.Contains(args, "--session-id new") || !strings.Contains(args, "--permission-mode plan") || strings.Contains(args, "--model") {
		t.Error(args)
	}
}

func TestEnvironment(t *testing.T) {
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("KEPT", "yes")
	env := environment(map[string]string{"NEW": "x"})
	if slices.Contains(env, "CLAUDECODE=1") || !slices.Contains(env, "KEPT=yes") || !slices.Contains(env, "NEW=x") {
		t.Error(env)
	}
}

// play runs a shell script in place of claude.
func play(t *testing.T, script string) harness.Session {
	t.Helper()
	s, err := (&Harness{Command: []string{"sh", "-c", script}}).Start(context.Background(), harness.Options{Cwd: t.TempDir(), PriorCostUSD: 1})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func collect(s harness.Session) (events []harness.Event) {
	for e := range s.Events() {
		events = append(events, e)
	}
	return events
}

func TestTranslatesOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out")
	err := os.WriteFile(path, []byte(`warning: not json
{"type":"system","subtype":"init","session_id":"s1"}
{"type":"user","isReplay":true,"uuid":"unknown","message":{"content":"x"}}
{"type":"user","message":{"content":"synthetic"}}
{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"hm"},{"type":"thinking","thinking":""},{"type":"text","text":"hi"},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls"}}]}}
{"type":"assistant","parent_tool_use_id":"t1","message":{"content":[{"type":"text","text":"subagent"}]}}
{"type":"user","parent_tool_use_id":null,"message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":[{"type":"text","text":"a"},{"type":"image"},{"type":"text","text":"b"}]}]}}
{"type":"system","subtype":"compact_boundary"}
{"type":"result","subtype":"success","stop_reason":"end_turn","total_cost_usd":1.5,"usage":{"input_tokens":1,"cache_creation_input_tokens":2,"cache_read_input_tokens":3,"output_tokens":4}}
{"type":"result","subtype":"success","stop_reason":"max_tokens","total_cost_usd":0.25}
{"type":"result","subtype":"success","stop_reason":"refusal","total_cost_usd":0.25}
{"type":"result","subtype":"error_max_turns","total_cost_usd":0.25}
{"type":"result","subtype":"error_max_budget_usd","total_cost_usd":0.25}
{"type":"result","subtype":"error_during_execution","is_error":true,"terminal_reason":"aborted_tools","total_cost_usd":0.25}`), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	s := play(t, "cat "+path)
	ended := func(reason pb.StopReason, message string, cost float64) harness.TurnEnded {
		return harness.TurnEnded{Reason: reason, Error: message, Usage: &pb.Usage{CostUsd: cost}}
	}
	first := ended(pb.StopReason_STOP_REASON_END_TURN, "", 0.5)
	first.Usage.InputTokens, first.Usage.OutputTokens = 6, 4
	want := []harness.Event{
		harness.SessionStarted{ID: "s1"}, harness.TurnStarted{},
		harness.Thought{Text: "hm"}, harness.Text{Text: "hi"},
		harness.ToolCall{ID: "t1", Title: "Bash", Input: map[string]any{"command": "ls"}},
		harness.ToolResult{ID: "t1", Output: "a\nb", Failed: true},
		harness.Compacted{},
		first,
		ended(pb.StopReason_STOP_REASON_MAX_TOKENS, "", 0.25), // The total went down, so it was reset.
		ended(pb.StopReason_STOP_REASON_REFUSAL, "", 0),
		ended(pb.StopReason_STOP_REASON_MAX_TURN_REQUESTS, "", 0),
		ended(pb.StopReason_STOP_REASON_ERROR, "error_max_budget_usd", 0),
		ended(pb.StopReason_STOP_REASON_CANCELLED, "", 0),
	}
	got := collect(s)
	if len(got) != len(want) {
		t.Fatalf("got %d events: %v", len(got), got)
	}
	for i := range want {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("event %d = %#v, want %#v", i, got[i], want[i])
		}
	}
	if s.Err() != nil {
		t.Error(s.Err())
	}
	if s.Send("m", "late") == nil || s.Interrupt() == nil {
		t.Error("sending to an exited process succeeded")
	}
}

func TestExitError(t *testing.T) {
	s := play(t, "head -c 9000 /dev/zero | tr '\\0' x >&2; echo not logged in >&2; exit 4")
	collect(s)
	if err := s.Err(); err == nil || !strings.Contains(err.Error(), "not logged in") || len(err.Error()) > 4200 {
		t.Errorf("err = %v", err)
	}
}

func TestCloseKillsAProcessThatWillNotExit(t *testing.T) {
	s := play(t, "sleep 60 & wait")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	go collect(s)
	s.Close(ctx)
	if time.Since(started) > 3*time.Second {
		t.Error("Close took too long")
	}
	if s.Send("m", "x") == nil {
		t.Error("sent to a closed session")
	}
}

func TestStartFailure(t *testing.T) {
	if _, err := (&Harness{Command: []string{"/does/not/exist"}}).Start(context.Background(), harness.Options{}); err == nil {
		t.Error("no error")
	}
}
