package agentd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentboard/harness"
	"projectforge/modules/agentboard/store"
)

func TestLoadConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if cfg, err := LoadConfig(path); err != nil || cfg.MaxDepth != 2 || cfg.BudgetUSD != 20 || cfg.AutoCompactTokens != 200_000 {
		t.Errorf("defaults = %+v, %v", cfg, err)
	}
	load := func(text string) (Config, error) {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return LoadConfig(path)
	}
	cfg, err := load(`{"budget_usd": 5, "idle_timeout": "3m", "harnesses": {"sonnet": {"type": "claude", "command": ["claude", "--model", "sonnet"]}}}`)
	if err != nil || cfg.BudgetUSD != 5 || time.Duration(cfg.IdleTimeout) != 3*time.Minute || cfg.MaxDepth != 2 {
		t.Errorf("config = %+v, %v", cfg, err)
	}
	if harnesses, err := cfg.BuildHarnesses(); err != nil || len(harnesses) != 2 {
		t.Errorf("harnesses = %v, %v", harnesses, err)
	}
	if m := cfg.spawnModel("sonnet"); m != "sonnet" {
		t.Errorf("default spawn model = %q", m)
	}
	cfg.Harnesses["other"] = HarnessConfig{Type: "codex", SpawnModel: "x"}
	if a, b := cfg.spawnModel("other"), cfg.spawnModel("none"); a != "x" || b != "" {
		t.Errorf("spawn models = %q, %q", a, b)
	}
	delete(cfg.Harnesses, "other")
	for _, bad := range []string{`{"budgets": 5}`, `{"idle_timeout": "soon"}`, `{"idle_timeout": 5}`} {
		if _, err := load(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	if _, err := LoadConfig(t.TempDir()); err == nil {
		t.Error("read a directory")
	}
	cfg.Harnesses["x"] = HarnessConfig{Type: "abacus"}
	if err := Serve(context.Background(), cfg, "", "", nil); err == nil || !strings.Contains(err.Error(), "abacus") {
		t.Errorf("unknown harness type: %v", err)
	}
}

func TestDefaultSocket(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1")
	if s := DefaultSocket(); s != "/run/user/1/agentboard/agentd.sock" {
		t.Error(s)
	}
	t.Setenv("XDG_RUNTIME_DIR", "")
	if s := DefaultSocket(); !strings.HasSuffix(s, "/agentboard/agentd.sock") {
		t.Error(s)
	}
}

func TestPrompts(t *testing.T) {
	cfg := DefaultConfig()
	chief := &pb.Agent{Id: "a_1", Name: "Chief", Config: &pb.AgentConfig{}}
	helper := &pb.Agent{Id: "a_2", Name: "Helper", Description: "helps", Depth: 2, Config: &pb.AgentConfig{SystemPrompt: "Speak French."}}
	if p := systemPrompt(cfg, chief, nil, ""); !strings.Contains(p, "root of the team") || !strings.Contains(p, "agentctl spawn") {
		t.Error(p)
	}
	if p := systemPrompt(cfg, helper, chief, ""); !strings.Contains(p, `created you, is "Chief"`) || strings.Contains(p, "agentctl spawn") || !strings.Contains(p, "Speak French.") {
		t.Error(p)
	}

	chief.Personality = "A calm captain."
	if p := systemPrompt(cfg, chief, nil, ""); !strings.Contains(p, "personality") || !strings.Contains(p, "\nA calm captain.\n") {
		t.Error(p)
	}
	chief.ExtraInstructions = new("Be brief.")
	if p := systemPrompt(cfg, chief, nil, "For all."); strings.Contains(p, "captain") || !strings.HasSuffix(p, "\nFor all.\n\nBe brief.\n") {
		t.Error(p)
	}
	if p := systemPrompt(cfg, helper, chief, "For all."); !strings.HasSuffix(p, "\nSpeak French.\n\nFor all.\n") {
		t.Error(p)
	}

	m := &pb.Message{Id: "m_1", Text: "hi", Context: `#a"b`, InReplyTo: "m_0", Sender: sender(chief, "")}
	want := "<message id=\"m_1\" from=\"Chief\" from_type=\"agent\" in_reply_to=\"m_0\" context=\"#a&#34;b\" tagged=\"nobody\">\nhi\n</message>"
	if got := envelope(m, "Chief", "Helper", nil); got != want {
		t.Error(got)
	}
	m.Attachments = []*pb.Attachment{{Name: `a"b.png`, Type: "image/png", Size: 3, Path: "/x/a.png"}}
	want = "\nhi\n<attachment name=\"a&#34;b.png\" type=\"image/png\" size=\"3\" path=\"/x/a.png\" />\n</message>"
	if got := envelope(m, "Chief", "Helper", nil); !strings.HasSuffix(got, want) {
		t.Error(got)
	}
	m.Text = "@Chief hi"
	if got := envelope(m, "Chief", "Helper", []string{"Chief", "Helper"}); !strings.Contains(got, `tagged="others"`) || !strings.Contains(got, "do not reply") {
		t.Error(got)
	}
	m = &pb.Message{Id: "m_1", Sender: sender(nil, "lens")}
	if got := envelope(m, "lens", "Helper", nil); !strings.Contains(got, `from_type="operator"`) {
		t.Error(got)
	}
	if got := envelope(m, systemClient, "Helper", nil); !strings.Contains(got, `from_type="system"`) {
		t.Error(got)
	}
	if got := envelope(&pb.Message{Text: "bare", Direct: true}, "x", "Helper", nil); got != "bare" {
		t.Error(got)
	}
}

// simple is a harness without steering, driven by the test.
type simple struct {
	sent   chan string
	events chan harness.Event
}

func (s *simple) Info() harness.Info { return harness.Info{} }
func (s *simple) Start(context.Context, harness.Options) (harness.Session, error) {
	return s, nil
}
func (s *simple) Send(id, _ string) error      { s.sent <- id; return nil }
func (s *simple) Interrupt() error             { return nil }
func (s *simple) Compact() error               { return nil }
func (s *simple) Close(context.Context) error  { close(s.events); return nil }
func (s *simple) Events() <-chan harness.Event { return s.events }
func (s *simple) Err() error                   { return nil }

func newDaemon(t *testing.T, h harness.Harness) (*Daemon, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	d, err := New(context.Background(), DefaultConfig(), "", t.TempDir(), st, map[string]harness.Harness{"claude": h})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	return d, st
}

func TestHarnessWithoutSteeringGetsOneMessagePerTurn(t *testing.T) {
	h := &simple{sent: make(chan string, 10), events: make(chan harness.Event)}
	d, _ := newDaemon(t, h)
	ctx := context.Background()
	list, err := d.ListAgents(ctx, &pb.ListAgentsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, text := range []string{"one", "two"} {
		resp, err := d.SendMessage(ctx, &pb.SendMessageRequest{RecipientAgentIds: []string{list.Agents[0].Id}, Text: text})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, resp.Message.Id)
	}
	for i, id := range ids {
		if got := <-h.sent; got != id {
			t.Fatalf("sent %s, want %s", got, id)
		}
		if len(h.sent) != 0 {
			t.Fatal("sent a message during a turn")
		}
		h.events <- harness.TurnStarted{}
		h.events <- harness.MessageRead{ID: id}
		h.events <- harness.Thought{Text: "hm"}
		h.events <- harness.Compacted{}
		h.events <- harness.ToolCall{Title: "odd", Input: map[string]any{"x": make(chan int)}}
		h.events <- harness.TurnEnded{Reason: pb.StopReason_STOP_REASON_END_TURN}
		_ = i
	}
	if _, err := d.CompactAgent(ctx, &pb.CompactAgentRequest{AgentId: list.Agents[0].Id}); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "cannot compact") {
		t.Errorf("compacting without support: %v", err)
	}
	// A turn the harness starts by itself counts as running.
	h.events <- harness.TurnStarted{}
	h.events <- harness.Text{Text: "background task finished"}
	h.events <- harness.Text{Text: "."}
	if a, err := d.GetAgent(ctx, &pb.GetAgentRequest{AgentId: list.Agents[0].Id}); err != nil || a.Agent.State != pb.AgentState_AGENT_STATE_RUNNING {
		t.Errorf("agent = %v, %v", a, err)
	}
}

