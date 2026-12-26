package agentboard_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	"projectforge/modules/agentboard/agentd"
	pb "projectforge/modules/agentboard/gen/agentboard/v1"
)

// fakeClock is what agentd takes for the time.
type fakeClock struct {
	mu    sync.Mutex
	now   time.Time
	looks int
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.looks++
	return c.now
}

type scheduleEnv struct {
	*env
	clock *fakeClock
}

func startSchedules(t *testing.T, now string, configure ...func(*agentd.Config)) *scheduleEnv {
	t.Helper()
	t.Parallel()
	clock := &fakeClock{now: at(now)}
	configure = append(configure, func(c *agentd.Config) { c.Clock, c.ClockTick = clock.Now, 2*time.Millisecond })
	return &scheduleEnv{start(t, configure...), clock}
}

// at reads a time in UTC.
func at(s string) time.Time {
	t, err := time.Parse("2006-01-02 15:04", s)
	if err != nil {
		panic(err)
	}
	return t
}

// set changes the clock and waits until agentd has seen it.
func (e *scheduleEnv) set(now time.Time) {
	e.t.Helper()
	e.clock.mu.Lock()
	e.clock.now = now
	looks := e.clock.looks
	e.clock.mu.Unlock()
	e.until("agentd to look at the clock", func() bool {
		e.clock.mu.Lock()
		defer e.clock.mu.Unlock()
		return e.clock.looks > looks+5
	})
}

// wake sets the clock as if the machine had slept, and waits for late runs.
func (e *scheduleEnv) wake(now string) {
	e.t.Helper()
	e.set(at(now))
	e.set(at(now).Add(time.Minute))
}

func (e *scheduleEnv) create(req *pb.CreateScheduleRequest) *pb.Schedule {
	e.t.Helper()
	if req.AgentId == "" {
		req.AgentId = e.chief.Id
	}
	if req.Name == "" {
		req.Name = "Report"
	}
	if req.TimeZone == "" {
		req.TimeZone = "UTC"
	}
	resp, err := e.schedules.CreateSchedule(e.ctx, req)
	e.check(err)
	return resp.Schedule
}

func (e *scheduleEnv) runs(s *pb.Schedule) []*pb.Run {
	e.t.Helper()
	resp, err := e.schedules.ListRuns(e.ctx, &pb.ListRunsRequest{ScheduleId: s.Id, PageSize: 100})
	e.check(err)
	return resp.Runs
}

// expect waits until the runs, oldest first, are these: "due state".
func (e *scheduleEnv) expect(s *pb.Schedule, want ...string) []*pb.Run {
	e.t.Helper()
	var got []string
	var runs []*pb.Run
	for deadline := time.Now().Add(wait); ; time.Sleep(5 * time.Millisecond) {
		runs, got = e.runs(s), nil
		slices.Reverse(runs)
		for _, r := range runs {
			got = append(got, r.DueTime.AsTime().Format("2006-01-02 15:04 ")+strings.ToLower(strings.TrimPrefix(r.State.String(), "RUN_STATE_")))
		}
		if slices.Equal(got, want) {
			return runs
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("runs:\n%s\nwant:\n%s\n%v", strings.Join(got, "\n"), strings.Join(want, "\n"), runs)
		}
	}
}

func (e *scheduleEnv) next(s *pb.Schedule, want string) {
	e.t.Helper()
	resp, err := e.schedules.ListSchedules(e.ctx, &pb.ListSchedulesRequest{AgentId: s.AgentId})
	e.check(err)
	for _, got := range resp.Schedules {
		if got.Id == s.Id && got.NextRunTime.AsTime().Equal(at(want)) {
			return
		}
	}
	e.t.Errorf("schedules = %v, want the next run at %s", resp.Schedules, want)
}

func (e *scheduleEnv) text(r *pb.Run) string {
	e.t.Helper()
	resp, err := e.agents.GetMessage(e.ctx, &pb.GetMessageRequest{MessageId: r.MessageId})
	e.check(err)
	return resp.Message.Text
}

