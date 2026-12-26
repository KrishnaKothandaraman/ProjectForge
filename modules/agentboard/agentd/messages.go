package agentd

import (
	"context"
	"errors"
	"slices"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentboard/store"
)

// receiver returns an error unless the agent can be sent messages.
func (d *Daemon) receiver(ctx context.Context, id string) error {
	agent, err := d.agent(ctx, id)
	if err != nil {
		return err
	}
	if agent.State == pb.AgentState_AGENT_STATE_STOPPED || d.draining[id] {
		return status.Errorf(codes.FailedPrecondition, "%q is stopped (%s)", agent.Name, agent.StateReason)
	}
	return nil
}

// group returns whom a reply in a group goes to: everyone who has the original
// message, except the caller and agents that are gone or stopped.
func (d *Daemon) group(ctx context.Context, original *pb.Message, caller *pb.Agent) ([]string, error) {
	members := []string{original.Sender.GetAgentId()}
	for _, r := range original.Deliveries {
		members = append(members, r.AgentId)
	}
	var recipients []string
	for _, id := range members {
		if id == "" || id == caller.GetId() || slices.Contains(recipients, id) {
			continue
		}
		switch err := d.receiver(ctx, id); status.Code(err) {
		case codes.OK:
			recipients = append(recipients, id)
		case codes.NotFound, codes.FailedPrecondition:
		default:
			return nil, err
		}
	}
	return recipients, nil
}

// send stores a message once per idempotency key and starts delivery.
func (d *Daemon) send(ctx context.Context, m *pb.Message, recipients []string, idempotencyKey string) (*pb.Message, error) {
	for _, id := range recipients {
		if err := d.receiver(ctx, id); err != nil {
			return nil, err
		}
	}
	err := d.write(ctx, func(tx *txn) error { return tx.addMessage(m, recipients, idempotencyKey) })
	if errors.Is(err, store.ErrConflict) {
		return d.store.MessageByKey(ctx, store.IdempotencyKey(m.Sender, idempotencyKey))
	}
	if err != nil {
		return nil, err
	}
	d.pump()
	return m, nil
}

func (d *Daemon) SendMessage(ctx context.Context, req *pb.SendMessageRequest) (*pb.SendMessageResponse, error) {
	if len(req.RecipientAgentIds) == 0 {
		return nil, status.Error(codes.InvalidArgument, "at least one recipient is required")
	}
	if strings.TrimSpace(req.Text) == "" && len(req.Files) == 0 {
		return nil, status.Error(codes.InvalidArgument, "text is required")
	}
	attachments, err := d.attach(req.Files) // Before locking: copying can take a while.
	if err != nil {
		return nil, err
	}
	var m *pb.Message
	defer func() { d.discardUnused(attachments, m) }()
	d.mu.Lock()
	defer d.mu.Unlock()
	caller, err := d.caller(ctx)
	if err != nil {
		return nil, err
	}
	recipients := slices.Compact(slices.Sorted(slices.Values(req.RecipientAgentIds)))
	if caller != nil && slices.Contains(recipients, caller.Id) {
		return nil, status.Error(codes.InvalidArgument, "an agent cannot message itself")
	}
	m, err = d.send(ctx, &pb.Message{
		Sender: sender(caller, req.Client), Text: req.Text, Context: req.Context, Metadata: req.Metadata,
		Attachments: attachments,
	}, recipients, req.IdempotencyKey)
	return &pb.SendMessageResponse{Message: m}, err
}

