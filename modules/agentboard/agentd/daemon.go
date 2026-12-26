// Package agentd implements the Agentboard daemon: the agent tree, message
// delivery and the processes behind them.
package agentd

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentboard/harness"
	"projectforge/modules/agentboard/store"
)

const (
	// systemClient sends notices from the daemon itself.
	systemClient = "agentd"
	// maxCrashes in a row before an agent is marked failed.
	maxCrashes = 3
	// closeTimeout is how long a process gets to exit before it is killed.
	closeTimeout = 5 * time.Second
)

// Daemon implements both gRPC services.
//
// mu guards every state change, so handlers read, decide and write without
// racing. The database is the source of truth; memory holds only what belongs
// to a running process.
type Daemon struct {
	pb.UnimplementedAgentServiceServer
	pb.UnimplementedSessionServiceServer
	pb.UnimplementedScheduleServiceServer

	cfg       Config
	socket    string
	files     string                 // Directory of attachments.
	pictures  string                 // Directory of agents' pictures.
	builtIn   map[string]*pb.Picture // by name
	store     *store.Store
	harnesses map[string]harness.Harness

	mu       sync.Mutex
	live     map[string]*process    // by agent ID
	draining map[string]bool        // agents being stopped
	crashes  map[string]int         // in a row, by agent ID
	compacts map[string]*compaction // requested ones, by agent ID
	limits   *pb.AccountLimits      // as last reported by any process
	shared   string                 // Instructions for every agent.
	closing  bool
	ticked   time.Time     // when runDue last ran
	awake    time.Time     // when agentd started or the machine woke up
	changed  chan struct{} // closed and replaced after every commit
	stop     chan struct{} // closed by Close
	tasks    sync.WaitGroup
}

// process is an agent's loaded harness session.
type process struct {
	harness.Session
	agentID   string
	sessionID string
	turnID    string // empty between turns
	idleSince time.Time
	stale     bool    // Its instructions or limits are outdated.
	costLimit float64 // The agent's when it started.
	said      string  // The last text of its turn.
	news      string  // Goes with its next message, which saves a turn.
}

