package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"projectforge/modules/agentlens/store"
)

func TestSavedFields(t *testing.T) {
	path, ctx := filepath.Join(t.TempDir(), "lens.db"), context.Background()
	expect := func(want string) {
		t.Helper()
		var out strings.Builder
		if err := savedFields([]string{"-db", path}, &out); err != nil || strings.TrimSpace(out.String()) != want {
			t.Errorf("got %s, %v; want %s", &out, err, want)
		}
	}
	expect("{}")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	expect("{}") // The user's own profile is not an agent's.
	for id, data := range map[string]string{"a_1": "x", "a_2": ""} {
		if err := st.PutProfile(ctx, &store.Profile{AgentID: id}); err != nil {
			t.Fatal(err)
		}
		if err := st.SetPicture(ctx, id, store.Picture{ID: "p_1", Data: []byte(data)}); err != nil {
			t.Fatal(err)
		}
	}
	expect(`{"a_1":{"personality":true,"picture":"p_1"},"a_2":{"personality":true}}`)
	if err := savedFields([]string{"-nonsense"}, nil); err == nil {
		t.Error("an unknown flag is accepted")
	}
	if err := savedFields([]string{"-db", filepath.Dir(path)}, nil); err == nil {
		t.Error("a directory is accepted")
	}
}
