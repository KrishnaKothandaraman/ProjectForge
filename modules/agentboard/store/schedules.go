package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
)

// PutSchedule inserts or updates a schedule. now is when its next run was
// computed, which shows later whether the clock was set back.
func (q *Queries) PutSchedule(ctx context.Context, s *pb.Schedule, now time.Time) error {
	data, err := encode(s)
	if err != nil {
		return err
	}
	var next sql.NullInt64
	if s.NextRunTime != nil {
		next = sql.NullInt64{Int64: s.NextRunTime.AsTime().UnixMicro(), Valid: true}
	}
	_, err = q.q.ExecContext(ctx, `
		INSERT INTO schedules (id, agent_id, next, next_set, data) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET next = excluded.next, next_set = excluded.next_set, data = excluded.data`,
		s.Id, s.AgentId, next, now.UnixMicro(), data)
	return translate(err)
}

func (q *Queries) Schedule(ctx context.Context, id string) (*pb.Schedule, error) {
	var data string
	if err := q.q.QueryRowContext(ctx, `SELECT data FROM schedules WHERE id = ?`, id).Scan(&data); err != nil {
		return nil, translate(err)
	}
	return decode(data, &pb.Schedule{})
}

// Schedules returns the schedules of one agent, or of all when agentID is empty,
// oldest first.
func (q *Queries) Schedules(ctx context.Context, agentID string) ([]*pb.Schedule, error) {
	data, err := column[string](ctx, q.q, `SELECT data FROM schedules WHERE ? = '' OR agent_id = ? ORDER BY number`, agentID, agentID)
	return decodeAll(data, err, func() *pb.Schedule { return &pb.Schedule{} })
}

// DueSchedules returns the schedules that have to run, longest wait first.
func (q *Queries) DueSchedules(ctx context.Context, now time.Time) ([]string, error) {
	return column[string](ctx, q.q, `SELECT id FROM schedules WHERE next <= ? ORDER BY next, number`, now.UnixMicro())
}

// SchedulesSetAfter returns the waiting schedules whose next run was computed at a
// later time than now, so the clock was set back since.
func (q *Queries) SchedulesSetAfter(ctx context.Context, now time.Time) ([]string, error) {
	return column[string](ctx, q.q, `SELECT id FROM schedules WHERE next > ? AND next_set > ? ORDER BY number`, now.UnixMicro(), now.UnixMicro())
}

// DeleteSchedule deletes a schedule and its runs.
func (q *Queries) DeleteSchedule(ctx context.Context, id string) error {
	_, err := q.q.ExecContext(ctx, `DELETE FROM schedules WHERE id = ?`, id)
	return err
}

// keptRuns is how many runs are kept of each schedule.
const keptRuns = 100

// PutRun inserts or updates a run, and drops old ones. A second one for the same
// due time, other than a manual one, gives ErrConflict.
func (q *Queries) PutRun(ctx context.Context, agentID string, r *pb.Run) error {
	data, err := encode(r)
	if err != nil {
		return err
	}
	message := sql.NullString{String: r.MessageId, Valid: r.MessageId != ""}
	due := sql.NullInt64{Int64: r.DueTime.AsTime().UnixMicro(), Valid: !r.Manual}
	_, err = q.q.ExecContext(ctx, `
		INSERT INTO runs (id, schedule_id, agent_id, message_id, due, state, data) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET message_id = excluded.message_id, state = excluded.state, data = excluded.data`,
		r.Id, r.ScheduleId, agentID, message, due, r.State, data)
	if err != nil {
		return translate(err)
	}
	_, err = q.q.ExecContext(ctx, `
		DELETE FROM runs WHERE schedule_id = ? AND state NOT IN (?, ?)
		AND number <= (SELECT number FROM runs WHERE schedule_id = ? ORDER BY number DESC LIMIT 1 OFFSET ?)`,
		r.ScheduleId, pb.RunState_RUN_STATE_QUEUED, pb.RunState_RUN_STATE_RUNNING, r.ScheduleId, keptRuns)
	return err
}

func (q *Queries) run(ctx context.Context, query string, args ...any) (*pb.Run, error) {
	var data string
	err := q.q.QueryRowContext(ctx, query, args...).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decode(data, &pb.Run{})
}

// Run returns a run, or nil.
func (q *Queries) Run(ctx context.Context, id string) (*pb.Run, error) {
	return q.run(ctx, `SELECT data FROM runs WHERE id = ?`, id)
}

// RunByMessage returns the run that a message is about, or nil.
func (q *Queries) RunByMessage(ctx context.Context, messageID string) (*pb.Run, error) {
	return q.run(ctx, `SELECT data FROM runs WHERE message_id = ?`, messageID)
}

// RunByDue returns the run for a due time, or nil.
func (q *Queries) RunByDue(ctx context.Context, scheduleID string, due time.Time) (*pb.Run, error) {
	return q.run(ctx, `SELECT data FROM runs WHERE schedule_id = ? AND due = ?`, scheduleID, due.UnixMicro())
}

// LastRun returns the newest run of a schedule, or nil.
func (q *Queries) LastRun(ctx context.Context, scheduleID string) (*pb.Run, error) {
	return q.run(ctx, `SELECT data FROM runs WHERE schedule_id = ? ORDER BY number DESC LIMIT 1`, scheduleID)
}

// UnfinishedRun returns the queued or running run of a schedule, or nil.
func (q *Queries) UnfinishedRun(ctx context.Context, scheduleID string) (*pb.Run, error) {
	return q.run(ctx, `SELECT data FROM runs WHERE schedule_id = ? AND state IN (?, ?)`,
		scheduleID, pb.RunState_RUN_STATE_QUEUED, pb.RunState_RUN_STATE_RUNNING)
}

// RunningRuns returns the runs whose message an agent has read in this turn.
func (q *Queries) RunningRuns(ctx context.Context, agentID string) ([]*pb.Run, error) {
	data, err := column[string](ctx, q.q, `SELECT data FROM runs WHERE agent_id = ? AND state = ? ORDER BY number`, agentID, pb.RunState_RUN_STATE_RUNNING)
	return decodeAll(data, err, func() *pb.Run { return &pb.Run{} })
}

// Runs returns up to limit runs of a schedule, newest first, that are older than
// the run called before, if any.
func (q *Queries) Runs(ctx context.Context, scheduleID, before string, limit int) ([]*pb.Run, error) {
	data, err := column[string](ctx, q.q, `
		SELECT data FROM runs WHERE schedule_id = ? AND (? = '' OR number < (SELECT number FROM runs WHERE id = ?))
		ORDER BY number DESC LIMIT ?`, scheduleID, before, before, limit)
	return decodeAll(data, err, func() *pb.Run { return &pb.Run{} })
}