// New opens the daemon on a store and starts delivering waiting messages. dir
// is the directory for attachments and pictures.
func New(ctx context.Context, cfg Config, socket, dir string, st *store.Store, harnesses map[string]harness.Harness) (*Daemon, error) {
	if harnesses[cfg.DefaultHarness] == nil {
		return nil, fmt.Errorf("default harness %q is not configured", cfg.DefaultHarness)
	}
	d := &Daemon{
		cfg: cfg, socket: socket, store: st, harnesses: harnesses,
		files: filepath.Join(dir, "attachments"), pictures: filepath.Join(dir, "pictures"),
		live: map[string]*process{}, draining: map[string]bool{}, crashes: map[string]int{}, compacts: map[string]*compaction{},
		changed: make(chan struct{}), stop: make(chan struct{}),
	}
	if err := d.unpackPictures(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.recover(ctx); err != nil {
		return nil, err
	}
	d.pump()
	d.tasks.Go(d.unloadIdle)
	d.tasks.Go(d.runSchedules)
	return d, nil
}

// recover creates the root agent on first start, reads the last known limits and cleans up after a daemon
// that did not shut down properly.
func (d *Daemon) recover(ctx context.Context) error {
	return d.write(ctx, func(tx *txn) error {
		limits, err := tx.AccountLimits(ctx)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		d.limits = limits
		if d.shared, err = tx.SharedInstructions(ctx); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		agents, err := tx.Agents(ctx, false)
		if err != nil {
			return err
		}
		if len(agents) == 0 {
			_, err := d.createAgent(tx, &pb.Agent{
				Name:        d.cfg.Chief,
				Description: "Root of the agent tree. Coordinates every other agent.",
				Config:      d.withDefaults(&pb.AgentConfig{Cwd: d.cfg.Cwd}, nil),
			})
			return err
		}
		for _, agent := range agents {
			// From before there were pictures, or a built-in one that is gone.
			if p := agent.Picture; p == nil || p.Name != "" && d.builtIn[p.Name] == nil {
				if err := d.assignPicture(tx, agent); err != nil {
					return err
				}
				if err := tx.saveAgent(agent); err != nil {
					return err
				}
			}
			if agent.State == pb.AgentState_AGENT_STATE_RUNNING {
				if err := tx.endTurn(agent, "", pb.StopReason_STOP_REASON_ERROR, "agentd restarted"); err != nil {
					return err
				}
				agent.State = pb.AgentState_AGENT_STATE_IDLE
				if err := tx.saveAgent(agent); err != nil {
					return err
				}
			}
			if agent.Compaction != nil {
				agent.Compaction = nil
				if err := tx.saveAgent(agent); err != nil {
					return err
				}
			}
			if err := tx.interruptRuns(agent.Id, "agentd restarted"); err != nil {
				return err
			}
			if err := tx.requeue(agent.Id); err != nil {
				return err
			}
		}
		return nil
	})
}

// Close stops every process. Agents keep their state and continue when a new
// daemon opens the same store.
func (d *Daemon) Close() {
	d.mu.Lock()
	if !d.closing {
		d.closing = true
		close(d.stop)
		for id, p := range d.live {
			d.must(d.write(context.Background(), func(tx *txn) error {
				agent, err := tx.Agent(tx.ctx, id)
				if err != nil {
					return err
				}
				return d.detach(tx, agent, p, pb.AgentState_AGENT_STATE_IDLE, "", pb.StopReason_STOP_REASON_ERROR, "agentd is shutting down")
			}))
		}
	}
	d.mu.Unlock()
	d.tasks.Wait()
}

// must logs failures that have no caller to return to.
func (d *Daemon) must(err error) {
	if err != nil {
		slog.Error("agentd state update failed", "error", err)
	}
}

// ---------------------------------------------------------------- Writing

// txn is a transaction that records an event with every change.
type txn struct {
	*store.Queries
	ctx context.Context
	now func() time.Time // The clock for scheduled tasks.
}

// write commits fn's changes together with their events and wakes watchers.
// d.mu must be held, which is also what keeps event order meaningful.
func (d *Daemon) write(ctx context.Context, fn func(*txn) error) error {
	// A caller hanging up must not undo half of what it asked for.
	ctx = context.WithoutCancel(ctx)
	if err := d.store.Tx(ctx, func(q *store.Queries) error { return fn(&txn{q, ctx, d.cfg.Clock}) }); err != nil {
		return err
	}
	close(d.changed)
	d.changed = make(chan struct{})
	return nil
}

func (tx *txn) emit(e *pb.Event) error {
	e.Time = timestamppb.Now()
	return tx.AddEvent(tx.ctx, e)
}

func (tx *txn) saveAgent(a *pb.Agent) error {
	if err := tx.PutAgent(tx.ctx, a); err != nil {
		return err
	}
	return tx.emit(&pb.Event{Kind: &pb.Event_AgentChanged{AgentChanged: a}})
}

func (tx *txn) saveUpdate(u *pb.SessionUpdate) error {
	return tx.emit(&pb.Event{Kind: &pb.Event_SessionUpdate{SessionUpdate: u}})
}

func (tx *txn) endTurn(a *pb.Agent, turnID string, reason pb.StopReason, message string) error {
	return tx.saveUpdate(&pb.SessionUpdate{
		AgentId: a.Id, SessionId: a.CurrentSessionId, TurnId: turnID,
		Kind: &pb.SessionUpdate_TurnEnded{TurnEnded: &pb.TurnEnded{StopReason: reason, Error: message}},
	})
}

func (tx *txn) setDelivery(messageID, agentID string, state pb.DeliveryState, message string) error {
	delivery := &pb.Delivery{AgentId: agentID, State: state, Error: message, UpdateTime: timestamppb.Now()}
	if err := tx.SetDelivery(tx.ctx, messageID, delivery); err != nil {
		return err
	}
	if err := tx.emit(&pb.Event{Kind: &pb.Event_DeliveryChanged{DeliveryChanged: &pb.DeliveryChanged{MessageId: messageID, Delivery: delivery}}}); err != nil {
		return err
	}
	return tx.runDelivered(messageID, agentID, state, message)
}

func (tx *txn) moveDeliveries(agentID string, from, to pb.DeliveryState, message string) error {
	ids, err := tx.MessageIDs(tx.ctx, agentID, from)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := tx.setDelivery(id, agentID, to, message); err != nil {
			return err
		}
	}
	return nil
}

