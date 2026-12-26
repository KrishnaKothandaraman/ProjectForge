package store

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
)

func TestChecklists(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "lens.db")
	s := must[*Store](t)(Open(path))
	add := func(conversation, title, by string) int64 {
		t.Helper()
		return must[int64](t)(s.AddItem(ctx, conversation, title, by))
	}
	set := func(conversation string, id int64, done bool, by string, want bool) {
		t.Helper()
		if got := must[bool](t)(s.SetDone(ctx, conversation, id, done, by)); got != want {
			t.Errorf("SetDone(%s, %d) = %v, want %v", conversation, id, got, want)
		}
	}
	boat, map_, oars := add("a_1", "Paint the boat", ""), add("a_1", "Draw a map", "a_1"), add("a_1", "Buy oars", "")
	add("c_1", "Elsewhere", "a_2")
	set("a_1", boat, true, "a_1", true)
	set("a_1", boat, true, "", true) // Stays with who was first.
	set("a_1", map_, true, "", true)
	set("a_1", map_, false, "", true)
	set("c_1", oars, true, "", false) // Not on that list.
	set("a_1", 99, true, "", false)

	s.Close()
	s = must[*Store](t)(Open(path))
	defer s.Close()
	list := must[map[string][]Item](t)(s.Checklists(ctx, "a_1"))["a_1"]
	var ids []int64
	for _, item := range list {
		ids = append(ids, item.ID)
	}
	if !slices.Equal(ids, []int64{map_, oars, boat}) {
		t.Fatalf("order = %v", ids)
	}
	if m := list[0]; m.Title != "Draw a map" || m.AddedBy != "a_1" || m.AddedAt.IsZero() || m.DoneBy != nil || m.DoneAt != nil {
		t.Errorf("open item = %+v", m)
	}
	if b := list[2]; b.AddedBy != "" || b.DoneBy == nil || *b.DoneBy != "a_1" || b.DoneAt == nil {
		t.Errorf("done item = %+v", b)
	}
	if all := must[map[string][]Item](t)(s.Checklists(ctx, "")); len(all) != 2 || len(all["c_1"]) != 1 {
		t.Errorf("all = %v", all)
	}
}