// messages counts all messages that scheduled runs sent.
func (e *scheduleEnv) messages() (n int) {
	e.t.Helper()
	marker := e.send("!say marker", e.spawn(e.ctx, "Marker "+time.Now().String(), nil))
	e.watch(&pb.WatchEventsRequest{}, func(ev *pb.Event) bool {
		if ev.GetMessageCreated().GetSender().GetClient() == "schedule" {
			n++
		}
		return ev.GetMessageCreated().GetId() == marker.Id
	})
	return n
}

func TestScheduledRun(t *testing.T) {
	e := startSchedules(t, "2026-01-30 08:00")
	s := e.create(&pb.CreateScheduleRequest{Cron: "0  9 31 * *", Text: "!sh agentctl reply $MSG_ID 'all good'\n!say done"})
	if s.Cron != "0 9 31 * *" || s.Words == "" || s.MissedRuns != pb.MissedRuns_MISSED_RUNS_ONCE {
		t.Errorf("schedule = %v", s)
	}
	e.set(at("2026-01-31 08:59"))
	e.expect(s)
	e.set(at("2026-01-31 09:00"))
	r := e.expect(s, "2026-01-31 09:00 done")[0]
	if r.Answer != "all good" || r.AnswerMessageId == "" || r.CostUsd <= 0 || r.StartTime == nil || r.EndTime == nil || r.Error != "" {
		t.Errorf("run = %v", r)
	}
	if text := e.text(r); !strings.Contains(text, `"Report" is due: Saturday 31 January 2026, 09:00 (UTC). The operator wrote this task:`) {
		t.Errorf("text = %s", text)
	}
	e.next(s, "2026-03-31 09:00") // There is no 31 February.

	// A later answer replaces it.
	e.send("!sh agentctl reply "+r.MessageId+" better", e.chief)
	e.until("the new answer", func() bool { return e.runs(s)[0].Answer == "better" })
	list, err := e.schedules.ListSchedules(e.ctx, &pb.ListSchedulesRequest{})
	e.check(err)
	if last := list.Schedules[0].LastRun; last.GetId() != r.Id || last.Answer != "" {
		t.Errorf("last run = %v", last)
	}
	// Filtered watchers see it too.
	seen := 0
	e.watch(&pb.WatchEventsRequest{AgentIds: []string{e.chief.Id}}, func(ev *pb.Event) bool {
		if ev.GetScheduleChanged() != nil {
			seen++
		}
		return seen == 4 // Created, moved on, queued and running.
	})
}

func TestScheduledRunWithoutReplyKeepsLastText(t *testing.T) {
	e := startSchedules(t, "2026-03-01 08:00")
	s := e.create(&pb.CreateScheduleRequest{Cron: "0 9 * * *", Text: "!say first\n!say last"})
	e.set(at("2026-03-01 09:00"))
	if r := e.expect(s, "2026-03-01 09:00 done")[0]; r.Answer != "last" || r.AnswerMessageId != "" {
		t.Errorf("run = %v", r)
	}
}

func TestMissedRunsAfterSleep(t *testing.T) {
	e := startSchedules(t, "2026-03-01 08:00")
	once := e.create(&pb.CreateScheduleRequest{Cron: "0 9 * * *", Text: "!say x"})
	all := e.create(&pb.CreateScheduleRequest{Cron: "0 9 * * *", Text: "!say x", MissedRuns: pb.MissedRuns_MISSED_RUNS_ALL})
	skip := e.create(&pb.CreateScheduleRequest{Cron: "0 9 * * *", Text: "!say x", MissedRuns: pb.MissedRuns_MISSED_RUNS_SKIP})
	e.set(at("2026-03-04 12:00"))
	for _, s := range []*pb.Schedule{once, all, skip} {
		e.expect(s) // The network may not be back yet.
	}
	e.set(at("2026-03-04 12:01"))
	r := e.expect(once, "2026-03-04 09:00 done")[0]
	if text := e.text(r); r.MissedCount != 3 || !strings.Contains(text, "is late") || !strings.Contains(text, "3 earlier run(s)") {
		t.Errorf("run = %v, text = %s", r, text)
	}
	e.expect(all, "2026-03-01 09:00 done", "2026-03-02 09:00 done", "2026-03-03 09:00 done", "2026-03-04 09:00 done")
	if r := e.expect(skip, "2026-03-04 09:00 skipped")[0]; r.MissedCount != 3 || r.Error == "" {
		t.Errorf("run = %v", r)
	}
	for _, s := range []*pb.Schedule{once, all, skip} {
		e.next(s, "2026-03-05 09:00")
	}
}

