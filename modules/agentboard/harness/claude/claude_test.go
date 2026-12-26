package claude

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentboard/harness"
)

func TestArgs(t *testing.T) {
	h := &Harness{}
	args := strings.Join(h.args(harness.Options{
		Model: "haiku", SystemPrompt: "be nice", AutoCompactTokens: 100_000, PriorCostUSD: 2, BudgetUSD: 18, ResumeID: "id",
	}, "id"), " ")
	for _, want := range []string{"--permission-mode auto", "--resume id", "--model haiku", "--append-system-prompt be nice --system-prompt-snapshot off", "--autocompact 100000", "--max-budget-usd 18"} {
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
{"type":"system","subtype":"init","session_id":"s1","model":"big[1m]"}
{"type":"control_response","response":{"subtype":"error","error":"unknown request"}}
{"type":"control_response","response":{"subtype":"success","response":{"rate_limits":null}}}
{"type":"control_response","response":{"subtype":"success","response":{"rate_limits":{"limits":[{"kind":"weekly_scoped","percent":1,"scope":{"model":{"display_name":"Fable"}}},{"kind":"weekly_scoped","percent":1,"scope":null},{"kind":"weekly_all","percent":null},{"kind":"new","percent":3},{"kind":"weekly_all","percent":5,"resets_at":null,"scope":null},{"kind":"session","percent":43,"percent_precise":42.5,"resets_at":"2026-12-26T20:00:00+00:00"}]}}}}
{"type":"user","isReplay":true,"uuid":"unknown","message":{"content":"x"}}
{"type":"user","message":{"content":"synthetic"}}
{"type":"assistant","message":{"model":"big","usage":{"input_tokens":1,"cache_creation_input_tokens":20,"cache_read_input_tokens":300,"output_tokens":4000},"content":[{"type":"thinking","thinking":"hm"},{"type":"thinking","thinking":""},{"type":"text","text":"hi"},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls"}}]}}
{"type":"assistant","parent_tool_use_id":"t1","message":{"model":"small","usage":{"input_tokens":7},"content":[{"type":"text","text":"subagent"}]}}
{"type":"user","parent_tool_use_id":null,"message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":[{"type":"text","text":"a"},{"type":"image"},{"type":"text","text":"b"}]}]}}
{"type":"assistant","message":{"model":"big","usage":{"input_tokens":321},"content":[]}}
{"type":"assistant","message":{"model":"<synthetic>","usage":{"input_tokens":0},"content":[]}}
{"type":"system","subtype":"status","status":"compacting"}
{"type":"system","subtype":"status","status":null,"compact_result":"success"}
{"type":"system","subtype":"compact_boundary"}
{"type":"control_response","response":{"response":{"totalTokens":50}}}
{"type":"assistant","message":{"model":"big","usage":{"input_tokens":321},"content":[]}}
{"type":"result","subtype":"success","stop_reason":"end_turn","total_cost_usd":1.5,"usage":{"input_tokens":1,"cache_creation_input_tokens":2,"cache_read_input_tokens":3,"output_tokens":4},"modelUsage":{"big[1m]":{"contextWindow":1000000},"big":{"contextWindow":200000},"small":{"contextWindow":5}}}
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
	overBudget := ended(pb.StopReason_STOP_REASON_ERROR, "error_max_budget_usd", 0)
	overBudget.BudgetSpent = true
	want := []harness.Event{
		harness.SessionStarted{ID: "s1"}, harness.TurnStarted{},
		harness.LimitsReported{Limits: &pb.AccountLimits{Limits: []*pb.AccountLimit{
			{Name: "5 hours", UsedPercent: 42.5, ResetTime: timestamppb.New(time.Date(2026, 12, 26, 20, 0, 0, 0, time.UTC))},
			{Name: "Weekly", UsedPercent: 5},
			{Name: "Fable weekly", UsedPercent: 1},
		}}},
		harness.ContextUsed{Tokens: 321},
		harness.Thought{Text: "hm"}, harness.Text{Text: "hi"},
		harness.ToolCall{ID: "t1", Title: "Bash", Input: map[string]any{"command": "ls"}},
		harness.ToolResult{ID: "t1", Output: "a\nb", Failed: true},
		harness.CompactionStarted{}, harness.CompactionEnded{}, harness.Compacted{},
		harness.ContextUsed{Tokens: 50},
		harness.ContextUsed{Tokens: 321},
		harness.ContextUsed{Window: 1_000_000},
		first,
		ended(pb.StopReason_STOP_REASON_MAX_TOKENS, "", 0.25), // The total went down, so it was reset.
		ended(pb.StopReason_STOP_REASON_REFUSAL, "", 0),
		ended(pb.StopReason_STOP_REASON_MAX_TURN_REQUESTS, "", 0),
		overBudget,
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

// The window is that of the model that answered, even after a switch.
// The answers of Claude Code 2.1.358 to a /compact message, shortened.
func TestCompact(t *testing.T) {
	const begin = `{"type":"command_lifecycle","command_uuid":"ID","state":"started"}
{"type":"system","subtype":"status","status":"compacting"}
`
	const result = `{"type":"result","subtype":"success","total_cost_usd":1.5}
`
	for name, test := range map[string]struct {
		output string
		want   []harness.Event
	}{
		"success": {begin + `{"type":"system","subtype":"status","status":null,"compact_result":"success"}
{"type":"system","subtype":"init","session_id":"s1","model":"big"}
{"type":"system","subtype":"compact_boundary"}
{"type":"user","isReplay":true,"uuid":"ID","message":{"content":"/compact"}}
` + result + `{"type":"control_response","response":{"response":{"totalTokens":50}}}
`, []harness.Event{
			harness.CompactionStarted{}, harness.SessionStarted{ID: "s1"}, harness.Compacted{},
			harness.CompactionEnded{Usage: &pb.Usage{CostUsd: 0.5}}, harness.ContextUsed{Tokens: 50},
		}},
		"nothing to compact": {`{"type":"command_lifecycle","command_uuid":"ID","state":"started"}
{"type":"system","subtype":"init","session_id":"s1","model":"big"}
{"type":"assistant","message":{"model":"<synthetic>","content":[{"type":"text","text":"Error: No messages to compact"}]}}
` + result, []harness.Event{
			harness.SessionStarted{ID: "s1"}, harness.CompactionEnded{Error: "No messages to compact", Usage: &pb.Usage{CostUsd: 0.5}},
		}},
		"failure": {begin + `{"type":"system","subtype":"status","status":null,"compact_result":"failed","compact_error":"overloaded"}
` + result, []harness.Event{
			harness.CompactionStarted{}, harness.CompactionEnded{Error: "overloaded", Usage: &pb.Usage{CostUsd: 0.5}},
		}},
		"failure of an automatic one": {`{"type":"system","subtype":"status","status":"compacting"}
{"type":"system","subtype":"status","status":null,"compact_result":"failed"}
`, []harness.Event{
			harness.CompactionStarted{}, harness.CompactionEnded{Error: "failed"},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "out")
			if err := os.WriteFile(path, []byte(test.output), 0o600); err != nil {
				t.Fatal(err)
			}
			s := play(t, `id=$(grep -m1 /compact | sed 's/.*"uuid":"\([^"]*\)".*/\1/'); sed "s/ID/$id/" `+path)
			if err := s.Compact(); err != nil {
				t.Fatal(err)
			}
			var got []harness.Event
			for _, e := range collect(s) {
				if _, ok := e.(harness.LimitsReported); !ok {
					got = append(got, e)
				}
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Errorf("got  %+v\nwant %+v", got, test.want)
			}
		})
	}
}

func TestWindow(t *testing.T) {
	var l line
	if err := json.Unmarshal([]byte(`{"modelUsage":{"big":{"contextWindow":9},"small":{"contextWindow":5}}}`), &l); err != nil {
		t.Fatal(err)
	}
	for call, want := range map[string]int64{"big": 9, "small": 5, "other": 0, "": 0} {
		if got := (&session{sessionModel: "big", callModel: call}).window(l); got != want {
			t.Errorf("window for %q = %d, want %d", call, got, want)
		}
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

func TestParseLimits(t *testing.T) {
	// As sent by Claude Code 2.1.358, without the fields that agentd ignores.
	const fields = `"five_hour":{"utilization":52,"utilization_precise":51.9,"resets_at":"2026-12-26T19:10:00+00:00","limit_dollars":null},
		"seven_day":{"utilization":5,"resets_at":null},"seven_day_opus":null,
		"model_scoped":[{"display_name":"Fable","utilization":0,"utilization_precise":0,"resets_at":"2026-12-29T13:00:00+00:00"}]`
	const list = `"limits":[{"kind":"session","percent":1},{"kind":"weekly_all","percent":2},
		{"kind":"weekly_scoped","percent":3,"scope":{"model":{"display_name":"Fable"}}}]`
	for name, test := range map[string]struct{ limits, want string }{
		"fields":        {fields, "5 hours 51.9 19:10, Weekly 5, Fable weekly 0 13:00"},
		"list":          {list, "5 hours 1, Weekly 2, Fable weekly 3"},
		"both":          {fields + "," + list, "5 hours 51.9 19:10, Weekly 5, Fable weekly 0 13:00"},
		"some fields":   {`"five_hour":null,"seven_day":{"utilization":null},"model_scoped":null,` + list, "5 hours 1, Weekly 2, Fable weekly 3"},
		"nameless":      {`"model_scoped":[{"utilization":4},{"display_name":"X"}]`, ""},
		"neither":       {`"five_hour":null,"limits":[]`, ""},
		"unknown shape": {`"five_hour":7`, ""},
	} {
		var got []string
		for _, l := range parseLimits(json.RawMessage(`{"rate_limits":{` + test.limits + `}}`)).GetLimits() {
			text := fmt.Sprint(l.Name, " ", l.UsedPercent)
			if l.ResetTime != nil {
				text += l.ResetTime.AsTime().Format(" 15:04")
			}
			got = append(got, text)
		}
		if strings.Join(got, ", ") != test.want {
			t.Errorf("%s = %q, want %q", name, got, test.want)
		}
	}
}
