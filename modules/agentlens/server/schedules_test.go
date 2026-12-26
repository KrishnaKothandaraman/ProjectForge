package server

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
)

// fakeSchedules has one schedule with one run. It remembers what it was asked.
type fakeSchedules struct {
	pb.UnimplementedScheduleServiceServer
	mu     sync.Mutex
	known  bool // Else it is an agentd without schedules.
	refuse error
	asked  string
}

var due = time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)

func fakeRun() *pb.Run {
	return &pb.Run{Id: "r1", ScheduleId: "sc1", DueTime: timestamppb.New(due), State: pb.RunState_RUN_STATE_INTERRUPTED, Error: "gone", CostUsd: 0.5, Answer: "hi", AnswerMessageId: "m9"}
}

func fakeSchedule() *pb.Schedule {
	last := fakeRun()
	last.Answer = ""
	return &pb.Schedule{Id: "sc1", AgentId: "a_chief", Name: "Report", Text: "do it", Cron: "0 9 * * *", TimeZone: "UTC", MissedRuns: pb.MissedRuns_MISSED_RUNS_ONCE,
		Words: "Every day at 09:00", NextRunTime: timestamppb.New(due.Add(24 * time.Hour)), LastRun: last}
}

func (f *fakeSchedules) answer(req proto.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, _ := protojson.Marshal(req)
	f.asked = strings.ReplaceAll(string(data), " ", "")
	return f.refuse
}

func (f *fakeSchedules) ListSchedules(context.Context, *pb.ListSchedulesRequest) (*pb.ListSchedulesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.known {
		return nil, status.Error(codes.Unimplemented, "unknown service")
	}
	return &pb.ListSchedulesResponse{Schedules: []*pb.Schedule{fakeSchedule()}}, nil
}

func (f *fakeSchedules) CreateSchedule(_ context.Context, req *pb.CreateScheduleRequest) (*pb.CreateScheduleResponse, error) {
	return &pb.CreateScheduleResponse{Schedule: fakeSchedule()}, f.answer(req)
}

func (f *fakeSchedules) UpdateSchedule(_ context.Context, req *pb.UpdateScheduleRequest) (*pb.UpdateScheduleResponse, error) {
	return &pb.UpdateScheduleResponse{Schedule: fakeSchedule()}, f.answer(req)
}

func (f *fakeSchedules) DeleteSchedule(_ context.Context, req *pb.DeleteScheduleRequest) (*pb.DeleteScheduleResponse, error) {
	return &pb.DeleteScheduleResponse{}, f.answer(req)
}

func (f *fakeSchedules) RunSchedule(_ context.Context, req *pb.RunScheduleRequest) (*pb.RunScheduleResponse, error) {
	return &pb.RunScheduleResponse{Run: fakeRun()}, f.answer(req)
}

func (f *fakeSchedules) ResumeRun(_ context.Context, req *pb.ResumeRunRequest) (*pb.ResumeRunResponse, error) {
	return &pb.ResumeRunResponse{Run: fakeRun()}, f.answer(req)
}

func (f *fakeSchedules) ListRuns(_ context.Context, req *pb.ListRunsRequest) (*pb.ListRunsResponse, error) {
	return &pb.ListRunsResponse{Runs: []*pb.Run{fakeRun()}, More: true}, f.answer(req)
}

func (f *fakeSchedules) PreviewSchedule(_ context.Context, req *pb.PreviewScheduleRequest) (*pb.PreviewScheduleResponse, error) {
	return &pb.PreviewScheduleResponse{Words: "Every day", NextRunTimes: []*timestamppb.Timestamp{timestamppb.New(due)}}, f.answer(req)
}

const (
	runJSON      = `{"id":"r1","dueAt":"2026-03-01T09:00:00Z","status":"interrupted","error":"gone","costUsd":0.5,"answer":"hi","messageId":"m9","conversation":"a_chief"}`
	scheduleJSON = `{"id":"sc1","agentId":"a_chief","name":"Report","text":"do it","cron":"0 9 * * *","timeZone":"UTC","paused":false,"missed":"once",` +
		`"words":"Every day at 09:00","nextRun":"2026-03-02T09:00:00Z","lastRun":{"id":"r1","dueAt":"2026-03-01T09:00:00Z","status":"interrupted","error":"gone","costUsd":0.5,"messageId":"m9","conversation":"a_chief"}}`
)

