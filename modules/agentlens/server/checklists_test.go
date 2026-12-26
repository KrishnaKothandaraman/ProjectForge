package server

import (
	"encoding/json"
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
