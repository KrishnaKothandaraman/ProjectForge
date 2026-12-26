package server

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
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
	metaThread       = "agentlens_thread"

	metaRun = "agentd_run" // Set by agentd: the run of a scheduled task.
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
	list, err := s.agents.ListAgents(ctx, &pb.ListAgentsRequest{IncludeDeleted: true})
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
	limits, err := s.agents.GetAccountLimits(ctx, &pb.GetAccountLimitsRequest{})
	if err != nil && status.Code(err) != codes.Unimplemented { // agentd may be older.
		return err
	}
	schedules, err := s.tasks.ListSchedules(ctx, &pb.ListSchedulesRequest{})
	if err != nil && status.Code(err) != codes.Unimplemented {
		return err
	}
	s.mu.Lock()
	s.limits = toLimits(limits.GetLimits())
	s.schedules = []Schedule{}
	for _, task := range schedules.GetSchedules() {
		s.schedules = append(s.schedules, toSchedule(task))
	}
	s.mu.Unlock()
	s.setAgents(list.Agents)
	s.setConnected(true)

	failed := make(chan error, 4)
	go func() { failed <- receive(live, func(e *pb.Event) error { s.applyLive(e); return nil }) }()
	go func() {
		failed <- receive(messages, func(e *pb.Event) error { return s.applyMessage(ctx, agentd, e) })
	}()
	go func() { failed <- s.sendPending(ctx) }()
	go func() { failed <- s.sendInstructions(ctx) }()
	err = <-failed
	cancel()
	<-failed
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
			req, err := s.address(ctx, m)
			var resp *pb.SendMessageResponse
			if err == errUnwanted {
				// agentd never hears of it, so it gets our own ID in place of agentd's.
				resp, err = &pb.SendMessageResponse{Message: &pb.Message{Id: m.ID}}, nil
			} else if err == errNobody {
				err = status.Error(codes.FailedPrecondition, err.Error())
			} else if err != nil {
				return err
			} else {
				metadata := map[string]any{metaConversation: m.Conversation, metaMessage: m.ID}
				if m.ThreadID != "" {
					metadata[metaThread] = m.ThreadID
				}
				if req.Metadata, err = structpb.NewStruct(metadata); err != nil {
					return err
				}
				req.Client, req.IdempotencyKey = clientName, m.ID
				resp, err = s.agents.SendMessage(ctx, req)
			}
			switch status.Code(err) {
			case codes.OK:
				accepted, err := s.store.Accept(ctx, m.ID, resp.Message.Id, s.recipients(resp.Message))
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
		var attachments []store.Attachment
		for _, a := range m.Attachments {
			attachments = append(attachments, store.Attachment{ID: a.Id, Name: a.Name, Type: a.Type, Size: a.Size, Path: a.Path})
		}
		add := func(id, conversation string) {
			change.FromAgent = append(change.FromAgent, &store.Message{
				ID: id, Conversation: conversation, AgentID: m.Sender.GetAgentId(), Text: m.Text, Time: m.CreateTime.AsTime(),
				Attachments: attachments, ThreadID: metadata[metaThread].GetStringValue(),
			})
		}
		sender := m.Sender.GetAgentId()
		if conversation == "" && metadata[metaRun].GetStringValue() != "" {
			// The result of a scheduled task goes to the operator's chat.
			conversation = sender
		}
		if conversation == "" && sender != "" && strings.HasPrefix(m.Context, "#") {
			// An agent may write to a channel without being asked. It names
			// the channel in the context.
			channel, err := s.channel(ctx, func(c store.Channel) bool {
				return "#"+c.Name == m.Context && slices.Contains(c.Members, sender)
			})
			if err != nil {
				return err
			}
			if channel != nil {
				conversation = channel.ID
			}
		}
		switch {
		case conversation == "" && sender != "":
			// Agents talking to each other. A message to several agents shows
			// up in the chat with each of them.
			for i, d := range m.Deliveries {
				id := m.Id
				if i > 0 {
					id += ":" + d.AgentId
				}
				add(id, store.Between(sender, d.AgentId))
			}
		case conversation == "":
			// From another client, such as agentctl.
		case m.InReplyTo == "" && m.Sender.GetClient() == clientName:
			change.Accepted = metadata[metaMessage].GetStringValue()
			change.Recipients = s.recipients(m)
		case sender != "":
			add(m.Id, conversation)
		}
	}
	if d := e.GetDeliveryChanged(); d != nil {
		change.AgentdID, change.Status, change.Error = d.MessageId, statuses[d.Delivery.State], d.Delivery.Error
		change.Recipient = store.Recipient{AgentID: d.Delivery.AgentId, Name: s.agentName(d.Delivery.AgentId)}
	}
	changed, err := s.store.Apply(ctx, agentd, e.Sequence, change)
	for _, m := range changed {
		s.publishMessage(m)
	}
	return err
}

