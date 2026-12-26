package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentlens/store"
)

func (e *env) find(name string) []Profile {
	e.t.Helper()
	code, data := e.request("GET", "/api/profiles?name="+name, "", "Sec-Fetch-Site", "")
	var found []Profile
	if code == 200 {
		if err := json.Unmarshal([]byte(data), &found); err != nil {
			e.t.Fatal(err)
		}
	}
	return found
}

// sent waits until agentd has instructions that satisfy ok.
func (e *env) sent(what string, ok func(extra map[string]string, shared string) bool) {
	e.t.Helper()
	e.until(what, func() bool {
		e.agentd.mu.Lock()
		defer e.agentd.mu.Unlock()
		return len(e.agentd.shared) > 0 && ok(e.agentd.extra, e.agentd.shared[len(e.agentd.shared)-1])
	})
}

func TestUserProfile(t *testing.T) {
	e := start(t)
	e.sent("the tag as a name", func(_ map[string]string, shared string) bool {
		return strings.Contains(shared, "come from @sam, the human you work for.") && strings.Contains(shared, "/api/profiles")
	})
	next := e.watch()
	next("the state", func(u update) bool { return u.Type == "state" })
	patch := func(want int, body string, header ...string) string {
		t.Helper()
		code, data := e.request("PATCH", "/api/profiles/me", body, header...)
		if code != want {
			t.Errorf("PATCH %.80s = %d %s, want %d", body, code, data, want)
		}
		return data
	}
	patch(403, `{"name":"x"}`, "Sec-Fetch-Site", "")
	patch(403, `{"name":"x"}`, "Sec-Fetch-Site", "cross-site")
	patch(200, `{"name":" Sam\n Example ","callNames":["Sam"," Sammy",""],"description":"Builds boats.","birthDate":"1990-04-05"}`, "Sec-Fetch-Site", "", CommandHeader, "x")
	patch(200, `{"tag":"@sam.e"}`)
	if u := next("the tag", func(u update) bool { return u.Type == "me" && u.Me.Name == "sam.e" }); u.Me.Picture != "" {
		t.Errorf("me = %+v", u.Me)
	}
	want := Profile{ID: "me", Kind: "person", Tag: "sam.e", Name: "Sam Example", CallNames: []string{"Sam", "Sammy"}, Description: "Builds boats.", BirthDate: "1990-04-05"}
	for _, name := range []string{"@SAM.E", "sammy", "sam%20example", "me"} {
		if found := e.find(name); len(found) != 1 || !equalProfiles(found[0], want) {
			t.Errorf("%s = %+v, want %+v", name, found, want)
		}
	}
	if found := e.find("nobody"); found != nil {
		t.Errorf("nobody = %+v", found)
	}
	e.sent("the name", func(_ map[string]string, shared string) bool {
		return strings.Contains(shared, "come from Sam Example (@sam.e), the human you work for.") && strings.Contains(shared, "call them Sam or Sammy.") &&
			strings.Contains(shared, "Do not address people or agents by name in every message")
	})

	for _, bad := range []string{`{}`, `x`, `{"tag":"two words"}`, `{"tag":"a@b"}`, `{"name":"` + strings.Repeat("x", 101) + `"}`,
		`{"callNames":["1","2","3","4","5","6"]}`, `{"description":"` + strings.Repeat("x", 10_001) + `"}`,
		`{"birthDate":"5 April"}`, `{"birthDate":"1990-02-30"}`, `{"birthDate":"9990-04-05"}`} {
		patch(400, bad)
	}
	e.addAgent("a_2", "Canary", pb.AgentState_AGENT_STATE_IDLE)
	patch(409, `{"tag":"canary"}`)

	e.request("PUT", "/api/me/picture", "GIF89a and more")
	if found := e.find("sam"); len(found) != 1 || !strings.HasSuffix(found[0].Picture, "/api/me/picture") {
		t.Errorf("with a picture = %+v", found)
	}
	if code, _ := e.request("PUT", "/api/me/picture", "GIF89a", "Sec-Fetch-Site", ""); code != 403 {
		t.Errorf("an agent's change of the user's picture = %d", code)
	}
	patch(200, `{"tag":"","name":"","callNames":[],"birthDate":""}`)
	if found := e.find("sam"); len(found) != 1 || found[0].Name != "" || len(found[0].CallNames) != 0 || found[0].BirthDate != "" {
		t.Errorf("after a reset = %+v", found)
	}
	e.store.Close()
	patch(500, `{"name":"x"}`)
	if code, _ := e.request("GET", "/api/profiles", ""); code != 500 {
		t.Errorf("GET with a broken database = %d", code)
	}
}