// requeue takes back messages whose process went away before reading them.
func (tx *txn) requeue(agentID string) error {
	return tx.moveDeliveries(agentID, pb.DeliveryState_DELIVERY_STATE_DELIVERED, pb.DeliveryState_DELIVERY_STATE_QUEUED, "")
}

func newID(prefix string) string {
	return prefix + "_" + strings.ToLower(rand.Text()[:10])
}

// addMessage stores a message, queued for each recipient agent.
func (tx *txn) addMessage(m *pb.Message, recipients []string, idempotencyKey string) error {
	m.Id = newID("m")
	m.CreateTime = timestamppb.Now()
	for _, id := range recipients {
		m.Deliveries = append(m.Deliveries, &pb.Delivery{
			AgentId: id, State: pb.DeliveryState_DELIVERY_STATE_QUEUED, UpdateTime: m.CreateTime,
		})
	}
	if err := tx.AddMessage(tx.ctx, m, store.IdempotencyKey(m.Sender, idempotencyKey)); err != nil {
		return err
	}
	if err := tx.emit(&pb.Event{Kind: &pb.Event_MessageCreated{MessageCreated: m}}); err != nil {
		return err
	}
	return tx.runAnswered(m)
}

// notifyParent tells a parent about trouble it would otherwise wait on forever.
func (tx *txn) notifyParent(child *pb.Agent, text string) error {
	if child.ParentId == "" {
		return nil
	}
	return tx.notify(child.ParentId, fmt.Sprintf("Your agent %q (%s) %s.", child.Name, child.Id, text))
}

func (tx *txn) notify(agentID, text string) error {
	return tx.addMessage(&pb.Message{
		Sender: &pb.Participant{Kind: &pb.Participant_Client{Client: systemClient}},
		Text:   text + " This is a notice; do not reply to it.",
	}, []string{agentID}, "")
}

func (d *Daemon) withDefaults(config *pb.AgentConfig, parent *pb.Agent) *pb.AgentConfig {
	out := &pb.AgentConfig{
		Harness: config.GetHarness(), Model: config.GetModel(), Cwd: config.GetCwd(), SystemPrompt: config.GetSystemPrompt(),
		BudgetUsd: &d.cfg.BudgetUSD, AutoCompactTokens: &d.cfg.AutoCompactTokens,
	}
	if out.Harness == "" {
		out.Harness = d.cfg.DefaultHarness
	}
	if out.Cwd == "" {
		out.Cwd = parent.GetConfig().GetCwd()
	}
	if config.GetBudgetUsd() > 0 {
		out.BudgetUsd = config.BudgetUsd
	}
	if config.GetAutoCompactTokens() > 0 {
		out.AutoCompactTokens = config.AutoCompactTokens
	}
	return out
}

// createAgent completes and stores an agent with its first session.
func (d *Daemon) createAgent(tx *txn, agent *pb.Agent) (*pb.Agent, error) {
	agent.Id = newID("a")
	agent.State = pb.AgentState_AGENT_STATE_IDLE
	agent.CreateTime = timestamppb.Now()
	agent.LastActiveTime = agent.CreateTime
	agent.Usage = &pb.Usage{}
	session := newSession(agent)
	agent.CurrentSessionId = session.Id
	if err := d.assignPicture(tx, agent); err != nil {
		return nil, err
	}
	if err := tx.saveAgent(agent); err != nil {
		return nil, err
	}
	return agent, tx.PutSession(tx.ctx, session)
}