func (d *Daemon) ReplyMessage(ctx context.Context, req *pb.ReplyMessageRequest) (*pb.ReplyMessageResponse, error) {
	if strings.TrimSpace(req.Text) == "" && len(req.Files) == 0 {
		return nil, status.Error(codes.InvalidArgument, "text is required")
	}
	attachments, err := d.attach(req.Files)
	if err != nil {
		return nil, err
	}
	var m *pb.Message
	defer func() { d.discardUnused(attachments, m) }()
	d.mu.Lock()
	defer d.mu.Unlock()
	caller, err := d.caller(ctx)
	if err != nil {
		return nil, err
	}
	original, err := d.message(ctx, req.MessageId)
	if err != nil {
		return nil, err
	}
	if caller != nil && !slices.ContainsFunc(original.Deliveries, func(r *pb.Delivery) bool { return r.AgentId == caller.Id }) {
		return nil, status.Errorf(codes.PermissionDenied, "message %s was not sent to %q", original.Id, caller.Name)
	}
	var recipients []string
	if original.Context != "" {
		if recipients, err = d.group(ctx, original, caller); err != nil {
			return nil, err
		}
	} else if id := original.Sender.GetAgentId(); id != "" {
		recipients = []string{id}
	}
	m, err = d.send(ctx, &pb.Message{
		Sender: sender(caller, ""), Text: req.Text, Context: original.Context,
		InReplyTo: original.Id, Metadata: original.Metadata, Attachments: attachments,
	}, recipients, req.IdempotencyKey)
	return &pb.ReplyMessageResponse{Message: m}, err
}

func (d *Daemon) message(ctx context.Context, id string) (*pb.Message, error) {
	m, err := d.store.Message(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "no message with ID %q", id)
	}
	return m, err
}

func (d *Daemon) GetMessage(ctx context.Context, req *pb.GetMessageRequest) (*pb.GetMessageResponse, error) {
	m, err := d.message(ctx, req.MessageId)
	return &pb.GetMessageResponse{Message: m}, err
}

// tail calls fn for each stored event after a sequence, then for new ones, until
// fn returns false, ctx ends or the daemon closes. Events come from the database
// rather than a buffer, so a slow reader misses nothing.
func (d *Daemon) tail(ctx context.Context, after int64, sessionUpdates bool, fn func(*pb.Event) (bool, error)) error {
	const batch = 200
	for {
		d.mu.Lock()
		changed := d.changed
		d.mu.Unlock()
		events, err := d.store.Events(ctx, after, sessionUpdates, batch)
		if err != nil {
			return err
		}
		for _, e := range events {
			if more, err := fn(e); err != nil || !more {
				return err
			}
			after = e.Sequence
		}
		if len(events) == batch {
			continue
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case <-d.stop:
			return status.Error(codes.Unavailable, "agentd is shutting down")
		}
	}
}

// concerns reports whether an event involves one of the agents.
func concerns(e *pb.Event, agentIDs []string) bool {
	has := func(id string) bool { return slices.Contains(agentIDs, id) }
	switch k := e.Kind.(type) {
	case *pb.Event_AgentChanged:
		return has(k.AgentChanged.Id)
	case *pb.Event_AgentDeletedId:
		return has(k.AgentDeletedId)
	case *pb.Event_DeliveryChanged:
		return has(k.DeliveryChanged.Delivery.AgentId)
	case *pb.Event_SessionUpdate:
		return has(k.SessionUpdate.AgentId)
	case *pb.Event_ScheduleChanged:
		return has(k.ScheduleChanged.AgentId)
	case *pb.Event_MessageCreated:
		m := k.MessageCreated
		return has(m.Sender.GetAgentId()) || slices.ContainsFunc(m.Deliveries, func(r *pb.Delivery) bool { return has(r.AgentId) })
	}
	return false
}

func (d *Daemon) WatchEvents(req *pb.WatchEventsRequest, stream grpc.ServerStreamingServer[pb.WatchEventsResponse]) error {
	ctx := stream.Context()
	after := req.AfterSequence
	if req.LiveOnly {
		var err error
		if after, err = d.store.LastSequence(ctx); err != nil {
			return err
		}
	}
	// Tells the client it is subscribed, so it can act without missing events.
	if err := stream.SendHeader(nil); err != nil {
		return err
	}
	return d.tail(ctx, after, req.IncludeSessionUpdates, func(e *pb.Event) (bool, error) {
		if len(req.AgentIds) > 0 && !concerns(e, req.AgentIds) {
			return true, nil
		}
		return true, stream.Send(&pb.WatchEventsResponse{Event: e})
	})
}