func TestSchedulesAreFollowed(t *testing.T) {
	e := start(t)
	e.until("connection", func() bool { e.server.mu.Lock(); defer e.server.mu.Unlock(); return e.server.connected })
	next := e.watch()
	if first := next("the state", func(u update) bool { return u.Type == "state" }); first.Schedules == nil || len(first.Schedules) != 0 {
		t.Errorf("schedules of an old agentd = %v", first.Schedules)
	}
	check := func(u update) {
		t.Helper()
		if got, _ := json.Marshal(u.Schedules); string(got) != "["+scheduleJSON+"]" {
			t.Errorf("schedules = %s", got)
		}
	}
	changed := func(s *pb.Schedule) update {
		e.agentd.add(&pb.Event{Kind: &pb.Event_ScheduleChanged{ScheduleChanged: s}})
		return next("the schedules", func(u update) bool { return u.Type == "schedules" })
	}
	paused := fakeSchedule()
	paused.Paused, paused.NextRunTime, paused.LastRun = true, nil, nil
	if u := changed(paused); len(u.Schedules) != 1 || !u.Schedules[0].Paused || u.Schedules[0].NextRun != nil || u.Schedules[0].LastRun != nil {
		t.Errorf("schedules = %v", u.Schedules)
	}
	check(changed(fakeSchedule()))
	e.agentd.add(&pb.Event{Kind: &pb.Event_ScheduleDeletedId{ScheduleDeletedId: "sc1"}})
	if u := next("the schedules", func(u update) bool { return u.Type == "schedules" }); u.Schedules == nil || len(u.Schedules) != 0 {
		t.Errorf("schedules = %v", u.Schedules)
	}

	e.tasks.mu.Lock()
	e.tasks.known = true
	e.tasks.mu.Unlock()
	e.grpc.Stop()
	next("the loss", func(u update) bool { return !u.Connected })
	e.listen()
	check(next("the new state", func(u update) bool { return u.Type == "state" && u.Connected }))
}

func TestScheduleRequests(t *testing.T) {
	e := start(t)
	e.agentd.add(&pb.Event{Kind: &pb.Event_ScheduleChanged{ScheduleChanged: fakeSchedule()}})
	e.until("the schedule", func() bool { return e.server.taskAgent("sc1") != "" })
	for _, c := range []struct {
		method, path, body string
		status             int
		asked, want        string
	}{
		{"POST", "", `{"agentId":"a_chief","name":"n","text":"t","cron":"c","timeZone":"z","missed":"all"}`, 201,
			`{"agentId":"a_chief","name":"n","text":"t","cron":"c","timeZone":"z","missedRuns":"MISSED_RUNS_ALL"}`, scheduleJSON},
		{"POST", "", `{}`, 201, `{}`, scheduleJSON},
		{"PATCH", "/sc1", `{"paused":false,"text":""}`, 200, `{"scheduleId":"sc1","text":"","paused":false}`, scheduleJSON},
		{"POST", "/sc1/run", ``, 200, `{"scheduleId":"sc1"}`, runJSON},
		{"POST", "/sc1/runs/r1/resume", ``, 200, `{"runId":"r1"}`, runJSON},
		{"GET", "/sc1/runs?before=r5", ``, 200, `{"scheduleId":"sc1","beforeRunId":"r5"}`, `{"runs":[` + runJSON + `],"more":true}`},
		{"GET", "/preview?cron=0+9&timeZone=UTC", ``, 200, `{"cron":"09","timeZone":"UTC"}`, `{"words":"Every day","next":["2026-03-01T09:00:00Z"]}`},
		{"DELETE", "/sc1", ``, 204, `{"scheduleId":"sc1"}`, ``},
	} {
		code, body := e.request(c.method, "/api/schedules"+c.path, c.body)
		e.tasks.mu.Lock()
		asked := e.tasks.asked
		e.tasks.mu.Unlock()
		if code != c.status || strings.TrimSpace(body) != c.want || asked != c.asked {
			t.Errorf("%s %s = %d %s\nasked %s", c.method, c.path, code, body, asked)
		}
	}
	for _, body := range []string{"nope", `{"missed":"twice"}`} {
		for _, r := range [][2]string{{"POST", ""}, {"PATCH", "/sc1"}} {
			if code, _ := e.request(r[0], "/api/schedules"+r[1], body); code != 400 {
				t.Errorf("%v with %s = %d", r, body, code)
			}
		}
	}
	for code, want := range map[codes.Code]int{
		codes.InvalidArgument: 400, codes.NotFound: 404, codes.FailedPrecondition: 409, codes.Unimplemented: 502, codes.Unavailable: 502,
	} {
		e.tasks.mu.Lock()
		e.tasks.refuse = status.Error(code, "because")
		e.tasks.mu.Unlock()
		got, body := e.request("DELETE", "/api/schedules/sc1", "")
		if got != want || !strings.Contains(body, `"error":"`) || code != codes.Unimplemented && !strings.Contains(body, "because") {
			t.Errorf("%v = %d %s", code, got, body)
		}
	}
}

func TestScheduledResultGoesToTheOperatorsChat(t *testing.T) {
	e := start(t)
	metadata, _ := structpb.NewStruct(map[string]any{"agentd_run": "r1"})
	task := &pb.Message{Id: "m_task", Text: "do it", Metadata: metadata, CreateTime: timestamppb.Now(),
		Sender:     &pb.Participant{Kind: &pb.Participant_Client{Client: "schedule"}},
		Deliveries: []*pb.Delivery{{AgentId: "a_chief"}}}
	e.agentd.add(&pb.Event{Kind: &pb.Event_MessageCreated{MessageCreated: task}})
	e.agentd.reply("m_result", task, "all good")
	var body string
	e.until("the result", func() bool {
		_, body = e.request("GET", "/api/conversations/a_chief/messages", "")
		return strings.Contains(body, "all good")
	})
	if !strings.Contains(body, `"id":"m_result"`) || strings.Contains(body, "do it") {
		t.Errorf("messages = %s", body)
	}
	unread, err := e.store.Unread(t.Context())
	if err != nil || unread["a_chief"] != 1 {
		t.Errorf("unread = %v, %v", unread, err)
	}
}