func newSession(agent *pb.Agent) *pb.Session {
	now := timestamppb.Now()
	return &pb.Session{
		Id: newID("s"), AgentId: agent.Id, Cwd: agent.Config.Cwd,
		Usage: &pb.Usage{}, CreateTime: now, UpdateTime: now,
	}
}

// --------------------------------------------------------------- Delivery

// pump delivers whatever can be delivered now. It runs after every change that
// could unblock a message. d.mu must be held.
func (d *Daemon) pump() {
	if d.closing {
		return
	}
	ctx := context.Background()
	waiting, err := d.store.AgentsWithQueued(ctx)
	if err != nil {
		d.must(err)
		return
	}
	for _, id := range waiting {
		if !d.draining[id] {
			d.must(d.deliver(ctx, id))
		}
	}
}

// deliver hands an agent its queued messages, loading its process if needed.
func (d *Daemon) deliver(ctx context.Context, agentID string) error {
	agent, err := d.store.Agent(ctx, agentID)
	if err != nil {
		return err
	}
	h := d.harnesses[agent.Config.Harness]
	running := agent.State == pb.AgentState_AGENT_STATE_RUNNING
	switch {
	case agent.State == pb.AgentState_AGENT_STATE_STOPPED:
		return nil
	case !running && agent.Compaction != nil:
		return nil
	case h == nil:
		return d.crashed(ctx, agent, fmt.Errorf("harness %q is not configured", agent.Config.Harness), maxCrashes)
	case running && !h.Info().Steering:
		return nil
	case !running:
		count, err := d.store.CountAgents(ctx, pb.AgentState_AGENT_STATE_RUNNING)
		if err != nil {
			return err
		}
		if count >= d.cfg.MaxRunning {
			return nil
		}
	}

	p := d.live[agentID]
	if p == nil {
		if p, err = d.load(ctx, agent, h); err != nil {
			return d.crashed(ctx, agent, err, 1)
		}
	}
	return d.write(ctx, func(tx *txn) error {
		ids, err := tx.MessageIDs(ctx, agentID, pb.DeliveryState_DELIVERY_STATE_QUEUED)
		if err != nil {
			return err
		}
		if !h.Info().Steering {
			ids = ids[:1]
		}
		agents, err := tx.Agents(ctx, false)
		if err != nil {
			return err
		}
		var names []string
		for _, a := range agents {
			names = append(names, a.Name)
		}
		sent := false
		for _, id := range ids {
			m, err := tx.Message(ctx, id)
			if err != nil {
				return err
			}
			name := m.Sender.GetClient()
			if sender := m.Sender.GetAgentId(); sender != "" {
				a, err := tx.Agent(ctx, sender)
				if err != nil {
					return err
				}
				name = a.Name
			}
			text := envelope(m, name, agent.Name, names)
			if !m.Direct {
				text += p.news
			}
			if p.Send(id, text) != nil {
				break // The process is exiting. follow handles that.
			}
			if !m.Direct {
				p.news = ""
			}
			sent = true
			if err := tx.setDelivery(id, agentID, pb.DeliveryState_DELIVERY_STATE_DELIVERED, ""); err != nil {
				return err
			}
		}
		if running || !sent {
			return nil
		}
		agent.State, agent.StateReason = pb.AgentState_AGENT_STATE_RUNNING, ""
		agent.LastActiveTime = timestamppb.Now()
		return tx.saveAgent(agent)
	})
}

