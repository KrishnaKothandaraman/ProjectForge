package ctl

import (
	"context"
	"fmt"
	"strings"
	"text/tabwriter"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
)

var scheduleCommands = map[string]command{
	"create": (*client).createSchedule, "list": (*client).listSchedules, "show": (*client).showSchedule,
	"edit": (*client).editSchedule, "pause": (*client).pauseSchedule, "resume": (*client).unpauseSchedule,
	"delete": (*client).deleteSchedule, "run": (*client).runSchedule, "resume-run": (*client).resumeRun,
}

func (c *client) schedule(ctx context.Context, args []string) error {
	if len(args) > 0 {
		if run := scheduleCommands[args[0]]; run != nil {
			return run(c, ctx, args[1:])
		}
	}
	fmt.Fprint(c.errOut, "agentctl schedule: expected create, list, show, edit, pause, resume, delete, run or resume-run\n\n", usage)
	return errUsage
}

// findSchedule resolves the name or ID of a schedule.
func (c *client) findSchedule(ctx context.Context, nameOrID string) (*pb.Schedule, error) {
	resp, err := c.schedules.ListSchedules(ctx, &pb.ListSchedulesRequest{})
	if err != nil {
		return nil, err
	}
	var found []*pb.Schedule
	for _, s := range resp.Schedules {
		if s.Id == nameOrID {
			return s, nil
		}
		if strings.EqualFold(s.Name, strings.TrimSpace(nameOrID)) {
			found = append(found, s)
		}
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("no scheduled task %q; see agentctl schedule list", nameOrID)
	case 1:
		return found[0], nil
	}
	return nil, fmt.Errorf("%d scheduled tasks are called %q; use the ID from agentctl schedule list", len(found), nameOrID)
}

// oneSchedule parses the arguments of a command that takes only a schedule.
func (c *client) oneSchedule(ctx context.Context, name string, args []string) (*pb.Schedule, error) {
	rest, err := c.parse(newFlags("schedule "+name), args, 1)
	if err != nil {
		return nil, err
	}
	return c.findSchedule(ctx, rest[0])
}

func missedRuns(name string) (pb.MissedRuns, error) {
	if v := pb.MissedRuns_value["MISSED_RUNS_"+strings.ToUpper(name)]; v != 0 {
		return pb.MissedRuns(v), nil
	}
	return 0, fmt.Errorf("--missed must be once, all or skip, not %q", name)
}

func at(t *timestamppb.Timestamp) string {
	if t == nil {
		return "-"
	}
	return t.AsTime().Local().Format("2006-01-02 15:04")
}

func runState(r *pb.Run) string {
	if r == nil {
		return "-"
	}
	return strings.ToLower(strings.TrimPrefix(r.State.String(), "RUN_STATE_"))
}

func nextRun(s *pb.Schedule) string {
	if s.Paused {
		return "paused"
	}
	return at(s.NextRunTime)
}

func (c *client) saved(what string, s *pb.Schedule) error {
	fmt.Fprintf(c.out, "%s %q (%s). %s, %s. Next run: %s\n", what, s.Name, s.Id, s.Words, s.TimeZone, nextRun(s))
	return nil
}

func (c *client) createSchedule(ctx context.Context, args []string) error {
	req := &pb.CreateScheduleRequest{}
	flags := newFlags("schedule create")
	flags.StringVar(&req.Name, "name", "", "")
	flags.StringVar(&req.Cron, "cron", "", "")
	flags.StringVar(&req.TimeZone, "tz", "", "")
	missed := flags.String("missed", "once", "")
	agent := flags.String("agent", "", "")
	rest, err := c.parse(flags, args, 1)
	if err != nil {
		return err
	}
	if req.MissedRuns, err = missedRuns(*missed); err != nil {
		return err
	}
	if req.Text, err = c.text(rest[0]); err != nil {
		return err
	}
	if *agent != "" {
		a, err := c.find(ctx, *agent)
		if err != nil {
			return err
		}
		req.AgentId = a.Id
	}
	resp, err := c.schedules.CreateSchedule(ctx, req)
	if err != nil {
		return err
	}
	return c.saved("Created", resp.Schedule)
}

func (c *client) listSchedules(ctx context.Context, args []string) error {
	req := &pb.ListSchedulesRequest{}
	flags := newFlags("schedule list")
	agent := flags.String("agent", "", "")
	asJSON := flags.Bool("json", false, "")
	if _, err := c.parse(flags, args, 0); err != nil {
		return err
	}
	if *agent != "" {
		a, err := c.find(ctx, *agent)
		if err != nil {
			return err
		}
		req.AgentId = a.Id
	}
	resp, err := c.schedules.ListSchedules(ctx, req)
	if err != nil {
		return err
	}
	if *asJSON {
		return c.json(resp)
	}
	agents, err := c.agents.ListAgents(ctx, &pb.ListAgentsRequest{})
	if err != nil {
		return err
	}
	names := map[string]string{}
	for _, a := range agents.Agents {
		names[a.Id] = a.Name
	}
	w := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tAGENT\tSCHEDULE\tTIME ZONE\tNEXT RUN\tLAST RUN")
	for _, s := range resp.Schedules {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.Id, s.Name, names[s.AgentId], s.Words, s.TimeZone, nextRun(s), runState(s.LastRun))
	}
	return w.Flush()
}

