package server

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentlens/store"
)

// Keys in the metadata that agentd stores with our messages and copies onto
// replies to them.
const (
	metaConversation = "agentlens_conversation"
	metaMessage      = "agentlens_message"
)

const clientName = "agentlens"

// Run follows agentd until ctx ends, reconnecting when it goes away.
func (s *Server) Run(ctx context.Context) {
	for ctx.Err() == nil {
		err := s.follow(ctx)
		s.setConnected(false)
		if ctx.Err() != nil {
			return
		}
		slog.Warn("agentd is not available; trying again", "error", status.Convert(err).Message())
		select {
		case <-time.After(s.retry):
		case <-ctx.Done():
		}
	}
}

// follow runs one connection: a live stream for what agents are doing now, a
// resumable stream for messages, and the outbox. It returns when any fails.
func (s *Server) follow(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Subscribe before listing, so that no change falls in between.
	live, err := s.agents.WatchEvents(ctx, &pb.WatchEventsRequest{LiveOnly: true, IncludeSessionUpdates: true})
	if err != nil {
		return err
	}
	if _, err := live.Header(); err != nil {
		return err
	}
	list, err := s.agents.ListAgents(ctx, &pb.ListAgentsRequest{})
	if err != nil {
		return err
	}
	if len(list.Agents) == 0 {
		return errors.New("agentd has no agents")
	}
	// The root agent's ID tells one agentd database from another.
	agentd := list.Agents[0].Id
	cursor, err := s.store.Cursor(ctx, agentd)
	if err != nil {
		return err
	}
	messages, err := s.agents.WatchEvents(ctx, &pb.WatchEventsRequest{AfterSequence: cursor})
	if err != nil {
		return err
	}
	s.setAgents(list.Agents)
	s.setConnected(true)

	failed := make(chan error, 3)
	go func() { failed <- receive(live, func(e *pb.Event) error { s.applyLive(e); return nil }) }()
	go func() {
		failed <- receive(messages, func(e *pb.Event) error { return s.applyMessage(ctx, agentd, e) })
	}()
	go func() { failed <- s.sendPending(ctx) }()
	err = <-failed
	cancel()
	<-failed
	<-failed
	return err
}

type eventStream interface {
	Recv() (*pb.WatchEventsResponse, error)
}

func receive(stream eventStream, apply func(*pb.Event) error) error {
	for {
		resp, err := stream.Recv()
		if err != nil {
			return err
		}
		if err := apply(resp.Event); err != nil {
			return err
		}
	}
}

