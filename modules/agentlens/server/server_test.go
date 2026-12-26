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
	"os"
	"path/filepath"
	"slices"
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
	"projectforge/modules/todos"
)

// fakeAgentd keeps a log of events like agentd does. Tests add to it.
type fakeAgentd struct {
	pb.UnimplementedAgentServiceServer
	mu      sync.Mutex
	changed *sync.Cond
	root    string
	dir     string // For pictures.
	events  []*pb.Event
	byKey   map[string]*pb.Message
	refuse  error
	loseAck bool // Accept a message, then fail the call.
	limits  *pb.AccountLimits
	old     bool        // Does not know about limits.
	agents  []*pb.Agent // Further ones that it has from the start.
	extra   map[string]string
	shared  []string
}

func newFakeAgentd() *fakeAgentd {
	f := &fakeAgentd{root: "a_chief", byKey: map[string]*pb.Message{}, extra: map[string]string{}}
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
	return &pb.ListAgentsResponse{Agents: append([]*pb.Agent{{Id: f.root, Name: "Fleet Chief", State: pb.AgentState_AGENT_STATE_IDLE}}, f.agents...)}, nil
}

func (f *fakeAgentd) GetAccountLimits(ctx context.Context, req *pb.GetAccountLimitsRequest) (*pb.GetAccountLimitsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.old {
		return f.UnimplementedAgentServiceServer.GetAccountLimits(ctx, req)
	}
	return &pb.GetAccountLimitsResponse{Limits: f.limits}, nil
}

func (f *fakeAgentd) UpdateAgent(_ context.Context, req *pb.UpdateAgentRequest) (*pb.UpdateAgentResponse, error) {
	if req.ExtraInstructions != nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.extra[req.AgentId] = *req.ExtraInstructions
		return &pb.UpdateAgentResponse{}, nil
	}
	changed := &pb.Agent{Id: req.AgentId, Name: req.GetName(), Config: &pb.AgentConfig{BudgetUsd: req.BudgetUsd}, Usage: &pb.Usage{CostUsd: 3}}
	if req.ResetSpent {
		changed.CostUsdAtReset = 2.5
	}
	a, err := f.change(changed)
	return &pb.UpdateAgentResponse{Agent: a}, err
}

func (f *fakeAgentd) SetSharedInstructions(_ context.Context, req *pb.SetSharedInstructionsRequest) (*pb.SetSharedInstructionsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shared = append(f.shared, req.Text)
	return &pb.SetSharedInstructionsResponse{}, nil
}

func (f *fakeAgentd) SetPicture(_ context.Context, req *pb.SetPictureRequest) (*pb.SetPictureResponse, error) {
	path := filepath.Join(f.dir, "new.png")
	if err := os.WriteFile(path, req.GetData(), 0o600); err != nil {
		return nil, err
	}
	a, err := f.change(&pb.Agent{Id: req.AgentId, Picture: &pb.Picture{Id: "p_" + string(req.GetData()), Type: "image/png", Path: path}})
	return &pb.SetPictureResponse{Agent: a}, err
}

func (f *fakeAgentd) change(a *pb.Agent) (*pb.Agent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refuse != nil {
		return nil, f.refuse
	}
	f.addLocked(&pb.Event{Kind: &pb.Event_AgentChanged{AgentChanged: a}})
	return a, nil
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
			Id: fmt.Sprintf("m_%s_%d", f.root, len(f.byKey)), Text: req.Text, Metadata: req.Metadata, Context: req.Context, CreateTime: timestamppb.Now(),
			Sender: &pb.Participant{Kind: &pb.Participant_Client{Client: req.Client}},
		}
		for _, id := range req.RecipientAgentIds {
			m.Deliveries = append(m.Deliveries, &pb.Delivery{AgentId: id, State: pb.DeliveryState_DELIVERY_STATE_QUEUED})
		}
		for i, path := range req.Files {
			data, err := os.ReadFile(path)
			if err != nil {
				return nil, status.Error(codes.NotFound, err.Error())
			}
			m.Attachments = append(m.Attachments, &pb.Attachment{Id: fmt.Sprintf("%s_f%d", m.Id, i), Name: filepath.Base(path), Path: path, Size: int64(len(data))})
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
	tasks  *fakeSchedules
	store  *store.Store
	server *Server
	todos  todos.Home
	url    string
	grpc   *grpc.Server
	listen func()
}

func start(t *testing.T) *env {
	t.Helper()
	return startWith(t, newFakeAgentd())
}

