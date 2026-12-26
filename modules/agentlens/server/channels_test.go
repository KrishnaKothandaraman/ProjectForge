package server

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/types/known/timestamppb"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentlens/store"
)

func (e *env) addAgent(id, name string, state pb.AgentState) {
	e.t.Helper()
	e.agentd.add(&pb.Event{Kind: &pb.Event_AgentChanged{AgentChanged: &pb.Agent{Id: id, Name: name, ParentId: "a_chief", State: state}}})
	e.until("the agent to be known", func() bool {
		e.server.mu.Lock()
		defer e.server.mu.Unlock()
		return slices.ContainsFunc(e.server.known, func(a Agent) bool { return a.ID == id && a.State == toAgent(&pb.Agent{State: state}).State })
	})
}

// call sends JSON and decodes the answer into out, unless out is nil.
func (e *env) call(method, path string, in, out any, want int) string {
	e.t.Helper()
	body, _ := json.Marshal(in)
	code, data := e.request(method, path, string(body))
	if code != want {
		e.t.Fatalf("%s %s = %d %s, want %d", method, path, code, data, want)
	}
	if out != nil {
		if err := json.Unmarshal([]byte(data), out); err != nil {
			e.t.Fatal(err)
		}
	}
	return data
}

type object = map[string]any

func TestCreateChannel(t *testing.T) {
	e := start(t)
	e.addAgent("a_2", "Canary", pb.AgentState_AGENT_STATE_IDLE)
	next := e.watch()
	first := next("the first state", func(u update) bool { return u.Type == "state" })
	if first.Channels == nil || first.UnreadThreads == nil {
		t.Errorf("the first state leaves out empty channels or threads: %+v", first)
	}

	var c Channel
	e.call("POST", "/api/channels", object{"name": "#Launch", "members": []string{"a_2"}, "todo": object{"title": "Ship it", "body": "Do the thing."}}, &c, 201)
	if c.Name != "launch" || c.TodoTitle != "Ship it" || !slices.Equal(c.Members, []string{"a_chief", "a_2"}) {
		t.Fatalf("channel = %+v", c)
	}
	if got := next("the new channel", func(u update) bool { return u.Type == "channels" }); len(got.Channels) != 1 || got.Channels[0].ID != c.ID {
		t.Fatalf("update = %+v", got)
	}
	list, err := e.todos.List()
	if err != nil || len(list) != 1 || list[0].ID != c.TodoID {
		t.Fatalf("todos = %+v, %v", list, err)
	}
	if text, err := os.ReadFile(e.todos.Workspace(c.TodoID) + "/IMPLEMENTATION.md"); err != nil || !strings.Contains(string(text), "Do the thing.") {
		t.Errorf("agenda in the workspace = %q, %v", text, err)
	}

	// Refused requests must not leave a todo behind.
	todo := object{"title": "x"}
	for want, bad := range map[string]object{
		"a channel name has": {"name": "two words", "todo": todo},
		"no agent":           {"name": "a", "todo": todo, "members": []string{"a_9"}},
		"needs a title":      {"name": "a", "todo": object{"title": " "}},
		"no such agenda":     {"name": "a", "todoId": "pf999"},
	} {
		if data := e.call("POST", "/api/channels", bad, nil, 400); !strings.Contains(data, want) {
			t.Errorf("error = %s, want %q", data, want)
		}
	}
	e.call("POST", "/api/channels", object{"name": "launch", "todo": todo}, nil, 409)
	e.call("POST", "/api/channels", "text", nil, 400)

	var open []Todo
	e.call("GET", "/api/todos", nil, &open, 200)
	if len(open) != 1 || open[0].Title != "Ship it" || !strings.HasPrefix(open[0].Body, "# Agenda\n") {
		t.Fatalf("open todos = %+v", open)
	}
	var second Channel
	e.call("POST", "/api/channels", object{"name": "again", "todoId": open[0].ID}, &second, 201)
	if !slices.Equal(second.Members, []string{"a_chief"}) || second.TodoID != c.TodoID {
		t.Errorf("channel with an existing agenda = %+v", second)
	}
	e.call("PUT", "/api/channels/"+second.ID, object{"members": []string{"a_2"}}, &second, 200)
	if !slices.Equal(second.Members, []string{"a_chief", "a_2"}) {
		t.Errorf("members = %v", second.Members)
	}
	e.call("PUT", "/api/channels/"+second.ID, object{"members": []string{"a_9"}}, nil, 400)
	e.call("PUT", "/api/channels/"+second.ID, "text", nil, 400)
	e.call("PUT", "/api/channels/c_none", object{}, nil, 404)
}

