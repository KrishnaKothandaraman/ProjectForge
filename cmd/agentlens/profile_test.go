package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"projectforge/modules/agentlens/server"
)

func TestProfile(t *testing.T) {
	t.Setenv("AGENTD_AGENT_ID", "")
	var patched string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sam := server.Profile{ID: "me", Kind: "person", Tag: "sam", Name: "Sam Example", CallNames: []string{"Sam", "Sammy"}, BirthDate: "1990-04-05"}
		body, _ := io.ReadAll(r.Body)
		switch name := r.URL.Query().Get("name"); {
		case r.Method == "PATCH" && r.Header.Get(server.CommandHeader) != "":
			patched = r.URL.Path + " " + string(body)
			json.NewEncoder(w).Encode(sam)
		case name == "me":
			json.NewEncoder(w).Encode([]server.Profile{sam})
		case name == "Two Words":
			json.NewEncoder(w).Encode([]server.Profile{sam, sam})
		default:
			w.WriteHeader(404)
			io.WriteString(w, `{"error":"nobody"}`)
		}
	}))
	defer api.Close()
	run := func(want string, args ...string) {
		t.Helper()
		var out strings.Builder
		if err := profile(append(args, "-url", api.URL), &out); err != nil {
			out.WriteString(err.Error())
		}
		if !strings.Contains(out.String(), want) {
			t.Errorf("%q printed %q, want %q", args, out.String(), want)
		}
	}
	run("Call them:   Sam, Sammy\n")
	run("Born:        1990-04-05\n")
	run("nobody", "x")
	run("put the name first", "--name", "x", "y")
	if patched != "" {
		t.Errorf("changed without flags: %s", patched)
	}
	run("Name:        Sam Example", "--name", "Sam Example", "--call", "Sam,Sammy", "--born", "1990-04-05")
	if patched != `/api/profiles/me {"birthDate":"1990-04-05","callNames":["Sam","Sammy"],"name":"Sam Example"}` {
		t.Errorf("sent %s", patched)
	}
	run("2 profiles", "Two Words", "--description", "x")
	run("private facts", "-h")
	t.Setenv("AGENTD_AGENT_ID", "a_1")
	run("only the operator", "--name", "x")
	run("Sam Example")
}
