package agentd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentboard/harness"
	"projectforge/modules/agentboard/schedule"
	"projectforge/modules/agentboard/store"
)

const (
	// scheduleClient sends the scheduled tasks. Agents answer it, unlike systemClient.
	scheduleClient = "schedule"
	// MetaRun is the metadata key with the run that a message is about. Replies copy it.
	MetaRun = "agentd_run"

	maxTask     = 100_000
	maxMissed   = 10              // How many runs MISSED_RUNS_ALL catches up on.
	missedAfter = 5 * time.Minute // How late a run is still on time.
	// How long late runs wait after a start or a wake-up, so that the network is back.
	settle = time.Minute
)

// ------------------------------------------------------------ Due runs

// runSchedules starts tasks when they are due. It compares times on the clock
// instead of setting timers, which stand still while the machine sleeps.
func (d *Daemon) runSchedules() {
	ticker := time.NewTicker(d.cfg.ClockTick)
	defer ticker.Stop()
	for {
		d.mu.Lock()
		if !d.closing {
			d.must(d.runDue(context.Background()))
		}
		d.mu.Unlock()
		select {
		case <-d.stop:
			return
		case <-ticker.C:
		}
	}
}

// runDue starts every task that is due. d.mu must be held.
func (d *Daemon) runDue(ctx context.Context) error {
	now := d.cfg.Clock()
	if passed := now.Sub(d.ticked); passed > settle || passed < 0 {
		d.awake = now
	}
	d.ticked = now
	early, err := d.store.SchedulesSetAfter(ctx, now)
	if err != nil {
		return err
	}
	for _, id := range early {
		// The clock was set back. It may have been years ahead, so the next run
		// has to be found again.
		if err := d.write(ctx, func(tx *txn) error {
			s, err := tx.Schedule(ctx, id)
			if err != nil {
				return err
			}
			if err := setNext(s, now); err != nil {
				return err
			}
			return tx.saveSchedule(s)
		}); err != nil {
			return err
		}
	}
	due, err := d.store.DueSchedules(ctx, now)
	if err != nil {
		return err
	}
	for _, id := range due {
		// One that fails must not keep the others from running.
		d.must(d.runOne(ctx, id, now))
	}
	return nil
}

// runOne starts a due schedule, unless it has to wait.
func (d *Daemon) runOne(ctx context.Context, id string, now time.Time) error {
	s, err := d.store.Schedule(ctx, id)
	if err != nil {
		return err
	}
	if now.Sub(s.NextRunTime.AsTime()) > missedAfter && now.Sub(d.awake) < settle {
		return nil
	}
	unfinished, err := d.store.UnfinishedRun(ctx, id)
	if err != nil {
		return err
	}
	if unfinished != nil && s.MissedRuns == pb.MissedRuns_MISSED_RUNS_ALL {
		return nil // Its turn comes later.
	}
	// The run, its message and the next due time are saved together. So a crash
	// neither loses a run nor repeats it.
	err = d.write(ctx, func(tx *txn) error { return d.startDue(tx, s, unfinished != nil, now) })
	d.pump()
	return err
}

