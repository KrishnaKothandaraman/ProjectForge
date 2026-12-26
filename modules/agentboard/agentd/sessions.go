package agentd

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentboard/store"
)

const (
	protocolVersion = 1
	// Version is the daemon's version.
	Version = "0.1.0"
)

func (d *Daemon) Initialize(context.Context, *pb.InitializeRequest) (*pb.InitializeResponse, error) {
	resp := &pb.InitializeResponse{
		ProtocolVersion: protocolVersion,
		ServerVersion:   Version,
		Limits: &pb.Limits{
			MaxDepth: d.cfg.MaxDepth, MaxRunningAgents: int32(d.cfg.MaxRunning),
			DefaultBudgetUsd: d.cfg.BudgetUSD, DefaultAutoCompactTokens: d.cfg.AutoCompactTokens,
		},
	}
	for _, name := range slices.Sorted(maps.Keys(d.harnesses)) {
		info := d.harnesses[name].Info()
		resp.Harnesses = append(resp.Harnesses, &pb.HarnessInfo{
			Name: name, SupportsSteering: info.Steering, SupportsResume: info.Resume, ReportsReads: info.ReportsReads,
			SupportsCompaction: info.Compaction,
		})
	}
	return resp, nil
}

// session returns a session and its agent, if the caller may control it.
func (d *Daemon) session(ctx context.Context, id string) (*pb.Session, *pb.Agent, error) {
	session, err := d.store.Session(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, status.Errorf(codes.NotFound, "no session with ID %q", id)
	}
	if err != nil {
		return nil, nil, err
	}
	agent, err := d.managed(ctx, session.AgentId)
	return session, agent, err
}

// switchSession makes a session current and the agent ready for messages.
func (d *Daemon) switchSession(tx *txn, agent *pb.Agent, session *pb.Session) error {
	p := d.live[agent.Id]
	if p != nil && p.sessionID == session.Id {
		p = nil // Already loaded.
	}
	if agent.CurrentSessionId != session.Id {
		agent.ContextTokens = 0
	}
	agent.CurrentSessionId = session.Id
	return d.detach(tx, agent, p, pb.AgentState_AGENT_STATE_IDLE, "", pb.StopReason_STOP_REASON_CANCELLED, "")
}

func checkNotRunning(agent *pb.Agent) error {
	if agent.State == pb.AgentState_AGENT_STATE_RUNNING {
		return status.Errorf(codes.FailedPrecondition, "%q is running a turn; cancel it first", agent.Name)
	}
	return nil
}

func (d *Daemon) NewSession(ctx context.Context, req *pb.NewSessionRequest) (*pb.NewSessionResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	agent, err := d.managed(ctx, req.AgentId)
	if err != nil {
		return nil, err
	}
	if agent.State == pb.AgentState_AGENT_STATE_STOPPED {
		return nil, status.Errorf(codes.FailedPrecondition, "%q is stopped; resume it first", agent.Name)
	}
	if err := checkNotRunning(agent); err != nil {
		return nil, err
	}
	session := newSession(agent)
	err = d.write(ctx, func(tx *txn) error {
		if err := tx.PutSession(tx.ctx, session); err != nil {
			return err
		}
		return d.switchSession(tx, agent, session)
	})
	d.pump()
	return &pb.NewSessionResponse{Session: session}, err
}

func (d *Daemon) ResumeSession(ctx context.Context, req *pb.ResumeSessionRequest) (*pb.ResumeSessionResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	session, agent, err := d.session(ctx, req.SessionId)
	if err != nil {
		return nil, err
	}
	if d.draining[agent.Id] {
		return nil, status.Errorf(codes.FailedPrecondition, "%q is being stopped", agent.Name)
	}
	if err := checkNotRunning(agent); err != nil {
		return nil, err
	}
	if req.BudgetUsd != nil || req.AutoCompactTokens != nil {
		if err := d.operatorOnly(ctx); err != nil {
			return nil, err
		}
		if req.BudgetUsd != nil {
			if err := checkBudget(*req.BudgetUsd); err != nil {
				return nil, err
			}
			agent.Config.BudgetUsd = req.BudgetUsd
		}
	}
	if agent.Usage.GetCostUsd() >= costLimit(agent) {
		return nil, status.Errorf(codes.FailedPrecondition, "%q has spent $%.2f of its $%.2f budget; the operator must raise or reset it", agent.Name, spent(agent), agent.Config.GetBudgetUsd())
	}
	if req.AutoCompactTokens != nil {
		agent.Config.AutoCompactTokens = req.AutoCompactTokens
	}
	if req.BudgetUsd != nil || req.AutoCompactTokens != nil {
		// Both are fixed when a process starts, so start a new one.
		if p := d.live[agent.Id]; p != nil {
			delete(d.live, agent.Id)
			d.unload(p)
		}
	}
	err = d.write(ctx, func(tx *txn) error { return d.switchSession(tx, agent, session) })
	d.pump()
	return &pb.ResumeSessionResponse{Session: session}, err
}