func TestMissedRunsAreLimited(t *testing.T) {
	e := startSchedules(t, "2026-03-01 08:30")
	s := e.create(&pb.CreateScheduleRequest{Cron: "0 * * * *", Text: "!say x", MissedRuns: pb.MissedRuns_MISSED_RUNS_ALL})
	e.wake("2026-03-02 08:30") // 24 runs.
	e.until("the runs", func() bool {
		runs := e.runs(s)
		return len(runs) == 10 && runs[0].State == pb.RunState_RUN_STATE_DONE
	})
	runs := e.runs(s)
	if first := runs[9]; first.MissedCount != 14 || !first.DueTime.AsTime().Equal(at("2026-03-01 23:00")) || runs[0].MissedCount != 0 {
		t.Errorf("runs = %v", runs)
	}
}

func TestMissedRunAfterRestart(t *testing.T) {
	e := startSchedules(t, "2026-03-01 08:00")
	s := e.create(&pb.CreateScheduleRequest{Cron: "0 9 * * *", Text: "!say x"})
	e.stop()
	e.clock.now = at("2026-03-02 09:30")
	e.serve()
	e.wake("2026-03-02 09:30")
	e.expect(s, "2026-03-02 09:00 done")
	e.stop()
	e.serve()
	e.wake("2026-03-02 09:32")
	e.expect(s, "2026-03-02 09:00 done")
	if n := e.messages(); n != 1 {
		t.Errorf("%d messages, want 1", n)
	}
}

func TestClockSetBack(t *testing.T) {
	e := startSchedules(t, "2026-03-01 08:00")
	s := e.create(&pb.CreateScheduleRequest{Cron: "0 9 * * *", Text: "!say x"})
	e.set(at("2026-03-01 09:00"))
	e.expect(s, "2026-03-01 09:00 done")
	e.set(at("2026-03-01 08:58")) // An hour that comes twice does not run twice.
	e.next(s, "2026-03-01 09:00")
	e.set(at("2026-03-01 09:00"))
	e.next(s, "2026-03-02 09:00")
	e.expect(s, "2026-03-01 09:00 done")

	e.wake("2036-03-01 08:00") // A wrong clock, corrected later.
	e.until("the late run", func() bool { return len(e.runs(s)) == 2 })
	e.set(at("2026-03-01 10:00"))
	e.next(s, "2026-03-02 09:00")
}

func TestRunWhileTheLastIsUnfinished(t *testing.T) {
	e := startSchedules(t, "2026-03-01 08:30")
	gate := filepath.Join(e.dir, "gate")
	task := "!sh while [ ! -e " + gate + " ]; do sleep 0.01; done"
	once := e.create(&pb.CreateScheduleRequest{Cron: "0 * * * *", Text: task})
	all := e.create(&pb.CreateScheduleRequest{Cron: "0 * * * *", Text: task, MissedRuns: pb.MissedRuns_MISSED_RUNS_ALL})
	e.set(at("2026-03-01 09:00"))
	e.until("the runs to start", func() bool { return len(e.runs(once)) == 1 && len(e.runs(all)) == 1 })
	e.set(at("2026-03-01 10:00"))
	if runs := e.runs(once); len(runs) != 2 || runs[0].State != pb.RunState_RUN_STATE_SKIPPED {
		t.Errorf("runs = %v", runs)
	}
	if runs := e.runs(all); len(runs) != 1 {
		t.Errorf("runs = %v", runs)
	}
	_, err := e.schedules.RunSchedule(e.ctx, &pb.RunScheduleRequest{ScheduleId: once.Id})
	e.code(err, codes.FailedPrecondition)
	e.check(os.WriteFile(gate, nil, 0o600))
	e.expect(once, "2026-03-01 09:00 done", "2026-03-01 10:00 skipped")
	e.set(at("2026-03-01 10:01"))
	e.expect(all, "2026-03-01 09:00 done", "2026-03-01 10:00 done")
}