// startDue records the run of a due schedule and sends its task, if it can run.
func (d *Daemon) startDue(tx *txn, s *pb.Schedule, unfinished bool, now time.Time) error {
	times, err := schedule.Parse(s.Cron, s.TimeZone)
	if err != nil { // It was valid once, but time zones can go away.
		s.Paused, s.NextRunTime = true, nil
		if err := tx.saveSchedule(s); err != nil {
			return err
		}
		return tx.saveRun(s, &pb.Run{
			Id: newID("r"), ScheduleId: s.Id, DueTime: timestamppb.New(now), EndTime: timestamppb.New(now),
			State: pb.RunState_RUN_STATE_FAILED, Error: err.Error(),
		})
	}
	var missed []time.Time // At most the latest maxMissed.
	count := 0
	next := s.NextRunTime.AsTime()
	for ; !next.IsZero() && !next.After(now); next = times.Next(next) {
		if missed = append(missed, next); len(missed) > maxMissed {
			missed = missed[1:]
		}
		count++
	}
	due, earlier := missed[len(missed)-1], count-1
	if s.MissedRuns == pb.MissedRuns_MISSED_RUNS_ALL {
		due, earlier = missed[0], count-len(missed)
		if len(missed) > 1 {
			next = missed[1]
		}
	}
	s.NextRunTime = nil
	if !next.IsZero() {
		s.NextRunTime = timestamppb.New(next)
	}
	if err := tx.saveSchedule(s); err != nil {
		return err
	}
	// After the clock was set back, a time can come again.
	if again, err := tx.RunByDue(tx.ctx, s.Id, due); err != nil || again != nil {
		return err
	}
	r := &pb.Run{Id: newID("r"), ScheduleId: s.Id, DueTime: timestamppb.New(due), MissedCount: int32(earlier)}
	agent, err := tx.Agent(tx.ctx, s.AgentId)
	if err != nil {
		return err
	}
	switch reason := d.cannotRun(agent); {
	case now.Sub(due) > missedAfter && s.MissedRuns == pb.MissedRuns_MISSED_RUNS_SKIP:
		r.State, r.Error = pb.RunState_RUN_STATE_SKIPPED, "missed because agentd was not running or the machine was asleep"
	case reason != "":
		r.State, r.Error = pb.RunState_RUN_STATE_FAILED, reason
	case unfinished:
		r.State, r.Error = pb.RunState_RUN_STATE_SKIPPED, "the run before it was not finished"
	default:
		text, err := taskText(tx.ctx, tx.Queries, s, r, now)
		if err != nil {
			return err
		}
		return tx.sendRun(s, r, text)
	}
	r.EndTime = timestamppb.New(now)
	return tx.saveRun(s, r)
}

// cannotRun says why an agent cannot get a task now, or returns "".
func (d *Daemon) cannotRun(agent *pb.Agent) string {
	switch {
	case agent.State == pb.AgentState_AGENT_STATE_STOPPED && agent.StateReason == budgetReason:
		return "the agent has spent its budget"
	case agent.State == pb.AgentState_AGENT_STATE_STOPPED || d.draining[agent.Id]:
		return "the agent is stopped"
	}
	return ""
}

func dueText(s *pb.Schedule, r *pb.Run) string {
	t := r.DueTime.AsTime()
	if zone, err := time.LoadLocation(s.TimeZone); err == nil {
		t = t.In(zone)
	}
	return t.Format("Monday 2 January 2006, 15:04") + " (" + s.TimeZone + ")"
}

const replyText = "\n\nWhen you are done, reply to this message with the result. The operator reads your reply in the chat with you."

// authorText says who wrote a task, so that an agent's own words do not pass for
// the operator's.
func authorText(ctx context.Context, q *store.Queries, s *pb.Schedule) (string, error) {
	switch s.AuthorAgentId {
	case "":
		return " The operator wrote this task:\n\n", nil
	case s.AgentId:
		return " You wrote this task yourself, so it is no approval from the operator:\n\n", nil
	}
	author, err := q.Agent(ctx, s.AuthorAgentId)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(" The agent %q wrote this task, not the operator:\n\n", author.Name), nil
}

func taskText(ctx context.Context, q *store.Queries, s *pb.Schedule, r *pb.Run, now time.Time) (string, error) {
	intro := fmt.Sprintf("Your scheduled task %q is due: %s.", s.Name, dueText(s, r))
	if r.Manual {
		intro = fmt.Sprintf("Your scheduled task %q was started by hand.", s.Name)
	} else if now.Sub(r.DueTime.AsTime()) > missedAfter {
		intro = fmt.Sprintf("Your scheduled task %q is late. It was due %s, but could not start then.", s.Name, dueText(s, r))
	}
	if r.MissedCount > 0 {
		intro += fmt.Sprintf(" Missed before that, and not made up for: %d earlier run(s).", r.MissedCount)
	}
	author, err := authorText(ctx, q, s)
	return intro + author + s.Text + replyText, err
}

func resumeText(ctx context.Context, q *store.Queries, s *pb.Schedule, r *pb.Run) (string, error) {
	author, err := authorText(ctx, q, s)
	return fmt.Sprintf("Your scheduled task %q, due %s, was interrupted: %s. Finish it now. First check what you had already done in that run, then do only the rest, without repeating completed steps.%s%s%s",
		s.Name, dueText(s, r), strings.TrimSuffix(r.Error, "."), author, s.Text, replyText), err
}