func equalProfiles(a, b Profile) bool {
	names := slices.Equal(a.CallNames, b.CallNames)
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return names && string(x) == string(y)
}

func TestAgentProfiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fox.png")
	if err := os.WriteFile(path, []byte("fox"), 0o600); err != nil {
		t.Fatal(err)
	}
	picture := &pb.Picture{Id: "p_1", Type: "image/png", Path: path}
	created := time.Date(2026, 3, 4, 12, 0, 0, 0, time.Local)
	agentd := newFakeAgentd()
	agentd.agents = []*pb.Agent{
		{Id: "a_fox", CreateTime: timestamppb.New(created), Name: "Fox", Description: "hunts", Personality: "Dry wit", Picture: picture},
		{Id: "a_done", Name: "Wolf", Personality: "Calm", ExtraInstructions: new(instructions(Agent{Personality: "Calm"}))},
		{Id: "a_gone", Name: "Bear", Personality: "Loud", Picture: picture, DeleteTime: timestamppb.Now()},
	}
	e := startWith(t, agentd)
	e.sent("what is not there yet", func(extra map[string]string, _ string) bool {
		_, chief := extra["a_chief"]
		return chief && strings.HasSuffix(extra["a_fox"], ":\nDry wit") && len(extra) == 2
	})
	for id, personality := range map[string]string{"a_fox": "Dry wit", "a_gone": "Loud"} {
		p, err := e.store.Profile(context.Background(), id)
		if err != nil || p.Personality != personality || p.PictureID != "p_1" {
			t.Errorf("%s = %+v, %v", id, p, err)
		}
		if code, data := e.request("GET", "/api/agents/"+id+"/picture", ""); code != 200 || data != "fox" {
			t.Errorf("picture of %s = %d %s", id, code, data)
		}
	}
	want := Profile{ID: "a_fox", Kind: "agent", Tag: "Fox", Name: "Fox", CallNames: []string{}, Description: "hunts", Personality: "Dry wit", BirthDate: "2026-03-04", Picture: e.url + "/api/agents/a_fox/picture?v=p_1"}
	if found := e.find("fox"); len(found) != 1 || !equalProfiles(found[0], want) {
		t.Errorf("fox = %+v", found)
	}
	if found := e.find("bear"); found != nil {
		t.Errorf("a deleted agent = %+v", found)
	}
	if found := e.find(""); len(found) != 4 {
		t.Errorf("all = %+v", found)
	}

	if code, data := e.request("PATCH", "/api/profiles/a_fox", `{"name":"Mister Fox","callNames":["Foxy"],"description":"Sly","personality":"Warm","birthDate":"2020-02-29"}`); code != 200 || !strings.Contains(data, `"name":"Mister Fox"`) {
		t.Errorf("PATCH = %d %s", code, data)
	}
	want.Name, want.CallNames, want.Description, want.Personality, want.BirthDate = "Mister Fox", []string{"Foxy"}, "Sly", "Warm", "2020-02-29"
	if found := e.find("foxy"); len(found) != 1 || !equalProfiles(found[0], want) {
		t.Errorf("foxy = %+v", found)
	}
	e.sent("the new personality", func(extra map[string]string, _ string) bool { return strings.HasSuffix(extra["a_fox"], ":\nWarm") })
	for target, code := range map[string]int{"a_fox": 400, "a_none": 404} {
		if got, _ := e.request("PATCH", "/api/profiles/"+target, `{"tag":"x"}`); got != code {
			t.Errorf("tag of %s = %d, want %d", target, got, code)
		}
	}

	if _, data := e.request("PATCH", "/api/profiles/a_fox", `{"birthDate":""}`); !strings.Contains(data, `"birthDate":"2026-03-04"`) {
		t.Errorf("without a date = %s", data)
	}

	// agentd's old copy does not come back, but a new picture does.
	if err := os.WriteFile(path, []byte("new fox"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.agentd.add(&pb.Event{Kind: &pb.Event_AgentChanged{AgentChanged: &pb.Agent{Id: "a_fox", Name: "Fox", Personality: "Dry wit",
		Picture: &pb.Picture{Id: "p_2", Type: "image/png", Path: path}}}})
	e.until("the new picture", func() bool { _, data := e.request("GET", "/api/agents/a_fox/picture", ""); return data == "new fox" })
	if found := e.find("foxy"); len(found) != 1 || found[0].Personality != "Warm" {
		t.Errorf("after an event = %+v", found)
	}
	// A new agent gets instructions, one that has some keeps them.
	e.agentd.add(&pb.Event{Kind: &pb.Event_AgentChanged{AgentChanged: &pb.Agent{Id: "a_other", Name: "Other", ExtraInstructions: new("theirs")}}})
	e.agentd.add(&pb.Event{Kind: &pb.Event_AgentChanged{AgentChanged: &pb.Agent{Id: "a_new", Name: "New"}}})
	e.sent("a new agent", func(extra map[string]string, _ string) bool {
		_, isNew := extra["a_new"]
		_, other := extra["a_other"]
		return isNew && !other
	})

	// What cannot be copied stays in use from agentd, which keeps its instructions.
	e.agentd.add(&pb.Event{Kind: &pb.Event_AgentChanged{AgentChanged: &pb.Agent{Id: "a_bad", Name: "Bad", Personality: "Odd",
		Picture: &pb.Picture{Id: "p_3", Type: "image/png", Path: filepath.Dir(path)}}}})
	e.agentd.add(&pb.Event{Kind: &pb.Event_AgentChanged{AgentChanged: &pb.Agent{Id: "a_last", Name: "Last"}}})
	e.sent("the last agent", func(extra map[string]string, _ string) bool {
		_, last := extra["a_last"]
		_, bad := extra["a_bad"]
		return last && !bad
	})
	if found := e.find("bad"); len(found) != 1 || found[0].Personality != "Odd" {
		t.Errorf("bad = %+v", found)
	}
}

func TestBirthday(t *testing.T) {
	late := time.Date(2026, 3, 4, 23, 0, 0, 0, time.UTC)
	for want, got := range map[string]string{
		"2026-03-04": birthday(late, time.UTC), "2026-03-05": birthday(late, time.FixedZone("east", 7200)), "": birthday(time.Time{}, time.UTC),
	} {
		if got != want {
			t.Errorf("birthday = %q, want %q", got, want)
		}
	}
}

func TestNames(t *testing.T) {
	s := &Server{}
	for want, p := range map[string]store.Profile{
		"come from the human you work for.":                 {},
		"come from Sam Example, the human you work for.":    {Name: "Sam Example"},
		"come from @sam, the human you work for.":           {Tag: "sam"},
		"come from Sam (@sam), the human you work for. \"T": {Name: "Sam", Tag: "sam"},
	} {
		if got := s.sharedInstructions(p); !strings.Contains(got, want) {
			t.Errorf("%+v: %s", p, got)
		}
	}
	for want, p := range map[string]store.Profile{
		"the operator": {}, "Sam E": {Name: "Sam @E"}, "Sammy": {Name: "Sam", CallNames: []string{"Sammy"}},
	} {
		if got := callName(p); got != want {
			t.Errorf("%+v is called %q, want %q", p, got, want)
		}
	}
}
