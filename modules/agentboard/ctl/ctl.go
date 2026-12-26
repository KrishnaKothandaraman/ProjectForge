// Package ctl implements agentctl, the command-line client for agentd.
package ctl

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"projectforge/modules/agentboard/agentd"
	pb "projectforge/modules/agentboard/gen/agentboard/v1"
)

const usage = `agentctl talks to agentd, the Agentboard daemon.

Usage:
  agentctl list [--filter TEXT] [--json]
  agentctl spawn --name NAME [--description TEXT] [--cwd DIR] [--message TEXT]
                 [--model MODEL] [--parent AGENT] [--harness NAME] [--budget USD]
  agentctl send --to AGENT[,AGENT...] [--context TEXT] [--file PATH]... TEXT
  agentctl reply [--file PATH]... MESSAGE_ID TEXT
  agentctl show MESSAGE_ID         Show a message and who has read it
  agentctl prompt AGENT TEXT       Send a prompt and print the turn it starts
  agentctl attach AGENT            Follow an agent's output
  agentctl cancel AGENT            Interrupt the current turn
  agentctl stop [--grace DURATION] AGENT
  agentctl resume [--budget USD] [--context-window TOKENS] AGENT
  agentctl reset-budget AGENT      Count its spending from $0 again; operator only
  agentctl compact AGENT           Summarize its context to shrink it, after its
                                   current turn if it is in one
  agentctl rename AGENT NEW_NAME   Operator only
  agentctl delete AGENT
  agentctl picture [--agent AGENT] NAME|--file PATH
                                   Change your picture, or another agent's

Scheduled tasks, your own or those of agents below you:
  agentctl schedule create --name NAME --cron CRON [--tz ZONE] [--agent AGENT]
                           [--missed once|all|skip] TEXT
  agentctl schedule list [--agent AGENT] [--json]
  agentctl schedule show [--before RUN_ID] [--json] SCHEDULE
                                   Show the task and its past runs
  agentctl schedule edit [--name NAME] [--cron CRON] [--tz ZONE] [--text TEXT]
                         [--missed once|all|skip] SCHEDULE
  agentctl schedule pause|resume|delete SCHEDULE
  agentctl schedule run SCHEDULE   Run it now, besides its schedule
  agentctl schedule resume-run RUN_ID
                                   Finish a run that was interrupted

Agents can set a --budget up to the default; only the operator can go higher.

MODEL is haiku for simple tasks, sonnet (the default) for most work, or opus for
hard tasks. fable needs the human operator's explicit request or approval.
AGENT is a name or an ID. A TEXT of "-" is read from standard input.
--file attaches a copy of a file; repeat it for more. A message can have 10 files
of up to 25 MB each.
A picture is a built-in face, such as shades-grin or wink-tongue, or a PNG, JPEG,
GIF or WebP file of up to 2 MB.
CRON is minute, hour, day of the month, month and day of the week, such as
"0 9 * * 1-5" for 09:00 from Monday to Friday. A day of the month can be L, the
last one. ZONE is a time zone such as Europe/Berlin; the default is this machine's.
SCHEDULE is a name or an ID. --missed says what happens to runs missed while the
machine was off: once (the default) does the latest, all the latest 10, skip none.
The socket is $AGENTD_SOCKET, or the default one for this user.
`

var errUsage = errors.New("usage")

type client struct {
	agents    pb.AgentServiceClient
	sessions  pb.SessionServiceClient
	schedules pb.ScheduleServiceClient
	in        io.Reader
	out       io.Writer
	errOut    io.Writer
}

type command func(*client, context.Context, []string) error

var commands = map[string]command{
	"list": (*client).list, "spawn": (*client).spawn, "send": (*client).send, "reply": (*client).reply,
	"show": (*client).show, "prompt": (*client).prompt, "attach": (*client).attach, "cancel": (*client).cancel,
	"stop": (*client).stop, "resume": (*client).resume, "delete": (*client).delete,
	"picture": (*client).picture, "reset-budget": (*client).resetBudget, "rename": (*client).rename, "compact": (*client).compact,
	"schedule": (*client).schedule,
}