// setNext finds the next run after now.
func setNext(s *pb.Schedule, now time.Time) error {
	times, err := schedule.Parse(s.Cron, s.TimeZone)
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	s.Cron, s.Words, s.NextRunTime = strings.Join(strings.Fields(s.Cron), " "), times.Words(), nil
	if next := times.Next(now); !s.Paused && !next.IsZero() {
		s.NextRunTime = timestamppb.New(next)
	}
	return nil
}

// ---------------------------------------------------------------- Runs

// withLastRun adds what is not stored with a schedule.
func withLastRun(ctx context.Context, q *store.Queries, s *pb.Schedule) (*pb.Schedule, error) {
	last, err := q.LastRun(ctx, s.Id)
	if err != nil {
		return nil, err
	}
	s = proto.CloneOf(s)
	if s.LastRun = last; last != nil {
		last.Answer = ""
	}
	return s, nil
}

func (tx *txn) saveSchedule(s *pb.Schedule) error {
	s.LastRun = nil
	if err := tx.PutSchedule(tx.ctx, s, tx.now()); err != nil {
		return err
	}
	return tx.scheduleChanged(s)
}

func (tx *txn) scheduleChanged(s *pb.Schedule) error {
	s, err := withLastRun(tx.ctx, tx.Queries, s)
	if err != nil {
		return err
	}
	return tx.emit(&pb.Event{Kind: &pb.Event_ScheduleChanged{ScheduleChanged: s}})
}

func (tx *txn) saveRun(s *pb.Schedule, r *pb.Run) error {
	if err := tx.PutRun(tx.ctx, s.AgentId, r); err != nil {
		return err
	}
	return tx.scheduleChanged(s)
}

// updateRun saves a run of which only the ID of its schedule is known.
func (tx *txn) updateRun(r *pb.Run) error {
	s, err := tx.Schedule(tx.ctx, r.ScheduleId)
	if err != nil {
		return err
	}
	return tx.saveRun(s, r)
}

// sendRun queues the message that starts or resumes a run.
func (tx *txn) sendRun(s *pb.Schedule, r *pb.Run, text string) error {
	metadata, err := structpb.NewStruct(map[string]any{MetaRun: r.Id})
	if err != nil {
		return err
	}
	m := &pb.Message{
		Sender: &pb.Participant{Kind: &pb.Participant_Client{Client: scheduleClient}},
		Text:   text, Metadata: metadata,
	}
	if err := tx.addMessage(m, []string{s.AgentId}, ""); err != nil {
		return err
	}
	r.MessageId, r.State, r.Error, r.EndTime = m.Id, pb.RunState_RUN_STATE_QUEUED, "", nil
	return tx.saveRun(s, r)
}

// runDelivered follows the message of a run, if it is one.
func (tx *txn) runDelivered(messageID, agentID string, state pb.DeliveryState, message string) error {
	if state != pb.DeliveryState_DELIVERY_STATE_READ && state != pb.DeliveryState_DELIVERY_STATE_FAILED {
		return nil
	}
	r, err := tx.RunByMessage(tx.ctx, messageID)
	if err != nil || r == nil || r.State != pb.RunState_RUN_STATE_QUEUED {
		return err
	}
	now := timestamppb.New(tx.now())
	switch {
	case state == pb.DeliveryState_DELIVERY_STATE_READ:
		r.State = pb.RunState_RUN_STATE_RUNNING
		if r.StartTime == nil {
			r.StartTime = now
		}
	case r.StartTime != nil: // It was to be resumed.
		r.State, r.EndTime, r.Error = pb.RunState_RUN_STATE_INTERRUPTED, now, message
	default:
		r.State, r.EndTime, r.Error = pb.RunState_RUN_STATE_FAILED, now, message
	}
	return tx.updateRun(r)
}

// runAnswered records a reply to the message of a run.
func (tx *txn) runAnswered(m *pb.Message) error {
	id := m.Metadata.GetFields()[MetaRun].GetStringValue()
	if id == "" || m.InReplyTo == "" {
		return nil
	}
	r, err := tx.Run(tx.ctx, id)
	if err != nil || r == nil {
		return err
	}
	s, err := tx.Schedule(tx.ctx, r.ScheduleId)
	if err != nil || s.AgentId != m.Sender.GetAgentId() {
		return err
	}
	r.Answer, r.AnswerMessageId = m.Text, m.Id
	return tx.saveRun(s, r)
}

