package agentd

import (
	"context"
	"math"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
)

func (d *Daemon) UpdateAgent(ctx context.Context, req *pb.UpdateAgentRequest) (*pb.UpdateAgentResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	agent, err := d.managed(ctx, req.AgentId)
	if err != nil {
		return nil, err
	}
	changed := false
	if req.BudgetUsd != nil {
		if err := d.operatorOnly(ctx); err != nil {
			return nil, err
		}
		if err := checkBudget(*req.BudgetUsd); err != nil {
			return nil, err
		}
		changed = changed || *req.BudgetUsd != agent.Config.GetBudgetUsd()
		agent.Config.BudgetUsd = req.BudgetUsd
	}
	if req.ResetSpent {
		if err := d.operatorOnly(ctx); err != nil {
			return nil, err
		}
		changed = changed || spent(agent) > 0
		agent.CostUsdAtReset = agent.Usage.GetCostUsd()
	}
	if req.ExtraInstructions != nil {
		if err := d.operatorOnly(ctx); err != nil {
			return nil, err
		}
		text, err := checkInstructions(*req.ExtraInstructions)
		if err != nil {
			return nil, err
		}
		changed = changed || agent.ExtraInstructions == nil || text != *agent.ExtraInstructions
		agent.ExtraInstructions = &text
	}
	oldName := agent.Name
	if req.Name != nil {
		if err := d.operatorOnly(ctx); err != nil {
			return nil, err
		}
		name, err := checkName(*req.Name)
		if err != nil {
			return nil, err
		}
		changed = changed || name != oldName
		rename(agent, name)
	}
	if !changed {
		return &pb.UpdateAgentResponse{Agent: agent}, nil
	}
	if err := d.write(ctx, func(tx *txn) error { return d.applyBudget(tx, agent) }); err != nil {
		return nil, nameTaken(err, agent.Name)
	}
	if !strings.EqualFold(oldName, agent.Name) {
		for _, p := range d.live {
			p.news += renamed(oldName, agent.Name)
		}
	}
	if p := d.live[agent.Id]; p != nil {
		p.stale = true
		d.unloadStale(p, agent)
	}
	d.pump()
	return &pb.UpdateAgentResponse{Agent: agent}, nil
}

// spent is the cost that counts against an agent's budget.
func spent(agent *pb.Agent) float64 { return agent.Usage.GetCostUsd() - agent.CostUsdAtReset }

// costLimit is the total cost at which an agent's budget is spent.
func costLimit(agent *pb.Agent) float64 { return agent.CostUsdAtReset + agent.Config.GetBudgetUsd() }

// applyBudget saves an agent, and stops or resumes it as its budget demands. A
// running turn goes on; its end checks the budget again.
func (d *Daemon) applyBudget(tx *txn, agent *pb.Agent) error {
	exhausted := agent.Usage.GetCostUsd() >= costLimit(agent)
	switch agent.State {
	case pb.AgentState_AGENT_STATE_IDLE, pb.AgentState_AGENT_STATE_FAILED:
		if exhausted {
			return d.stopForBudget(tx, agent)
		}
	case pb.AgentState_AGENT_STATE_STOPPED:
		if !exhausted && agent.StateReason == budgetReason {
			agent.State, agent.StateReason = pb.AgentState_AGENT_STATE_IDLE, ""
		}
	}
	return tx.saveAgent(agent)
}

func (d *Daemon) stopForBudget(tx *txn, agent *pb.Agent) error {
	if err := d.halt(tx, agent, budgetReason); err != nil {
		return err
	}
	return tx.notifyParent(agent, "was stopped because it spent its budget")
}

// operatorOnly returns an error if an agent makes the call.
func (d *Daemon) operatorOnly(ctx context.Context) error {
	caller, err := d.caller(ctx)
	if err == nil && caller != nil {
		err = status.Error(codes.PermissionDenied, "only the operator can rename an agent, change or reset a budget, or change a context window or instructions")
	}
	return err
}

func checkBudget(usd float64) error {
	if !(usd > 0) || math.IsInf(usd, 0) {
		return status.Error(codes.InvalidArgument, "a budget must be more than $0")
	}
	return nil
}

// unloadStale closes a process that has outdated instructions or limits, unless
// it is in the middle of something. The next message starts one with the current
// ones.
func (d *Daemon) unloadStale(p *process, agent *pb.Agent) {
	if p.stale && d.live[agent.Id] == p && agent.State == pb.AgentState_AGENT_STATE_IDLE && agent.Compaction == nil {
		delete(d.live, agent.Id)
		d.unload(p)
	}
}