// Run executes one command and returns the process exit code.
func Run(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(errOut, usage)
		return 2
	}
	if args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(out, usage)
		return 0
	}
	run, ok := commands[args[0]]
	if !ok {
		fmt.Fprintf(errOut, "agentctl: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
	socket := os.Getenv("AGENTD_SOCKET")
	if socket == "" {
		socket = agentd.DefaultSocket()
	}
	conn, err := grpc.NewClient("unix:"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		fmt.Fprintln(errOut, "agentctl:", err)
		return 1
	}
	defer conn.Close()
	if id := os.Getenv("AGENTD_AGENT_ID"); id != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, agentd.AgentIDKey, id)
	}
	c := &client{pb.NewAgentServiceClient(conn), pb.NewSessionServiceClient(conn), pb.NewScheduleServiceClient(conn), in, out, errOut}
	switch err := run(c, ctx, args[1:]); {
	case err == nil:
		return 0
	case errors.Is(err, errUsage):
		return 2
	case ctx.Err() != nil:
		return 130
	default:
		fmt.Fprintln(errOut, "agentctl:", status.Convert(err).Message())
		return 1
	}
}

// parse reads flags and exactly n positional arguments, before or after them.
func (c *client) parse(flags *flag.FlagSet, args []string, n int) ([]string, error) {
	flags.SetOutput(c.errOut)
	flags.Usage = func() { fmt.Fprint(c.errOut, usage) }
	var positional []string
	for {
		if err := flags.Parse(args); err != nil {
			return nil, errUsage
		}
		if args = flags.Args(); len(args) == 0 {
			break
		}
		positional, args = append(positional, args[0]), args[1:]
	}
	if len(positional) != n {
		fmt.Fprintf(c.errOut, "agentctl %s: expected %d argument(s), got %d; quote text that has spaces\n", flags.Name(), n, len(positional))
		return nil, errUsage
	}
	return positional, nil
}

func newFlags(name string) *flag.FlagSet { return flag.NewFlagSet(name, flag.ContinueOnError) }

// fileFlag collects each --file as an absolute path, since agentd runs in another
// directory.
func fileFlag(flags *flag.FlagSet, files *[]string) {
	flags.Func("file", "", func(path string) error {
		path, err := filepath.Abs(path)
		*files = append(*files, path)
		return err
	})
}

func (c *client) text(arg string) (string, error) {
	if arg != "-" {
		return arg, nil
	}
	data, err := io.ReadAll(c.in)
	return strings.TrimSpace(string(data)), err
}

// find resolves a name or ID.
func (c *client) find(ctx context.Context, nameOrID string) (*pb.Agent, error) {
	resp, err := c.agents.ListAgents(ctx, &pb.ListAgentsRequest{})
	if err != nil {
		return nil, err
	}
	nameOrID = strings.TrimSpace(strings.TrimPrefix(nameOrID, "@"))
	for _, a := range resp.Agents {
		if a.Id == nameOrID || strings.EqualFold(a.Name, nameOrID) {
			return a, nil
		}
	}
	for _, a := range resp.Agents {
		if slices.ContainsFunc(a.FormerNames, func(name string) bool { return strings.EqualFold(name, nameOrID) }) {
			return nil, fmt.Errorf("no agent named %q; it is now called %q", nameOrID, a.Name)
		}
	}
	return nil, fmt.Errorf("no agent named %q; see agentctl list", nameOrID)
}

