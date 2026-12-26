package agentd

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentboard/harness"
)

// compaction is a requested one that has not ended.
type compaction struct {
	sent bool          // to the harness
	done chan struct{} // closed at the end
	err  error         // set before done is closed
}

// sizeTimeout is how long to wait for the new size after a compaction.
const sizeTimeout = 3 * time.Second

func (d *Daemon) CompactAgent(ctx context.Context, req *pb.CompactAgentRequest) (*pb.CompactAgentResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	agent, err := d.managed(ctx, req.AgentId)
	if err != nil {
		return nil, err
	}
	session, err := d.store.Session(ctx, agent.CurrentSessionId)
	if err != nil {
		return nil, err
	}
	h := d.harnesses[agent.Config.Harness]
	switch {
	case agent.State == pb.AgentState_AGENT_STATE_STOPPED || d.draining[agent.Id]:
		return nil, status.Errorf(codes.FailedPrecondition, "%q is stopped; resume it first", agent.Name)
	case h == nil || !h.Info().Compaction:
		return nil, status.Errorf(codes.FailedPrecondition, "%q runs on %q, which cannot compact on request", agent.Name, agent.Config.Harness)
	case session.HarnessSessionId == "":
		return nil, status.Errorf(codes.FailedPrecondition, "%q has nothing to compact yet", agent.Name)
	}
	resp := &pb.CompactAgentResponse{TokensBefore: agent.ContextTokens}
	c := d.compacts[agent.Id]
	if c == nil {
		c = &compaction{done: make(chan struct{})}
		d.compacts[agent.Id] = c
		if agent.Compaction == nil { // Otherwise the harness is at it already.
			agent.Compaction = &pb.CompactionStatus{Since: timestamppb.Now()}
			if err := d.write(ctx, func(tx *txn) error { return tx.saveAgent(agent) }); err != nil {
				delete(d.compacts, agent.Id)
				return nil, err
			}
		}
	}
	if agent.State == pb.AgentState_AGENT_STATE_RUNNING {
		resp.Queued = true
		return resp, nil
	}
	if err := d.compact(ctx, agent.Id); err != nil {
		return nil, err
	}

	d.mu.Unlock()
	select {
	case <-c.done:
	case <-ctx.Done():
	}
	d.mu.Lock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if c.err != nil {
		return nil, status.Errorf(codes.Aborted, "%q was not compacted: %v", agent.Name, c.err)
	}
	for timeout := time.After(sizeTimeout); ; {
		if agent, err = d.store.Agent(ctx, req.AgentId); err != nil {
			return nil, err
		}
		resp.TokensAfter = agent.ContextTokens
		if resp.TokensAfter > 0 {
			return resp, nil
		}
		changed := d.changed
		d.mu.Unlock()
		select {
		case <-changed:
			d.mu.Lock()
		case <-timeout:
			d.mu.Lock()
			return resp, nil
		}
	}
}

// compact starts an agent's requested compaction, unless it is in a turn. It loads
// the process if needed. d.mu must be held.
func (d *Daemon) compact(ctx context.Context, agentID string) error {
	c := d.compacts[agentID]
	if c == nil || c.sent || d.closing {
		return nil
	}
	agent, err := d.store.Agent(ctx, agentID)
	if err != nil || agent.State == pb.AgentState_AGENT_STATE_RUNNING {
		return err
	}
	p := d.live[agentID]
	if p == nil {
		p, err = d.load(ctx, agent, d.harnesses[agent.Config.Harness])
	}
	if err == nil {
		err = p.Compact()
	}
	if err != nil {
		return d.crashed(ctx, agent, err, 1)
	}
	c.sent = true
	return nil
}

func (d *Daemon) compactionEnded(tx *txn, p *process, e harness.CompactionEnded) (budgetState, error) {
	session, err := tx.Session(tx.ctx, p.sessionID)
	if err != nil {
		return budgetLeft, err
	}
	addUsage(session.Usage, e.Usage)
	if err := tx.PutSession(tx.ctx, session); err != nil {
		return budgetLeft, err
	}
	agent, err := tx.Agent(tx.ctx, p.agentID)
	if err != nil {
		return budgetLeft, err
	}
	addUsage(agent.Usage, e.Usage)
	if e.Error == "" {
		d.dropCompaction(agent, nil)
	} else {
		d.dropCompaction(agent, errors.New(e.Error))
	}
	p.idleSince = time.Now()
	if err := tx.saveAgent(agent); err != nil {
		return budgetLeft, err
	}
	if e.Usage != nil && agent.Usage.CostUsd >= costLimit(agent) {
		return budgetSpent, nil
	}
	return budgetLeft, nil
}

// dropCompaction ends an agent's compaction, if it has one. The caller saves the
// agent.
func (d *Daemon) dropCompaction(agent *pb.Agent, err error) {
	agent.Compaction = nil
	c := d.compacts[agent.Id]
	if c == nil {
		return
	}
	if err != nil {
		slog.Warn("agent was not compacted", "agent", agent.Name, "error", err)
	}
	c.err = err
	close(c.done)
	delete(d.compacts, agent.Id)
}
