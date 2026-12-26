package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentlens/store"
)

// fakeAgentd keeps a log of events like agentd does. Tests add to it.
type fakeAgentd struct {
	pb.UnimplementedAgentServiceServer
	mu      sync.Mutex
	changed *sync.Cond
	root    string
	events  []*pb.Event
	byKey   map[string]*pb.Message
	refuse  error
	loseAck bool // Accept a message, then fail the call.
}

func newFakeAgentd() *fakeAgentd {
	f := &fakeAgentd{root: "a_chief", byKey: map[string]*pb.Message{}}
	f.changed = sync.NewCond(&f.mu)
	return f
}

func (f *fakeAgentd) add(e *pb.Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addLocked(e)
}

func (f *fakeAgentd) addLocked(e *pb.Event) {
	e.Sequence = int64(len(f.events) + 1)
	f.events = append(f.events, e)
	f.changed.Broadcast()
}

func (f *fakeAgentd) ListAgents(context.Context, *pb.ListAgentsRequest) (*pb.ListAgentsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &pb.ListAgentsResponse{Agents: []*pb.Agent{{Id: f.root, Name: "Fleet Chief", State: pb.AgentState_AGENT_STATE_IDLE}}}, nil
}

func (f *fakeAgentd) SendMessage(_ context.Context, req *pb.SendMessageRequest) (*pb.SendMessageResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refuse != nil {
		return nil, f.refuse
	}
	m := f.byKey[req.IdempotencyKey]
	if m == nil {
		m = &pb.Message{
			Id: fmt.Sprintf("m_%s_%d", f.root, len(f.byKey)), Text: req.Text, Metadata: req.Metadata, CreateTime: timestamppb.Now(),
			Sender: &pb.Participant{Kind: &pb.Participant_Client{Client: req.Client}},
		}
		f.byKey[req.IdempotencyKey] = m
		f.addLocked(&pb.Event{Kind: &pb.Event_MessageCreated{MessageCreated: m}})
	}
	if f.loseAck {
		f.loseAck = false
		return nil, status.Error(codes.Unavailable, "gone")
	}
	return &pb.SendMessageResponse{Message: m}, nil
}

func (f *fakeAgentd) WatchEvents(req *pb.WatchEventsRequest, stream grpc.ServerStreamingServer[pb.WatchEventsResponse]) error {
	stop := context.AfterFunc(stream.Context(), func() { f.mu.Lock(); f.changed.Broadcast(); f.mu.Unlock() })
	defer stop()
	f.mu.Lock()
	defer f.mu.Unlock()
	next := int(req.AfterSequence)
	if req.LiveOnly {
		next = len(f.events)
	}
	stream.SendHeader(nil)
	for {
		for ; next < len(f.events); next++ {
			if e := f.events[next]; req.IncludeSessionUpdates || e.GetSessionUpdate() == nil {
				if err := stream.Send(&pb.WatchEventsResponse{Event: e}); err != nil {
					return err
				}
			}
		}
		if stream.Context().Err() != nil {
			return nil
		}
		f.changed.Wait()
	}
}

func (f *fakeAgentd) deliver(m *pb.Message, state pb.DeliveryState) {
	f.add(&pb.Event{Kind: &pb.Event_DeliveryChanged{DeliveryChanged: &pb.DeliveryChanged{
		MessageId: m.Id, Delivery: &pb.Delivery{AgentId: f.root, State: state},
	}}})
}

func (f *fakeAgentd) reply(id string, to *pb.Message, text string) {
	f.add(&pb.Event{Kind: &pb.Event_MessageCreated{MessageCreated: &pb.Message{
		Id: id, Text: text, InReplyTo: to.Id, Metadata: to.Metadata, CreateTime: timestamppb.Now(),
		Sender: &pb.Participant{Kind: &pb.Participant_AgentId{AgentId: f.root}},
	}}})
}

func (f *fakeAgentd) update(u *pb.SessionUpdate) {
	u.AgentId = f.root
	f.add(&pb.Event{Kind: &pb.Event_SessionUpdate{SessionUpdate: u}})
}

type env struct {
	t      *testing.T
	agentd *fakeAgentd
	store  *store.Store
	server *Server
	url    string
	grpc   *grpc.Server
	listen func()
}

