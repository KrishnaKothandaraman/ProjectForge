package store

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "lens.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func TestChannels(t *testing.T) {
	ctx, s := context.Background(), open(t)
	c := &Channel{Name: "ops", TodoID: "pf1", Members: []string{"a_1", "a_2"}}
	if err := s.AddChannel(ctx, c); err != nil || c.ID == "" {
		t.Fatal(c, err)
	}
	if err := s.AddChannel(ctx, &Channel{Name: "ops"}); err != ErrNameTaken {
		t.Fatal("second channel with the name:", err)
	}
	if err := s.SetMembers(ctx, c.ID, []string{"a_1", "a_3"}); err != nil {
		t.Fatal(err)
	}
	got := must[[]Channel](t)(s.Channels(ctx))
	if len(got) != 1 || got[0].TodoID != "pf1" || !slices.Equal(got[0].Members, []string{"a_1", "a_3"}) {
		t.Fatalf("channels = %+v", got)
	}
}

// After the upgrade, agents get the channels they know explained once more.
func TestIntroduceAgain(t *testing.T) {
	ctx, s := context.Background(), open(t)
	c := &Channel{Name: "ops", Members: []string{"a_1"}}
	if err := s.AddChannel(ctx, c); err != nil {
		t.Fatal(err)
	}
	say := func(agentdID string, want int) {
		t.Helper()
		m := must[*Message](t)(s.AddOwn(ctx, c.ID, Draft{Text: "hi"}))
		must[*Message](t)(s.Accept(ctx, m.ID, agentdID, []Recipient{{"a_1", "Ann"}}))
		if got := must[[]string](t)(s.Reached(ctx, c.ID)); len(got) != want {
			t.Errorf("reached after %s = %v", agentdID, got)
		}
	}
	say("m_1", 1)
	if _, err := s.db.Exec(`ALTER TABLE channels DROP COLUMN introduced; PRAGMA user_version = 5`); err != nil {
		t.Fatal(err)
	}
	if err := upgrade(s.db, 5); err != nil {
		t.Fatal(err)
	}
	if got := must[[]string](t)(s.Reached(ctx, c.ID)); len(got) != 0 {
		t.Errorf("reached after the upgrade = %v", got)
	}
	say("m_2", 1)

	// The upgrade to unsubscribing does the same.
	if _, err := s.db.Exec(`DROP TABLE unsubscribed`); err != nil {
		t.Fatal(err)
	}
	if err := upgrade(s.db, 6); err != nil {
		t.Fatal(err)
	}
	if got := must[[]string](t)(s.Reached(ctx, c.ID)); len(got) != 0 {
		t.Errorf("reached after the second upgrade = %v", got)
	}
}

func TestDeliveries(t *testing.T) {
	ctx, s := context.Background(), open(t)
	c := &Channel{Name: "ops"}
	if err := s.AddChannel(ctx, c); err != nil {
		t.Fatal(err)
	}
	m := must[*Message](t)(s.AddOwn(ctx, c.ID, Draft{Text: "hi"}))
	must[*Message](t)(s.Accept(ctx, m.ID, "m_1", []Recipient{{"a_1", "Ann"}, {"a_2", "Bob"}}))
	if got := must[[]string](t)(s.Reached(ctx, c.ID)); len(got) != 2 {
		t.Fatalf("reached = %v", got)
	}
	for i, step := range []struct {
		to     Recipient
		status Status
		err    string
		want   Status
		reason string
	}{
		{Recipient{"a_1", "Ann"}, Read, "", Sent, ""},
		{Recipient{"a_2", "Bob"}, Delivered, "", Delivered, ""},
		{Recipient{"a_2", "Bob"}, Read, "", Read, ""},
		{Recipient{"a_2", "Robert"}, Failed, "stopped", Failed, "Robert: stopped"}, // Renamed.
	} {
		if _, err := s.Apply(ctx, "d", int64(i+1), Event{AgentdID: "m_1", Status: step.status, Error: step.err, Recipient: step.to}); err != nil {
			t.Fatal(err)
		}
		got := must[*Message](t)(s.Message(ctx, m.ID))
		if got.Status != step.want || got.Error != step.reason {
			t.Errorf("after step %d: %s %q, want %s %q", i, got.Status, got.Error, step.want, step.reason)
		}
	}
}