// sendPending hands stored messages to agentd in order. The message ID is the
// idempotency key, so sending one again after a lost answer is harmless.
func (s *Server) sendPending(ctx context.Context) error {
	for {
		pending, err := s.store.Pending(ctx)
		if err != nil {
			return err
		}
		for _, m := range pending {
			metadata, err := structpb.NewStruct(map[string]any{metaConversation: m.Conversation, metaMessage: m.ID})
			if err != nil {
				return err
			}
			resp, err := s.agents.SendMessage(ctx, &pb.SendMessageRequest{
				RecipientAgentIds: []string{m.Conversation}, Text: m.Text, Client: clientName,
				IdempotencyKey: m.ID, Metadata: metadata,
			})
			switch status.Code(err) {
			case codes.OK:
				accepted, err := s.store.Accept(ctx, m.ID, resp.Message.Id)
				if err != nil {
					return err
				}
				if accepted != nil {
					s.publishMessage(accepted)
				}
			case codes.NotFound, codes.FailedPrecondition, codes.InvalidArgument:
				failed, err := s.store.Fail(ctx, m.ID, status.Convert(err).Message())
				if err != nil {
					return err
				}
				if failed != nil {
					s.publishMessage(failed)
				}
			default:
				return err
			}
		}
		if len(pending) > 0 {
			continue
		}
		select {
		case <-s.outbox:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

var statuses = map[pb.DeliveryState]store.Status{
	pb.DeliveryState_DELIVERY_STATE_QUEUED:    store.Sent,
	pb.DeliveryState_DELIVERY_STATE_DELIVERED: store.Delivered,
	pb.DeliveryState_DELIVERY_STATE_READ:      store.Read,
	pb.DeliveryState_DELIVERY_STATE_FAILED:    store.Failed,
}

// applyMessage records what an event says about our conversations.
func (s *Server) applyMessage(ctx context.Context, agentd string, e *pb.Event) error {
	var change store.Event
	if m := e.GetMessageCreated(); m != nil {
		metadata := m.Metadata.GetFields()
		conversation := metadata[metaConversation].GetStringValue()
		change.AgentdID = m.Id
		switch sender := m.Sender.GetAgentId(); {
		case conversation == "":
			// Not ours, such as agents talking to each other.
		case m.InReplyTo == "" && m.Sender.GetClient() == clientName:
			change.Accepted = metadata[metaMessage].GetStringValue()
		case m.InReplyTo != "" && sender != "":
			change.Reply = &store.Message{Conversation: conversation, AgentID: sender, Text: m.Text, Time: m.CreateTime.AsTime()}
		}
	}
	if d := e.GetDeliveryChanged(); d != nil {
		change.AgentdID, change.Status, change.Error = d.MessageId, statuses[d.Delivery.State], d.Delivery.Error
	}
	changed, err := s.store.Apply(ctx, agentd, e.Sequence, change)
	if err == nil && changed != nil {
		s.publishMessage(changed)
	}
	return err
}

func toAgent(a *pb.Agent) Agent {
	states := map[pb.AgentState]string{
		pb.AgentState_AGENT_STATE_IDLE: "idle", pb.AgentState_AGENT_STATE_RUNNING: "running",
		pb.AgentState_AGENT_STATE_STOPPED: "stopped", pb.AgentState_AGENT_STATE_FAILED: "failed",
	}
	return Agent{
		ID: a.Id, Name: a.Name, Description: a.Description, ParentID: a.ParentId,
		State: states[a.State], StateReason: a.StateReason,
		CostUSD: a.Usage.GetCostUsd(), BudgetUSD: a.Config.GetBudgetUsd(),
	}
}

func (s *Server) setConnected(connected bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.connected != connected {
		s.connected = connected
		s.publish(update{Type: "state", Agents: s.known, Steps: s.steps})
	}
}

func (s *Server) setAgents(agents []*pb.Agent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.known = nil
	for _, a := range agents {
		s.known = append(s.known, toAgent(a))
	}
	s.publish(update{Type: "agents", Agents: s.known})
}

// applyLive tracks agents and what they are doing.
func (s *Server) applyLive(e *pb.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch k := e.Kind.(type) {
	case *pb.Event_AgentChanged:
		agent := toAgent(k.AgentChanged)
		i := slices.IndexFunc(s.known, func(a Agent) bool { return a.ID == agent.ID })
		if i < 0 {
			s.known = append(s.known, agent)
		} else {
			s.known[i] = agent
		}
		s.publish(update{Type: "agents", Agents: s.known})
	case *pb.Event_AgentDeletedId:
		s.known = slices.DeleteFunc(s.known, func(a Agent) bool { return a.ID == k.AgentDeletedId })
		delete(s.steps, k.AgentDeletedId)
		s.publish(update{Type: "agents", Agents: s.known})
	case *pb.Event_SessionUpdate:
		s.addStep(k.SessionUpdate)
	}
}

func shorten(text string) string {
	const limit = 2000
	if runes := []rune(text); len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return text
}

// addStep records what an agent did. s.mu must be held.
func (s *Server) addStep(u *pb.SessionUpdate) {
	steps := s.steps[u.AgentId]
	switch k := u.Kind.(type) {
	case *pb.SessionUpdate_TurnStarted:
		steps = []Step{}
	case *pb.SessionUpdate_AgentMessageChunk:
		steps = append(steps, Step{"text", shorten(k.AgentMessageChunk.Text)})
	case *pb.SessionUpdate_ToolCall:
		// Show the argument that says most, when there is one.
		detail := k.ToolCall.Title
		for _, name := range []string{"command", "file_path", "pattern", "url", "query"} {
			if value := k.ToolCall.Input.GetFields()[name].GetStringValue(); value != "" {
				detail += ": " + value
				break
			}
		}
		steps = append(steps, Step{"tool", shorten(detail)})
	case *pb.SessionUpdate_TurnEnded:
		if k.TurnEnded.StopReason != pb.StopReason_STOP_REASON_ERROR {
			return
		}
		steps = append(steps, Step{"error", shorten(k.TurnEnded.Error)})
	default:
		return
	}
	if extra := len(steps) - maxSteps; extra > 0 {
		steps = steps[extra:]
	}
	s.steps[u.AgentId] = steps
	s.publish(update{Type: "steps", Steps: map[string][]Step{u.AgentId: steps}})
}