func start(t *testing.T) *env {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "lens.db"))
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, agentd: newFakeAgentd(), store: st}
	var mu sync.Mutex
	var listener *bufconn.Listener
	e.listen = func() {
		mu.Lock()
		defer mu.Unlock()
		listener = bufconn.Listen(1 << 20)
		e.grpc = grpc.NewServer()
		pb.RegisterAgentServiceServer(e.grpc, e.agentd)
		go e.grpc.Serve(listener)
	}
	e.listen()
	conn, err := grpc.NewClient("passthrough:agentd", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			mu.Lock()
			defer mu.Unlock()
			return listener.DialContext(ctx)
		}))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.server = New(ctx, st, pb.NewAgentServiceClient(conn), fstest.MapFS{"index.html": {Data: []byte("the app")}})
	e.server.retry = 20 * time.Millisecond
	done := make(chan struct{})
	go func() { e.server.Run(ctx); close(done) }()
	web := httptest.NewServer(e.server.Handler())
	e.url = web.URL
	t.Cleanup(func() {
		cancel()
		<-done
		web.Close()
		conn.Close()
		e.grpc.Stop()
		st.Close()
	})
	e.until("connection", func() bool { return e.server.isKnown("a_chief") })
	return e
}

func (e *env) until(what string, ok func() bool) {
	e.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (e *env) request(method, path, body string, header ...string) (int, string) {
	e.t.Helper()
	req, err := http.NewRequest(method, e.url+path, strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
		if header[i] == "Host" {
			req.Host = header[i+1]
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

func (e *env) post(text string) *store.Message {
	e.t.Helper()
	body, _ := json.Marshal(map[string]string{"text": text})
	code, data := e.request("POST", "/api/conversations/a_chief/messages", string(body))
	m := &store.Message{}
	if err := json.Unmarshal([]byte(data), m); code != 201 || err != nil {
		e.t.Fatalf("post = %d %s", code, data)
	}
	return m
}

func (e *env) messages() (messages []*store.Message) {
	e.t.Helper()
	_, data := e.request("GET", "/api/conversations/a_chief/messages", "")
	if err := json.Unmarshal([]byte(data), &messages); err != nil {
		e.t.Fatal(err)
	}
	return messages
}

func (e *env) untilStatus(id string, want store.Status) {
	e.t.Helper()
	e.until(string(want), func() bool {
		for _, m := range e.messages() {
			if m.ID == id {
				return m.Status == want
			}
		}
		return false
	})
}

// accepted returns agentd's copy of our message.
func (e *env) accepted(m *store.Message) (got *pb.Message) {
	e.t.Helper()
	e.until("agentd to have the message", func() bool {
		e.agentd.mu.Lock()
		defer e.agentd.mu.Unlock()
		got = e.agentd.byKey[m.ID]
		return got != nil
	})
	return got
}

func TestChat(t *testing.T) {
	e := start(t)
	m := e.post("hello")
	if m.Status != store.Pending {
		t.Errorf("status = %s", m.Status)
	}
	e.untilStatus(m.ID, store.Sent)
	got := e.accepted(m)
	e.agentd.deliver(got, pb.DeliveryState_DELIVERY_STATE_DELIVERED)
	e.untilStatus(m.ID, store.Delivered)
	e.agentd.deliver(got, pb.DeliveryState_DELIVERY_STATE_READ)
	e.untilStatus(m.ID, store.Read)
	e.agentd.reply("m_r", got, "hi there")
	e.until("the reply", func() bool { return len(e.messages()) == 2 })
	if r := e.messages()[1]; r.Text != "hi there" || r.AgentID != "a_chief" || r.Status != "" {
		t.Errorf("reply = %+v", r)
	}
}

func TestIgnoresOtherMessages(t *testing.T) {
	e := start(t)
	e.agentd.reply("m_x", &pb.Message{Id: "m_other"}, "agents among themselves")
	e.agentd.deliver(&pb.Message{Id: "m_x"}, pb.DeliveryState_DELIVERY_STATE_READ)
	m := e.post("mine")
	e.untilStatus(m.ID, store.Sent)
	if got := e.messages(); len(got) != 1 {
		t.Errorf("messages = %v", got)
	}
}

func TestOutageLosesNothing(t *testing.T) {
	e := start(t)
	first := e.post("first")
	e.untilStatus(first.ID, store.Sent)
	e.grpc.Stop()
	e.until("disconnect", func() bool { e.server.mu.Lock(); defer e.server.mu.Unlock(); return !e.server.connected })
	second := e.post("second") // Stored while agentd is away.
	e.agentd.reply("m_r", e.accepted(first), "while you were out")
	e.listen()
	e.untilStatus(second.ID, store.Sent)
	e.until("the missed reply", func() bool { return len(e.messages()) == 3 })
}

func TestLostAnswerDoesNotSendTwice(t *testing.T) {
	e := start(t)
	e.agentd.mu.Lock()
	e.agentd.loseAck = true
	e.agentd.mu.Unlock()
	m := e.post("once")
	e.untilStatus(m.ID, store.Sent)
	if n := len(e.agentd.byKey); n != 1 {
		t.Errorf("agentd has %d messages", n)
	}
}

func TestRefusedMessageFails(t *testing.T) {
	e := start(t)
	e.agentd.mu.Lock()
	e.agentd.refuse = status.Error(codes.FailedPrecondition, `"Fleet Chief" is stopped (budget)`)
	e.agentd.mu.Unlock()
	m := e.post("hello?")
	e.untilStatus(m.ID, store.Failed)
	if got := e.messages()[0]; !strings.Contains(got.Error, "is stopped") {
		t.Errorf("message = %+v", got)
	}
}

func TestNewAgentdDatabaseStartsOver(t *testing.T) {
	e := start(t)
	for range 3 {
		m := e.post("x")
		e.untilStatus(m.ID, store.Sent)
	}
	e.grpc.Stop()
	fresh := newFakeAgentd()
	fresh.root = "a_new"
	e.agentd = fresh
	e.listen()
	e.until("the new root", func() bool { return e.server.isKnown("a_new") })
	code, _ := e.request("POST", "/api/conversations/a_new/messages", `{"text":"hi"}`)
	if code != 201 {
		t.Fatal(code)
	}
	// Its events restart at 1, before our old position.
	e.until("a status", func() bool {
		messages, err := e.store.Messages(context.Background(), "a_new", 0, 10)
		return err == nil && messages[0].Status == store.Sent
	})
}

// watch reads updates until ok accepts one.
func (e *env) watch() func(what string, ok func(update) bool) update {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	req, _ := http.NewRequestWithContext(ctx, "GET", e.url+"/api/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { cancel(); resp.Body.Close() })
	lines := bufio.NewScanner(resp.Body)
	return func(what string, ok func(update) bool) update {
		e.t.Helper()
		for lines.Scan() {
			var u update
			if data, found := strings.CutPrefix(lines.Text(), "data: "); found {
				if err := json.Unmarshal([]byte(data), &u); err != nil {
					e.t.Fatal(err)
				}
				if ok(u) {
					return u
				}
			}
		}
		e.t.Fatalf("stream ended before %s", what)
		return update{}
	}
}

func TestEventStream(t *testing.T) {
	e := start(t)
	next := e.watch()
	next("connected state", func(u update) bool { return u.Connected && len(u.Agents) == 1 && u.Agents[0].State == "idle" })

	e.agentd.add(&pb.Event{Kind: &pb.Event_AgentChanged{AgentChanged: &pb.Agent{Id: "a_chief", Name: "Fleet Chief", State: pb.AgentState_AGENT_STATE_RUNNING}}})
	next("running", func(u update) bool { return u.Type == "agents" && u.Agents[0].State == "running" })
	e.agentd.add(&pb.Event{Kind: &pb.Event_AgentChanged{AgentChanged: &pb.Agent{Id: "a_2", Name: "Lead"}}})
	next("new agent", func(u update) bool { return len(u.Agents) == 2 })

	e.agentd.update(&pb.SessionUpdate{Kind: &pb.SessionUpdate_TurnStarted{TurnStarted: &pb.TurnStarted{}}})
	input := &pb.ToolCall{Title: "Bash"}
	input.Input = mustStruct(t, map[string]any{"command": "ls"})
	e.agentd.update(&pb.SessionUpdate{Kind: &pb.SessionUpdate_ToolCall{ToolCall: input}})
	e.agentd.update(&pb.SessionUpdate{Kind: &pb.SessionUpdate_Compaction{Compaction: &pb.Compaction{}}})
	e.agentd.update(&pb.SessionUpdate{Kind: &pb.SessionUpdate_AgentMessageChunk{AgentMessageChunk: &pb.TextChunk{Text: strings.Repeat("é", 3000)}}})
	e.agentd.update(&pb.SessionUpdate{Kind: &pb.SessionUpdate_TurnEnded{TurnEnded: &pb.TurnEnded{StopReason: pb.StopReason_STOP_REASON_ERROR, Error: "usage limit"}}})
	u := next("steps", func(u update) bool { return len(u.Steps["a_chief"]) == 3 })
	steps := u.Steps["a_chief"]
	if steps[0] != (Step{"tool", "Bash: ls"}) || len([]rune(steps[1].Text)) != 2001 || steps[2] != (Step{"error", "usage limit"}) {
		t.Errorf("steps = %v", steps)
	}
	for range maxSteps + 5 {
		e.agentd.update(&pb.SessionUpdate{Kind: &pb.SessionUpdate_AgentMessageChunk{AgentMessageChunk: &pb.TextChunk{Text: "x"}}})
	}
	next("a full list", func(u update) bool {
		return len(u.Steps["a_chief"]) == maxSteps && u.Steps["a_chief"][0].Kind == "text"
	})
	e.agentd.update(&pb.SessionUpdate{Kind: &pb.SessionUpdate_TurnStarted{TurnStarted: &pb.TurnStarted{}}})
	next("a cleared list", func(u update) bool { return u.Type == "steps" && len(u.Steps["a_chief"]) == 0 })
	e.agentd.update(&pb.SessionUpdate{Kind: &pb.SessionUpdate_TurnEnded{TurnEnded: &pb.TurnEnded{StopReason: pb.StopReason_STOP_REASON_END_TURN}}})

	e.agentd.add(&pb.Event{Kind: &pb.Event_AgentDeletedId{AgentDeletedId: "a_2"}})
	next("deletion", func(u update) bool { return u.Type == "agents" && len(u.Agents) == 1 })
	m := e.post("hey")
	next("the message", func(u update) bool { return u.Message != nil && u.Message.ID == m.ID && u.Message.Status == store.Sent })
	e.grpc.Stop()
	next("disconnect", func(u update) bool { return u.Type == "state" && !u.Connected })
}

func TestSlowBrowserIsDropped(t *testing.T) {
	e := start(t)
	queue := make(chan []byte, 1)
	e.server.mu.Lock()
	e.server.clients[queue] = true
	e.server.publish(update{Type: "agents"})
	e.server.publish(update{Type: "agents"})
	_, there := e.server.clients[queue]
	e.server.mu.Unlock()
	<-queue
	if _, open := <-queue; open || there {
		t.Error("the slow browser was kept")
	}
}

func TestRequestChecks(t *testing.T) {
	e := start(t)
	const path = "/api/conversations/a_chief/messages"
	check := func(want int, method, path, body string, header ...string) {
		t.Helper()
		if code, data := e.request(method, path, body, header...); code != want {
			t.Errorf("%s %s %v = %d %s, want %d", method, path, header, code, data, want)
		}
	}
	check(400, "POST", path, `nonsense`)
	check(400, "POST", path, `{"text":"  "}`)
	check(400, "POST", path, `{"text":"`+strings.Repeat("x", maxText+1)+`"}`)
	check(404, "POST", "/api/conversations/nobody/messages", `{"text":"x"}`)
	check(400, "GET", path+"?before=x", "")
	check(200, "GET", path+"?before=5", "")
	check(200, "GET", "/", "")
	check(200, "GET", "/", "", "Host", "localhost:7717")
	check(200, "GET", "/", "", "Host", "[::1]")
	// A website the user visits, directly or by pointing its name here.
	check(403, "GET", path, "", "Host", "evil.example")
	check(403, "POST", path, `{"text":"x"}`, "Origin", "https://evil.example")
	check(403, "POST", path, `{"text":"x"}`, "Sec-Fetch-Site", "cross-site")

	e.server.static = fstest.MapFS{}
	check(503, "GET", "/", "")
	e.store.Close()
	check(500, "GET", path, "")
	check(500, "POST", path, `{"text":"x"}`)
}

func mustStruct(t *testing.T, fields map[string]any) *structpb.Struct {
	t.Helper()
	s, err := structpb.NewStruct(fields)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
