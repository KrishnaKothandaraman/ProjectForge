package server

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
)

// Schedule is a task that an agent does at set times.
type Schedule struct {
	ID       string     `json:"id"`
	AgentID  string     `json:"agentId"`
	Name     string     `json:"name"`
	Text     string     `json:"text"`
	Cron     string     `json:"cron"`
	TimeZone string     `json:"timeZone"`
	Paused   bool       `json:"paused"`
	Missed   string     `json:"missed"` // once, all or skip
	Words    string     `json:"words"`  // Cron in plain words.
	NextRun  *time.Time `json:"nextRun,omitempty"`
	LastRun  *Run       `json:"lastRun,omitempty"` // Without its answer.
}

// Run is one time that a scheduled task was due.
type Run struct {
	ID          string     `json:"id"`
	DueAt       time.Time  `json:"dueAt"`
	StartedAt   *time.Time `json:"startedAt,omitempty"`
	EndedAt     *time.Time `json:"endedAt,omitempty"`
	Status      string     `json:"status"` // queued, running, done, failed, skipped or interrupted
	Manual      bool       `json:"manual,omitempty"`
	MissedCount int32      `json:"missedCount,omitempty"` // Runs before it that were missed for good.
	Error       string     `json:"error,omitempty"`
	CostUSD     float64    `json:"costUsd,omitempty"`
	Answer      string     `json:"answer,omitempty"`
	// Where the answer is, if the agent sent it as a message.
	MessageID    string `json:"messageId,omitempty"`
	Conversation string `json:"conversation,omitempty"`
}

func optional(t *timestamppb.Timestamp) *time.Time {
	if t == nil {
		return nil
	}
	return new(t.AsTime())
}

func toRun(r *pb.Run, agentID string) Run {
	run := Run{
		ID: r.Id, DueAt: r.DueTime.AsTime(), StartedAt: optional(r.StartTime), EndedAt: optional(r.EndTime),
		Status: strings.ToLower(strings.TrimPrefix(r.State.String(), "RUN_STATE_")),
		Manual: r.Manual, MissedCount: r.MissedCount, Error: r.Error, CostUSD: r.CostUsd, Answer: r.Answer,
	}
	if r.AnswerMessageId != "" {
		run.MessageID, run.Conversation = r.AnswerMessageId, agentID
	}
	return run
}

func toSchedule(s *pb.Schedule) Schedule {
	schedule := Schedule{
		ID: s.Id, AgentID: s.AgentId, Name: s.Name, Text: s.Text, Cron: s.Cron, TimeZone: s.TimeZone, Paused: s.Paused,
		Missed: strings.ToLower(strings.TrimPrefix(s.MissedRuns.String(), "MISSED_RUNS_")), Words: s.Words, NextRun: optional(s.NextRunTime),
	}
	if s.LastRun != nil {
		schedule.LastRun = new(toRun(s.LastRun, s.AgentId))
	}
	return schedule
}

// respondSchedule answers with what agentd returned, or its error.
func respondSchedule[T any](w http.ResponseWriter, code int, value func() T, err error) {
	message := status.Convert(err).Message()
	switch status.Code(err) {
	case codes.OK:
		respond(w, code, value())
	case codes.InvalidArgument:
		respondError(w, http.StatusBadRequest, message)
	case codes.NotFound:
		respondError(w, http.StatusNotFound, message)
	case codes.FailedPrecondition:
		respondError(w, http.StatusConflict, message)
	case codes.Unimplemented:
		respondError(w, http.StatusBadGateway, "the installed agentd is too old for scheduled tasks")
	default:
		slog.Error("scheduled task", "error", err)
		respondError(w, http.StatusBadGateway, "agentd could not do this: "+message)
	}
}

// scheduleBody is what a browser sends to create or change a schedule.
type scheduleBody struct {
	AgentID  string  `json:"agentId"`
	Name     *string `json:"name"`
	Text     *string `json:"text"`
	Cron     *string `json:"cron"`
	TimeZone *string `json:"timeZone"`
	Missed   *string `json:"missed"`
	Paused   *bool   `json:"paused"`

	missed *pb.MissedRuns
}

