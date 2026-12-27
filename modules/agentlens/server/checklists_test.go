package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentlens/store"
)

func TestChecklists(t *testing.T) {
	e := start(t)
	e.addAgent("a_2", "Canary", pb.AgentState_AGENT_STATE_IDLE)
	e.addAgent("a_9", "Outsider", pb.AgentState_AGENT_STATE_IDLE)
	var c Channel
	e.call("POST", "/api/channels", object{"name": "ops", "members": []string{"a_2"}, "todo": object{"title": "Run"}}, &c, 201)
	next := e.watch()
	if first := next("the first state", func(u update) bool { return u.Type == "state" }); first.Checklists == nil {
		t.Error("the first state leaves out that there are no lists")
	}
	// As curl sends it, with a title for POST.
	do := func(method, path, title string, want int) (items []store.Item) {
		t.Helper()
		req, _ := http.NewRequest(method, e.url+"/api/checklists/"+path, strings.NewReader(url.Values{"title": {title}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if !strings.Contains(path, "agent=") {
			req.Header.Set("Sec-Fetch-Site", "same-origin")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s %s = %d, want %d", method, path, resp.StatusCode, want)
		}
		if want < 300 {
			if err := json.NewDecoder(resp.Body).Decode(&items); err != nil || items == nil {
				t.Fatalf("%s %s: %v, %v", method, path, items, err)
			}
		}
		return items
	}

	do("GET", "a_2", "", 200)
	do("POST", "a_2", " Oil the\n hinges ", 201)
	items := do("POST", "a_2?agent=a_2", "Feed & water 100%", 201)
	if len(items) != 2 || items[0].Title != "Oil the hinges" || items[0].AddedBy != "" || items[1].Title != "Feed & water 100%" || items[1].AddedBy != "a_2" {
		t.Fatalf("items = %+v", items)
	}
	next("both", func(u update) bool { return u.Type == "checklists" && len(u.Checklists["a_2"]) == 2 })
	items = do("PUT", "a_2/1?agent=a_2", "", 200)
	if last := items[1]; last.ID != 1 || last.DoneBy == nil || *last.DoneBy != "a_2" {
		t.Errorf("after ticking: %+v", items)
	}
	next("the tick", func(u update) bool { return u.Type == "checklists" && u.Checklists["a_2"][1].DoneBy != nil })
	do("DELETE", "a_2/1?agent=a_2", "", 403)
	if items = do("DELETE", "a_2/1", "", 200); items[0].DoneBy != nil {
		t.Errorf("after unticking: %+v", items)
	}

	// A channel has its own, which members find by its name too.
	do("POST", "ops?agent=a_2", "Count the boats", 201)
	if items = do("GET", c.ID+"?agent=a_chief", "", 200); len(items) != 1 || items[0].AddedBy != "a_2" {
		t.Errorf("the channel's items = %+v", items)
	}
	e.watch()("all lists", func(u update) bool {
		return u.Type == "state" && len(u.Checklists["a_2"]) == 2 && len(u.Checklists[c.ID]) == 1
	})

	// Not for others, and nothing that does not exist.
	for _, path := range []string{"a_2?agent=a_9", "a_2?agent=a_chief", "ops?agent=a_9", "a_2~a_9?agent=a_2", "nope"} {
		do("GET", path, "", 404)
	}
	do("PUT", "a_2/3", "", 404) // The channel's.
	do("PUT", "a_2/x", "", 404)
	do("POST", "a_2", " \n", 400)
	do("POST", "a_2", strings.Repeat("ä", maxItemTitle), 201)
	do("POST", "a_2", strings.Repeat("ä", maxItemTitle+1), 400)
	if code, text := e.request("GET", "/api/checklists/a_2", "", "Sec-Fetch-Site", ""); code != 403 || !strings.Contains(text, "agent=$AGENTD_AGENT_ID") {
		t.Errorf("without an agent: %d %s", code, text)
	}

	e.sent("how to use the lists", func(_ map[string]string, shared string) bool {
		return strings.Contains(shared, e.url+"/api/checklists/CHAT")
	})
	e.store.Close()
	do("GET", "a_2", "", 500)
}

func TestHandOver(t *testing.T) {
	e := start(t)
	e.addAgent("a_2", "Canary", pb.AgentState_AGENT_STATE_IDLE)
	e.addAgent("a_3", "Otter", pb.AgentState_AGENT_STATE_IDLE)
	var c Channel
	e.call("POST", "/api/channels", object{"name": "ops", "members": []string{"a_2"}, "todo": object{"title": "Run"}}, &c, 201)
	add := func(title string) int64 {
		t.Helper()
		id, err := e.store.AddItem(context.Background(), "a_chief", title, "")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	boat, map_, oars := add(`Paint "the" boat for @Canary`), add("Draw a map"), add("Buy oars")
	next := e.watch()
	hand := func(to, from, text string, want int, ids ...int64) *store.Message {
		t.Helper()
		var items []object
		for _, id := range ids {
			items = append(items, object{"id": id, "from": from})
		}
		m := &store.Message{}
		e.call("POST", "/api/conversations/"+to+"/messages", object{"text": text, "todos": items}, m, want)
		return m
	}
	command := func(chat string, id int64) string {
		return fmt.Sprintf(`curl -sS -X PUT "%s/api/checklists/%s/%d?agent=$AGENTD_AGENT_ID"`, e.url, chat, id)
	}

	m := hand(c.ID, "a_chief", "@Canary go", 201, boat, map_)
	if len(m.Todos) != 2 || m.Todos[0].From != "a_chief" || m.Todos[1].Title != "Draw a map" || m.Text != "@Canary go" {
		t.Errorf("message = %+v", m)
	}
	next("the channel's list", func(u update) bool { return u.Type == "checklists" && len(u.Checklists[c.ID]) == 2 })
	e.watch()("both lists", func(u update) bool {
		return u.Type == "state" && len(u.Checklists["a_chief"]) == 1 && len(u.Checklists[c.ID]) == 2
	})
	text := e.accepted(m).Text
	for _, part := range []string{"@Canary go\n\n[", `"Paint \"the\" boat for Canary": ` + command("ops", boat), `"Draw a map": ` + command("ops", map_)} {
		if !strings.Contains(text, part) {
			t.Errorf("%q is not in %q", part, text)
		}
	}
	// The command works for a member as it stands there.
	if code, _ := e.request("PUT", fmt.Sprintf("/api/checklists/ops/%d?agent=a_2", boat), "", "Sec-Fetch-Site", ""); code != 200 {
		t.Errorf("ticking off = %d", code)
	}

	// Without text, to one agent, in a thread, and with the form that files need.
	root := hand("a_2", "a_chief", "", 201, oars)
	if text := e.accepted(root).Text; !strings.HasPrefix(text, "[The operator") || !strings.Contains(text, command("$AGENTD_AGENT_ID", oars)) {
		t.Errorf("text = %q", text)
	}
	if quote, err := e.server.quote(context.Background(), root.ID); err != nil || !strings.Contains(quote, "Buy oars") {
		t.Errorf("quote = %q, %v", quote, err)
	}
	form := func(todos string) (int, string) {
		t.Helper()
		body := "--x\r\nContent-Disposition: form-data; name=\"threadId\"\r\n\r\n" + root.ID +
			"\r\n--x\r\nContent-Disposition: form-data; name=\"todos\"\r\n\r\n" + todos + "\r\n--x--\r\n"
		return e.request("POST", "/api/conversations/a_2/messages", body, "Content-Type", "multipart/form-data; boundary=x")
	}
	if code, text := form(fmt.Sprintf(`[{"id":%d,"from":"a_2"}]`, oars)); code != 201 || !strings.Contains(text, "Buy oars") {
		t.Errorf("form = %d %s", code, text)
	}
	if code, _ := form("oars"); code != 400 {
		t.Errorf("broken form = %d", code)
	}

	hand("a_2", c.ID, "late", 409, boat) // Done already.
	hand("a_2", "a_chief", "late", 409, map_)
	hand("a_2", c.ID, "many", 400, make([]int64, maxHanded+1)...)
	hand("a_2", c.ID, "", 400)
}