func TestInterruptedRunsAndResume(t *testing.T) {
	for _, test := range []struct {
		name, why string
		cut       func(*scheduleEnv)
	}{
		{"restart", "shutting down", func(e *scheduleEnv) { e.stop(); e.serve() }},
		{"stop", "stopped", func(e *scheduleEnv) {
			_, err := e.agents.StopAgent(e.ctx, &pb.StopAgentRequest{AgentId: e.chief.Id})
			e.check(err)
		}},
		{"cancel", "", func(e *scheduleEnv) {
			_, err := e.sessions.CancelTurn(e.ctx, &pb.CancelTurnRequest{SessionId: e.get(e.chief).CurrentSessionId})
			e.check(err)
		}},
		{"error", "oops", nil},
		{"crash", "", nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := startSchedules(t, "2026-03-01 08:00")
			first := filepath.Join(e.dir, "first")
			// Blocks or fails the first time only.
			text := "!sh test -e " + first + " || { touch " + first + "; exec sleep 60; }\n!say finished"
			switch test.name {
			case "error":
				text = "!error oops"
			case "crash":
				text = "!exit"
			}
			s := e.create(&pb.CreateScheduleRequest{Cron: "0 9 * * *", Text: text})
			e.set(at("2026-03-01 09:00"))
			if test.cut != nil {
				e.expect(s, "2026-03-01 09:00 running")
				e.until("the command to start", func() bool { _, err := os.Stat(first); return err == nil })
				test.cut(e)
			}
			r := e.expect(s, "2026-03-01 09:00 interrupted")[0]
			if r.Error == "" || !strings.Contains(r.Error, test.why) {
				t.Errorf("run = %v", r)
			}
			e.set(at("2026-03-01 09:01"))
			e.expect(s, "2026-03-01 09:00 interrupted") // Not repeated by itself.

			resume := func() (*pb.Run, error) {
				resp, err := e.schedules.ResumeRun(e.ctx, &pb.ResumeRunRequest{RunId: r.Id})
				return resp.GetRun(), err
			}
			if test.name == "stop" {
				_, err := resume()
				e.code(err, codes.FailedPrecondition)
				_, err = e.sessions.ResumeSession(e.ctx, &pb.ResumeSessionRequest{SessionId: e.get(e.chief).CurrentSessionId})
				e.check(err)
			}
			if test.cut == nil {
				newText := "!say finished"
				_, err := e.schedules.UpdateSchedule(e.ctx, &pb.UpdateScheduleRequest{ScheduleId: s.Id, Text: &newText})
				e.check(err)
			}
			resumed, err := resume()
			e.check(err)
			if resumed.Id != r.Id || !strings.Contains(e.text(resumed), "First check what you had already done") {
				t.Errorf("resumed = %v", resumed)
			}
			done := e.expect(s, "2026-03-01 09:00 done")[0]
			if done.Id != r.Id || done.Answer != "finished" || done.Error != "" || !proto.Equal(done.StartTime, r.StartTime) || done.CostUsd < r.CostUsd {
				t.Errorf("before = %v, after = %v", r, done)
			}
			_, err = resume()
			e.code(err, codes.FailedPrecondition)
		})
	}
}

