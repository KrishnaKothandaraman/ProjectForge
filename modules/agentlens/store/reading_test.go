package store

import (
	"context"
	"maps"
	"path/filepath"
	"testing"
	"time"
)

func TestUnread(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "lens.db")
	s := must[*Store](t)(Open(path))
	defer func() { s.Close() }()
	sequence := int64(0)
	say := func(id, conversation, thread string) *Message {
		t.Helper()
		sequence++
		m := &Message{ID: id, Conversation: conversation, AgentID: "a_1", ThreadID: thread, Text: id, Time: time.Now()}
		return must[[]*Message](t)(s.Apply(ctx, "d", sequence, Event{FromAgent: []*Message{m}}))[0]
	}
	want := func(step string, want map[string]int) {
		t.Helper()
		if got := must[map[string]int](t)(s.Unread(ctx)); got == nil || !maps.Equal(got, want) {
			t.Errorf("%s: unread = %#v, want %v", step, got, want)
		}
	}
	read := func(conversation string, number int64) {
		t.Helper()
		if err := s.ReadChat(ctx, conversation, number); err != nil {
			t.Fatal(err)
		}
	}
	want("no messages", nil)
	first, second := say("m1", "a_1", ""), say("m2", "a_1", "")
	say("m3", "a_1", first.ID)
	must[*Message](t)(s.AddOwn(ctx, "a_1", Draft{Text: "mine"}))
	other := say("m4", "a_2", "")
	want("messages", map[string]int{"a_1": 2, "a_2": 1})
	read("a_1", first.Number)
	want("read one", map[string]int{"a_1": 1, "a_2": 1})
	read("a_1", second.Number)
	read("a_1", first.Number)     // Late, from another browser.
	read("a_2", other.Number+100) // Must not hide messages to come.
	want("read all of one chat", map[string]int{"a_2": 1})

	// After an upgrade, what is there already counts as read.
	if _, err := s.db.Exec(undoProfiles + `DROP TABLE reading; DROP TABLE unsubscribed; ALTER TABLE channels DROP COLUMN introduced; PRAGMA user_version = 4`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = must[*Store](t)(Open(path))
	want("upgraded", nil)
	say("m5", "a_2", "")
	want("after the upgrade", map[string]int{"a_2": 1})
	s.Close()
	if _, err := s.Unread(ctx); err == nil {
		t.Error("read from a closed database")
	}
}
