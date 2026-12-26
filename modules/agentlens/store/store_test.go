package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestStore(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "a b?.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, text := range []string{"one", "two", "three"} {
		m, err := s.AddOwn(ctx, "c", text)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, m.ID)
	}
	apply := func(sequence int64, e Event) *Message {
		t.Helper()
		m, err := s.Apply(ctx, "d", sequence, e)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	if m := apply(1, Event{Accepted: ids[0], AgentdID: "m1"}); m.Status != Sent {
		t.Errorf("accepted = %+v", m)
	}
	read := apply(2, Event{AgentdID: "m1", Status: Read})
	// agentd's answer arriving after its events must not undo them.
	if m, err := s.Accept(ctx, ids[0], "m1"); m != nil || err != nil {
		t.Errorf("late answer changed %+v, %v", m, err)
	}
	reply := Event{AgentdID: "m2", Reply: &Message{Conversation: "c", AgentID: "a", Text: "hi", Time: time.Now()}}
	first := apply(3, reply)
	if first == nil || first.Revision <= read.Revision {
		t.Errorf("reply = %+v after %+v", first, read)
	}
	if again := apply(3, reply); again != nil {
		t.Errorf("the reply was stored twice: %+v", again)
	}
	if m, err := s.Fail(ctx, ids[1], "no"); err != nil || m.Status != Failed || m.Error != "no" {
		t.Errorf("failed = %+v, %v", m, err)
	}
	if m, err := s.Fail(ctx, ids[1], "no"); m != nil || err != nil {
		t.Errorf("failed twice: %+v, %v", m, err)
	}

	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n, err := s.Cursor(ctx, "d"); n != 3 || err != nil {
		t.Errorf("cursor = %d, %v", n, err)
	}
	if n, err := s.Cursor(ctx, "other"); n != 0 || err != nil {
		t.Errorf("cursor for another agentd = %d, %v", n, err)
	}
	pending, err := s.Pending(ctx)
	if err != nil || len(pending) != 1 || pending[0].ID != ids[2] {
		t.Errorf("pending = %v, %v", pending, err)
	}
	page, err := s.Messages(ctx, "c", 0, 2)
	if err != nil || len(page) != 2 || page[0].Text != "three" || page[1].Text != "hi" {
		t.Errorf("newest page = %v, %v", page, err)
	}
	page, err = s.Messages(ctx, "c", page[0].Number, 2)
	if err != nil || len(page) != 2 || page[0].Text != "one" {
		t.Errorf("older page = %v, %v", page, err)
	}
	if _, err := Open(filepath.Join(t.TempDir(), "missing", "x.db")); err == nil {
		t.Error("opened a database in a missing directory")
	}
}