func (d *Daemon) ListSessions(ctx context.Context, req *pb.ListSessionsRequest) (*pb.ListSessionsResponse, error) {
	var before int64
	if req.PageToken != "" {
		var err error
		if before, err = strconv.ParseInt(req.PageToken, 10, 64); err != nil {
			return nil, status.Error(codes.InvalidArgument, "invalid page token")
		}
	}
	size := int(req.PageSize)
	if size <= 0 || size > 1000 {
		size = 100
	}
	sessions, next, err := d.store.Sessions(ctx, req.AgentId, before, size)
	resp := &pb.ListSessionsResponse{Sessions: sessions}
	if next != 0 {
		resp.NextPageToken = strconv.FormatInt(next, 10)
	}
	return resp, err
}

func (d *Daemon) CancelTurn(ctx context.Context, req *pb.CancelTurnRequest) (*pb.CancelTurnResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, _, err := d.session(ctx, req.SessionId); err != nil {
		return nil, err
	}
	for _, p := range d.live {
		if p.sessionID == req.SessionId && p.turnID != "" {
			if err := p.Interrupt(); err != nil {
				return nil, status.Error(codes.Unavailable, err.Error())
			}
		}
	}
	return &pb.CancelTurnResponse{}, nil
}

// startPrompt queues the prompt and returns where its events begin.
func (d *Daemon) startPrompt(ctx context.Context, req *pb.PromptRequest) (*pb.Message, int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	session, agent, err := d.session(ctx, req.SessionId)
	if err != nil {
		return nil, 0, err
	}
	if agent.CurrentSessionId != session.Id {
		return nil, 0, status.Errorf(codes.FailedPrecondition, "session %s is not current; resume it first", session.Id)
	}
	caller, err := d.caller(ctx)
	if err != nil {
		return nil, 0, err
	}
	after, err := d.store.LastSequence(ctx)
	if err != nil {
		return nil, 0, err
	}
	m, err := d.send(ctx, &pb.Message{Sender: sender(caller, ""), Text: req.Text, Direct: true}, []string{agent.Id}, "")
	return m, after, err
}

func (d *Daemon) Prompt(req *pb.PromptRequest, stream grpc.ServerStreamingServer[pb.PromptResponse]) error {
	if strings.TrimSpace(req.Text) == "" {
		return status.Error(codes.InvalidArgument, "text is required")
	}
	ctx := stream.Context()
	m, after, err := d.startPrompt(ctx, req)
	if err != nil {
		return err
	}
	if err := stream.Send(&pb.PromptResponse{Kind: &pb.PromptResponse_Message{Message: m}}); err != nil {
		return err
	}
	agentID := m.Deliveries[0].AgentId
	turnID, read := "", false
	return d.tail(ctx, after, true, func(e *pb.Event) (bool, error) {
		switch k := e.Kind.(type) {
		case *pb.Event_DeliveryChanged:
			if k.DeliveryChanged.MessageId != m.Id {
				break
			}
			switch delivery := k.DeliveryChanged.Delivery; delivery.State {
			case pb.DeliveryState_DELIVERY_STATE_READ:
				read = true
			case pb.DeliveryState_DELIVERY_STATE_FAILED:
				return false, status.Errorf(codes.Aborted, "prompt was not delivered: %s", delivery.Error)
			}
		case *pb.Event_AgentChanged:
			if a := k.AgentChanged; a.Id == agentID && a.State == pb.AgentState_AGENT_STATE_STOPPED {
				return false, status.Errorf(codes.Aborted, "%q was stopped: %s", a.Name, a.StateReason)
			}
		case *pb.Event_SessionUpdate:
			u := k.SessionUpdate
			if u.AgentId != agentID {
				break
			}
			if u.GetTurnStarted() != nil {
				turnID = u.TurnId
			}
			if !read || u.TurnId != turnID {
				break
			}
			if err := stream.Send(&pb.PromptResponse{Kind: &pb.PromptResponse_Update{Update: u}}); err != nil {
				return false, err
			}
			if ended := u.GetTurnEnded(); ended != nil {
				return false, stream.Send(&pb.PromptResponse{Kind: &pb.PromptResponse_StopReason{StopReason: ended.StopReason}})
			}
		}
		return true, nil
	})
}
