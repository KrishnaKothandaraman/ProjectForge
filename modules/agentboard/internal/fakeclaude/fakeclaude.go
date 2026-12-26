// Package fakeclaude imitates "claude -p" with stream-json, for tests.
//
// It obeys lines in a message that start with "!":
//
//	!say TEXT     print assistant text
//	!sh COMMAND   run a tool; $MSG is the last message read, $MSG_ID its ID
//	!cost USD     make the turn cost more
//	!context N    make a model call with N tokens of context
//	!compact      compact the context, as the real one does by itself
//	!nocompact    make the next /compact fail
//	!limit N      use N percent of the account's limits
//	!error TEXT   end the turn with an error
//	!exit         die at once
//
// "/compact" as a whole message compacts between turns, which takes a moment.
//
// Like the real thing it reads new messages between tool calls, echoes them when
// it does, can be interrupted, and reports a session's cost across resumes.
// Sessions are files in $FAKECLAUDE_DIR.
package fakeclaude

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type input struct {
	Type      string `json:"type"`
	UUID      string `json:"uuid"`
	RequestID string `json:"request_id"`
	Request   struct {
		Subtype string `json:"subtype"`
	} `json:"request"`
	Message struct {
		Content string `json:"content"`
	} `json:"message"`
}

// compactedTokens is the context's size after a compaction.
const compactedTokens = 2600

type object = map[string]any

func emit(o object) {
	data, _ := json.Marshal(o)
	fmt.Println(string(data))
}

var messageID = regexp.MustCompile(`<message id="([^"]+)"`)

