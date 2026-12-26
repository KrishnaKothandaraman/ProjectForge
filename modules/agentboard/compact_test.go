package agentboard_test

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
)

func (e *env) compact(a *pb.Agent) (*pb.CompactAgentResponse, error) {
	return e.agents.CompactAgent(e.ctx, &pb.CompactAgentRequest{AgentId: a.Id})
}

func (e *env) untilCompacting(a *pb.Agent) {
	e.t.Helper()
	e.until("the compaction to run", func() bool { return e.get(a).Compaction.GetRunning() })
}

func TestCompact(t *testing.T) {
	t.Parallel()
	e := start(t)
	_, err := e.compact(e.chief)
	e.code(err, codes.FailedPrecondition) // No session yet.
	_, _, err = e.prompt(e.chief, "!context 90000")
	e.check(err)
	before := e.untilState(e.chief, pb.AgentState_AGENT_STATE_IDLE)

	// A message during the compaction waits and is then read.
	after := e.lastSequence()
	type result struct {
		resp *pb.CompactAgentResponse
		err  error
	}
	results := make(chan result, 2)
	for range 2 { // The second one joins the first.
		go func() {
			resp, err := e.compact(e.chief)
			results <- result{resp, err}
		}()
	}
	e.untilCompacting(e.chief)
	m := e.send("!say hello", e.chief)
	if got := e.get(e.chief); got.Compaction.GetRunning() && m.Deliveries[0].State != pb.DeliveryState_DELIVERY_STATE_QUEUED {
		t.Errorf("delivery during the compaction = %v", m.Deliveries[0])
	}
	for range 2 {
		r := <-results
		e.check(r.err)
		if r.resp.Queued || r.resp.TokensBefore != 90_000 || r.resp.TokensAfter != 2_600 {
			t.Errorf("response = %v", r.resp)
		}
	}
	e.untilDelivery(m, pb.DeliveryState_DELIVERY_STATE_READ)
	got := e.untilState(e.chief, pb.AgentState_AGENT_STATE_IDLE)
	if got.Compaction != nil || got.CurrentSessionId != before.CurrentSessionId || got.ContextTokens != 2_600 {
		t.Errorf("agent = %v", got)
	}
	// 0.02 for the compaction and 0.01 for the turn.
	if cost := got.Usage.CostUsd - before.Usage.CostUsd; cost < 0.029 || cost > 0.031 {
		t.Errorf("cost = %v", cost)
	}
	turns, compactions, messages := 0, 0, 0
	last := e.lastSequence()
	e.watch(&pb.WatchEventsRequest{AfterSequence: after, IncludeSessionUpdates: true}, func(ev *pb.Event) bool {
		if ev.GetSessionUpdate().GetTurnStarted() != nil {
			turns++
		}
		if ev.GetSessionUpdate().GetCompaction() != nil {
			compactions++
		}
		if ev.GetMessageCreated() != nil {
			messages++
		}
		return ev.Sequence >= last
	})
	if turns != 1 || compactions != 1 || messages != 1 {
		t.Errorf("%d turns, %d compactions and %d messages, want 1 of each", turns, compactions, messages)
	}

	// The harness refuses.
	_, _, err = e.prompt(e.chief, "!nocompact")
	e.check(err)
	e.untilState(e.chief, pb.AgentState_AGENT_STATE_IDLE)
	_, err = e.compact(e.chief)
	e.code(err, codes.Aborted)
	if got := e.get(e.chief); got.Compaction != nil || got.ContextTokens != 2_600 || !strings.Contains(err.Error(), "No messages to compact") {
		t.Errorf("after a failure: %v, %v", got, err)
	}
}