func (c *client) showSchedule(ctx context.Context, args []string) error {
	flags := newFlags("schedule show")
	before := flags.String("before", "", "")
	asJSON := flags.Bool("json", false, "")
	rest, err := c.parse(flags, args, 1)
	if err != nil {
		return err
	}
	s, err := c.findSchedule(ctx, rest[0])
	if err != nil {
		return err
	}
	resp, err := c.schedules.ListRuns(ctx, &pb.ListRunsRequest{ScheduleId: s.Id, BeforeRunId: *before})
	if err != nil {
		return err
	}
	if *asJSON {
		if err := c.json(s); err != nil {
			return err
		}
		return c.json(resp)
	}
	missed := strings.ToLower(strings.TrimPrefix(s.MissedRuns.String(), "MISSED_RUNS_"))
	fmt.Fprintf(c.out, "%s (%s)\n%s (%s), %s\nNext run: %s\nMissed runs: %s\n\n%s\n\n", s.Name, s.Id, s.Words, s.Cron, s.TimeZone, nextRun(s), missed, s.Text)
	w := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "RUN\tDUE\tSTATE\tCOST\tRESULT")
	for _, r := range resp.Runs {
		cost := "-"
		if r.CostUsd > 0 {
			cost = fmt.Sprintf("$%.2f", r.CostUsd)
		}
		result := r.Error
		if result == "" {
			result = r.Answer
		}
		result = strings.Join(strings.Fields(result), " ")
		if runes := []rune(result); len(runes) > 100 {
			result = string(runes[:100]) + "…"
		}
		if r.AnswerMessageId != "" {
			result += " [" + r.AnswerMessageId + "]"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", r.Id, at(r.DueTime), runState(r), cost, result)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if resp.More {
		fmt.Fprintf(c.out, "Older runs: agentctl schedule show --before %s %s\n", resp.Runs[len(resp.Runs)-1].Id, s.Id)
	}
	return nil
}

func (c *client) editSchedule(ctx context.Context, args []string) error {
	req := &pb.UpdateScheduleRequest{}
	flags := newFlags("schedule edit")
	set := func(name string, field **string) {
		flags.Func(name, "", func(value string) error { *field = &value; return nil })
	}
	set("name", &req.Name)
	set("cron", &req.Cron)
	set("tz", &req.TimeZone)
	set("text", &req.Text)
	missed := flags.String("missed", "", "")
	rest, err := c.parse(flags, args, 1)
	if err != nil {
		return err
	}
	if *missed != "" {
		value, err := missedRuns(*missed)
		if err != nil {
			return err
		}
		req.MissedRuns = &value
	}
	if req.Text != nil {
		if *req.Text, err = c.text(*req.Text); err != nil {
			return err
		}
	}
	s, err := c.findSchedule(ctx, rest[0])
	if err != nil {
		return err
	}
	req.ScheduleId = s.Id
	resp, err := c.schedules.UpdateSchedule(ctx, req)
	if err != nil {
		return err
	}
	return c.saved("Changed", resp.Schedule)
}

func (c *client) pauseSchedule(ctx context.Context, args []string) error {
	return c.setPaused(ctx, "pause", "Paused", args, true)
}

func (c *client) unpauseSchedule(ctx context.Context, args []string) error {
	return c.setPaused(ctx, "resume", "Resumed", args, false)
}

func (c *client) setPaused(ctx context.Context, name, done string, args []string, paused bool) error {
	s, err := c.oneSchedule(ctx, name, args)
	if err != nil {
		return err
	}
	resp, err := c.schedules.UpdateSchedule(ctx, &pb.UpdateScheduleRequest{ScheduleId: s.Id, Paused: proto.Bool(paused)})
	if err != nil {
		return err
	}
	return c.saved(done, resp.Schedule)
}

func (c *client) deleteSchedule(ctx context.Context, args []string) error {
	s, err := c.oneSchedule(ctx, "delete", args)
	if err != nil {
		return err
	}
	if _, err := c.schedules.DeleteSchedule(ctx, &pb.DeleteScheduleRequest{ScheduleId: s.Id}); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "Deleted %q\n", s.Name)
	return nil
}

func (c *client) runSchedule(ctx context.Context, args []string) error {
	s, err := c.oneSchedule(ctx, "run", args)
	if err != nil {
		return err
	}
	resp, err := c.schedules.RunSchedule(ctx, &pb.RunScheduleRequest{ScheduleId: s.Id})
	if err != nil {
		return err
	}
	fmt.Fprintf(c.out, "Started run %s of %q\n", resp.Run.Id, s.Name)
	return nil
}

func (c *client) resumeRun(ctx context.Context, args []string) error {
	rest, err := c.parse(newFlags("schedule resume-run"), args, 1)
	if err != nil {
		return err
	}
	resp, err := c.schedules.ResumeRun(ctx, &pb.ResumeRunRequest{RunId: rest[0]})
	if err != nil {
		return err
	}
	fmt.Fprintf(c.out, "Resumed run %s\n", resp.Run.Id)
	return nil
}
