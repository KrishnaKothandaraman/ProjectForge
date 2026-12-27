package store

import (
	"context"
	"errors"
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

func TestHandOver(t *testing.T) {
	ctx := context.Background()
	s := must[*Store](t)(Open(filepath.Join(t.TempDir(), "lens.db")))
	defer s.Close()
	boat, oars := must[int64](t)(s.AddItem(ctx, "a_1", "Paint the boat", "a_1")), must[int64](t)(s.AddItem(ctx, "a_2", "Buy oars", ""))
	titles := func(conversation string) (titles []string) {
		t.Helper()
		for _, item := range must[map[string][]Item](t)(s.Checklists(ctx, conversation))[conversation] {
			titles = append(titles, item.Title)
		}
		return titles
	}
	both := []HandedItem{{ID: boat, From: "a_1", Title: "ignored"}, {ID: oars, From: "a_2"}}
	m := must[*Message](t)(s.AddOwn(ctx, "c_1", Draft{Todos: both}))
	want := []HandedItem{{ID: boat, From: "a_1", Title: "Paint the boat"}, {ID: oars, From: "a_2", Title: "Buy oars"}}
	if stored := must[*Message](t)(s.Message(ctx, m.ID)); !slices.Equal(m.Todos, want) || !slices.Equal(stored.Todos, want) {
		t.Errorf("todos = %v, stored %v", m.Todos, stored.Todos)
	}
	if len(titles("a_1"))+len(titles("a_2")) != 0 || !slices.Equal(titles("c_1"), []string{"Paint the boat", "Buy oars"}) {
		t.Errorf("lists = %v %v %v", titles("a_1"), titles("a_2"), titles("c_1"))
	}

	// All or nothing: one that was moved or done keeps the message from being stored.
	must[bool](t)(s.SetDone(ctx, "c_1", oars, true, ""))
	for title, items := range map[string][]HandedItem{
		"Paint the boat": {{ID: boat, From: "a_1"}},
		"Buy oars":       {{ID: boat, From: "c_1"}, {ID: oars, From: "c_1"}},
		"":               {{ID: 99, From: "c_1"}},
	} {
		_, err := s.AddOwn(ctx, "a_2", Draft{Text: "hi", Todos: items})
		if gone := (*ItemGoneError)(nil); !errors.As(err, &gone) || gone.Title != title {
			t.Errorf("handing over %v = %v", items, err)
		}
	}
	if messages := must[[]*Message](t)(s.Messages(ctx, "a_2", 0, 10)); len(messages) != 0 || len(titles("c_1")) != 2 {
		t.Errorf("messages = %v, list = %v", messages, titles("c_1"))
	}
}