// Main runs the fake with the process's arguments and exits.
func Main() {
	args := os.Args[1:]
	after := func(flag string) string {
		if i := slices.Index(args, flag); i >= 0 {
			return args[i+1]
		}
		return ""
	}
	session, cost := after("--session-id"), 0.0
	if resumed := after("--resume"); resumed != "" {
		session = resumed
		data, err := os.ReadFile(filepath.Join(os.Getenv("FAKECLAUDE_DIR"), session))
		if err != nil {
			fmt.Fprintln(os.Stderr, "No conversation found with session ID:", session)
			os.Exit(1)
		}
		cost, _ = strconv.ParseFloat(string(data), 64)
	}

	budget, _ := strconv.ParseFloat(after("--max-budget-usd"), 64)
	prior := cost // Does not count against the budget.

	var limit atomic.Int64
	messages := make(chan input, 100)
	interrupts := make(chan input, 10)
	go func() {
		defer close(messages)
		called := false // The real one leaves out limits of models after a model call.
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			var in input
			json.Unmarshal(scanner.Bytes(), &in)
			if in.Request.Subtype == "get_usage" {
				limits := object{"five_hour": object{"utilization": limit.Load(), "resets_at": nil}}
				if !called {
					limits["model_scoped"] = []object{{"display_name": "Fable", "utilization": 7, "resets_at": nil}}
				}
				emit(object{"type": "control_response", "response": object{"request_id": in.RequestID, "subtype": "success",
					"response": object{"rate_limits": limits}}})
			} else if in.Request.Subtype == "get_context_usage" {
				emit(object{"type": "control_response", "response": object{"request_id": in.RequestID, "subtype": "success",
					"response": object{"totalTokens": compactedTokens}}})
			} else if in.Type == "control_request" {
				interrupts <- in
			} else {
				called = true
				messages <- in
			}
		}
	}()

	compact := func() {
		emit(object{"type": "system", "subtype": "status", "status": "compacting"})
		time.Sleep(300 * time.Millisecond)
		emit(object{"type": "system", "subtype": "status", "status": nil, "compact_result": "success"})
	}
	refuse := false
	for first := range messages {
		if first.Message.Content == "/compact" {
			emit(object{"type": "command_lifecycle", "command_uuid": first.UUID, "state": "started"})
			result := object{"type": "result", "subtype": "success", "total_cost_usd": cost}
			if refuse {
				emit(object{"type": "system", "subtype": "init", "session_id": session, "model": "fake"})
				emit(object{"type": "assistant", "message": object{"content": []object{{"type": "text", "text": "Error: No messages to compact"}}}})
			} else {
				compact()
				cost += 0.02
				result["total_cost_usd"] = cost
				emit(object{"type": "system", "subtype": "init", "session_id": session, "model": "fake"})
				emit(object{"type": "system", "subtype": "compact_boundary"})
			}
			refuse = false
			emit(object{"type": "user", "uuid": first.UUID, "isReplay": true, "message": object{"content": "/compact"}})
			emit(result)
			continue
		}
		cost += 0.01
		os.WriteFile(filepath.Join(os.Getenv("FAKECLAUDE_DIR"), session), []byte(fmt.Sprint(cost)), 0o600)
		emit(object{"type": "system", "subtype": "init", "session_id": session, "model": "fake"})
		var todo []string
		read := func(in input) {
			emit(object{"type": "user", "uuid": in.UUID, "isReplay": true, "message": object{"content": in.Message.Content}})
			os.Setenv("MSG", in.Message.Content)
			if m := messageID.FindStringSubmatch(in.Message.Content); m != nil {
				os.Setenv("MSG_ID", m[1])
			}
			for line := range strings.Lines(in.Message.Content) {
				if strings.HasPrefix(line, "!") {
					todo = append(todo, strings.TrimSpace(line[1:]))
				}
			}
		}
		read(first)
		result := object{"type": "result", "subtype": "success", "stop_reason": "end_turn", "terminal_reason": "completed"}
		for calls := 0; len(todo) > 0; calls++ {
			// Like the real one, it keeps running but refuses every further turn.
			if budget > 0 && cost-prior >= budget {
				result["subtype"], result["is_error"], result["errors"] = "error_max_budget_usd", true, []string{"Reached maximum budget"}
				break
			}
			verb, rest, _ := strings.Cut(todo[0], " ")
			todo = todo[1:]
			switch verb {
			case "say":
				emit(object{"type": "assistant", "message": object{"content": []object{{"type": "text", "text": rest}}}})
			case "context":
				tokens, _ := strconv.Atoi(rest)
				emit(object{"type": "assistant", "message": object{"model": "fake", "content": []object{},
					"usage": object{"input_tokens": 1, "cache_read_input_tokens": tokens - 1}}})
				result["modelUsage"] = object{"fake": object{"contextWindow": 1_000_000}}
			case "nocompact":
				refuse = true
			case "compact":
				compact()
				emit(object{"type": "system", "subtype": "compact_boundary"})
			case "limit":
				percent, _ := strconv.ParseInt(rest, 10, 64)
				limit.Store(percent)
			case "cost":
				extra, _ := strconv.ParseFloat(rest, 64)
				cost += extra
			case "error":
				result["subtype"], result["is_error"], result["result"] = "success", true, rest
			case "exit":
				fmt.Fprintln(os.Stderr, "fake crash")
				os.Exit(3)
			case "sh":
				id := fmt.Sprint("tool", calls)
				emit(object{"type": "assistant", "message": object{"content": []object{
					{"type": "tool_use", "id": id, "name": "Bash", "input": object{"command": rest}}}}})
				ctx, cancel := context.WithCancel(context.Background())
				finished := make(chan struct{})
				go func() {
					select {
					case in := <-interrupts:
						emit(object{"type": "control_response", "response": object{"request_id": in.RequestID}})
						result["subtype"], result["is_error"], result["terminal_reason"] = "error_during_execution", true, "aborted_tools"
						todo = nil
						cancel()
					case <-finished:
					}
				}()
				command := exec.CommandContext(ctx, "sh", "-c", rest)
				command.WaitDelay = 10 * time.Millisecond
				output, err := command.CombinedOutput()
				close(finished)
				emit(object{"type": "user", "message": object{"content": []object{
					{"type": "tool_result", "tool_use_id": id, "is_error": err != nil, "content": string(output)}}}})
				cancel()
			}
			for more := true; more && result["is_error"] == nil; {
				select {
				case in, ok := <-messages:
					if more = ok; ok {
						read(in)
					}
				default:
					more = false
				}
			}
		}
		result["total_cost_usd"] = cost
		result["usage"] = object{"input_tokens": 10, "output_tokens": 5}
		os.WriteFile(filepath.Join(os.Getenv("FAKECLAUDE_DIR"), session), []byte(fmt.Sprint(cost)), 0o600)
		emit(result)
	}
	os.Exit(0)
}