// A run that no turn has read yet waits through a restart but not through a stop.
func TestQueuedRun(t *testing.T) {
	queue := func(t *testing.T) (*scheduleEnv, *pb.Schedule, *pb.Agent) {
		e := startSchedules(t, "2026-03-01 08:00", func(c *agentd.Config) { c.MaxRunning = 1 })
		other := e.spawn(e.ctx, "Other", nil)
		e.send("!sh sleep 60", other)
		e.untilState(other, pb.AgentState_AGENT_STATE_RUNNING)
		s := e.create(&pb.CreateScheduleRequest{Cron: "0 9 * * *", Text: "!say x"})
		e.set(at("2026-03-01 09:00"))
		e.expect(s, "2026-03-01 09:00 queued")
		return e, s, other
	}
	t.Run("restart", func(t *testing.T) {
		e, s, _ := queue(t)
		e.stop()
		e.serve()
		e.expect(s, "2026-03-01 09:00 done")
		if n := e.messages(); n != 1 {
			t.Errorf("%d messages, want 1", n)
		}
	})
	t.Run("stop", func(t *testing.T) {
		e, s, _ := queue(t)
		_, err := e.agents.StopAgent(e.ctx, &pb.StopAgentRequest{AgentId: e.chief.Id})
		e.check(err)
		r := e.expect(s, "2026-03-01 09:00 failed")[0]
		if !strings.Contains(r.Error, "stopped") {
			t.Errorf("run = %v", r)
		}
		e.set(at("2026-03-02 09:00"))
		if r := e.expect(s, "2026-03-01 09:00 failed", "2026-03-02 09:00 failed")[1]; r.Error != "the agent is stopped" || r.MessageId != "" {
			t.Errorf("run = %v", r)
		}
		_, err = e.schedules.RunSchedule(e.ctx, &pb.RunScheduleRequest{ScheduleId: s.Id})
		e.code(err, codes.FailedPrecondition)
	})
	t.Run("delete", func(t *testing.T) {
		e, s, other := queue(t)
		m := &pb.Message{Id: e.runs(s)[0].MessageId}
		_, err := e.schedules.DeleteSchedule(e.ctx, &pb.DeleteScheduleRequest{ScheduleId: s.Id})
		e.check(err)
		e.untilDelivery(m, pb.DeliveryState_DELIVERY_STATE_FAILED)
		_, err = e.schedules.ListRuns(e.ctx, &pb.ListRunsRequest{ScheduleId: s.Id})
		e.code(err, codes.NotFound)
		// Its agent takes a schedule with it.
		e.create(&pb.CreateScheduleRequest{AgentId: other.Id, Cron: "0 9 * * *", Text: "x"})
		_, err = e.agents.DeleteAgent(e.ctx, &pb.DeleteAgentRequest{AgentId: other.Id})
		e.check(err)
		list, err := e.schedules.ListSchedules(e.ctx, &pb.ListSchedulesRequest{})
		e.check(err)
		if len(list.Schedules) != 0 {
			t.Errorf("schedules = %v", list.Schedules)
		}
	})
}

func TestScheduleWithSpentBudget(t *testing.T) {
	e := startSchedules(t, "2026-03-01 08:00")
	a := e.spawn(e.ctx, "Poor", &pb.AgentConfig{BudgetUsd: proto.Float64(1)})
	s := e.create(&pb.CreateScheduleRequest{AgentId: a.Id, Cron: "0 9 * * *", Text: "!cost 2\n!say x"})
	e.set(at("2026-03-01 09:00"))
	e.untilState(a, pb.AgentState_AGENT_STATE_STOPPED)
	e.set(at("2026-03-02 09:00"))
	runs := e.runs(s)
	if len(runs) != 2 || runs[0].State != pb.RunState_RUN_STATE_FAILED || runs[0].Error != "the agent has spent its budget" || runs[1].CostUsd < 2 {
		t.Errorf("runs = %v", runs)
	}
}