func TestRecoversFromAnUncleanExit(t *testing.T) {
	h := &simple{sent: make(chan string, 10), events: make(chan harness.Event)}
	d, st := newDaemon(t, h)
	ctx := context.Background()
	list, _ := d.ListAgents(ctx, &pb.ListAgentsRequest{})
	m, err := d.SendMessage(ctx, &pb.SendMessageRequest{RecipientAgentIds: []string{list.Agents[0].Id}, Text: "x"})
	if err != nil {
		t.Fatal(err)
	}
	<-h.sent
	// A second daemon opens the store as the first one left it: running, with
	// a message delivered but not read.
	h2 := &simple{sent: make(chan string, 10), events: make(chan harness.Event)}
	d2, err := New(ctx, DefaultConfig(), "", t.TempDir(), st, map[string]harness.Harness{"claude": h2})
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	if got := <-h2.sent; got != m.Message.Id {
		t.Errorf("redelivered %q, want %q", got, m.Message.Id)
	}
	if _, err := New(ctx, DefaultConfig(), "", t.TempDir(), st, nil); err == nil {
		t.Error("started without a default harness")
	}
}

func TestMediaType(t *testing.T) {
	for _, test := range []struct{ name, head, want string }{
		{"shot", "\x89PNG\r\n\x1a\n", "image/png"},
		{"page.png", "<html>", "image/png"}, // Harmless: browsers get nosniff.
		{"page.html", "<html>", "text/html; charset=utf-8"},
		{"x.svg", "<svg>", "image/svg+xml"},
		{"x.avif", "\x00\x00\x00\x20ftypavif", "image/avif"},
		{"README", "hello", "text/plain; charset=utf-8"},
		{"blob", "\x00\x01", "application/octet-stream"},
	} {
		if got := mediaType(test.name, []byte(test.head)); got != test.want {
			t.Errorf("%s is %q, want %q", test.name, got, test.want)
		}
	}
}