func TestCompactAfterTurn(t *testing.T) {
	e := start(t)
	t.Setenv("AGENTD_SOCKET", e.socket())
	first := e.send("!context 90000\n!sh sleep 0.5\n!say done", e.chief)
	e.untilDelivery(first, pb.DeliveryState_DELIVERY_STATE_READ)
	e.until("the context", func() bool { return e.get(e.chief).ContextTokens > 0 })
	after := e.lastSequence()
	resp, err := e.compact(e.chief)
	e.check(err)
	if !resp.Queued || resp.TokensBefore != 90_000 || resp.TokensAfter != 0 {
		t.Errorf("response = %v", resp)
	}
	got := e.get(e.chief)
	if c := got.Compaction; c == nil || c.Running || time.Since(c.Since.AsTime()) > wait || got.State != pb.AgentState_AGENT_STATE_RUNNING {
		t.Errorf("agent = %v", got)
	}
	if out, _, _ := e.ctl("", "list"); !strings.Contains(out, "90k, to be compacted") {
		t.Error(out)
	}
	e.untilCompacting(e.chief)
	second := e.send("!say more", e.chief)
	e.untilDelivery(second, pb.DeliveryState_DELIVERY_STATE_READ)
	// The turn was not cut short, and the message came after the compaction.
	var order []string
	e.watch(&pb.WatchEventsRequest{AfterSequence: after, IncludeSessionUpdates: true}, func(ev *pb.Event) bool {
		u := ev.GetSessionUpdate()
		if text := u.GetAgentMessageChunk().GetText(); text != "" {
			order = append(order, text)
		}
		if u.GetCompaction() != nil {
			order = append(order, "compacted")
		}
		return len(order) == 3
	})
	if got := strings.Join(order, " "); got != "done compacted more" {
		t.Errorf("order = %q", got)
	}
}

func TestCompactionDoesNotStick(t *testing.T) {
	t.Parallel()
	e := start(t)
	begin := func() chan error {
		_, _, err := e.prompt(e.chief, "!context 90000")
		e.check(err)
		e.untilState(e.chief, pb.AgentState_AGENT_STATE_IDLE)
		done := make(chan error, 1)
		go func() {
			_, err := e.compact(e.chief)
			done <- err
		}()
		e.untilCompacting(e.chief)
		return done
	}
	done := begin()
	_, err := e.agents.StopAgent(e.ctx, &pb.StopAgentRequest{AgentId: e.chief.Id})
	e.check(err)
	e.code(<-done, codes.Aborted)
	if got := e.get(e.chief); got.Compaction != nil {
		t.Errorf("after a stop: %v", got)
	}
	_, err = e.compact(e.chief)
	e.code(err, codes.FailedPrecondition)

	_, err = e.sessions.ResumeSession(e.ctx, &pb.ResumeSessionRequest{SessionId: e.get(e.chief).CurrentSessionId})
	e.check(err)
	done = begin()
	m := e.send("!say later", e.chief)
	e.stop()
	if <-done == nil {
		t.Error("the compaction succeeded without agentd")
	}
	e.serve()
	e.untilDelivery(m, pb.DeliveryState_DELIVERY_STATE_READ)
	if got := e.get(e.chief); got.Compaction != nil {
		t.Errorf("after a restart: %v", got)
	}
}

// Claude Code also compacts by itself, during a turn.
func TestAutomaticCompaction(t *testing.T) {
	t.Parallel()
	e := start(t)
	m := e.send("!context 90000\n!compact\n!sh sleep 0.3", e.chief)
	e.untilCompacting(e.chief)
	got := e.untilState(e.chief, pb.AgentState_AGENT_STATE_IDLE)
	e.untilDelivery(m, pb.DeliveryState_DELIVERY_STATE_READ)
	if got.Compaction != nil || got.ContextTokens != 2_600 {
		t.Errorf("agent = %v", got)
	}
}

func TestCompactPermissionsAndCommand(t *testing.T) {
	e := start(t)
	t.Setenv("AGENTD_SOCKET", e.socket())
	lead := e.spawn(e.ctx, "Lead", nil)
	helper := e.spawn(e.as(lead), "Helper", nil)
	_, _, err := e.prompt(helper, "!context 155900")
	e.check(err)
	e.untilState(helper, pb.AgentState_AGENT_STATE_IDLE)
	compact := func(caller, agent *pb.Agent) error {
		_, err := e.agents.CompactAgent(e.as(caller), &pb.CompactAgentRequest{AgentId: agent.Id})
		return err
	}
	e.code(compact(lead, lead), codes.PermissionDenied)
	e.code(compact(helper, lead), codes.PermissionDenied)
	if out, _, _ := e.ctl("", "list"); !strings.Contains(out, "155k of 1000k") {
		t.Error(out)
	}
	if out, errOut, code := e.ctl("", "compact", "Helper"); code != 0 || out != "Compacted Helper from 155k to 2k tokens\n" {
		t.Errorf("compact printed %q, %q", out, errOut)
	}
	// A process that is not loaded is started for it.
	e.stop()
	e.serve()
	e.check(compact(lead, helper))
	if _, errOut, code := e.ctl("", "compact", "Lead"); code != 1 || !strings.Contains(errOut, "nothing to compact") {
		t.Errorf("compact printed %q", errOut)
	}
}
