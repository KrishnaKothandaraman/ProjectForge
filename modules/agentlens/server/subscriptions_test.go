package server

import (
	"slices"
	"strings"
	"testing"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentlens/store"
)

func TestUnsubscribe(t *testing.T) {
	e := start(t)
	e.addAgent("a_2", "Canary", pb.AgentState_AGENT_STATE_IDLE)
	e.addAgent("a_9", "Outsider", pb.AgentState_AGENT_STATE_IDLE)
	var c Channel
	e.call("POST", "/api/channels", object{"name": "ops", "members": []string{"a_2"}, "todo": object{"title": "Run"}}, &c, 201)
	root := e.send(c.ID, "hello", "")
	if text := e.accepted(root).Text; !strings.Contains(text, e.url+"/api/subscriptions/THREAD_ID/$AGENTD_AGENT_ID") || !strings.Contains(text, "the ID is "+c.ID) {
		t.Errorf("the introduction = %q", text)
	}
	expect := func(text, thread string, want ...string) {
		t.Helper()
		m := e.accepted(e.send(c.ID, text, thread))
		if got := recipients(m); !slices.Equal(got, want) {
			t.Errorf("%q went to %v, want %v", text, got, want)
		}
		if strings.Contains(m.Text, "About #ops") {
			t.Errorf("the channel was explained again: %q", m.Text)
		}
	}
	set := func(method, id, agent string, want int) {
		t.Helper()
		e.call(method, "/api/subscriptions/"+id+"/"+agent, nil, nil, want)
	}

	set("DELETE", root.ID, "a_2", 200)
	expect("in the thread", root.ID, "a_chief")
	expect("in the channel", "", "a_chief", "a_2")
	expect("a question, @canary", root.ID, "a_chief", "a_2")
	expect("still out", root.ID, "a_chief")
	set("PUT", root.ID, "a_2", 200)
	expect("back in", root.ID, "a_chief", "a_2")

	// A channel includes its threads.
	set("DELETE", c.ID, "a_2", 200)
	expect("out of the channel", "", "a_chief")
	expect("and its threads", root.ID, "a_chief")

	// Without any agent left, the message is only stored.
	set("DELETE", c.ID, "a_chief", 200)
	alone := e.send(c.ID, "a note", "")
	path := "/api/conversations/" + c.ID + "/messages"
	e.until("the note to be stored", func() bool {
		all := e.conversation(path)
		last := all[len(all)-1]
		return last.ID == alone.ID && last.Status == store.Sent && last.Error == ""
	})
	e.agentd.mu.Lock()
	if e.agentd.byKey[alone.ID] != nil {
		t.Error("agentd got the note")
	}
	e.agentd.mu.Unlock()
	// Threads can start from it.
	expect("@Canary look", alone.ID, "a_2")

	// Only members, and only of channels and threads that exist.
	reply := e.send(c.ID, "@Canary a reply", root.ID)
	e.accepted(reply)
	chat := e.post("direct")
	for _, id := range []string{"nope", reply.ID, chat.ID, "a_chief"} {
		set("DELETE", id, "a_2", 404)
	}
	set("DELETE", c.ID, "a_9", 404)
}

func TestTagged(t *testing.T) {
	names := []string{"Project X", "Project X Lead", "Ann"}
	for text, want := range map[string]string{
		"hi": "", "@project x lead, go": "Project X Lead", "@Project X: go": "Project X",
		"@Annie": "", "mail@ann": "Ann", "@": "",
	} {
		got := tagged(text, names)
		delete(got, "")
		if want == "" && len(got) != 0 || want != "" && (len(got) != 1 || !got[want]) {
			t.Errorf("tagged(%q) = %v, want %q", text, got, want)
		}
	}
}
