package server

import (
	"context"
	"fmt"
	"strings"
	"testing"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
)

func TestFaces(t *testing.T) {
	agentd := newFakeAgentd()
	const count = 63 // 9 eyes with 7 mouths.
	for i := range count {
		agentd.agents = append(agentd.agents, &pb.Agent{Id: fmt.Sprint("a_", i), Name: fmt.Sprint("Agent ", i), ParentId: "a_chief"})
	}
	e := startWith(t, agentd)
	profiles, err := e.store.Profiles(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for id, p := range profiles {
		if id != "" && id != "a_chief" {
			seen[p.PictureID] = true
		}
	}
	chief := faces()["chief"].ID
	if len(seen) != count || seen[chief] || profiles["a_chief"].PictureID != chief {
		t.Errorf("%d agents have %d faces; the chief has %s", count, len(seen), profiles["a_chief"].PictureID)
	}
	for _, eyes := range strings.Split(faceEyes, ", ") {
		for _, mouth := range strings.Split(faceMouths, ", ") {
			if !seen[faces()[eyes+"-"+mouth].ID] {
				t.Errorf("nobody has %s-%s", eyes, mouth)
			}
		}
	}
	// The same number of agents again: nobody shares a face with two others.
	for i := range count {
		e.agentd.add(&pb.Event{Kind: &pb.Event_AgentChanged{AgentChanged: &pb.Agent{Id: fmt.Sprint("b_", i), ParentId: "a_chief"}}})
	}
	e.until("the last agent", func() bool { return e.server.isKnown(fmt.Sprint("b_", count-1)) })
	if profiles, err = e.store.Profiles(context.Background()); err != nil {
		t.Fatal(err)
	}
	used := map[string]int{}
	for _, p := range profiles {
		if used[p.PictureID]++; used[p.PictureID] > 2 {
			t.Errorf("%s is used too often", p.PictureID)
		}
	}
}

func TestAgentPicture(t *testing.T) {
	const gif, path = "GIF89a and more", "/api/agents/a_fox/picture"
	e := start(t)
	for _, id := range []string{"a_fox", "a_owl"} {
		e.addAgent(id, id, pb.AgentState_AGENT_STATE_IDLE)
	}
	next := e.watch()
	next("the state", func(u update) bool { return u.Type == "state" })
	agent := []string{"Sec-Fetch-Site", ""} // As curl does.
	put := func(want int, answer, target, body string, header ...string) {
		t.Helper()
		if code, got := e.request("PUT", target, body, header...); code != want || !strings.Contains(got, answer) {
			t.Errorf("PUT %s = %d %.200s; want %d %s", target, code, got, want, answer)
		}
	}
	picture := func() string { _, data := e.request("GET", path, ""); return data }

	put(200, "p_shades-grin_", path+"?agent=a_fox&face=Shades-Grin", "", agent...)
	next("the face", func(u update) bool {
		for _, a := range u.Agents {
			if a.ID == "a_fox" && strings.Contains(a.Picture, "p_shades-grin_") {
				return true
			}
		}
		return false
	})
	if picture() != string(faces()["shades-grin"].Data) {
		t.Error("the face was not stored")
	}
	put(200, `"id":"a_fox"`, path+"?agent=a_fox", gif, agent...)
	if picture() != gif {
		t.Error("the image was not stored")
	}
	put(400, "Eyes: dots, happy", path+"?agent=a_fox&face=dragon", gif, agent...)
	put(400, "Mouths: smile", path+"?agent=a_fox&face=", gif, agent...)
	put(400, "request body", path+"?agent=a_fox", "", agent...)
	put(400, "PNG, JPEG, GIF or WebP", path, "<svg/>")
	put(400, "2 MB", path, gif+strings.Repeat("x", maxPictureSize))
	put(403, "only your own picture", path, "GIF89a", agent...)
	put(403, "only your own picture", path+"?agent=a_owl&face=dots-oh", "", agent...)
	put(403, "", path, "GIF89a", "Sec-Fetch-Site", "cross-site")
	put(404, "unknown agent", "/api/agents/a_none/picture?agent=a_none&face=dots-oh", "", agent...)
	if picture() != gif {
		t.Error("a refused change was stored")
	}
	put(200, "p_dots-oh_", path+"?face=dots-oh", "") // The operator, for any agent.

	e.store.Close()
	put(500, `"error"`, path, gif)
}