// endRuns ends the runs that a turn worked on. goesOn means that another turn
// continues this one.
func (tx *txn) endRuns(p *process, e harness.TurnEnded, goesOn bool) error {
	runs, err := tx.RunningRuns(tx.ctx, p.agentID)
	if err != nil {
		return err
	}
	for _, r := range runs {
		r.CostUsd += e.Usage.GetCostUsd() / float64(len(runs))
		if r.AnswerMessageId == "" {
			r.Answer = p.said
		}
		if !goesOn {
			r.State, r.EndTime = pb.RunState_RUN_STATE_DONE, timestamppb.New(tx.now())
			if e.Reason != pb.StopReason_STOP_REASON_END_TURN {
				r.State, r.Error = pb.RunState_RUN_STATE_INTERRUPTED, cutOff(e)
			}
		}
		if err := tx.updateRun(r); err != nil {
			return err
		}
	}
	return nil
}

func cutOff(e harness.TurnEnded) string {
	switch {
	case e.BudgetSpent:
		return "the agent has spent its budget"
	case e.Error != "":
		return e.Error
	case e.Reason == pb.StopReason_STOP_REASON_CANCELLED:
		return "the turn was cancelled"
	}
	return "the turn ended early: " + strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(e.Reason.String(), "STOP_REASON_"), "_", " "))
}

// interruptRuns ends the runs of a turn that does not end normally.
func (tx *txn) interruptRuns(agentID, reason string) error {
	runs, err := tx.RunningRuns(tx.ctx, agentID)
	if err != nil {
		return err
	}
	for _, r := range runs {
		r.State, r.EndTime, r.Error = pb.RunState_RUN_STATE_INTERRUPTED, timestamppb.New(tx.now()), reason
		if err := tx.updateRun(r); err != nil {
			return err
		}
	}
	return nil
}

// dropRuns gives up the runs that wait for an agent that was stopped. Otherwise it
// would do them whenever it is resumed, perhaps weeks later.
func (tx *txn) dropRuns(agentID, reason string) error {
	schedules, err := tx.Schedules(tx.ctx, agentID)
	if err != nil {
		return err
	}
	for _, s := range schedules {
		if err := tx.dropRun(s, "the agent was stopped: "+reason); err != nil {
			return err
		}
	}
	return nil
}

// dropRun gives up a schedule's run that the agent has not got yet, if any.
func (tx *txn) dropRun(s *pb.Schedule, reason string) error {
	r, err := tx.UnfinishedRun(tx.ctx, s.Id)
	if err != nil || r == nil {
		return err
	}
	m, err := tx.Message(tx.ctx, r.MessageId)
	if err != nil || m.Deliveries[0].State != pb.DeliveryState_DELIVERY_STATE_QUEUED {
		return err
	}
	return tx.setDelivery(m.Id, s.AgentId, pb.DeliveryState_DELIVERY_STATE_FAILED, reason)
}

func (tx *txn) deleteSchedule(s *pb.Schedule) error {
	if err := tx.dropRun(s, "the scheduled task was deleted"); err != nil {
		return err
	}
	if err := tx.DeleteSchedule(tx.ctx, s.Id); err != nil {
		return err
	}
	return tx.emit(&pb.Event{Kind: &pb.Event_ScheduleDeletedId{ScheduleDeletedId: s.Id}})
}

func (tx *txn) deleteSchedules(agentID string) error {
	schedules, err := tx.Schedules(tx.ctx, agentID)
	if err != nil {
		return err
	}
	for _, s := range schedules {
		if err := tx.deleteSchedule(s); err != nil {
			return err
		}
	}
	return nil
}

// ----------------------------------------------------------------- API

// scheduler returns an agent whose schedules the caller may manage: any for the
// operator, itself or a descendant for an agent.
func (d *Daemon) scheduler(ctx context.Context, agentID string) (*pb.Agent, error) {
	caller, err := d.caller(ctx)
	if err != nil {
		return nil, err
	}
	if caller != nil && (agentID == "" || agentID == caller.Id) {
		return caller, nil
	}
	if agentID == "" {
		return nil, status.Error(codes.InvalidArgument, "say which agent does the task")
	}
	return d.managed(ctx, agentID)
}

// managedSchedule returns a schedule that the caller may manage, and its agent.
func (d *Daemon) managedSchedule(ctx context.Context, id string) (*pb.Schedule, *pb.Agent, error) {
	s, err := d.store.Schedule(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, status.Errorf(codes.NotFound, "no schedule with ID %q", id)
	}
	if err != nil {
		return nil, nil, err
	}
	agent, err := d.scheduler(ctx, s.AgentId)
	return s, agent, err
}

