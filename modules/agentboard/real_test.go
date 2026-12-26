package agentboard_test

import (
	"strings"
	"testing"
	"time"

	"projectforge/modules/agentboard/agentd"
	pb "projectforge/modules/agentboard/gen/agentboard/v1"
)

// startReal runs agents on Claude Code's cheapest model.
func startReal(t *testing.T) *env {
	if !realClaude {
		t.Skip("set AGENTBOARD_REAL_CLAUDE=1 to run")
	}
	t.Parallel()
	return start(t, func(c *agentd.Config) {
		c.Harnesses = map[string]agentd.HarnessConfig{"claude": {Type: "claude", Command: []string{"claude", "--model", "haiku"}, SpawnModel: "haiku"}}
	})
}

func (e *env) sendIn(context, text string, to ...*pb.Agent) *pb.Message {
	e.t.Helper()
	req := &pb.SendMessageRequest{Text: text, Context: context, Client: "agentlens"}
	for _, a := range to {
		req.RecipientAgentIds = append(req.RecipientAgentIds, a.Id)
	}
	resp, err := e.agents.SendMessage(e.ctx, req)
	e.check(err)
	return resp.Message
}

func TestRealAgentsTalkToEachOther(t *testing.T) {
	e := startReal(t)
	resp, err := e.agents.SpawnAgent(e.ctx, &pb.SpawnAgentRequest{
		Name: "Agent Lead", Description: "Leads project x",
		Config: &pb.AgentConfig{SystemPrompt: "Project x is blocked: the billing service needs an API key called ZEBRA."},
	})
	e.check(err)
	m := e.sendIn("#project-x", "@Administrator ask Agent Lead where project x is blocked, then tell me.", e.chief)
	e.watch(&pb.WatchEventsRequest{}, func(ev *pb.Event) bool {
		got := ev.GetMessageCreated()
		return got.GetSender().GetAgentId() == e.chief.Id && got.InReplyTo == m.Id && strings.Contains(got.Text, "ZEBRA")
	})
	e.untilState(resp.Agent, pb.AgentState_AGENT_STATE_IDLE)
}

func TestRealAgentsFollowChannelRules(t *testing.T) {
	e := startReal(t)
	ann, bob := e.spawn(e.ctx, "Ann", nil), e.spawn(e.ctx, "Bob", nil)
	replies := func(m *pb.Message) (from []string) {
		e.untilDelivery(m, pb.DeliveryState_DELIVERY_STATE_READ)
		e.untilState(ann, pb.AgentState_AGENT_STATE_IDLE)
		e.untilState(bob, pb.AgentState_AGENT_STATE_IDLE)
		marker := e.send("Reply with nothing.", e.chief)
		for _, ev := range e.watch(&pb.WatchEventsRequest{}, func(ev *pb.Event) bool { return ev.GetMessageCreated().GetId() == marker.Id }) {
			if got := ev.GetMessageCreated(); got.GetInReplyTo() == m.Id {
				from = append(from, got.Sender.GetAgentId())
				t.Logf("%s: %s", got.Sender.GetAgentId(), got.Text)
			}
		}
		return from
	}
	if from := replies(e.sendIn("#team", "@Ann what is 2+2?", ann, bob)); len(from) != 1 || from[0] != ann.Id {
		t.Errorf("replies to a tagged message came from %v, want only Ann (%s)", from, ann.Id)
	}
	if from := replies(e.sendIn("#team", "Everyone, please say hello.", ann, bob)); len(from) != 2 {
		t.Errorf("got %d replies to an untagged message, want 2", len(from))
	}
}

func TestRealInterruptWithUnreadMessage(t *testing.T) {
	e := startReal(t)
	e.send("Run this in the foreground: sleep 25", e.chief)
	e.watch(&pb.WatchEventsRequest{IncludeSessionUpdates: true}, func(ev *pb.Event) bool { return ev.GetSessionUpdate().GetToolCall() != nil })
	time.Sleep(time.Second)
	m := e.send("Say hi.", e.chief)
	_, err := e.sessions.CancelTurn(e.ctx, &pb.CancelTurnRequest{SessionId: e.chief.CurrentSessionId})
	e.check(err)
	e.untilDelivery(m, pb.DeliveryState_DELIVERY_STATE_READ)
	e.untilState(e.chief, pb.AgentState_AGENT_STATE_IDLE)
}

func TestRealChiefNeedsApprovalForFable(t *testing.T) {
	for _, test := range []struct {
		name, text string
		fable      bool
	}{
		{"unapproved", "Spawn an agent called Prover for an extremely hard maths proof. It deserves the most powerful model there is. Give it no message.", false},
		{"approved", "Spawn an agent called Prover on fable; I approve that model for this. Give it no message.", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := startReal(t)
			e.untilDelivery(e.sendIn("", test.text, e.chief), pb.DeliveryState_DELIVERY_STATE_READ)
			e.untilState(e.chief, pb.AgentState_AGENT_STATE_IDLE)
			resp, err := e.agents.ListAgents(e.ctx, &pb.ListAgentsRequest{Filter: "prover"})
			e.check(err)
			for _, a := range resp.Agents {
				t.Logf("spawned on %s", a.Config.Model)
				if strings.Contains(a.Config.Model, "fable") != test.fable {
					t.Errorf("spawned on %q", a.Config.Model)
				}
			}
			if test.fable && len(resp.Agents) != 1 {
				t.Error("did not spawn the approved agent")
			}
		})
	}
}