func TestTagged(t *testing.T) {
	names := []string{"Project X", "Project X Lead", "Ann", "Zoë"}
	for _, test := range []struct{ text, recipient, want string }{
		{"hello", "Ann", "nobody"},
		{"mail me@example.com or @nobody", "Ann", "nobody"},
		{"@ann, hi", "Ann", "you"},
		{"@Ann", "Zoë", "others"},
		{"@Anna hi", "Ann", "nobody"},
		{"@Project X Lead: status?", "Project X", "others"},
		{"@Project X Lead: status?", "Project X Lead", "you"},
		{"@Ann and @Zoë", "Zoë", "you"},
	} {
		if got := tagged(test.text, test.recipient, names); got != test.want {
			t.Errorf("tagged(%q, %q) = %q, want %q", test.text, test.recipient, got, test.want)
		}
	}
}

func TestMergeLimits(t *testing.T) {
	now := time.Now()
	limit := func(name string, percent float64, resets time.Duration) *pb.AccountLimit {
		return &pb.AccountLimit{Name: name, UsedPercent: percent, ResetTime: timestamppb.New(now.Add(resets))}
	}
	old := &pb.AccountLimits{Limits: []*pb.AccountLimit{
		limit("5 hours", 1, time.Hour), limit("A weekly", 2, time.Hour), limit("B weekly", 3, 0), {Name: "C weekly", UsedPercent: 4}}}
	reported := &pb.AccountLimits{Limits: []*pb.AccountLimit{limit("5 hours", 9, time.Hour), limit("Weekly", 5, time.Hour)}}
	var got []string
	for _, l := range mergeLimits(old, reported, now).Limits {
		got = append(got, l.Name)
	}
	if strings.Join(got, ", ") != "5 hours, Weekly, A weekly, C weekly" || len(reported.Limits) != 2 {
		t.Errorf("merged = %v", got)
	}
	if first := mergeLimits(nil, reported, now); len(first.Limits) != 2 || !first.Limits[0].ReadTime.AsTime().Equal(now) {
		t.Errorf("first = %v", first)
	}
}