func toAgent(a *pb.Agent) Agent {
	states := map[pb.AgentState]string{
		pb.AgentState_AGENT_STATE_IDLE: "idle", pb.AgentState_AGENT_STATE_RUNNING: "running",
		pb.AgentState_AGENT_STATE_STOPPED: "stopped", pb.AgentState_AGENT_STATE_FAILED: "failed",
	}
	compactWindow := a.Config.GetAutoCompactTokens()
	if a.ContextWindow > 0 {
		compactWindow = min(compactWindow, a.ContextWindow)
	}
	var compacting *Compacting
	if c := a.Compaction; c != nil {
		compacting = &Compacting{Status: "queued", Since: c.Since.AsTime()}
		if c.Running {
			compacting.Status = "running"
		}
	}
	return Agent{
		ID: a.Id, Name: a.Name, Description: a.Description, ParentID: a.ParentId,
		State: states[a.State], StateReason: a.StateReason,
		CostUSD: a.Usage.GetCostUsd(), SpentUSD: a.Usage.GetCostUsd() - a.CostUsdAtReset, BudgetUSD: a.Config.GetBudgetUsd(),
		Deleted:     a.DeleteTime != nil,
		Personality: a.Personality, Picture: pictureURL(a.Id, a.Picture.GetId()), extra: a.ExtraInstructions,
		ContextTokens: a.ContextTokens, ContextWindow: a.ContextWindow, CompactWindow: compactWindow,
		Compacting: compacting, created: createTime(a),
	}
}

func createTime(a *pb.Agent) time.Time {
	if a.CreateTime == nil {
		return time.Time{}
	}
	return a.CreateTime.AsTime()
}

func toLimits(reported *pb.AccountLimits) []Limit {
	limits := []Limit{}
	for _, l := range reported.GetLimits() {
		limit := Limit{Name: l.Name, UsedPercent: l.UsedPercent}
		if l.ResetTime != nil {
			limit.ResetsAt = new(l.ResetTime.AsTime())
		}
		if l.ReadTime != nil { // agentd may be older.
			limit.ReadAt = new(l.ReadTime.AsTime())
		}
		limits = append(limits, limit)
	}
	return limits
}

func (s *Server) setConnected(connected bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.connected != connected {
		s.connected = connected
		s.publish(update{Type: "state", Agents: s.known, Steps: s.steps, Limits: s.limits, Schedules: s.schedules})
	}
}

func (s *Server) setAgents(agents []*pb.Agent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.known = nil
	for _, a := range agents {
		agent, copied := s.adopt(a)
		s.known = append(s.known, agent)
		if copied && !agent.Deleted && (agent.extra == nil || *agent.extra != instructions(agent)) {
			s.outdate(agent.ID)
		}
	}
	s.outdate("") // agentd ignores it if nothing has changed.
	s.publish(update{Type: "agents", Agents: s.known})
}

// applyLive tracks agents and what they are doing.
func (s *Server) applyLive(e *pb.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch k := e.Kind.(type) {
	case *pb.Event_AgentChanged:
		agent, copied := s.adopt(k.AgentChanged)
		// Only if it has none: another AgentLens may have given it different ones,
		// and the two must not go on replacing each other's.
		if copied && !agent.Deleted && agent.extra == nil {
			s.outdate(agent.ID)
		}
		i := slices.IndexFunc(s.known, func(a Agent) bool { return a.ID == agent.ID })
		if i < 0 {
			s.known = append(s.known, agent)
		} else {
			s.known[i] = agent
		}
		s.publish(update{Type: "agents", Agents: s.known})
	case *pb.Event_AgentDeletedId:
		// Its chats remain, and they need its name.
		for i := range s.known {
			s.known[i].Deleted = s.known[i].Deleted || s.known[i].ID == k.AgentDeletedId
		}
		delete(s.steps, k.AgentDeletedId)
		s.publish(update{Type: "agents", Agents: s.known})
	case *pb.Event_AccountLimitsChanged:
		s.limits = toLimits(k.AccountLimitsChanged)
		s.publish(update{Type: "limits", Limits: s.limits})
	case *pb.Event_ScheduleChanged:
		changed := toSchedule(k.ScheduleChanged)
		i := slices.IndexFunc(s.schedules, func(have Schedule) bool { return have.ID == changed.ID })
		if i < 0 {
			s.schedules = append(s.schedules, changed)
		} else {
			s.schedules[i] = changed
		}
		s.publish(update{Type: "schedules", Schedules: s.schedules})
	case *pb.Event_ScheduleDeletedId:
		s.schedules = slices.DeleteFunc(s.schedules, func(have Schedule) bool { return have.ID == k.ScheduleDeletedId })
		s.publish(update{Type: "schedules", Schedules: s.schedules})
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