// load starts the process for an agent's current session.
func (d *Daemon) load(ctx context.Context, agent *pb.Agent, h harness.Harness) (*process, error) {
	session, err := d.store.Session(ctx, agent.CurrentSessionId)
	if err != nil {
		return nil, err
	}
	var parent *pb.Agent
	if agent.ParentId != "" {
		if parent, err = d.store.Agent(ctx, agent.ParentId); err != nil {
			return nil, err
		}
	}
	agents, err := d.store.Agents(ctx, false)
	if err != nil {
		return nil, err
	}
	// Agents find agentctl next to agentd.
	path := os.Getenv("PATH")
	if executable, err := os.Executable(); err == nil {
		path = filepath.Dir(executable) + string(os.PathListSeparator) + path
	}
	running, err := h.Start(ctx, harness.Options{
		Cwd:               session.Cwd,
		Model:             agent.Config.Model,
		SystemPrompt:      systemPrompt(d.cfg, agent, parent, d.shared) + renames(agents),
		Env:               map[string]string{"AGENTD_AGENT_ID": agent.Id, "AGENTD_SOCKET": d.socket, "PATH": path},
		ResumeID:          session.HarnessSessionId,
		PriorCostUSD:      session.Usage.GetCostUsd(),
		BudgetUSD:         costLimit(agent) - agent.Usage.GetCostUsd(),
		AutoCompactTokens: agent.Config.GetAutoCompactTokens(),
	})
	if err != nil {
		return nil, err
	}
	p := &process{Session: running, agentID: agent.Id, sessionID: session.Id, idleSince: time.Now(), costLimit: costLimit(agent)}
	d.live[agent.Id] = p
	d.tasks.Go(func() { d.follow(p) })
	return p, nil
}