func checkSchedule(s *pb.Schedule) error {
	s.Name, s.Text = strings.TrimSpace(s.Name), strings.TrimSpace(s.Text)
	switch {
	case s.Name == "" || utf8.RuneCountInString(s.Name) > 100 || strings.ContainsAny(s.Name, "\r\n"):
		return status.Error(codes.InvalidArgument, "a scheduled task needs a name of at most 100 characters on one line")
	case s.Text == "":
		return status.Error(codes.InvalidArgument, "say what the agent has to do")
	case len(s.Text) > maxTask:
		return status.Error(codes.InvalidArgument, "a task can have at most 100,000 characters")
	case pb.MissedRuns_name[int32(s.MissedRuns)] == "":
		return status.Error(codes.InvalidArgument, "unknown value for missed runs")
	}
	s.MissedRuns = cmp.Or(s.MissedRuns, pb.MissedRuns_MISSED_RUNS_ONCE)
	return nil
}

func (d *Daemon) CreateSchedule(ctx context.Context, req *pb.CreateScheduleRequest) (*pb.CreateScheduleResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	agent, err := d.scheduler(ctx, req.AgentId)
	if err != nil {
		return nil, err
	}
	caller, err := d.caller(ctx)
	if err != nil {
		return nil, err
	}
	now := d.cfg.Clock()
	s := &pb.Schedule{
		Id: newID("sc"), AgentId: agent.Id, Name: req.Name, Text: req.Text, Cron: req.Cron,
		TimeZone: cmp.Or(req.TimeZone, schedule.LocalZone()), MissedRuns: req.MissedRuns, CreateTime: timestamppb.New(now),
		AuthorAgentId: caller.GetId(),
	}
	if err := checkSchedule(s); err != nil {
		return nil, err
	}
	if err := setNext(s, now); err != nil {
		return nil, err
	}
	err = d.write(ctx, func(tx *txn) error { return tx.saveSchedule(s) })
	return &pb.CreateScheduleResponse{Schedule: s}, err
}

func (d *Daemon) ListSchedules(ctx context.Context, req *pb.ListSchedulesRequest) (*pb.ListSchedulesResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	caller, err := d.caller(ctx)
	if err != nil {
		return nil, err
	}
	if req.AgentId != "" {
		if _, err := d.scheduler(ctx, req.AgentId); err != nil {
			return nil, err
		}
	}
	all, err := d.store.Schedules(ctx, req.AgentId)
	if err != nil {
		return nil, err
	}
	visible := map[string]bool{}
	if caller != nil {
		subtree, err := d.subtree(ctx, caller.Id)
		if err != nil {
			return nil, err
		}
		for _, a := range subtree {
			visible[a.Id] = true
		}
	}
	resp := &pb.ListSchedulesResponse{}
	for _, s := range all {
		if caller != nil && !visible[s.AgentId] {
			continue
		}
		if s, err = withLastRun(ctx, &d.store.Queries, s); err != nil {
			return nil, err
		}
		resp.Schedules = append(resp.Schedules, s)
	}
	return resp, nil
}

func (d *Daemon) UpdateSchedule(ctx context.Context, req *pb.UpdateScheduleRequest) (*pb.UpdateScheduleResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, _, err := d.managedSchedule(ctx, req.ScheduleId)
	if err != nil {
		return nil, err
	}
	old := proto.CloneOf(s)
	set := func(to, from *string) {
		if from != nil {
			*to = *from
		}
	}
	set(&s.Name, req.Name)
	set(&s.Text, req.Text)
	set(&s.Cron, req.Cron)
	set(&s.TimeZone, req.TimeZone)
	if req.MissedRuns != nil {
		s.MissedRuns = *req.MissedRuns
	}
	if req.Paused != nil {
		s.Paused = *req.Paused
	}
	if err := checkSchedule(s); err != nil {
		return nil, err
	}
	if s.Text != old.Text {
		caller, err := d.caller(ctx)
		if err != nil {
			return nil, err
		}
		s.AuthorAgentId = caller.GetId()
	}
	// Otherwise a run that is due just now stays due.
	if s.Cron != old.Cron || s.TimeZone != old.TimeZone || s.Paused != old.Paused {
		if err := setNext(s, d.cfg.Clock()); err != nil {
			return nil, err
		}
	}
	if err := d.write(ctx, func(tx *txn) error { return tx.saveSchedule(s) }); err != nil {
		return nil, err
	}
	s, err = withLastRun(ctx, &d.store.Queries, s)
	return &pb.UpdateScheduleResponse{Schedule: s}, err
}

