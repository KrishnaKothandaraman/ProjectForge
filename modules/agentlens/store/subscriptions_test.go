package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestSubscriptions(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "lens.db")
	s := must[*Store](t)(Open(path))
	set := func(id, agent string, subscribed bool) {
		t.Helper()
		if err := s.SetSubscribed(ctx, id, agent, subscribed); err != nil {
			t.Fatal(err)
		}
	}
	set("c_1", "a_1", false)
	set("l_1", "a_2", false)
	set("l_1", "a_2", false) // Twice is fine.
	set("l_2", "a_3", false)
	set("l_1", "a_4", false)
	set("l_1", "a_4", true)
	set("l_1", "a_5", true)

	s.Close()
	s = must[*Store](t)(Open(path))
	defer s.Close()
	for thread, want := range map[string][]string{"": {"a_1"}, "l_1": {"a_1", "a_2"}, "l_2": {"a_1", "a_3"}} {
		got := must[map[string]bool](t)(s.Unsubscribed(ctx, "c_1", thread))
		if len(got) != len(want) {
			t.Errorf("thread %q: %v, want %v", thread, got, want)
		}
		for _, id := range want {
			if !got[id] {
				t.Errorf("thread %q: %v, want %v", thread, got, want)
			}
		}
	}
}