func (c *client) json(m proto.Message) error {
	data, err := protojson.Marshal(m)
	if err != nil {
		return err
	}
	// protojson varies its spacing on purpose. Normalize it.
	var raw json.RawMessage = data
	encoder := json.NewEncoder(c.out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(raw)
}

func stateName(s pb.AgentState) string {
	return strings.ToLower(strings.TrimPrefix(s.String(), "AGENT_STATE_"))
}

func (c *client) list(ctx context.Context, args []string) error {
	flags := newFlags("list")
	filter := flags.String("filter", "", "")
	asJSON := flags.Bool("json", false, "")
	if _, err := c.parse(flags, args, 0); err != nil {
		return err
	}
	all, err := c.agents.ListAgents(ctx, &pb.ListAgentsRequest{})
	if err != nil {
		return err
	}
	resp, err := c.agents.ListAgents(ctx, &pb.ListAgentsRequest{Filter: *filter})
	if err != nil {
		return err
	}
	if *asJSON {
		return c.json(resp)
	}
	names := map[string]string{"": "-"}
	for _, a := range all.Agents {
		names[a.Id] = a.Name
	}
	w := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tSTATE\tMODEL\tPARENT\tCONTEXT\tCOST\tDESCRIPTION")
	for _, a := range resp.Agents {
		model := a.Config.GetModel()
		if model == "" {
			model = "default"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t$%.2f\t%s\n", a.Id, a.Name, stateName(a.State), model, names[a.ParentId], contextSize(a), a.Usage.GetCostUsd(), a.Description)
	}
	return w.Flush()
}

// contextSize is how full an agent's context is, such as "155k of 1000k".
func contextSize(a *pb.Agent) string {
	size := thousands(a.ContextTokens)
	if a.ContextWindow > 0 {
		size += " of " + thousands(a.ContextWindow)
	}
	switch {
	case a.Compaction == nil:
	case a.Compaction.Running:
		size += ", compacting"
	default:
		size += ", to be compacted"
	}
	return size
}

func thousands(tokens int64) string {
	switch {
	case tokens == 0:
		return "?"
	case tokens < 1000:
		return "<1k"
	}
	return fmt.Sprintf("%dk", tokens/1000)
}

func (c *client) compact(ctx context.Context, args []string) error {
	rest, err := c.parse(newFlags("compact"), args, 1)
	if err != nil {
		return err
	}
	a, err := c.find(ctx, rest[0])
	if err != nil {
		return err
	}
	resp, err := c.agents.CompactAgent(ctx, &pb.CompactAgentRequest{AgentId: a.Id})
	if err != nil {
		return err
	}
	if resp.Queued {
		fmt.Fprintf(c.out, "Queued: %s is in a turn and is compacted after it. Its context is now %s tokens.\n", a.Name, thousands(resp.TokensBefore))
		return nil
	}
	fmt.Fprintf(c.out, "Compacted %s from %s to %s tokens\n", a.Name, thousands(resp.TokensBefore), thousands(resp.TokensAfter))
	return nil
}

func (c *client) spawn(ctx context.Context, args []string) error {
	req := &pb.SpawnAgentRequest{Config: &pb.AgentConfig{}}
	flags := newFlags("spawn")
	flags.StringVar(&req.Name, "name", "", "")
	flags.StringVar(&req.Description, "description", "", "")
	flags.StringVar(&req.Config.Cwd, "cwd", "", "")
	flags.StringVar(&req.Config.Harness, "harness", "", "")
	flags.StringVar(&req.Config.Model, "model", "", "")
	message := flags.String("message", "", "")
	parent := flags.String("parent", "", "")
	budget := flags.Float64("budget", 0, "")
	if _, err := c.parse(flags, args, 0); err != nil {
		return err
	}
	var err error
	if req.InitialMessage, err = c.text(*message); err != nil {
		return err
	}
	if req.Config.Cwd != "" {
		if req.Config.Cwd, err = filepath.Abs(req.Config.Cwd); err != nil {
			return err
		}
	}
	if *budget > 0 {
		req.Config.BudgetUsd = budget
	}
	if *parent != "" {
		a, err := c.find(ctx, *parent)
		if err != nil {
			return err
		}
		req.ParentId = a.Id
	}
	resp, err := c.agents.SpawnAgent(ctx, req)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.out, "Spawned %q (%s) on %s\n", resp.Agent.Name, resp.Agent.Id, resp.Agent.Config.GetModel())
	return nil
}

func (c *client) send(ctx context.Context, args []string) error {
	req := &pb.SendMessageRequest{Client: "operator"}
	flags := newFlags("send")
	to := flags.String("to", "", "")
	flags.StringVar(&req.Context, "context", "", "")
	fileFlag(flags, &req.Files)
	rest, err := c.parse(flags, args, 1)
	if err != nil {
		return err
	}
	if req.Text, err = c.text(rest[0]); err != nil {
		return err
	}
	for name := range strings.SplitSeq(*to, ",") {
		a, err := c.find(ctx, name)
		if err != nil {
			return err
		}
		req.RecipientAgentIds = append(req.RecipientAgentIds, a.Id)
	}
	resp, err := c.agents.SendMessage(ctx, req)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.out, "Sent %s\n", resp.Message.Id)
	return nil
}