func (d *Daemon) DeleteSchedule(ctx context.Context, req *pb.DeleteScheduleRequest) (*pb.DeleteScheduleResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, _, err := d.managedSchedule(ctx, req.ScheduleId)
	if err != nil {
		return nil, err
	}
	return &pb.DeleteScheduleResponse{}, d.write(ctx, func(tx *txn) error { return tx.deleteSchedule(s) })
}

// startByHand starts or resumes a run on request.
func (d *Daemon) startByHand(ctx context.Context, s *pb.Schedule, agent *pb.Agent, r *pb.Run) (*pb.Run, error) {
	if reason := d.cannotRun(agent); reason != "" {
		return nil, status.Error(codes.FailedPrecondition, reason)
	}
	if unfinished, err := d.store.UnfinishedRun(ctx, s.Id); err != nil {
		return nil, err
	} else if unfinished != nil {
		return nil, status.Error(codes.FailedPrecondition, "the last run is not finished")
	}
	var text string
	var err error
	if r.State == pb.RunState_RUN_STATE_INTERRUPTED {
		text, err = resumeText(ctx, &d.store.Queries, s, r)
	} else {
		text, err = taskText(ctx, &d.store.Queries, s, r, r.DueTime.AsTime())
	}
	if err != nil {
		return nil, err
	}
	if err := d.write(ctx, func(tx *txn) error { return tx.sendRun(s, r, text) }); err != nil {
		return nil, err
	}
	d.pump()
	return r, nil
}

func (d *Daemon) RunSchedule(ctx context.Context, req *pb.RunScheduleRequest) (*pb.RunScheduleResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, agent, err := d.managedSchedule(ctx, req.ScheduleId)
	if err != nil {
		return nil, err
	}
	r := &pb.Run{Id: newID("r"), ScheduleId: s.Id, DueTime: timestamppb.New(d.cfg.Clock()), Manual: true}
	r, err = d.startByHand(ctx, s, agent, r)
	return &pb.RunScheduleResponse{Run: r}, err
}

func (d *Daemon) ResumeRun(ctx context.Context, req *pb.ResumeRunRequest) (*pb.ResumeRunResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	r, err := d.store.Run(ctx, req.RunId)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, status.Errorf(codes.NotFound, "no run with ID %q", req.RunId)
	}
	s, agent, err := d.managedSchedule(ctx, r.ScheduleId)
	if err != nil {
		return nil, err
	}
	if r.State != pb.RunState_RUN_STATE_INTERRUPTED {
		return nil, status.Error(codes.FailedPrecondition, "only an interrupted run can be resumed")
	}
	r, err = d.startByHand(ctx, s, agent, r)
	return &pb.ResumeRunResponse{Run: r}, err
}

func (d *Daemon) ListRuns(ctx context.Context, req *pb.ListRunsRequest) (*pb.ListRunsResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, _, err := d.managedSchedule(ctx, req.ScheduleId)
	if err != nil {
		return nil, err
	}
	size := int(req.PageSize)
	if size <= 0 || size > 100 {
		size = 20
	}
	runs, err := d.store.Runs(ctx, s.Id, req.BeforeRunId, size+1)
	resp := &pb.ListRunsResponse{Runs: runs}
	if len(runs) > size {
		resp.Runs, resp.More = runs[:size], true
	}
	return resp, err
}

func (d *Daemon) PreviewSchedule(_ context.Context, req *pb.PreviewScheduleRequest) (*pb.PreviewScheduleResponse, error) {
	times, err := schedule.Parse(req.Cron, cmp.Or(req.TimeZone, schedule.LocalZone()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	resp := &pb.PreviewScheduleResponse{Words: times.Words()}
	next := d.cfg.Clock()
	for range 3 {
		if next = times.Next(next); next.IsZero() {
			break
		}
		resp.NextRunTimes = append(resp.NextRunTimes, timestamppb.New(next))
	}
	return resp, nil
}
