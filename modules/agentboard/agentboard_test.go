package agentboard_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"

	"projectforge/modules/agentboard/agentd"
	"projectforge/modules/agentboard/ctl"
	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentboard/internal/fakeclaude"
	"projectforge/modules/agentboard/store"
)

// The test binary doubles as the fake Claude and as the agentctl that fake
// agents call.
func TestMain(m *testing.M) {
	switch os.Getenv("AGENTBOARD_TEST_ROLE") {
	case "fakeclaude":
		fakeclaude.Main()
	case "agentctl":
		os.Exit(ctl.Run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	dir, err := os.MkdirTemp("", "agentboard")
	if err != nil {
		panic(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nAGENTBOARD_TEST_ROLE=agentctl exec '%s' \"$@\"\n", os.Args[0])
	if err := os.WriteFile(filepath.Join(dir, "agentctl"), []byte(script), 0o755); err != nil {
		panic(err)
	}
	os.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	os.Setenv("FAKECLAUDE_DIR", dir)
	os.Unsetenv("AGENTD_AGENT_ID")
	// Race-enabled children would otherwise each sleep a second on exit.
	os.Setenv("GORACE", "atexit_sleep_ms=0")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// realClaude runs the tests that use Claude Code itself. They spend tokens.
var realClaude = os.Getenv("AGENTBOARD_REAL_CLAUDE") != ""

var wait = func() time.Duration {
	if realClaude {
		return 80 * time.Second
	}
	return 10 * time.Second
}()

type env struct {
	t        *testing.T
	ctx      context.Context
	dir      string
	cfg      agentd.Config
	agents   pb.AgentServiceClient
	sessions pb.SessionServiceClient
	chief    *pb.Agent
	stop     func()
}

func start(t *testing.T, configure ...func(*agentd.Config)) *env {
	t.Helper()
	// Unix socket paths are short, so t.TempDir will not do.
	dir, err := os.MkdirTemp("", "ab")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	cfg := agentd.DefaultConfig()
	cfg.Cwd = dir
	cfg.Harnesses = map[string]agentd.HarnessConfig{
		"claude": {Type: "claude", Command: []string{"env", "AGENTBOARD_TEST_ROLE=fakeclaude", os.Args[0]}},
		"broken": {Type: "claude", Command: []string{"sh", "-c", "echo no login >&2; exit 1"}},
		"absent": {Type: "claude", Command: []string{"/does/not/exist"}},
	}
	for _, f := range configure {
		f(&cfg)
	}
	e := &env{t: t, dir: dir, cfg: cfg}
	ctx, cancel := context.WithTimeout(context.Background(), 3*wait)
	t.Cleanup(cancel)
	e.ctx = ctx
	e.serve()
	t.Cleanup(func() { e.stop() })
	e.chief = e.byName("Fleet Chief")
	return e
}

func (e *env) socket() string   { return filepath.Join(e.dir, "s", "agentd.sock") }
func (e *env) database() string { return filepath.Join(e.dir, "db", "agentd.db") }

func (e *env) serve() {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ready, done := make(chan struct{}), make(chan error, 1)
	go func() {
		done <- agentd.Serve(ctx, e.cfg, e.socket(), e.database(), func() { close(ready) })
	}()
	select {
	case <-ready:
	case err := <-done:
		e.t.Fatal(err)
	}
	conn, err := grpc.NewClient("unix:"+e.socket(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		e.t.Fatal(err)
	}
	e.agents, e.sessions = pb.NewAgentServiceClient(conn), pb.NewSessionServiceClient(conn)
	stopped := false
	e.stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if err := <-done; err != nil {
			e.t.Error(err)
		}
		conn.Close()
	}
}

func (e *env) check(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) code(err error, want codes.Code) {
	e.t.Helper()
	if status.Code(err) != want {
		e.t.Errorf("got error %v, want code %v", err, want)
	}
}

// as makes calls on behalf of an agent.
func (e *env) as(a *pb.Agent) context.Context {
	return metadata.AppendToOutgoingContext(e.ctx, agentd.AgentIDKey, a.Id)
}

func (e *env) byName(name string) *pb.Agent {
	e.t.Helper()
	resp, err := e.agents.ListAgents(e.ctx, &pb.ListAgentsRequest{Filter: name})
	e.check(err)
	for _, a := range resp.Agents {
		if a.Name == name {
			return a
		}
	}
	e.t.Fatalf("no agent %q", name)
	return nil
}

func (e *env) get(a *pb.Agent) *pb.Agent {
	e.t.Helper()
	resp, err := e.agents.GetAgent(e.ctx, &pb.GetAgentRequest{AgentId: a.Id})
	e.check(err)
	return resp.Agent
}

func (e *env) spawn(ctx context.Context, name string, config *pb.AgentConfig) *pb.Agent {
	e.t.Helper()
	resp, err := e.agents.SpawnAgent(ctx, &pb.SpawnAgentRequest{Name: name, Config: config})
	e.check(err)
	return resp.Agent
}

func (e *env) send(text string, to ...*pb.Agent) *pb.Message {
	e.t.Helper()
	req := &pb.SendMessageRequest{Text: text, Client: "agentlens"}
	for _, a := range to {
		req.RecipientAgentIds = append(req.RecipientAgentIds, a.Id)
	}
	resp, err := e.agents.SendMessage(e.ctx, req)
	e.check(err)
	return resp.Message
}

func (e *env) until(what string, ok func() bool) {
	e.t.Helper()
	for deadline := time.Now().Add(wait); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (e *env) untilState(a *pb.Agent, want pb.AgentState) *pb.Agent {
	e.t.Helper()
	e.until(a.Name+" to be "+want.String(), func() bool { return e.get(a).State == want })
	return e.get(a)
}

func (e *env) untilDelivery(m *pb.Message, want pb.DeliveryState) {
	e.t.Helper()
	e.until("message to be "+want.String(), func() bool {
		resp, err := e.agents.GetMessage(e.ctx, &pb.GetMessageRequest{MessageId: m.Id})
		e.check(err)
		return !slices.ContainsFunc(resp.Message.Deliveries, func(d *pb.Delivery) bool { return d.State != want })
	})
}

// watch collects events until ok accepts one.
func (e *env) watch(req *pb.WatchEventsRequest, ok func(*pb.Event) bool) []*pb.Event {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.ctx, wait)
	defer cancel()
	stream, err := e.agents.WatchEvents(ctx, req)
	e.check(err)
	var events []*pb.Event
	for {
		resp, err := stream.Recv()
		if err != nil {
			e.t.Fatalf("event did not arrive: %v; got %v", err, events)
		}
		events = append(events, resp.Event)
		if ok(resp.Event) {
			return events
		}
	}
}

// lastSequence is the newest event when it is called.
func (e *env) lastSequence() int64 {
	db, err := store.Open(e.database())
	e.check(err)
	defer db.Close()
	n, err := db.LastSequence(e.ctx)
	e.check(err)
	return n
}

// untilMessage waits for a message with text in its first line.
func (e *env) untilMessage(text string) *pb.Message {
	e.t.Helper()
	events := e.watch(&pb.WatchEventsRequest{}, func(ev *pb.Event) bool {
		// Later lines may only tell a fake agent to send the text.
		first, _, _ := strings.Cut(ev.GetMessageCreated().GetText(), "\n")
		return strings.Contains(first, text)
	})
	return events[len(events)-1].GetMessageCreated()
}

func (e *env) prompt(a *pb.Agent, text string) (string, pb.StopReason, error) {
	e.t.Helper()
	stream, err := e.sessions.Prompt(e.ctx, &pb.PromptRequest{SessionId: e.get(a).CurrentSessionId, Text: text})
	e.check(err)
	var said []string
	for {
		resp, err := stream.Recv()
		if err != nil {
			return strings.Join(said, "|"), 0, err
		}
		if chunk := resp.GetUpdate().GetAgentMessageChunk(); chunk != nil {
			said = append(said, chunk.Text)
		}
		if resp.GetStopReason() != 0 {
			return strings.Join(said, "|"), resp.GetStopReason(), nil
		}
	}
}

// ctl runs agentctl as the operator.
func (e *env) ctl(stdin string, args ...string) (stdout, stderr string, code int) {
	var out, errOut bytes.Buffer
	code = ctl.Run(e.ctx, args, strings.NewReader(stdin), &out, &errOut)
	return out.String(), errOut.String(), code
}

func TestPromptStreamsATurn(t *testing.T) {
	t.Parallel()
	e := start(t)
	said, reason, err := e.prompt(e.chief, "!say hello\n!sh echo tool\n!say bye")
	e.check(err)
	if said != "hello|bye" || reason != pb.StopReason_STOP_REASON_END_TURN {
		t.Errorf("got %q, %v", said, reason)
	}
	chief := e.untilState(e.chief, pb.AgentState_AGENT_STATE_IDLE)
	if u := chief.Usage; u.CostUsd < 0.009 || u.InputTokens != 10 || u.OutputTokens != 5 {
		t.Errorf("usage = %v", u)
	}
}

// The scenario in DESIGN.md: the operator asks the Chief to ask the Lead.
func TestAgentsTalkToEachOther(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.check(func() error {
		_, _, err := e.prompt(e.chief, `!sh agentctl spawn --name "Agent Lead" --description "leads project x"`)
		return err
	}())
	lead := e.byName("Agent Lead")
	if lead.ParentId != e.chief.Id || lead.Depth != 1 {
		t.Fatalf("lead = %v", lead)
	}

	meta, _ := structpb.NewStruct(map[string]any{"channel": "c1"})
	resp, err := e.agents.SendMessage(e.ctx, &pb.SendMessageRequest{
		RecipientAgentIds: []string{e.chief.Id}, Client: "agentlens", Context: "#fire", Metadata: meta,
		Text: "@Fleet Chief ask the lead\n" +
			`!sh printf '%s\n' "Where are you blocked?" '!sh agentctl reply $MSG_ID "on the tests"' | agentctl send --to "agent lead" -` + "\n" +
			`!sh agentctl reply $MSG_ID "asking now"`,
	})
	e.check(err)

	question := e.untilMessage("Where are you blocked?")
	if question.Sender.GetAgentId() != e.chief.Id || question.Deliveries[0].AgentId != lead.Id {
		t.Errorf("question = %v", question)
	}
	answer := e.untilMessage("on the tests")
	if answer.Sender.GetAgentId() != lead.Id || answer.InReplyTo != question.Id || answer.Deliveries[0].AgentId != e.chief.Id {
		t.Errorf("answer = %v", answer)
	}
	e.untilDelivery(answer, pb.DeliveryState_DELIVERY_STATE_READ)
	e.untilDelivery(resp.Message, pb.DeliveryState_DELIVERY_STATE_READ)

	reply := e.untilMessage("asking now")
	if len(reply.Deliveries) != 0 || reply.InReplyTo != resp.Message.Id || reply.Context != "#fire" ||
		reply.Metadata.Fields["channel"].GetStringValue() != "c1" {
		t.Errorf("reply = %v", reply)
	}
}

func TestMessageIsReadDuringATurn(t *testing.T) {
	t.Parallel()
	e := start(t)
	first := e.send("!sh sleep 0.5\n!say end", e.chief)
	e.untilDelivery(first, pb.DeliveryState_DELIVERY_STATE_READ)
	second := e.send("!say second", e.chief)
	e.untilDelivery(second, pb.DeliveryState_DELIVERY_STATE_READ)
	e.untilState(e.chief, pb.AgentState_AGENT_STATE_IDLE)

	turns, states := 0, []pb.DeliveryState{}
	last, err := e.agents.GetMessage(e.ctx, &pb.GetMessageRequest{MessageId: second.Id})
	e.check(err)
	if len(last.Message.Deliveries) != 1 {
		t.Fatal(last)
	}
	e.watch(&pb.WatchEventsRequest{IncludeSessionUpdates: true}, func(ev *pb.Event) bool {
		if ev.GetSessionUpdate().GetTurnStarted() != nil {
			turns++
		}
		if c := ev.GetDeliveryChanged(); c.GetMessageId() == second.Id {
			states = append(states, c.Delivery.State)
		}
		return ev.GetSessionUpdate().GetTurnEnded() != nil
	})
	if turns != 1 || !slices.Equal(states, []pb.DeliveryState{pb.DeliveryState_DELIVERY_STATE_DELIVERED, pb.DeliveryState_DELIVERY_STATE_READ}) {
		t.Errorf("turns = %d, states = %v", turns, states)
	}
}

func TestTreeRules(t *testing.T) {
	t.Parallel()
	e := start(t)
	lead := e.spawn(e.as(e.chief), "Lead", nil)
	other := e.spawn(e.ctx, "Other", nil)
	helper := e.spawn(e.as(lead), "Helper", &pb.AgentConfig{Model: "haiku", Cwd: "/", SystemPrompt: "x", AutoCompactTokens: new(int64(200_000))})
	if lead.Config.Model != "sonnet" || helper.Config.Model != "haiku" || e.chief.Config.Model != "" {
		t.Errorf("models = %q, %q, %q", lead.Config.Model, helper.Config.Model, e.chief.Config.Model)
	}
	if helper.Depth != 2 || helper.Config.Cwd != "/" || helper.Config.GetAutoCompactTokens() != 200_000 || helper.Config.GetBudgetUsd() != 20 {
		t.Errorf("helper = %v", helper)
	}

	spawn := func(ctx context.Context, req *pb.SpawnAgentRequest, want codes.Code) {
		t.Helper()
		_, err := e.agents.SpawnAgent(ctx, req)
		e.code(err, want)
	}
	spawn(e.as(helper), &pb.SpawnAgentRequest{Name: "Too deep"}, codes.ResourceExhausted)
	spawn(e.as(lead), &pb.SpawnAgentRequest{Name: "x", ParentId: other.Id}, codes.PermissionDenied)
	spawn(e.as(&pb.Agent{Id: "ghost"}), &pb.SpawnAgentRequest{Name: "x"}, codes.PermissionDenied)
	spawn(e.ctx, &pb.SpawnAgentRequest{Name: "lead"}, codes.AlreadyExists)
	spawn(e.ctx, &pb.SpawnAgentRequest{Name: " "}, codes.InvalidArgument)
	spawn(e.ctx, &pb.SpawnAgentRequest{Name: "x", Config: &pb.AgentConfig{Cwd: "relative"}}, codes.InvalidArgument)
	spawn(e.ctx, &pb.SpawnAgentRequest{Name: "x", Config: &pb.AgentConfig{Harness: "nope"}}, codes.InvalidArgument)
	spawn(e.ctx, &pb.SpawnAgentRequest{Name: "x", ParentId: "nope"}, codes.NotFound)

	stop := func(ctx context.Context, a *pb.Agent, want codes.Code) {
		t.Helper()
		_, err := e.agents.StopAgent(ctx, &pb.StopAgentRequest{AgentId: a.Id})
		e.code(err, want)
	}
	stop(e.as(other), helper, codes.PermissionDenied)
	stop(e.as(helper), lead, codes.PermissionDenied)
	stop(e.as(lead), lead, codes.PermissionDenied)
	stop(e.as(&pb.Agent{Id: "ghost"}), lead, codes.PermissionDenied)
	stop(e.as(e.chief), helper, codes.OK) // A grandchild is a descendant.

	list, err := e.agents.ListAgents(e.ctx, &pb.ListAgentsRequest{AncestorId: e.chief.Id, States: []pb.AgentState{pb.AgentState_AGENT_STATE_IDLE}})
	e.check(err)
	if len(list.Agents) != 2 {
		t.Errorf("idle descendants = %v", list.Agents)
	}
}

func TestStopCascadesAndResumeContinues(t *testing.T) {
	t.Parallel()
	e := start(t)
	lead := e.spawn(e.ctx, "Lead", nil)
	helper := e.spawn(e.as(lead), "Helper", nil)
	e.untilDelivery(e.send("!sh sleep 30", helper), pb.DeliveryState_DELIVERY_STATE_READ)

	resp, err := e.agents.StopAgent(e.ctx, &pb.StopAgentRequest{AgentId: lead.Id, Reason: "enough"})
	e.check(err)
	if !slices.Equal(resp.StoppedAgentIds, []string{helper.Id, lead.Id}) {
		t.Errorf("stopped %v, want the helper first", resp.StoppedAgentIds)
	}
	if h := e.get(helper); h.State != pb.AgentState_AGENT_STATE_STOPPED || h.StateReason != "enough" {
		t.Errorf("helper = %v", h)
	}
	resp, err = e.agents.StopAgent(e.ctx, &pb.StopAgentRequest{AgentId: lead.Id})
	e.check(err)
	if len(resp.StoppedAgentIds) != 0 {
		t.Errorf("stopped twice: %v", resp)
	}

	_, err = e.agents.SendMessage(e.ctx, &pb.SendMessageRequest{RecipientAgentIds: []string{helper.Id}, Text: "hi"})
	e.code(err, codes.FailedPrecondition)
	_, err = e.agents.SpawnAgent(e.as(lead), &pb.SpawnAgentRequest{Name: "x"})
	e.code(err, codes.FailedPrecondition)
	_, err = e.sessions.NewSession(e.ctx, &pb.NewSessionRequest{AgentId: helper.Id})
	e.code(err, codes.FailedPrecondition)

	_, err = e.sessions.ResumeSession(e.as(lead), &pb.ResumeSessionRequest{SessionId: helper.CurrentSessionId})
	e.check(err)
	said, _, err := e.prompt(helper, "!say back")
	e.check(err)
	if said != "back" {
		t.Errorf("said %q", said)
	}
}

func TestStopWaitsForGracePeriod(t *testing.T) {
	t.Parallel()
	e := start(t)
	lead := e.spawn(e.ctx, "Lead", nil)
	e.untilDelivery(e.send("!sh sleep 0.4\n!say finished", lead), pb.DeliveryState_DELIVERY_STATE_READ)
	stopped := make(chan error, 1)
	go func() {
		_, err := e.agents.StopAgent(e.ctx, &pb.StopAgentRequest{AgentId: lead.Id, GracePeriod: durationpb.New(wait)})
		stopped <- err
	}()
	// No new work while it winds down.
	e.until("messages to be refused", func() bool {
		_, err := e.agents.SendMessage(e.ctx, &pb.SendMessageRequest{RecipientAgentIds: []string{lead.Id}, Text: "more"})
		return status.Code(err) == codes.FailedPrecondition
	})
	_, err := e.sessions.ResumeSession(e.ctx, &pb.ResumeSessionRequest{SessionId: lead.CurrentSessionId})
	e.code(err, codes.FailedPrecondition)
	e.check(<-stopped)
	events := e.watch(&pb.WatchEventsRequest{IncludeSessionUpdates: true, AgentIds: []string{lead.Id}}, func(ev *pb.Event) bool {
		return ev.GetSessionUpdate().GetTurnEnded() != nil
	})
	if r := events[len(events)-1].GetSessionUpdate().GetTurnEnded().StopReason; r != pb.StopReason_STOP_REASON_END_TURN {
		t.Errorf("turn ended with %v", r)
	}

	// A grace period that is too short, and one abandoned by its caller.
	for _, name := range []string{"Slow", "Kept"} {
		a := e.spawn(e.ctx, name, nil)
		e.untilDelivery(e.send("!sh sleep 30", a), pb.DeliveryState_DELIVERY_STATE_READ)
		ctx, grace, want := e.ctx, 20*time.Millisecond, pb.AgentState_AGENT_STATE_STOPPED
		if name == "Kept" {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(e.ctx, 50*time.Millisecond)
			defer cancel()
			grace, want = wait, pb.AgentState_AGENT_STATE_RUNNING
		}
		e.agents.StopAgent(ctx, &pb.StopAgentRequest{AgentId: a.Id, GracePeriod: durationpb.New(grace)})
		if got := e.get(a).State; got != want {
			t.Errorf("%s is %v, want %v", name, got, want)
		}
	}
}

func TestDelete(t *testing.T) {
	t.Parallel()
	e := start(t)
	lead := e.spawn(e.ctx, "Lead", nil)
	helper := e.spawn(e.as(lead), "Helper", nil)
	_, err := e.agents.DeleteAgent(e.ctx, &pb.DeleteAgentRequest{AgentId: e.chief.Id})
	e.code(err, codes.FailedPrecondition)
	_, err = e.agents.DeleteAgent(e.as(helper), &pb.DeleteAgentRequest{AgentId: lead.Id})
	e.code(err, codes.PermissionDenied)

	fromLead, err := e.agents.SendMessage(e.as(lead), &pb.SendMessageRequest{RecipientAgentIds: []string{e.chief.Id}, Text: "hi"})
	e.check(err)
	resp, err := e.agents.DeleteAgent(e.as(e.chief), &pb.DeleteAgentRequest{AgentId: lead.Id})
	e.check(err)
	if !slices.Equal(resp.DeletedAgentIds, []string{helper.Id, lead.Id}) {
		t.Errorf("deleted %v", resp.DeletedAgentIds)
	}
	_, err = e.agents.GetAgent(e.ctx, &pb.GetAgentRequest{AgentId: lead.Id})
	e.code(err, codes.NotFound)
	_, err = e.agents.ReplyMessage(e.as(e.chief), &pb.ReplyMessageRequest{MessageId: fromLead.Message.Id, Text: "late"})
	e.code(err, codes.NotFound)
	_, err = e.agents.SpawnAgent(e.as(lead), &pb.SpawnAgentRequest{Name: "x"})
	e.code(err, codes.PermissionDenied)
	e.spawn(e.ctx, "Lead", nil) // The name is free again.
	list, err := e.agents.ListAgents(e.ctx, &pb.ListAgentsRequest{IncludeDeleted: true})
	e.check(err)
	if len(list.Agents) != 4 {
		t.Errorf("got %d agents, want 4", len(list.Agents))
	}
	e.watch(&pb.WatchEventsRequest{AgentIds: []string{lead.Id}}, func(ev *pb.Event) bool { return ev.GetAgentDeletedId() == lead.Id })
}

func TestBrokenHarnessFailsAndTellsParent(t *testing.T) {
	t.Parallel()
	e := start(t)
	for _, name := range []string{"broken", "absent"} {
		a := e.spawn(e.ctx, "Uses "+name, &pb.AgentConfig{Harness: name})
		m := e.send("hi", a)
		e.untilDelivery(m, pb.DeliveryState_DELIVERY_STATE_FAILED)
		a = e.untilState(a, pb.AgentState_AGENT_STATE_FAILED)
		if name == "broken" && !strings.Contains(a.StateReason, "no login") {
			t.Errorf("reason = %q", a.StateReason)
		}
		notice := e.untilMessage(fmt.Sprintf("Your agent %q", a.Name))
		if notice.Sender.GetClient() != "agentd" || notice.Deliveries[0].AgentId != e.chief.Id {
			t.Errorf("notice = %v", notice)
		}
		// The next message tries again, and Prompt reports the failure.
		_, _, err := e.prompt(a, "again")
		e.code(err, codes.Aborted)
	}
}

func TestCrashDuringTurn(t *testing.T) {
	t.Parallel()
	e := start(t)
	_, reason, err := e.prompt(e.chief, "!exit")
	e.check(err)
	if reason != pb.StopReason_STOP_REASON_ERROR {
		t.Errorf("reason = %v", reason)
	}
	said, _, err := e.prompt(e.chief, "!say recovered")
	e.check(err)
	if said != "recovered" {
		t.Errorf("said %q", said)
	}
}

func TestFailedTurnTellsParent(t *testing.T) {
	t.Parallel()
	e := start(t)
	lead := e.spawn(e.ctx, "Lead", nil)
	_, reason, err := e.prompt(lead, "!error usage limit reached")
	e.check(err)
	if reason != pb.StopReason_STOP_REASON_ERROR {
		t.Errorf("reason = %v", reason)
	}
	e.untilMessage("had a turn fail: usage limit reached")
}

func TestBudget(t *testing.T) {
	t.Parallel()
	e := start(t)
	lead := e.spawn(e.ctx, "Lead", &pb.AgentConfig{BudgetUsd: new(1.0)})
	e.send("!cost 0.5", lead)
	e.until("the first turn's cost", func() bool { return e.get(lead).Usage.CostUsd > 0.5 })
	if e.get(lead).State == pb.AgentState_AGENT_STATE_STOPPED {
		t.Fatal("stopped too early")
	}
	e.send("!cost 0.5", lead)
	lead = e.untilState(lead, pb.AgentState_AGENT_STATE_STOPPED)
	if lead.StateReason != "budget" || lead.Usage.CostUsd > 1.1 {
		t.Errorf("lead = %v", lead)
	}
	e.untilMessage("spent its budget")

	resume := func(ctx context.Context, budget *float64, want codes.Code) {
		t.Helper()
		_, err := e.sessions.ResumeSession(ctx, &pb.ResumeSessionRequest{SessionId: lead.CurrentSessionId, BudgetUsd: budget})
		e.code(err, want)
	}
	resume(e.ctx, nil, codes.FailedPrecondition)
	resume(e.as(e.chief), new(5.0), codes.PermissionDenied)
	resume(e.ctx, new(5.0), codes.OK)
	said, _, err := e.prompt(lead, "!say more")
	e.check(err)
	if said != "more" {
		t.Errorf("said %q", said)
	}
}

func TestChangeContextWindow(t *testing.T) {
	t.Parallel()
	e := start(t)
	args := func(prompt string) (window string) {
		_, _, err := e.prompt(e.chief, prompt+"\n!sh tr '\\0' ' ' < /proc/$PPID/cmdline")
		e.check(err)
		e.watch(&pb.WatchEventsRequest{IncludeSessionUpdates: true}, func(ev *pb.Event) bool {
			output := ev.GetSessionUpdate().GetToolCallUpdate().GetOutput()
			if _, rest, ok := strings.Cut(output, "--autocompact "); ok {
				window = strings.Fields(rest)[0]
			}
			return ev.Sequence >= e.lastSequence()
		})
		e.untilState(e.chief, pb.AgentState_AGENT_STATE_IDLE)
		return window
	}
	if got := args("one"); got != "200000" {
		t.Errorf("default window = %s", got)
	}
	req := &pb.ResumeSessionRequest{SessionId: e.chief.CurrentSessionId, AutoCompactTokens: new(int64(300_000))}
	lead := e.spawn(e.as(e.chief), "Lead", nil)
	_, err := e.sessions.ResumeSession(e.as(e.chief), &pb.ResumeSessionRequest{SessionId: lead.CurrentSessionId, AutoCompactTokens: req.AutoCompactTokens})
	e.code(err, codes.PermissionDenied)
	_, err = e.sessions.ResumeSession(e.ctx, req)
	e.check(err)
	// The loaded process is replaced, and the conversation continues.
	if got := args("two"); got != "300000" {
		t.Errorf("window = %s after the change", got)
	}
	if got := e.get(e.chief); got.CurrentSessionId != e.chief.CurrentSessionId || got.Config.GetBudgetUsd() != 20 {
		t.Errorf("chief = %v", got)
	}
}

func TestPromptReportsStoppedAgent(t *testing.T) {
	t.Parallel()
	e := start(t, func(c *agentd.Config) { c.MaxRunning = 1 })
	e.untilDelivery(e.send("!sh sleep 30", e.chief), pb.DeliveryState_DELIVERY_STATE_READ)
	lead := e.spawn(e.ctx, "Lead", nil)
	go func() {
		time.Sleep(50 * time.Millisecond)
		e.agents.StopAgent(e.ctx, &pb.StopAgentRequest{AgentId: lead.Id})
	}()
	_, _, err := e.prompt(lead, "waits for a slot")
	e.code(err, codes.Aborted)
}

func TestRunningLimitQueuesTurns(t *testing.T) {
	t.Parallel()
	e := start(t, func(c *agentd.Config) { c.MaxRunning = 1 })
	lead := e.spawn(e.ctx, "Lead", nil)
	e.untilDelivery(e.send("!sh sleep 0.3", e.chief), pb.DeliveryState_DELIVERY_STATE_READ)
	m := e.send("!say x", lead)
	if m.Deliveries[0].State != pb.DeliveryState_DELIVERY_STATE_QUEUED || e.get(lead).State != pb.AgentState_AGENT_STATE_IDLE {
		t.Error("the second turn did not wait")
	}
	e.untilDelivery(m, pb.DeliveryState_DELIVERY_STATE_READ)
}

func TestRestartResumesSessions(t *testing.T) {
	t.Parallel()
	e := start(t)
	lead := e.spawn(e.ctx, "Lead", nil)
	_, _, err := e.prompt(lead, "!cost 1")
	e.check(err)
	e.untilDelivery(e.send("!sh sleep 30", e.chief), pb.DeliveryState_DELIVERY_STATE_READ)
	// Two daemons must not share a socket.
	if err := agentd.Serve(e.ctx, e.cfg, e.socket(), e.database(), nil); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Errorf("second daemon: %v", err)
	}

	e.stop()
	e.serve()
	if s := e.get(e.chief).State; s != pb.AgentState_AGENT_STATE_IDLE {
		t.Errorf("chief is %v after restart", s)
	}
	// The fake refuses to resume a session it has not seen.
	_, reason, err := e.prompt(lead, "!cost 1")
	e.check(err)
	if reason != pb.StopReason_STOP_REASON_END_TURN {
		t.Errorf("reason = %v", reason)
	}
	e.until("cost of both turns", func() bool { c := e.get(lead).Usage.CostUsd; return c > 2.01 && c < 2.03 })
}

func TestIdleProcessIsUnloadedAndResumed(t *testing.T) {
	t.Parallel()
	e := start(t, func(c *agentd.Config) { c.IdleTimeout = agentd.Duration(40 * time.Millisecond) })
	pid := func() string {
		_, _, err := e.prompt(e.chief, "!sh echo pid $PPID")
		e.check(err)
		var output string
		e.watch(&pb.WatchEventsRequest{IncludeSessionUpdates: true}, func(ev *pb.Event) bool {
			if u := ev.GetSessionUpdate().GetToolCallUpdate(); u != nil {
				output = u.Output
			}
			last, _ := e.agents.GetAgent(e.ctx, &pb.GetAgentRequest{AgentId: e.chief.Id})
			return ev.GetAgentChanged().GetUsage().GetInputTokens() == last.Agent.Usage.InputTokens
		})
		return output
	}
	first := pid()
	time.Sleep(200 * time.Millisecond)
	if second := pid(); first == "" || first == second {
		t.Errorf("process was not replaced: %q, %q", first, second)
	}
}

func TestCancelTurn(t *testing.T) {
	t.Parallel()
	e := start(t)
	id := &pb.CancelTurnRequest{SessionId: e.chief.CurrentSessionId}
	_, err := e.sessions.CancelTurn(e.ctx, id) // Nothing to cancel is fine.
	e.check(err)
	_, err = e.sessions.CancelTurn(e.ctx, &pb.CancelTurnRequest{SessionId: "nope"})
	e.code(err, codes.NotFound)
	go func() {
		time.Sleep(300 * time.Millisecond)
		e.sessions.CancelTurn(e.ctx, id)
	}()
	_, reason, err := e.prompt(e.chief, "!sh sleep 30")
	e.check(err)
	if reason != pb.StopReason_STOP_REASON_CANCELLED {
		t.Errorf("reason = %v", reason)
	}
	said, _, err := e.prompt(e.chief, "!say usable")
	e.check(err)
	if said != "usable" {
		t.Errorf("said %q", said)
	}
}

func TestSessions(t *testing.T) {
	t.Parallel()
	e := start(t)
	_, _, err := e.prompt(e.chief, "!say x")
	e.check(err)
	first := e.get(e.chief).CurrentSessionId
	e.untilState(e.chief, pb.AgentState_AGENT_STATE_IDLE)
	created, err := e.sessions.NewSession(e.ctx, &pb.NewSessionRequest{AgentId: e.chief.Id})
	e.check(err)
	if e.get(e.chief).CurrentSessionId != created.Session.Id {
		t.Error("the new session is not current")
	}
	stream, err := e.sessions.Prompt(e.ctx, &pb.PromptRequest{SessionId: first, Text: "x"})
	e.check(err)
	_, err = stream.Recv()
	e.code(err, codes.FailedPrecondition)

	var ids []string
	token := ""
	for {
		page, err := e.sessions.ListSessions(e.ctx, &pb.ListSessionsRequest{AgentId: e.chief.Id, PageSize: 1, PageToken: token})
		e.check(err)
		for _, s := range page.Sessions {
			ids = append(ids, s.Id)
		}
		if token = page.NextPageToken; token == "" {
			break
		}
	}
	if !slices.Equal(ids, []string{created.Session.Id, first}) {
		t.Errorf("sessions = %v", ids)
	}
	_, err = e.sessions.ListSessions(e.ctx, &pb.ListSessionsRequest{PageToken: "x"})
	e.code(err, codes.InvalidArgument)

	e.untilDelivery(e.send("!sh sleep 30", e.chief), pb.DeliveryState_DELIVERY_STATE_READ)
	_, err = e.sessions.NewSession(e.ctx, &pb.NewSessionRequest{AgentId: e.chief.Id})
	e.code(err, codes.FailedPrecondition)
	_, err = e.sessions.ResumeSession(e.ctx, &pb.ResumeSessionRequest{SessionId: first})
	e.code(err, codes.FailedPrecondition)
	_, err = e.sessions.NewSession(e.ctx, &pb.NewSessionRequest{AgentId: "nope"})
	e.code(err, codes.NotFound)
	_, err = e.sessions.ResumeSession(e.ctx, &pb.ResumeSessionRequest{SessionId: "nope"})
	e.code(err, codes.NotFound)
	_, err = e.sessions.CancelTurn(e.ctx, &pb.CancelTurnRequest{SessionId: created.Session.Id})
	e.check(err)
	e.untilState(e.chief, pb.AgentState_AGENT_STATE_IDLE)
	_, err = e.sessions.ResumeSession(e.ctx, &pb.ResumeSessionRequest{SessionId: first})
	e.check(err)
	if e.get(e.chief).CurrentSessionId != first {
		t.Error("the resumed session is not current")
	}
	info, err := e.sessions.Initialize(e.ctx, &pb.InitializeRequest{ProtocolVersion: 1})
	e.check(err)
	if info.Limits.MaxDepth != 2 || len(info.Harnesses) != 3 || !info.Harnesses[1].SupportsSteering {
		t.Errorf("info = %v", info)
	}
}

func TestSendAndReplyValidation(t *testing.T) {
	t.Parallel()
	e := start(t)
	lead := e.spawn(e.ctx, "Lead", nil)
	send := func(ctx context.Context, req *pb.SendMessageRequest, want codes.Code) *pb.Message {
		t.Helper()
		resp, err := e.agents.SendMessage(ctx, req)
		e.code(err, want)
		return resp.GetMessage()
	}
	chief := []string{e.chief.Id}
	send(e.ctx, &pb.SendMessageRequest{Text: "x"}, codes.InvalidArgument)
	send(e.ctx, &pb.SendMessageRequest{RecipientAgentIds: chief}, codes.InvalidArgument)
	send(e.ctx, &pb.SendMessageRequest{RecipientAgentIds: []string{"nope"}, Text: "x"}, codes.NotFound)
	send(e.as(e.chief), &pb.SendMessageRequest{RecipientAgentIds: chief, Text: "x"}, codes.InvalidArgument)
	send(e.as(&pb.Agent{Id: "ghost"}), &pb.SendMessageRequest{RecipientAgentIds: chief, Text: "x"}, codes.PermissionDenied)

	req := &pb.SendMessageRequest{RecipientAgentIds: append(chief, chief...), Text: "x", IdempotencyKey: "k", Client: "agentd"}
	first, again := send(e.ctx, req, codes.OK), send(e.ctx, req, codes.OK)
	if first.Id != again.Id || len(first.Deliveries) != 1 || first.Sender.GetClient() != "operator" {
		t.Errorf("first = %v, again = %v", first, again)
	}

	reply := func(ctx context.Context, id, text string, want codes.Code) {
		t.Helper()
		_, err := e.agents.ReplyMessage(ctx, &pb.ReplyMessageRequest{MessageId: id, Text: text})
		e.code(err, want)
	}
	reply(e.ctx, first.Id, "", codes.InvalidArgument)
	reply(e.ctx, "nope", "x", codes.NotFound)
	reply(e.as(lead), first.Id, "x", codes.PermissionDenied)
	reply(e.as(&pb.Agent{Id: "ghost"}), first.Id, "x", codes.PermissionDenied)

	stream, err := e.sessions.Prompt(e.ctx, &pb.PromptRequest{})
	e.check(err)
	_, err = stream.Recv()
	e.code(err, codes.InvalidArgument)
}

func TestWatchEvents(t *testing.T) {
	t.Parallel()
	e := start(t)
	lead := e.spawn(e.ctx, "Lead", nil)
	// More than one batch, replayed in order without gaps from a cursor.
	for i := range 250 {
		_, err := e.agents.SendMessage(e.ctx, &pb.SendMessageRequest{RecipientAgentIds: []string{lead.Id}, Text: fmt.Sprint("n", i)})
		e.check(err)
	}
	events := e.watch(&pb.WatchEventsRequest{AfterSequence: 3}, func(ev *pb.Event) bool { return ev.GetMessageCreated().GetText() == "n249" })
	last := int64(3)
	for _, ev := range events {
		if ev.Sequence <= last || ev.GetSessionUpdate() != nil {
			t.Fatalf("event %v after %d", ev, last)
		}
		last = ev.Sequence
	}

	stream, err := e.agents.WatchEvents(e.ctx, &pb.WatchEventsRequest{LiveOnly: true, AgentIds: []string{e.chief.Id}})
	e.check(err)
	_, err = stream.Header()
	e.check(err)
	e.send("to lead only", lead)
	e.send("to chief", e.chief)
	got, err := stream.Recv()
	e.check(err)
	if got.Event.GetMessageCreated().GetText() != "to chief" {
		t.Errorf("got %v", got)
	}
	// Shutting down ends open streams.
	e.stop()
	for err == nil {
		_, err = stream.Recv()
	}
	e.code(err, codes.Unavailable)
}

func TestAgentctl(t *testing.T) {
	e := start(t)
	t.Setenv("AGENTD_SOCKET", e.socket())
	run := func(want string, args ...string) string {
		t.Helper()
		out, errOut, code := e.ctl("from stdin\n", args...)
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("agentctl %v = %d\nout: %s\nerr: %s", args, code, out, errOut)
		}
		return out
	}
	fail := func(wantCode int, want string, args ...string) {
		t.Helper()
		_, errOut, code := e.ctl("", args...)
		if code != wantCode || !strings.Contains(errOut, want) {
			t.Errorf("agentctl %v = %d, %q; want %d, %q", args, code, errOut, wantCode, want)
		}
	}
	run("fable needs the human operator's explicit", "help")
	run(`Spawned "Project X Lead"`, "spawn", "--name", "Project X Lead", "--cwd", ".", "--budget", "3", "--message", "!say hi")
	run(`Spawned "Project X Helper"`, "spawn", "--name", "Project X Helper", "--parent", "project x lead", "--description", "helps")
	out := run("Project X Helper", "list", "--filter", "helps")
	if !strings.Contains(out, "Project X Lead") || strings.Contains(out, "Fleet Chief") {
		t.Errorf("list:\n%s", out)
	}
	run(`"name": "Fleet Chief"`, "list", "--json")
	id := strings.Fields(run("Sent m_", "send", "--to", "Fleet Chief,@Project X Helper", "--context", "#x", "-"))[1]
	run("from stdin", "show", id)
	run("Sent m_", "reply", id, "answer")
	run("[Bash] echo hi\nhello\n[turn ended: error oops]", "prompt", "Fleet Chief", "!sh echo hi\n!say hello\n!error oops")
	run("", "cancel", "Fleet Chief")
	run("Stopped 2 agent(s)", "stop", "Project X Lead", "--grace", "1s")
	run("Resumed", "resume", "--budget", "9", "--context-window", "250000", "Project X Lead")
	run("Deleted 2 agent(s)", "delete", "Project X Lead")

	fail(2, "Usage")
	fail(2, "unknown command", "dance")
	fail(2, "expected 1 argument", "stop")
	fail(2, "not defined", "list", "--nope")
	fail(1, "no agent named", "stop", "Nobody")
	fail(1, "no agent named", "spawn", "--name", "x", "--parent", "Nobody")
	fail(1, "name is required", "spawn")
	fail(1, "no agent named", "send", "--to", "Nobody", "x")
	fail(1, "text is required", "send", "--to", "Fleet Chief", " ")
	fail(1, "no message", "reply", "nope", "x")
	fail(1, "no message", "show", "nope")
	fail(1, "text is required", "prompt", "Fleet Chief", " ")
	fail(1, "cannot be deleted", "delete", "Fleet Chief")
	for _, args := range [][]string{{"send"}, {"reply"}, {"show"}, {"prompt"}, {"attach"}, {"cancel"}, {"resume"}, {"delete"}, {"spawn", "x"}} {
		fail(2, "expected", args...)
	}
	for _, args := range [][]string{{"prompt", "Nobody", "x"}, {"attach", "Nobody"}, {"cancel", "Nobody"}, {"resume", "Nobody"}, {"delete", "Nobody"}} {
		fail(1, "no agent named", args...)
	}
	t.Setenv("AGENTD_SOCKET", "/does/not/exist")
	fail(1, "", "list")
}

// syncBuffer lets a test read what a command is still writing.
type syncBuffer struct{ ch chan string }

func (b syncBuffer) Write(p []byte) (int, error) { b.ch <- string(p); return len(p), nil }

func TestAgentctlAttach(t *testing.T) {
	e := start(t)
	t.Setenv("AGENTD_SOCKET", e.socket())
	lead := e.spawn(e.ctx, "Lead", nil)
	out, errOut := syncBuffer{make(chan string, 100)}, syncBuffer{make(chan string, 100)}
	done := make(chan int, 1)
	go func() { done <- ctl.Run(e.ctx, []string{"attach", "Lead"}, nil, out, errOut) }()
	<-errOut.ch // Following.
	e.send("!say working\n!sh agentctl send --to 'Fleet Chief' news", lead)
	var seen string
	for !strings.Contains(seen, "[sent m_") {
		select {
		case text := <-out.ch:
			seen += text
		case <-time.After(wait):
			t.Fatalf("saw only %q", seen)
		}
	}
	if !strings.Contains(seen, "[received m_") || !strings.Contains(seen, "working\n") {
		t.Errorf("saw %q", seen)
	}
	_, err := e.agents.DeleteAgent(e.ctx, &pb.DeleteAgentRequest{AgentId: lead.Id})
	e.check(err)
	if code := <-done; code != 0 {
		t.Errorf("exit code %d", code)
	}

	ctx, cancel := context.WithCancel(e.ctx)
	go func() { done <- ctl.Run(ctx, []string{"attach", "Fleet Chief"}, nil, out, errOut) }()
	<-errOut.ch
	cancel()
	if code := <-done; code != 130 {
		t.Errorf("exit code %d after Ctrl+C", code)
	}
}