func (e *env) send(conversation, text, thread string) *store.Message {
	e.t.Helper()
	m := &store.Message{}
	e.call("POST", "/api/conversations/"+conversation+"/messages", object{"text": text, "threadId": thread}, m, 201)
	return m
}

func (e *env) conversation(path string) (messages []*store.Message) {
	e.t.Helper()
	e.call("GET", path, nil, &messages, 200)
	return messages
}

func recipients(m *pb.Message) (ids []string) {
	for _, d := range m.Deliveries {
		ids = append(ids, d.AgentId)
	}
	return ids
}

func TestChannelMessages(t *testing.T) {
	e := start(t)
	e.addAgent("a_2", "Canary", pb.AgentState_AGENT_STATE_IDLE)
	e.addAgent("a_3", "Sleeper", pb.AgentState_AGENT_STATE_STOPPED)
	var c Channel
	e.call("POST", "/api/channels", object{"name": "ops", "members": []string{"a_2", "a_3"}, "todo": object{"title": "Run @Canary"}}, &c, 201)
	path := "/api/conversations/" + c.ID + "/messages"

	first := e.send(c.ID, "@Canary hello", "")
	got := e.accepted(first)
	if got.Context != "#ops" || !slices.Equal(recipients(got), []string{"a_chief", "a_2"}) {
		t.Fatalf("agentd got context %q for %v", got.Context, recipients(got))
	}
	if !strings.Contains(got.Text, "About #ops") || !strings.HasSuffix(got.Text, "\n\n@Canary hello") || strings.Count(got.Text, "@Canary") != 1 {
		t.Errorf("first text = %q", got.Text)
	}
	if !strings.Contains(got.Text, "Address the operator in the same way, as sam.") {
		t.Errorf("the operator's name is missing: %q", got.Text)
	}
	second := e.accepted(e.send(c.ID, "again", ""))
	if second.Text != "again" {
		t.Errorf("the channel was explained twice: %q", second.Text)
	}

	// Only when everyone has read a message is it read.
	status := func(want store.Status) {
		t.Helper()
		e.until(string(want), func() bool { return e.conversation(path)[0].Status == want })
	}
	state := func(agent string, s pb.DeliveryState) {
		e.agentd.add(&pb.Event{Kind: &pb.Event_DeliveryChanged{DeliveryChanged: &pb.DeliveryChanged{
			MessageId: got.Id, Delivery: &pb.Delivery{AgentId: agent, State: s},
		}}})
	}
	state("a_2", pb.DeliveryState_DELIVERY_STATE_READ)
	state("a_chief", pb.DeliveryState_DELIVERY_STATE_DELIVERED)
	status(store.Delivered)
	state("a_chief", pb.DeliveryState_DELIVERY_STATE_READ)
	status(store.Read)

	// An agent answers, and another starts a message in the channel itself.
	e.agentd.reply("m_r", got, "hi all")
	own := func(id, sender, to string) {
		e.agentd.add(&pb.Event{Kind: &pb.Event_MessageCreated{MessageCreated: &pb.Message{
			Id: id, Text: "news", Context: to, CreateTime: timestamppb.Now(),
			Sender:     &pb.Participant{Kind: &pb.Participant_AgentId{AgentId: sender}},
			Deliveries: []*pb.Delivery{{AgentId: "a_chief"}},
		}}})
	}
	own("m_o", "a_2", "#ops")
	own("m_x", "a_9", "#ops") // Not a member, so it stays between the agents.
	e.until("both messages", func() bool { return len(e.conversation(path)) == 4 })
	all := e.conversation(path)
	if all[2].AgentID != "a_chief" || all[3].AgentID != "a_2" || all[3].Text != "news" {
		t.Errorf("messages = %+v %+v", all[2], all[3])
	}
	e.until("the outsider's message", func() bool {
		return len(e.conversation("/api/conversations/"+store.Between("a_9", "a_chief")+"/messages")) == 1
	})

	// Newcomers get the explanation, and nobody left means it cannot be sent.
	e.addAgent("a_3", "Sleeper", pb.AgentState_AGENT_STATE_IDLE)
	if m := e.accepted(e.send(c.ID, "welcome", "")); !strings.Contains(m.Text, "About #ops") {
		t.Errorf("text for a newcomer = %q", m.Text)
	}
	for id, name := range map[string]string{"a_chief": "Fleet Chief", "a_2": "Canary", "a_3": "Sleeper"} {
		e.addAgent(id, name, pb.AgentState_AGENT_STATE_STOPPED)
	}
	lost := e.send(c.ID, "anyone?", "")
	e.until("the message to fail", func() bool {
		m := e.conversation(path)
		last := m[len(m)-1]
		return last.ID == lost.ID && last.Status == store.Failed && last.Error == errNobody.Error()
	})
}