func startWith(t *testing.T, agentd *fakeAgentd) *env {
	t.Helper()
	agentd.dir = t.TempDir()
	st, err := store.Open(filepath.Join(t.TempDir(), "lens.db"))
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, agentd: agentd, tasks: &fakeSchedules{}, store: st, todos: todos.At(filepath.Join(t.TempDir(), "todos"))}
	var mu sync.Mutex
	var listener *bufconn.Listener
	e.listen = func() {
		mu.Lock()
		defer mu.Unlock()
		listener = bufconn.Listen(1 << 20)
		e.grpc = grpc.NewServer()
		pb.RegisterAgentServiceServer(e.grpc, e.agentd)
		pb.RegisterScheduleServiceServer(e.grpc, e.tasks)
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
	e.server = New(ctx, st, pb.NewAgentServiceClient(conn), pb.NewScheduleServiceClient(conn), fstest.MapFS{"index.html": {Data: []byte("the app")}}, e.todos, "sam")
	e.server.retry = 20 * time.Millisecond
	web := httptest.NewServer(e.server.Handler())
	e.url = web.URL
	e.server.URL = web.URL
	done := make(chan struct{})
	go func() { e.server.Run(ctx); close(done) }()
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
	if !slices.Contains(header, "Origin") {
		req.Header.Set("Sec-Fetch-Site", "same-origin") // As a browser does.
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

func TestChatsBetweenAgents(t *testing.T) {
	e := start(t)
	say := func(id, from string, to ...string) {
		m := &pb.Message{Id: id, Text: id, CreateTime: timestamppb.Now(), Sender: &pb.Participant{Kind: &pb.Participant_AgentId{AgentId: from}}}
		for _, agent := range to {
			m.Deliveries = append(m.Deliveries, &pb.Delivery{AgentId: agent})
		}
		e.agentd.add(&pb.Event{Kind: &pb.Event_MessageCreated{MessageCreated: m}})
	}
	e.agentd.add(&pb.Event{Kind: &pb.Event_AgentChanged{AgentChanged: &pb.Agent{Id: "a_2", Name: "Canary"}}})
	say("m_1", "a_chief", "a_2", "a_3")
	say("m_2", "a_2", "a_chief")
	e.agentd.add(&pb.Event{Kind: &pb.Event_AgentDeletedId{AgentDeletedId: "a_2"}})
	next := e.watch()
	next("the deletion", func(u update) bool { return len(u.Agents) == 2 && u.Agents[1].Deleted })

	pair, other := store.Between("a_chief", "a_2"), store.Between("a_chief", "a_3")
	e.until("all messages", func() bool {
		stored, err := e.store.Messages(context.Background(), pair, 0, 10)
		return err == nil && len(stored) == 2
	})
	e.watch()("both chats", func(u update) bool { return u.Type == "state" && slices.Equal(u.Chats, []string{pair, other}) })
	for chat, want := range map[string]int{pair: 2, other: 1} {
		if got, err := e.store.Messages(context.Background(), chat, 0, 10); err != nil || len(got) != want || got[0].AgentID != "a_chief" {
			t.Errorf("messages in %s = %v, %v", chat, got, err)
		}
	}
	for _, id := range []string{"a_2", pair} {
		resp, err := http.Post(e.url+"/api/conversations/"+id+"/messages", "application/json", strings.NewReader(`{"text":"hi"}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("sending to %s = %d", id, resp.StatusCode)
		}
	}
}

func TestProfiles(t *testing.T) {
	e := start(t)
	path := filepath.Join(t.TempDir(), "fox.png")
	if err := os.WriteFile(path, []byte("fox"), 0o600); err != nil {
		t.Fatal(err)
	}
	add := func(id, mediaType, path string) {
		e.agentd.add(&pb.Event{Kind: &pb.Event_AgentChanged{AgentChanged: &pb.Agent{
			Id: id, Picture: &pb.Picture{Id: "p_1", Type: mediaType, Path: path}}}})
	}
	add("a_fox", "image/png", path)
	add("a_svg", "image/svg+xml", path)
	add("a_lost", "image/png", path+"x")
	e.agentd.add(&pb.Event{Kind: &pb.Event_AgentChanged{AgentChanged: &pb.Agent{Id: "a_old"}}})
	e.agentd.add(&pb.Event{Kind: &pb.Event_AgentDeletedId{AgentDeletedId: "a_lost"}})
	e.until("the agents", func() bool {
		return e.server.isKnown("a_old") && !e.server.isKnown("a_lost")
	})

	for target, want := range map[string]struct {
		status int
		cache  string
	}{
		"a_fox/picture?v=p_1": {200, "private, max-age=31536000, immutable"},
		"a_fox/picture?v=p_0": {200, "no-cache"},
		"a_svg/picture":       {404, ""},
		"a_lost/picture":      {404, ""},
		"a_old/picture":       {404, ""},
		"nobody/picture":      {404, ""},
	} {
		resp, err := http.Get(e.url + "/api/agents/" + target)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want.status || resp.Header.Get("Cache-Control") != want.cache {
			t.Errorf("%s = %d %v", target, resp.StatusCode, resp.Header)
		}
	}

	check := func(method, target, body string, wantStatus int, want string) {
		t.Helper()
		if status, got := e.request(method, "/api/agents/"+target, body); status != wantStatus || !strings.Contains(got, want) {
			t.Errorf("%s %s = %d %s; want %d %s", method, target, status, got, wantStatus, want)
		}
	}
	check("PATCH", "a_fox", `{"name":"Wolf"}`, 200, `"name":"Wolf"`)
	check("PATCH", "a_fox", `{"personality":"Dry wit"}`, 200, `"personality":"Dry wit"`)
	check("PATCH", "a_fox", `{"personality":""}`, 200, `"personality":""`)
	check("PATCH", "a_fox", `{"budgetUsd":30.5}`, 200, `"budgetUsd":30.5`)
	check("PATCH", "a_fox", `{"budgetUsd":30.5}`, 200, `"costUsd":3,"spentUsd":3`)
	check("PATCH", "a_fox", `{"resetSpent":true}`, 200, `"costUsd":3,"spentUsd":0.5`)
	for _, bad := range []string{`{}`, `{"resetSpent":false}`, `{"resetSpent":1}`, `{"budgetUsd":null}`, `{"budgetUsd":"30"}`, `{"budgetUsd":NaN}`, `{"budgetUsd":1e999}`} {
		check("PATCH", "a_fox", bad, 400, `"error"`)
	}
	check("PATCH", "a_fox", `{"name":"Fox","personality":"Dry"}`, 200, `"personality":"Dry"`)
	check("PATCH", "a_fox", `{"personality":"`+strings.Repeat("x", maxAbout+1)+`"}`, 400, "10000")
	if status, _ := e.request("PATCH", "/api/agents/a_fox", `{"personality":"x"}`, "Sec-Fetch-Site", ""); status != 403 {
		t.Errorf("a change by an agent = %d", status)
	}
	check("PATCH", "a_lost", `{"personality":""}`, 404, `"error"`)
	check("PUT", "a_fox/picture", "new", 200, `"picture":"/api/agents/a_fox/picture?v=p_new"`)
	check("PUT", "a_fox/picture", "", 400, `"error"`)
	check("PUT", "a_fox/picture", strings.Repeat("x", maxPictureSize+1), 400, "2 MB")
	check("PUT", "a_lost/picture", "new", 404, `"error"`)
	for code, want := range map[codes.Code]int{codes.InvalidArgument: 400, codes.AlreadyExists: 409, codes.NotFound: 404, codes.Unavailable: 502} {
		e.agentd.mu.Lock()
		e.agentd.refuse = status.Error(code, "no")
		e.agentd.mu.Unlock()
		check("PUT", "a_fox/picture", "new", want, `"error"`)
	}
}

func TestAttachments(t *testing.T) {
	e := start(t)
	dir := t.TempDir()
	m := &pb.Message{Id: "m_1", Text: "look", CreateTime: timestamppb.Now(),
		Sender:     &pb.Participant{Kind: &pb.Participant_AgentId{AgentId: "a_chief"}},
		Deliveries: []*pb.Delivery{{AgentId: "a_2"}}}
	for _, f := range []*pb.Attachment{
		{Id: "f_png", Name: "shot.png", Type: "image/png"},
		{Id: "f_svg", Name: "dräw \"1\".svg", Type: "image/svg+xml"},
		{Id: "f_html", Name: "page.html", Type: "text/html; charset=utf-8"},
		{Id: "f_gone", Name: "gone.png", Type: "image/png"},
	} {
		f.Path, f.Size = filepath.Join(dir, f.Id), 5
		if f.Id != "f_gone" {
			if err := os.WriteFile(f.Path, []byte("bytes"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		m.Attachments = append(m.Attachments, f)
	}
	e.agentd.add(&pb.Event{Kind: &pb.Event_MessageCreated{MessageCreated: m}})
	chat := store.Between("a_chief", "a_2")
	e.until("the message", func() bool {
		stored, err := e.store.Messages(context.Background(), chat, 0, 10)
		return err == nil && len(stored) == 1 && len(stored[0].Attachments) == 4
	})
	status, body := e.request("GET", "/api/conversations/"+chat+"/messages", "")
	if status != http.StatusOK || strings.Contains(body, dir) || !strings.Contains(body, `{"id":"f_png","name":"shot.png","type":"image/png","size":5}`) {
		t.Errorf("messages = %d %s", status, body)
	}

	for id, disposition := range map[string]string{
		"f_png": "", "f_svg": "attachment; filename*=utf-8''dr%C3%A4w%20%221%22.svg", "f_html": "attachment; filename=page.html",
	} {
		resp, err := http.Get(e.url + "/api/attachments/" + id)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		h := resp.Header
		if resp.StatusCode != http.StatusOK || string(body) != "bytes" || h.Get("Content-Disposition") != disposition ||
			h.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(h.Get("Cache-Control"), "immutable") {
			t.Errorf("%s = %d %q %v", id, resp.StatusCode, body, h)
		}
	}
	for _, id := range []string{"f_gone", "nope", "..%2Ff_png"} {
		if status, _ := e.request("GET", "/api/attachments/"+id, ""); status != http.StatusNotFound {
			t.Errorf("%s = %d", id, status)
		}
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

func TestContextAndLimits(t *testing.T) {
	e := start(t)
	e.until("connection", func() bool { e.server.mu.Lock(); defer e.server.mu.Unlock(); return e.server.connected })
	next := e.watch()
	first := next("the state", func(u update) bool { return u.Type == "state" })
	if first.Limits == nil || len(first.Limits) != 0 {
		t.Errorf("unknown limits = %v", first.Limits)
	}
	since := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	for _, running := range []bool{false, true} {
		e.agentd.add(&pb.Event{Kind: &pb.Event_AgentChanged{AgentChanged: &pb.Agent{Id: "a_chief", Compaction: &pb.CompactionStatus{Running: running, Since: timestamppb.New(since)}}}})
		want := Compacting{Status: map[bool]string{false: "queued", true: "running"}[running], Since: since}
		next("the compaction", func(u update) bool {
			return u.Type == "agents" && u.Agents[0].Compacting != nil && *u.Agents[0].Compacting == want
		})
	}
	e.agentd.add(&pb.Event{Kind: &pb.Event_AgentChanged{AgentChanged: &pb.Agent{Id: "a_chief", ContextTokens: 5, ContextWindow: 9}}})
	next("the context", func(u update) bool {
		return u.Type == "agents" && u.Limits == nil && u.Agents[0].Compacting == nil && u.Agents[0].ContextTokens == 5 && u.Agents[0].ContextWindow == 9
	})

	for _, c := range []struct{ compact, context, want int64 }{{200, 0, 200}, {200, 1000, 200}, {300, 200, 200}, {0, 1000, 0}} {
		e.agentd.add(&pb.Event{Kind: &pb.Event_AgentChanged{AgentChanged: &pb.Agent{
			Id: "a_chief", ContextWindow: c.context, Config: &pb.AgentConfig{AutoCompactTokens: &c.compact}}}})
		if got := next("the window", func(u update) bool { return u.Type == "agents" }).Agents[0].CompactWindow; got != c.want {
			t.Errorf("compact window for %+v = %d", c, got)
		}
	}

	resets := time.Date(2026, 12, 26, 20, 0, 0, 0, time.UTC)
	reported := &pb.AccountLimits{Limits: []*pb.AccountLimit{
		{Name: "5 hours", UsedPercent: 42.5, ResetTime: timestamppb.New(resets), ReadTime: timestamppb.New(resets.Add(-time.Hour))}, {Name: "Weekly"}}}
	e.agentd.add(&pb.Event{Kind: &pb.Event_AccountLimitsChanged{AccountLimitsChanged: reported}})
	want := `[{"name":"5 hours","usedPercent":42.5,"resetsAt":"2026-12-26T20:00:00Z","readAt":"2026-12-26T19:00:00Z"},{"name":"Weekly","usedPercent":0}]`
	check := func(u update) {
		t.Helper()
		if got, _ := json.Marshal(u.Limits); string(got) != want || !u.Connected {
			t.Errorf("limits = %s, connected = %v", got, u.Connected)
		}
	}
	check(next("the limits", func(u update) bool { return u.Type == "limits" }))
	check(e.watch()("the state", func(u update) bool { return u.Type == "state" }))

	// They are read again after a reconnect. An older agentd has none.
	reconnect := func(old bool) update {
		e.agentd.mu.Lock()
		e.agentd.limits, e.agentd.old = reported, old
		e.agentd.mu.Unlock()
		e.grpc.Stop()
		next("the loss", func(u update) bool { return !u.Connected })
		e.listen()
		return next("the new state", func(u update) bool { return u.Type == "state" && u.Connected })
	}
	check(reconnect(false))
	if u := reconnect(true); len(u.Limits) != 0 {
		t.Errorf("limits from an old agentd = %v", u.Limits)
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
	next("deletion", func(u update) bool { return u.Type == "agents" && len(u.Agents) == 2 && u.Agents[1].Deleted })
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