func (c *client) reply(ctx context.Context, args []string) error {
	req := &pb.ReplyMessageRequest{}
	flags := newFlags("reply")
	fileFlag(flags, &req.Files)
	rest, err := c.parse(flags, args, 2)
	if err != nil {
		return err
	}
	req.MessageId = rest[0]
	if req.Text, err = c.text(rest[1]); err != nil {
		return err
	}
	resp, err := c.agents.ReplyMessage(ctx, req)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.out, "Sent %s\n", resp.Message.Id)
	return nil
}

func (c *client) show(ctx context.Context, args []string) error {
	rest, err := c.parse(newFlags("show"), args, 1)
	if err != nil {
		return err
	}
	resp, err := c.agents.GetMessage(ctx, &pb.GetMessageRequest{MessageId: rest[0]})
	if err != nil {
		return err
	}
	return c.json(resp.Message)
}

// render prints a session update for a person to follow.
func (c *client) render(u *pb.SessionUpdate) {
	switch k := u.Kind.(type) {
	case *pb.SessionUpdate_AgentMessageChunk:
		fmt.Fprintln(c.out, k.AgentMessageChunk.Text)
	case *pb.SessionUpdate_ToolCall:
		detail := k.ToolCall.Input.GetFields()["command"].GetStringValue()
		fmt.Fprintf(c.out, "[%s] %s\n", k.ToolCall.Title, detail)
	case *pb.SessionUpdate_Compaction:
		fmt.Fprintln(c.out, "[context compacted]")
	case *pb.SessionUpdate_TurnEnded:
		if e := k.TurnEnded; e.StopReason != pb.StopReason_STOP_REASON_END_TURN {
			fmt.Fprintf(c.out, "[turn ended: %s %s]\n", strings.ToLower(strings.TrimPrefix(e.StopReason.String(), "STOP_REASON_")), e.Error)
		}
	}
}

func (c *client) prompt(ctx context.Context, args []string) error {
	rest, err := c.parse(newFlags("prompt"), args, 2)
	if err != nil {
		return err
	}
	text, err := c.text(rest[1])
	if err != nil {
		return err
	}
	a, err := c.find(ctx, rest[0])
	if err != nil {
		return err
	}
	stream, err := c.sessions.Prompt(ctx, &pb.PromptRequest{SessionId: a.CurrentSessionId, Text: text})
	if err != nil {
		return err
	}
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if u := resp.GetUpdate(); u != nil {
			c.render(u)
		}
	}
}

func (c *client) attach(ctx context.Context, args []string) error {
	rest, err := c.parse(newFlags("attach"), args, 1)
	if err != nil {
		return err
	}
	a, err := c.find(ctx, rest[0])
	if err != nil {
		return err
	}
	stream, err := c.agents.WatchEvents(ctx, &pb.WatchEventsRequest{LiveOnly: true, IncludeSessionUpdates: true, AgentIds: []string{a.Id}})
	if err != nil {
		return err
	}
	if _, err := stream.Header(); err != nil {
		return err
	}
	fmt.Fprintf(c.errOut, "Following %q. Press Ctrl+C to leave.\n", a.Name)
	for {
		resp, err := stream.Recv()
		if err != nil {
			return err
		}
		switch k := resp.Event.Kind.(type) {
		case *pb.Event_SessionUpdate:
			c.render(k.SessionUpdate)
		case *pb.Event_MessageCreated:
			direction := "received"
			if k.MessageCreated.Sender.GetAgentId() == a.Id {
				direction = "sent"
			}
			fmt.Fprintf(c.out, "[%s %s] %s\n", direction, k.MessageCreated.Id, k.MessageCreated.Text)
		case *pb.Event_AgentDeletedId:
			fmt.Fprintln(c.out, "[deleted]")
			return nil
		}
	}
}

// one parses a command that takes a single agent.
func (c *client) one(ctx context.Context, flags *flag.FlagSet, args []string) (*pb.Agent, error) {
	rest, err := c.parse(flags, args, 1)
	if err != nil {
		return nil, err
	}
	return c.find(ctx, rest[0])
}

func (c *client) cancel(ctx context.Context, args []string) error {
	a, err := c.one(ctx, newFlags("cancel"), args)
	if err != nil {
		return err
	}
	_, err = c.sessions.CancelTurn(ctx, &pb.CancelTurnRequest{SessionId: a.CurrentSessionId})
	return err
}