func TestThread(t *testing.T) {
	e := start(t)
	root := e.post("@Fleet Chief " + strings.Repeat("long ", 80))
	e.accepted(root)
	next := e.watch()
	mine := e.send("a_chief", "and this?", root.ID)
	sent := e.accepted(mine)
	if !strings.HasPrefix(sent.Text, "[In the thread of message "+root.ID+" from the operator: \"Fleet Chief long") ||
		!strings.HasSuffix(sent.Text, "…\"]\n\nand this?") || sent.Context != "" {
		t.Errorf("agentd got %q", sent.Text)
	}
	e.agentd.reply("m_t", sent, "yes, this")
	changed := next("the unread thread", func(u update) bool {
		return u.Type == "message" && u.Message.ID == root.ID && u.Message.Thread != nil && u.Message.Thread.Unread
	})
	if changed.Message.Thread.Replies != 2 {
		t.Errorf("thread = %+v", changed.Message.Thread)
	}
	thread := e.conversation("/api/threads/" + root.ID)
	if len(thread) != 3 || thread[0].ID != root.ID {
		t.Fatalf("thread = %+v", thread)
	}
	replies := thread[1:]
	if replies[0].Text != "and this?" || replies[1].Text != "yes, this" {
		t.Fatalf("replies = %+v", replies)
	}
	if main := e.messages(); len(main) != 1 {
		t.Errorf("replies show up in the chat: %+v", main)
	}
	if u := e.watch()("state", func(u update) bool { return u.Type == "state" }); len(u.UnreadThreads) != 1 {
		t.Errorf("unread threads = %+v", u.UnreadThreads)
	}
	e.call("PUT", "/api/threads/"+root.ID+"/read", object{"number": replies[1].Number}, nil, 204)
	next("the thread to be read", func(u update) bool {
		return u.Type == "message" && u.Message.ID == root.ID && !u.Message.Thread.Unread
	})
	e.call("PUT", "/api/threads/"+root.ID+"/read", "text", nil, 400)

	// A thread about an agent's message names that agent.
	e.agentd.reply("m_u", e.accepted(root), "an answer")
	e.until("the answer", func() bool { return len(e.messages()) == 2 })
	if m := e.accepted(e.send("a_chief", "why?", "m_u")); !strings.HasPrefix(m.Text, `[In the thread of message m_u from Fleet Chief: "an answer"]`) {
		t.Errorf("agentd got %q", m.Text)
	}
	for _, id := range []string{"nope", mine.ID} {
		e.call("POST", "/api/conversations/a_chief/messages", object{"text": "x", "threadId": id}, nil, 400)
	}
}

func TestChannelsWithoutDatabase(t *testing.T) {
	e := start(t)
	e.store.Close()
	for _, r := range [][3]string{
		{"GET", "/api/threads/x", ""},
		{"PUT", "/api/threads/x/read", `{}`},
		{"POST", "/api/channels", `{"name":"a","todo":{"title":"x"}}`},
		{"PUT", "/api/channels/x", `{}`},
	} {
		if code, data := e.request(r[0], r[1], r[2]); code != 500 {
			t.Errorf("%s %s = %d %s", r[0], r[1], code, data)
		}
	}
}