func TestScheduleAPI(t *testing.T) {
	e := startSchedules(t, "2026-03-01 08:00")
	lead := e.spawn(e.as(e.chief), "Lead", nil)
	helper := e.spawn(e.as(lead), "Helper", nil)
	create := func(as, agent *pb.Agent, want codes.Code) *pb.Schedule {
		t.Helper()
		resp, err := e.schedules.CreateSchedule(e.as(as), &pb.CreateScheduleRequest{AgentId: agent.GetId(), Name: "Job", Cron: "0 9 * * *", Text: "!say x"})
		e.code(err, want)
		return resp.GetSchedule()
	}
	own := create(lead, nil, codes.OK)
	below := create(lead, helper, codes.OK)
	above := create(e.chief, nil, codes.OK)
	create(lead, e.chief, codes.PermissionDenied)
	if own.AgentId != lead.Id || own.AuthorAgentId != lead.Id || own.TimeZone == "" || below.AgentId != helper.Id {
		t.Errorf("own = %v, below = %v", own, below)
	}
	for _, test := range []struct {
		s    *pb.Schedule
		want string
	}{{own, "You wrote this task yourself"}, {below, `The agent "Lead" wrote this task, not the operator`}} {
		resp, err := e.schedules.RunSchedule(e.as(lead), &pb.RunScheduleRequest{ScheduleId: test.s.Id})
		e.check(err)
		if text := e.text(resp.Run); !resp.Run.Manual || !strings.Contains(text, test.want) || !strings.Contains(text, "started by hand") {
			t.Errorf("run = %v, text = %s", resp.Run, text)
		}
	}
	list, err := e.schedules.ListSchedules(e.as(lead), &pb.ListSchedulesRequest{})
	e.check(err)
	if len(list.Schedules) != 2 {
		t.Errorf("the lead sees %v", list.Schedules)
	}
	_, err = e.schedules.ListSchedules(e.as(lead), &pb.ListSchedulesRequest{AgentId: e.chief.Id})
	e.code(err, codes.PermissionDenied)
	_, err = e.schedules.DeleteSchedule(e.as(lead), &pb.DeleteScheduleRequest{ScheduleId: above.Id})
	e.code(err, codes.PermissionDenied)
	_, err = e.schedules.ResumeRun(e.ctx, &pb.ResumeRunRequest{RunId: "nope"})
	e.code(err, codes.NotFound)

	for _, bad := range []*pb.CreateScheduleRequest{
		{Name: "", Cron: "0 9 * * *", Text: "x"}, {Name: "x", Cron: "0 9 * * *"}, {Name: "x", Cron: "0 9 * *", Text: "x"},
		{Name: "x", Cron: "0 9 * * *", Text: "x", TimeZone: "Mars/Base"}, {Name: "x", Cron: "0 9 * * *", Text: strings.Repeat("x", 100_001)},
		{Name: "x", Cron: "0 9 * * *", Text: "x", MissedRuns: 9},
	} {
		bad.AgentId = lead.Id
		_, err := e.schedules.CreateSchedule(e.ctx, bad)
		e.code(err, codes.InvalidArgument)
	}
	_, err = e.schedules.CreateSchedule(e.ctx, &pb.CreateScheduleRequest{Name: "x", Cron: "0 9 * * *", Text: "x"})
	e.code(err, codes.InvalidArgument) // For which agent?

	// Editing keeps the rest, and the operator's text is the operator's.
	update := func(req *pb.UpdateScheduleRequest) *pb.Schedule {
		t.Helper()
		req.ScheduleId = above.Id
		resp, err := e.schedules.UpdateSchedule(e.ctx, req)
		e.check(err)
		return resp.Schedule
	}
	if s := update(&pb.UpdateScheduleRequest{Paused: proto.Bool(true)}); s.NextRunTime != nil || s.AuthorAgentId != e.chief.Id {
		t.Errorf("paused = %v", s)
	}
	e.wake("2026-03-03 10:00")
	s := update(&pb.UpdateScheduleRequest{
		Paused: proto.Bool(false), Text: proto.String("y"), TimeZone: proto.String("Europe/Berlin"),
		MissedRuns: pb.MissedRuns_MISSED_RUNS_ALL.Enum(), Name: proto.String("Other"),
	})
	if s.AuthorAgentId != "" || s.Name != "Other" || s.Cron != "0 9 * * *" || !s.NextRunTime.AsTime().Equal(at("2026-03-04 08:00")) {
		t.Errorf("edited = %v", s)
	}
	e.expect(above) // What came due while it was paused was not missed.
	_, err = e.schedules.UpdateSchedule(e.ctx, &pb.UpdateScheduleRequest{ScheduleId: above.Id, Cron: proto.String("nope")})
	e.code(err, codes.InvalidArgument)

	preview, err := e.schedules.PreviewSchedule(e.ctx, &pb.PreviewScheduleRequest{Cron: "0 9 29 2 *", TimeZone: "UTC"})
	e.check(err)
	if len(preview.NextRunTimes) != 3 || !preview.NextRunTimes[0].AsTime().Equal(at("2028-02-29 09:00")) || preview.Words == "" {
		t.Errorf("preview = %v", preview)
	}
	_, err = e.schedules.PreviewSchedule(e.ctx, &pb.PreviewScheduleRequest{Cron: "x"})
	e.code(err, codes.InvalidArgument)
}