// follow applies a process's events until it exits.
func (d *Daemon) follow(p *process) {
	for event := range p.Events() {
		d.mu.Lock()
		if d.live[p.agentID] == p {
			d.must(d.apply(p, event))
		}
		d.mu.Unlock()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.live[p.agentID] != p {
		return // Stopped on purpose.
	}
	ctx := context.Background()
	agent, err := d.store.Agent(ctx, p.agentID)
	if err != nil {
		d.must(err)
		return
	}
	waiting, err := d.store.MessageIDs(ctx, p.agentID, pb.DeliveryState_DELIVERY_STATE_QUEUED)
	if err != nil {
		d.must(err)
		return
	}
	if agent.State != pb.AgentState_AGENT_STATE_RUNNING && agent.Compaction == nil && len(waiting) == 0 {
		delete(d.live, p.agentID) // The next message starts a new process.
		return
	}
	cause := p.Err()
	if cause == nil {
		cause = errors.New("process exited unexpectedly")
	}
	d.must(d.crashed(ctx, agent, cause, 1))
}

func (d *Daemon) apply(p *process, event harness.Event) error {
	ctx := context.Background()
	budget := budgetLeft
	err := d.write(ctx, func(tx *txn) error {
		update := &pb.SessionUpdate{AgentId: p.agentID, SessionId: p.sessionID, TurnId: p.turnID}
		switch e := event.(type) {
		case harness.SessionStarted:
			session, err := tx.Session(ctx, p.sessionID)
			if err != nil {
				return err
			}
			session.HarnessSessionId = e.ID
			return tx.PutSession(ctx, session)
		case harness.MessageRead:
			return tx.setDelivery(e.ID, p.agentID, pb.DeliveryState_DELIVERY_STATE_READ, "")
		case harness.TurnStarted:
			p.turnID, p.said = newID("t"), ""
			update.TurnId = p.turnID
			update.Kind = &pb.SessionUpdate_TurnStarted{TurnStarted: &pb.TurnStarted{}}
			// A harness may start a turn by itself, such as when a background
			// task finishes.
			agent, err := tx.Agent(ctx, p.agentID)
			if err != nil {
				return err
			}
			if agent.State != pb.AgentState_AGENT_STATE_RUNNING {
				agent.State = pb.AgentState_AGENT_STATE_RUNNING
				if err := tx.saveAgent(agent); err != nil {
					return err
				}
			}
		case harness.Text:
			p.said = e.Text
			update.Kind = &pb.SessionUpdate_AgentMessageChunk{AgentMessageChunk: &pb.TextChunk{Text: e.Text}}
		case harness.Thought:
			update.Kind = &pb.SessionUpdate_AgentThoughtChunk{AgentThoughtChunk: &pb.TextChunk{Text: e.Text}}
		case harness.ToolCall:
			input, err := structpb.NewStruct(e.Input)
			if err != nil {
				slog.Warn("dropped tool input", "tool", e.Title, "error", err)
			}
			update.Kind = &pb.SessionUpdate_ToolCall{ToolCall: &pb.ToolCall{
				Id: e.ID, Title: e.Title, Input: input, Status: pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS,
			}}
		case harness.ToolResult:
			status := pb.ToolCallStatus_TOOL_CALL_STATUS_COMPLETED
			if e.Failed {
				status = pb.ToolCallStatus_TOOL_CALL_STATUS_FAILED
			}
			update.Kind = &pb.SessionUpdate_ToolCallUpdate{ToolCallUpdate: &pb.ToolCallUpdate{Id: e.ID, Status: status, Output: e.Output}}
		case harness.ContextUsed:
			agent, err := tx.Agent(ctx, p.agentID)
			if err != nil {
				return err
			}
			tokens, window := cmp.Or(e.Tokens, agent.ContextTokens), cmp.Or(e.Window, agent.ContextWindow)
			if tokens == agent.ContextTokens && window == agent.ContextWindow {
				return nil
			}
			agent.ContextTokens, agent.ContextWindow = tokens, window
			return tx.saveAgent(agent)
		case harness.LimitsReported:
			limits := mergeLimits(d.limits, e.Limits, time.Now())
			if err := tx.PutAccountLimits(ctx, limits); err != nil {
				return err
			}
			d.limits = limits
			return tx.emit(&pb.Event{Kind: &pb.Event_AccountLimitsChanged{AccountLimitsChanged: limits}})
		case harness.Compacted:
			agent, err := tx.Agent(ctx, p.agentID)
			if err != nil {
				return err
			}
			agent.ContextTokens = 0
			if err := tx.saveAgent(agent); err != nil {
				return err
			}
			update.Kind = &pb.SessionUpdate_Compaction{Compaction: &pb.Compaction{}}
		case harness.CompactionStarted:
			agent, err := tx.Agent(ctx, p.agentID)
			if err != nil {
				return err
			}
			agent.Compaction = &pb.CompactionStatus{Running: true, Since: timestamppb.Now()}
			return tx.saveAgent(agent)
		case harness.CompactionEnded:
			var err error
			budget, err = d.compactionEnded(tx, p, e)
			return err
		case harness.TurnEnded:
			var err error
			budget, err = d.turnEnded(tx, p, e)
			return err
		}
		return tx.saveUpdate(update)
	})
	if err != nil {
		return err
	}
	_, turn := event.(harness.TurnEnded)
	if _, compaction := event.(harness.CompactionEnded); turn || compaction {
		if budget != budgetLeft {
			err = d.write(ctx, func(tx *txn) error {
				agent, err := tx.Agent(ctx, p.agentID)
				if err != nil {
					return err
				}
				if budget == budgetSpent {
					return d.stopForBudget(tx, agent)
				}
				// The process refuses further turns, so replace it.
				if err := d.detach(tx, agent, p, pb.AgentState_AGENT_STATE_IDLE, "", pb.StopReason_STOP_REASON_CANCELLED, ""); err != nil {
					return err
				}
				return tx.notify(agent.Id, "Your last turn was cut off at your old budget. The operator has raised or reset it, so carry on where you left off.")
			})
		} else if p.stale {
			var agent *pb.Agent
			if agent, err = d.store.Agent(ctx, p.agentID); err == nil {
				d.unloadStale(p, agent)
			}
		}
		d.must(d.compact(ctx, p.agentID))
		d.pump()
	}
	return err
}

// mergeLimits notes when limits were reported. It keeps what is known about limits that a new report leaves out,
// until they reset. After its first model call Claude Code no longer reports the
// limits of single models.
func mergeLimits(old, reported *pb.AccountLimits, now time.Time) *pb.AccountLimits {
	merged := proto.CloneOf(reported)
	for _, l := range merged.Limits {
		l.ReadTime = timestamppb.New(now)
	}
	for _, l := range old.GetLimits() {
		expired := l.ResetTime != nil && !l.ResetTime.AsTime().After(now)
		if !expired && !slices.ContainsFunc(reported.GetLimits(), func(r *pb.AccountLimit) bool { return r.Name == l.Name }) {
			merged.Limits = append(merged.Limits, l)
		}
	}
	return merged
}

func addUsage(total, turn *pb.Usage) {
	total.InputTokens += turn.GetInputTokens()
	total.OutputTokens += turn.GetOutputTokens()
	total.CostUsd += turn.GetCostUsd()
	total.CostEstimated = total.CostEstimated || turn.GetCostEstimated()
}

// budgetState is what the end of a turn found out about the agent's budget.
type budgetState int

const (
	budgetLeft   budgetState = iota
	budgetSpent              // The agent has to stop.
	budgetRaised             // The process ended the turn at an earlier, lower limit.
)

// budgetReason is the state reason of agents that were stopped for their budget.
const budgetReason = "budget"

func (d *Daemon) turnEnded(tx *txn, p *process, e harness.TurnEnded) (budgetState, error) {
	delete(d.crashes, p.agentID)
	session, err := tx.Session(tx.ctx, p.sessionID)
	if err != nil {
		return budgetLeft, err
	}
	addUsage(session.Usage, e.Usage)
	session.UpdateTime = timestamppb.Now()
	if err := tx.PutSession(tx.ctx, session); err != nil {
		return budgetLeft, err
	}
	if err := tx.saveUpdate(&pb.SessionUpdate{
		AgentId: p.agentID, SessionId: p.sessionID, TurnId: p.turnID,
		Kind: &pb.SessionUpdate_TurnEnded{TurnEnded: &pb.TurnEnded{StopReason: e.Reason, Error: e.Error, Usage: e.Usage}},
	}); err != nil {
		return budgetLeft, err
	}
	p.turnID = ""
	p.idleSince = time.Now()

	agent, err := tx.Agent(tx.ctx, p.agentID)
	if err != nil {
		return budgetLeft, err
	}
	addUsage(agent.Usage, e.Usage)
	if agent.Compaction.GetRunning() {
		agent.Compaction = nil // It was cut off with the turn.
		if d.compacts[agent.Id] != nil {
			agent.Compaction = &pb.CompactionStatus{Since: timestamppb.Now()}
		}
	}
	agent.LastActiveTime = timestamppb.Now()
	// Messages the process holds but has not read start the next turn.
	unread, err := tx.MessageIDs(tx.ctx, p.agentID, pb.DeliveryState_DELIVERY_STATE_DELIVERED)
	if err != nil {
		return budgetLeft, err
	}
	if len(unread) == 0 {
		agent.State = pb.AgentState_AGENT_STATE_IDLE
	}
	if err := tx.saveAgent(agent); err != nil {
		return budgetLeft, err
	}
	limit := costLimit(agent)
	raised := e.BudgetSpent && agent.Usage.CostUsd < limit && limit > p.costLimit
	if err := tx.endRuns(p, e, raised); err != nil {
		return budgetLeft, err
	}
	switch {
	case raised:
		return budgetRaised, nil
	case agent.Usage.CostUsd >= limit, e.BudgetSpent: // The latter if only rounding is left.
		return budgetSpent, nil
	}
	if e.Reason == pb.StopReason_STOP_REASON_ERROR {
		return budgetLeft, tx.notifyParent(agent, "had a turn fail: "+e.Error)
	}
	return budgetLeft, nil
}

// crashed handles a process that could not start or died during a turn. It
// tries again until maxCrashes in a row.
func (d *Daemon) crashed(ctx context.Context, agent *pb.Agent, cause error, count int) error {
	slog.Warn("agent process failed", "agent", agent.Name, "error", cause)
	d.crashes[agent.Id] += count
	failed := d.crashes[agent.Id] >= maxCrashes
	err := d.write(ctx, func(tx *txn) error {
		if p := d.live[agent.Id]; p != nil {
			delete(d.live, agent.Id)
			if err := tx.interruptRuns(agent.Id, cause.Error()); err != nil {
				return err
			}
			if p.turnID != "" {
				if err := tx.endTurn(agent, p.turnID, pb.StopReason_STOP_REASON_ERROR, cause.Error()); err != nil {
					return err
				}
			}
		}
		if err := tx.requeue(agent.Id); err != nil {
			return err
		}
		d.dropCompaction(agent, cause)
		agent.State = pb.AgentState_AGENT_STATE_IDLE
		if !failed {
			return tx.saveAgent(agent)
		}
		agent.State, agent.StateReason = pb.AgentState_AGENT_STATE_FAILED, cause.Error()
		if err := tx.moveDeliveries(agent.Id, pb.DeliveryState_DELIVERY_STATE_QUEUED, pb.DeliveryState_DELIVERY_STATE_FAILED, cause.Error()); err != nil {
			return err
		}
		if err := tx.saveAgent(agent); err != nil {
			return err
		}
		return tx.notifyParent(agent, "failed: "+cause.Error())
	})
	if err != nil {
		return err
	}
	if failed {
		delete(d.crashes, agent.Id)
	}
	d.pump()
	return nil
}

// detach lets go of an agent's process, if any, and closes it in the background.
func (d *Daemon) detach(tx *txn, agent *pb.Agent, p *process, state pb.AgentState, stateReason string, stopReason pb.StopReason, message string) error {
	if p != nil {
		delete(d.live, agent.Id)
		if err := tx.interruptRuns(agent.Id, cmp.Or(message, "the turn was cancelled")); err != nil {
			return err
		}
		if p.turnID != "" {
			if err := tx.endTurn(agent, p.turnID, stopReason, message); err != nil {
				return err
			}
			p.Interrupt()
		}
		d.unload(p)
	}
	if d.live[agent.Id] == nil {
		d.dropCompaction(agent, fmt.Errorf("the agent's process was closed: %s", cmp.Or(message, "its session or settings changed")))
	}
	agent.State, agent.StateReason = state, stateReason
	if err := tx.requeue(agent.Id); err != nil {
		return err
	}
	if state == pb.AgentState_AGENT_STATE_STOPPED {
		if err := tx.dropRuns(agent.Id, stateReason); err != nil {
			return err
		}
	}
	return tx.saveAgent(agent)
}

func (d *Daemon) unload(p *process) {
	d.tasks.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		p.Session.Close(ctx)
	})
}

// halt stops one agent.
func (d *Daemon) halt(tx *txn, agent *pb.Agent, reason string) error {
	return d.detach(tx, agent, d.live[agent.Id], pb.AgentState_AGENT_STATE_STOPPED, reason, pb.StopReason_STOP_REASON_CANCELLED, reason)
}

// unloadIdle closes processes that have had nothing to do for a while.
func (d *Daemon) unloadIdle() {
	timeout := time.Duration(d.cfg.IdleTimeout)
	ticker := time.NewTicker(max(timeout/4, 10*time.Millisecond))
	defer ticker.Stop()
	for {
		select {
		case <-d.stop:
			return
		case <-ticker.C:
		}
		d.mu.Lock()
		for id, p := range d.live {
			agent, err := d.store.Agent(context.Background(), id)
			if err == nil && agent.State == pb.AgentState_AGENT_STATE_IDLE && agent.Compaction == nil && time.Since(p.idleSince) > timeout {
				delete(d.live, id)
				d.unload(p)
			}
		}
		d.mu.Unlock()
	}
}
