package agentd

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentboard/store"
)

// AgentIDKey is the request metadata key that names the calling agent.
const AgentIDKey = "agentd-agent-id"

// caller returns the calling agent, or nil for the operator.
func (d *Daemon) caller(ctx context.Context) (*pb.Agent, error) {
	values := metadata.ValueFromIncomingContext(ctx, AgentIDKey)
	if len(values) == 0 || values[0] == "" {
		return nil, nil
	}
	agent, err := d.store.Agent(ctx, values[0])
	if errors.Is(err, store.ErrNotFound) || err == nil && agent.DeleteTime != nil {
		return nil, status.Errorf(codes.PermissionDenied, "unknown calling agent %q", values[0])
	}
	return agent, err
}

func (d *Daemon) agent(ctx context.Context, id string) (*pb.Agent, error) {
	agent, err := d.store.Agent(ctx, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && agent.DeleteTime != nil {
		return nil, status.Errorf(codes.NotFound, "no agent with ID %q", id)
	}
	return agent, err
}

// managed returns an agent that the caller may control: any for the operator,
// only descendants for an agent.
func (d *Daemon) managed(ctx context.Context, id string) (*pb.Agent, error) {
	caller, err := d.caller(ctx)
	if err != nil {
		return nil, err
	}
	agent, err := d.agent(ctx, id)
	if err != nil || caller == nil {
		return agent, err
	}
	subtree, err := d.subtree(ctx, caller.Id)
	if err != nil {
		return nil, err
	}
	for _, descendant := range subtree {
		if descendant.Id == id && id != caller.Id {
			return agent, nil
		}
	}
	return nil, status.Errorf(codes.PermissionDenied, "%q is not a descendant of %q", agent.Name, caller.Name)
}

// subtree returns an agent and its descendants, deepest first.
func (d *Daemon) subtree(ctx context.Context, rootID string) ([]*pb.Agent, error) {
	agents, err := d.store.Agents(ctx, false)
	if err != nil {
		return nil, err
	}
	inside := map[string]bool{rootID: true}
	var out []*pb.Agent
	for _, agent := range agents { // Parents come before their children.
		if inside[agent.Id] || inside[agent.ParentId] {
			inside[agent.Id] = true
			out = append(out, agent)
		}
	}
	slices.SortStableFunc(out, func(a, b *pb.Agent) int { return int(b.Depth - a.Depth) })
	return out, nil
}

func sender(caller *pb.Agent, client string) *pb.Participant {
	if caller != nil {
		return &pb.Participant{Kind: &pb.Participant_AgentId{AgentId: caller.Id}}
	}
	// The daemon's own notices must stay recognizable.
	if client == "" || client == systemClient {
		client = "operator"
	}
	return &pb.Participant{Kind: &pb.Participant_Client{Client: client}}
}

func (d *Daemon) SpawnAgent(ctx context.Context, req *pb.SpawnAgentRequest) (*pb.SpawnAgentResponse, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	if cwd := req.Config.GetCwd(); cwd != "" && !filepath.IsAbs(cwd) {
		return nil, status.Errorf(codes.InvalidArgument, "cwd %q is not an absolute path", cwd)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	caller, err := d.caller(ctx)
	if err != nil {
		return nil, err
	}
	parentID := req.ParentId
	switch {
	case caller != nil && parentID != "" && parentID != caller.Id:
		return nil, status.Error(codes.PermissionDenied, "agents may only spawn under themselves")
	case caller != nil:
		parentID = caller.Id
	case parentID == "":
		agents, err := d.store.Agents(ctx, false)
		if err != nil {
			return nil, err
		}
		parentID = agents[0].Id // The Fleet Chief is always the first.
	}
	parent, err := d.agent(ctx, parentID)
	if err != nil {
		return nil, err
	}
	if parent.State == pb.AgentState_AGENT_STATE_STOPPED || d.draining[parent.Id] {
		return nil, status.Errorf(codes.FailedPrecondition, "parent %q is stopped", parent.Name)
	}
	if parent.Depth >= d.cfg.MaxDepth {
		return nil, status.Errorf(codes.ResourceExhausted, "%q is at the maximum depth of %d and cannot spawn agents", parent.Name, d.cfg.MaxDepth)
	}
	config := d.withDefaults(req.Config, parent)
	if caller != nil && config.GetBudgetUsd() > d.cfg.BudgetUSD {
		return nil, status.Errorf(codes.PermissionDenied, "a budget of $%.2f is too high: agents can give at most $%.2f, and only the operator can go higher", config.GetBudgetUsd(), d.cfg.BudgetUSD)
	}
	if d.harnesses[config.Harness] == nil {
		return nil, status.Errorf(codes.InvalidArgument, "harness %q is not configured", config.Harness)
	}
	if config.Model == "" {
		config.Model = d.cfg.spawnModel(config.Harness)
	}

	resp := &pb.SpawnAgentResponse{}
	err = d.write(ctx, func(tx *txn) error {
		var err error
		resp.Agent, err = d.createAgent(tx, &pb.Agent{
			Name: name, Description: req.Description, ParentId: parent.Id, Depth: parent.Depth + 1, Config: config,
		})
		if err != nil || req.InitialMessage == "" {
			return err
		}
		resp.Message = &pb.Message{Sender: sender(caller, ""), Text: req.InitialMessage}
		return tx.addMessage(resp.Message, []string{resp.Agent.Id}, "")
	})
	if errors.Is(err, store.ErrConflict) {
		return nil, status.Errorf(codes.AlreadyExists, "an agent named %q already exists", name)
	}
	if err != nil {
		return nil, err
	}
	d.pump()
	return resp, nil
}

func (d *Daemon) GetAgent(ctx context.Context, req *pb.GetAgentRequest) (*pb.GetAgentResponse, error) {
	agent, err := d.agent(ctx, req.AgentId)
	return &pb.GetAgentResponse{Agent: agent}, err
}

func (d *Daemon) GetAccountLimits(context.Context, *pb.GetAccountLimitsRequest) (*pb.GetAccountLimitsResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return &pb.GetAccountLimitsResponse{Limits: d.limits}, nil
}

func (d *Daemon) ListAgents(ctx context.Context, req *pb.ListAgentsRequest) (*pb.ListAgentsResponse, error) {
	agents, err := d.store.Agents(ctx, req.IncludeDeleted)
	if err != nil {
		return nil, err
	}
	filter := strings.ToLower(req.Filter)
	below := map[string]bool{req.AncestorId: true}
	resp := &pb.ListAgentsResponse{}
	for _, a := range agents {
		if req.AncestorId != "" {
			if !below[a.ParentId] {
				continue
			}
			below[a.Id] = true
		}
		if strings.Contains(strings.ToLower(a.Name+"\n"+a.Description), filter) &&
			(len(req.States) == 0 || slices.Contains(req.States, a.State)) {
			resp.Agents = append(resp.Agents, a)
		}
	}
	return resp, nil
}

func (d *Daemon) StopAgent(ctx context.Context, req *pb.StopAgentRequest) (*pb.StopAgentResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	reason := req.Reason
	if reason == "" {
		reason = "stopped on request"
	}
	stopped, err := d.stopSubtree(ctx, req.AgentId, reason, req.GracePeriod.AsDuration())
	return &pb.StopAgentResponse{StoppedAgentIds: stopped}, err
}

// stopSubtree stops an agent and its descendants. It releases d.mu while it
// waits for running turns.
func (d *Daemon) stopSubtree(ctx context.Context, id, reason string, grace time.Duration) ([]string, error) {
	if _, err := d.managed(ctx, id); err != nil {
		return nil, err
	}
	agents, err := d.subtree(ctx, id)
	if err != nil {
		return nil, err
	}
	for _, a := range agents {
		d.draining[a.Id] = true
		defer delete(d.draining, a.Id)
	}
	deadline := time.After(grace)
	for waiting := grace > 0; waiting; {
		if agents, err = d.subtree(ctx, id); err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(agents, func(a *pb.Agent) bool { return a.State == pb.AgentState_AGENT_STATE_RUNNING }) {
			break
		}
		changed := d.changed
		d.mu.Unlock()
		select {
		case <-changed:
		case <-deadline:
			waiting = false
		case <-ctx.Done():
			waiting = false
		}
		d.mu.Lock()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if agents, err = d.subtree(ctx, id); err != nil {
		return nil, err
	}
	var stopped []string
	err = d.write(ctx, func(tx *txn) error {
		for _, a := range agents {
			if a.State == pb.AgentState_AGENT_STATE_STOPPED {
				continue
			}
			if err := d.halt(tx, a, reason); err != nil {
				return err
			}
			stopped = append(stopped, a.Id)
		}
		return nil
	})
	d.pump() // Stopping frees running slots.
	return stopped, err
}

func (d *Daemon) DeleteAgent(ctx context.Context, req *pb.DeleteAgentRequest) (*pb.DeleteAgentResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	agent, err := d.managed(ctx, req.AgentId)
	if err != nil {
		return nil, err
	}
	if agent.ParentId == "" {
		return nil, status.Errorf(codes.FailedPrecondition, "%q is the root of the tree and cannot be deleted", agent.Name)
	}
	if _, err := d.stopSubtree(ctx, agent.Id, "deleted", 0); err != nil {
		return nil, err
	}
	agents, err := d.subtree(ctx, agent.Id)
	if err != nil {
		return nil, err
	}
	resp := &pb.DeleteAgentResponse{}
	err = d.write(ctx, func(tx *txn) error {
		for _, a := range agents {
			if err := tx.moveDeliveries(a.Id, pb.DeliveryState_DELIVERY_STATE_QUEUED, pb.DeliveryState_DELIVERY_STATE_FAILED, "agent was deleted"); err != nil {
				return err
			}
			a.DeleteTime = timestamppb.Now()
			if err := tx.PutAgent(tx.ctx, a); err != nil {
				return err
			}
			if err := tx.emit(&pb.Event{Kind: &pb.Event_AgentDeletedId{AgentDeletedId: a.Id}}); err != nil {
				return err
			}
			resp.DeletedAgentIds = append(resp.DeletedAgentIds, a.Id)
		}
		return nil
	})
	return resp, err
}