func (c *client) stop(ctx context.Context, args []string) error {
	flags := newFlags("stop")
	grace := flags.Duration("grace", 0, "")
	a, err := c.one(ctx, flags, args)
	if err != nil {
		return err
	}
	resp, err := c.agents.StopAgent(ctx, &pb.StopAgentRequest{AgentId: a.Id, GracePeriod: durationpb.New(max(*grace, time.Duration(0)))})
	if err != nil {
		return err
	}
	fmt.Fprintf(c.out, "Stopped %d agent(s)\n", len(resp.StoppedAgentIds))
	return nil
}

func (c *client) resume(ctx context.Context, args []string) error {
	flags := newFlags("resume")
	budget := flags.Float64("budget", 0, "")
	window := flags.Int64("context-window", 0, "")
	a, err := c.one(ctx, flags, args)
	if err != nil {
		return err
	}
	req := &pb.ResumeSessionRequest{SessionId: a.CurrentSessionId}
	if *budget > 0 {
		req.BudgetUsd = budget
	}
	if *window > 0 {
		req.AutoCompactTokens = window
	}
	if _, err := c.sessions.ResumeSession(ctx, req); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "Resumed %q\n", a.Name)
	return nil
}

func (c *client) resetBudget(ctx context.Context, args []string) error {
	a, err := c.one(ctx, newFlags("reset-budget"), args)
	if err != nil {
		return err
	}
	resp, err := c.agents.UpdateAgent(ctx, &pb.UpdateAgentRequest{AgentId: a.Id, ResetSpent: true})
	if err != nil {
		return err
	}
	a = resp.Agent
	fmt.Fprintf(c.out, "%q has its whole budget of $%.2f again. It has cost $%.2f in total.\n", a.Name, a.Config.GetBudgetUsd(), a.Usage.GetCostUsd())
	return nil
}

func (c *client) rename(ctx context.Context, args []string) error {
	names, err := c.parse(newFlags("rename"), args, 2)
	if err != nil {
		return err
	}
	a, err := c.find(ctx, names[0])
	if err != nil {
		return err
	}
	resp, err := c.agents.UpdateAgent(ctx, &pb.UpdateAgentRequest{AgentId: a.Id, Name: &names[1]})
	if err != nil {
		return err
	}
	fmt.Fprintf(c.out, "%q is now called %q\n", a.Name, resp.Agent.Name)
	return nil
}

func (c *client) delete(ctx context.Context, args []string) error {
	a, err := c.one(ctx, newFlags("delete"), args)
	if err != nil {
		return err
	}
	resp, err := c.agents.DeleteAgent(ctx, &pb.DeleteAgentRequest{AgentId: a.Id})
	if err != nil {
		return err
	}
	fmt.Fprintf(c.out, "Deleted %d agent(s)\n", len(resp.DeletedAgentIds))
	return nil
}

func (c *client) picture(ctx context.Context, args []string) error {
	flags := newFlags("picture")
	agent := flags.String("agent", os.Getenv("AGENTD_AGENT_ID"), "")
	file := flags.String("file", "", "")
	n := 1
	for _, arg := range args {
		if name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "="); name == "file" && arg[0] == '-' {
			n = 0
		}
	}
	names, err := c.parse(flags, args, n)
	if err != nil {
		return err
	}
	if *agent == "" {
		return errors.New("say whose picture with --agent")
	}
	a, err := c.find(ctx, *agent)
	if err != nil {
		return err
	}
	req := &pb.SetPictureRequest{AgentId: a.Id}
	if n == 1 {
		req.Picture = &pb.SetPictureRequest_Name{Name: names[0]}
	} else {
		data, err := readPicture(*file)
		if err != nil {
			return err
		}
		req.Picture = &pb.SetPictureRequest_Data{Data: data}
	}
	if _, err := c.agents.SetPicture(ctx, req); err != nil {
		return err
	}
	fmt.Fprintln(c.out, "changed the picture of", a.Name)
	return nil
}

// readPicture checks the size first, so that a wrong path cannot load a huge file.
func readPicture(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, fmt.Errorf("%s is not an image file", path)
	}
	if info.Size() > 2<<20 {
		return nil, fmt.Errorf("%s is larger than 2 MB", path)
	}
	return os.ReadFile(path)
}