func TestThreads(t *testing.T) {
	ctx, s := context.Background(), open(t)
	root := must[*Message](t)(s.AddOwn(ctx, "a_1", Draft{Text: "root"}))
	_, changed, err := s.AddReply(ctx, root, Draft{Text: "mine"})
	if err != nil || changed.Thread == nil || changed.Thread.Replies != 1 || changed.Thread.Unread {
		t.Fatalf("after my reply: %+v, %v", changed, err)
	}
	reply := &Message{ID: "m_9", Conversation: "a_1", AgentID: "a_1", Text: "theirs", Time: time.Now(), ThreadID: root.ID}
	got, err := s.Apply(ctx, "d", 1, Event{AgentdID: "m_9", FromAgent: []*Message{reply}})
	if err != nil || len(got) != 2 || got[0].ID != "m_9" || got[1].ID != root.ID || !got[1].Thread.Unread || got[1].Thread.Replies != 2 {
		t.Fatalf("after an agent's reply: %+v, %v", got, err)
	}
	if u := must[[]UnreadThread](t)(s.UnreadThreads(ctx)); len(u) != 1 || u[0].ID != root.ID || u[0].Conversation != "a_1" || u[0].Text != "root" || !u[0].LastTime.Equal(got[1].Thread.LastTime) {
		t.Fatalf("unread = %+v", u)
	}
	if main := must[[]*Message](t)(s.Messages(ctx, "a_1", 0, 50)); len(main) != 1 || main[0].Thread == nil {
		t.Fatalf("the conversation shows %+v", main)
	}
	replies := must[[]*Message](t)(s.Thread(ctx, root.ID))[1:]
	if len(replies) != 2 || replies[1].ID != "m_9" {
		t.Fatalf("replies = %+v", replies)
	}
	if m := must[*Message](t)(s.ReadThread(ctx, root.ID, replies[1].Number)); m == nil || m.Thread.Unread {
		t.Fatalf("after reading: %+v", m)
	}
	if m := must[*Message](t)(s.ReadThread(ctx, root.ID, replies[1].Number)); m != nil {
		t.Fatalf("reading twice changed %+v", m)
	}
	if u := must[[]UnreadThread](t)(s.UnreadThreads(ctx)); u == nil || len(u) != 0 {
		t.Fatalf("unread after reading = %#v", u)
	}
	// A reply in a thread we do not have must not be lost.
	lost := &Message{ID: "m_10", Conversation: "a_1", AgentID: "a_1", Text: "hm", Time: time.Now(), ThreadID: "gone"}
	if got, err := s.Apply(ctx, "d", 2, Event{AgentdID: "m_10", FromAgent: []*Message{lost}}); err != nil || len(got) != 1 || got[0].ThreadID != "" {
		t.Fatalf("reply without a root: %+v, %v", got, err)
	}
	if m := must[*Message](t)(s.Message(ctx, "nope")); m != nil {
		t.Fatal(m)
	}
}

func TestUpgradeToChannels(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "lens.db")
	s := must[*Store](t)(Open(path))
	m := must[*Message](t)(s.AddOwn(ctx, "a_1", Draft{Text: "old"}))
	if _, err := s.db.Exec(undoChannels + `PRAGMA user_version = 2`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = must[*Store](t)(Open(path))
	defer s.Close()
	got := must[[]*Message](t)(s.Messages(ctx, "a_1", 0, 50))
	if len(got) != 1 || got[0].ID != m.ID || got[0].Text != "old" || got[0].Thread != nil {
		t.Fatalf("after the upgrade: %+v", got)
	}
	if err := s.AddChannel(ctx, &Channel{Name: "new"}); err != nil {
		t.Fatal(err)
	}
}

func TestUnreadThreadsOrder(t *testing.T) {
	ctx, s := context.Background(), open(t)
	first := must[*Message](t)(s.AddOwn(ctx, "a_1", Draft{Text: strings.Repeat("é", 400)}))
	second := must[*Message](t)(s.AddOwn(ctx, "a_1", Draft{Text: "second"}))
	must[*Message](t)(s.AddOwn(ctx, "a_1", Draft{Text: "no replies"}))
	now := time.Now()
	for i, root := range []*Message{second, first} {
		id := fmt.Sprintf("m_%d", i)
		reply := &Message{ID: id, Conversation: "a_1", AgentID: "a_1", Text: "reply", Time: now.Add(time.Duration(i) * time.Second), ThreadID: root.ID}
		if _, err := s.Apply(ctx, "d", int64(i+1), Event{AgentdID: id, FromAgent: []*Message{reply}}); err != nil {
			t.Fatal(err)
		}
	}
	u := must[[]UnreadThread](t)(s.UnreadThreads(ctx))
	if len(u) != 2 || u[0].ID != first.ID || u[1].ID != second.ID || u[0].Text != strings.Repeat("é", 300) {
		t.Errorf("unread = %+v", u)
	}
	if err := s.ReadChat(ctx, "a_1", 1000); err != nil {
		t.Fatal(err)
	}
	if u := must[[]UnreadThread](t)(s.UnreadThreads(ctx)); len(u) != 2 {
		t.Errorf("reading the chat left %d unread threads, want 2", len(u))
	}
}