func TestOldRunsAreDropped(t *testing.T) {
	e := startSchedules(t, "2026-03-01 08:00")
	_, err := e.agents.StopAgent(e.ctx, &pb.StopAgentRequest{AgentId: e.chief.Id})
	e.check(err)
	s := e.create(&pb.CreateScheduleRequest{Cron: "* * * * *", Text: "x"})
	for i := range 103 {
		e.set(at("2026-03-01 08:01").Add(time.Duration(i) * time.Minute))
	}
	page, err := e.schedules.ListRuns(e.ctx, &pb.ListRunsRequest{ScheduleId: s.Id})
	e.check(err)
	if len(page.Runs) != 20 || !page.More || !page.Runs[0].DueTime.AsTime().Equal(at("2026-03-01 09:43")) {
		t.Errorf("page = %v", page)
	}
	page, err = e.schedules.ListRuns(e.ctx, &pb.ListRunsRequest{ScheduleId: s.Id, PageSize: 100, BeforeRunId: page.Runs[19].Id})
	e.check(err)
	if len(page.Runs) != 80 || page.More {
		t.Errorf("%d more runs, more = %v", len(page.Runs), page.More)
	}
}

func TestAgentctlSchedule(t *testing.T) {
	e := start(t)
	t.Setenv("AGENTD_SOCKET", e.socket())
	run := func(want string, args ...string) string {
		t.Helper()
		out, errOut, code := e.ctl("!say from stdin\n", append([]string{"schedule"}, args...)...)
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("agentctl schedule %v = %d\nout: %s\nerr: %s", args, code, out, errOut)
		}
		return out
	}
	fail := func(wantCode int, want string, args ...string) {
		t.Helper()
		_, errOut, code := e.ctl("", append([]string{"schedule"}, args...)...)
		if code != wantCode || !strings.Contains(errOut, want) {
			t.Errorf("agentctl schedule %v = %d, %q; want %d, %q", args, code, errOut, wantCode, want)
		}
	}
	created := run("Europe/Berlin. Next run: 20", "create", "--name", "Report", "--cron", "0 9 L * *", "--tz", "Europe/Berlin", "--agent", "administrator", "--missed", "all", "-")
	id := created[strings.Index(created, "(")+1 : strings.Index(created, ")")]
	run("Administrator", "list", "--agent", "Administrator")
	run(`"cron": "0 9 L * *"`, "list", "--json")
	run("Next run: paused", "pause", "report")
	run("paused", "list")
	run("Next run: 20", "resume", id)
	run(`Changed "Summary"`, "edit", "--name", "Summary", "--cron", "0 8 * * 1", "--missed", "skip", "--text", "-", "Report")
	started := strings.Fields(run("Started run r_", "run", "Summary"))[2]
	e.until("the run", func() bool {
		return strings.Contains(run("", "show", "Summary"), "from stdin") && strings.Contains(run("", "show", id), "done")
	})
	out := run("Missed runs: skip", "show", "Summary")
	if !strings.Contains(out, "$0.01") {
		t.Errorf("show:\n%s", out)
	}
	run(`"answer": "from stdin"`, "show", "--json", id)
	fail(1, "only an interrupted run", "resume-run", started)
	run("Changed", "edit", "--text", "!error "+strings.Repeat("long ", 40), id)
	broken := strings.Fields(run("Started run r_", "run", id))[2]
	e.until("the run", func() bool { return strings.Contains(run("", "show", id), "interrupted") })
	run("…", "show", id)
	run("Changed", "edit", "--text", "!sh agentctl reply $MSG_ID fixed", id)
	run("Resumed run "+broken, "resume-run", broken)
	e.until("the answer", func() bool { return strings.Contains(run("", "show", id), "fixed [m_") })
	for range 20 {
		run("Started", "run", id)
		e.until("the run", func() bool {
			s := run("", "show", id)
			return !strings.Contains(s, "queued") && !strings.Contains(s, "running")
		})
	}
	run("RUN", "show", "--before", started, id)
	run("Older runs: agentctl schedule show --before r_", "show", id)
	run("Created", "create", "--name", "summary", "--cron", "0 8 * * 1", "--agent", "Administrator", "x")
	fail(1, "2 scheduled tasks are called", "delete", "Summary")
	run("Deleted", "delete", id)

	fail(2, "expected create")
	fail(2, "expected create", "dance")
	fail(1, "no scheduled task", "run", "nope")
	fail(1, "--missed must be", "create", "--missed", "twice", "x")
	fail(1, "--missed must be", "edit", "--missed", "twice", "x")
	fail(1, "no agent named", "create", "--agent", "Nobody", "x")
	fail(1, "no agent named", "list", "--agent", "Nobody")
	fail(1, "which agent", "create", "--name", "x", "--cron", "0 8 * * 1", "x")
}