// readSchedule reads the request. If it can't, it answers and returns false.
func readSchedule(w http.ResponseWriter, r *http.Request) (body scheduleBody, ok bool) {
	// Escapes can take six bytes for one.
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 6*maxText+4096)).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "send JSON with the scheduled task")
		return body, false
	}
	if body.Missed != nil {
		value := pb.MissedRuns(pb.MissedRuns_value["MISSED_RUNS_"+strings.ToUpper(*body.Missed)])
		if value == 0 {
			respondError(w, http.StatusBadRequest, "missed must be once, all or skip")
			return body, false
		}
		body.missed = &value
	}
	return body, true
}

func (s *Server) createSchedule(w http.ResponseWriter, r *http.Request) {
	body, ok := readSchedule(w, r)
	if !ok {
		return
	}
	// The getters give "" for what is missing, which agentd explains.
	fields := &pb.UpdateScheduleRequest{Name: body.Name, Text: body.Text, Cron: body.Cron, TimeZone: body.TimeZone, MissedRuns: body.missed}
	resp, err := s.tasks.CreateSchedule(r.Context(), &pb.CreateScheduleRequest{
		AgentId: body.AgentID, Name: fields.GetName(), Text: fields.GetText(), Cron: fields.GetCron(),
		TimeZone: fields.GetTimeZone(), MissedRuns: fields.GetMissedRuns(),
	})
	respondSchedule(w, http.StatusCreated, func() Schedule { return toSchedule(resp.Schedule) }, err)
}

func (s *Server) updateSchedule(w http.ResponseWriter, r *http.Request) {
	body, ok := readSchedule(w, r)
	if !ok {
		return
	}
	resp, err := s.tasks.UpdateSchedule(r.Context(), &pb.UpdateScheduleRequest{
		ScheduleId: r.PathValue("id"), Name: body.Name, Text: body.Text, Cron: body.Cron, TimeZone: body.TimeZone,
		MissedRuns: body.missed, Paused: body.Paused,
	})
	respondSchedule(w, http.StatusOK, func() Schedule { return toSchedule(resp.Schedule) }, err)
}

func (s *Server) deleteSchedule(w http.ResponseWriter, r *http.Request) {
	_, err := s.tasks.DeleteSchedule(r.Context(), &pb.DeleteScheduleRequest{ScheduleId: r.PathValue("id")})
	if err == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	respondSchedule[any](w, 0, nil, err)
}

// taskAgent returns the agent that does a scheduled task.
func (s *Server) taskAgent(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, schedule := range s.schedules {
		if schedule.ID == id {
			return schedule.AgentID
		}
	}
	return ""
}

func (s *Server) runSchedule(w http.ResponseWriter, r *http.Request) {
	resp, err := s.tasks.RunSchedule(r.Context(), &pb.RunScheduleRequest{ScheduleId: r.PathValue("id")})
	respondSchedule(w, http.StatusOK, func() Run { return toRun(resp.Run, s.taskAgent(r.PathValue("id"))) }, err)
}

func (s *Server) resumeRun(w http.ResponseWriter, r *http.Request) {
	resp, err := s.tasks.ResumeRun(r.Context(), &pb.ResumeRunRequest{RunId: r.PathValue("run")})
	respondSchedule(w, http.StatusOK, func() Run { return toRun(resp.Run, s.taskAgent(r.PathValue("id"))) }, err)
}

func (s *Server) listRuns(w http.ResponseWriter, r *http.Request) {
	type page struct {
		Runs []Run `json:"runs"`
		More bool  `json:"more"`
	}
	resp, err := s.tasks.ListRuns(r.Context(), &pb.ListRunsRequest{ScheduleId: r.PathValue("id"), BeforeRunId: r.URL.Query().Get("before")})
	respondSchedule(w, http.StatusOK, func() page {
		result := page{Runs: []Run{}, More: resp.More}
		agent := s.taskAgent(r.PathValue("id"))
		for _, run := range resp.Runs {
			result.Runs = append(result.Runs, toRun(run, agent))
		}
		return result
	}, err)
}

func (s *Server) previewSchedule(w http.ResponseWriter, r *http.Request) {
	type preview struct {
		Words string      `json:"words"`
		Next  []time.Time `json:"next"`
	}
	query := r.URL.Query()
	resp, err := s.tasks.PreviewSchedule(r.Context(), &pb.PreviewScheduleRequest{Cron: query.Get("cron"), TimeZone: query.Get("timeZone")})
	respondSchedule(w, http.StatusOK, func() preview {
		result := preview{Words: resp.Words, Next: []time.Time{}}
		for _, t := range resp.NextRunTimes {
			result.Next = append(result.Next, t.AsTime())
		}
		return result
	}, err)
}
