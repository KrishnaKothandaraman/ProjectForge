package store

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// undoChannels takes a database back to the version before channels, and so also
// before the user's picture and what is unread.
const undoChannels = `DROP INDEX messages_thread; ALTER TABLE messages DROP COLUMN thread; ALTER TABLE messages DROP COLUMN thread_read;
	DROP TABLE channels; DROP TABLE channel_members; DROP TABLE deliveries; DROP TABLE profiles; DROP TABLE reading; DROP TABLE unsubscribed; DROP TABLE checklist_items; ALTER TABLE messages DROP COLUMN todos;`

// undoProfiles brings back version 7.
const undoProfiles = `DROP TABLE checklist_items; ALTER TABLE messages DROP COLUMN todos; DROP TABLE profiles; CREATE TABLE my_picture (one INTEGER PRIMARY KEY CHECK (one = 1), id TEXT NOT NULL, type TEXT NOT NULL, data BLOB NOT NULL);`

func TestStore(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "a b?.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, text := range []string{"one", "two", "three"} {
		m, err := s.AddOwn(ctx, "c", Draft{Text: text})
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
		if len(m) == 0 {
			return nil
		}
		return m[0]
	}
	if m := apply(1, Event{Accepted: ids[0], AgentdID: "m1"}); m.Status != Sent {
		t.Errorf("accepted = %+v", m)
	}
	read := apply(2, Event{AgentdID: "m1", Status: Read})
	// agentd's answer arriving after its events must not undo them.
	if m, err := s.Accept(ctx, ids[0], "m1", nil); m != nil || err != nil {
		t.Errorf("late answer changed %+v, %v", m, err)
	}
	reply := Event{FromAgent: []*Message{{ID: "m2", Conversation: "c", AgentID: "a", Text: "hi", Time: time.Now()}}}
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

func TestAttachments(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "lens.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// A database from before attachments keeps its messages and its place.
	if _, err := s.Apply(ctx, "d", 3, Event{FromAgent: []*Message{{ID: "old", Conversation: "a", AgentID: "a"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(undoChannels + `ALTER TABLE messages DROP COLUMN attachments; DROP TABLE attachments; PRAGMA user_version = 1`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Cursor(ctx, "d"); n != 3 || err != nil {
		t.Errorf("cursor = %d, %v", n, err)
	}

	file := Attachment{ID: "f", Name: "a.png", Type: "image/png", Size: 3, Path: "/x/a.png"}
	event := Event{FromAgent: []*Message{
		{ID: "1", Conversation: "a", AgentID: "a", Attachments: []Attachment{file}},
		{ID: "2", Conversation: "b", AgentID: "a", Attachments: []Attachment{file}}, // The same file in two chats.
	}}
	if added, err := s.Apply(ctx, "d", 4, event); err != nil || len(added) != 2 {
		t.Fatalf("added = %v, %v", added, err)
	}
	messages, err := s.Messages(ctx, "a", 0, 10)
	if err != nil || len(messages) != 2 || messages[0].Attachments != nil || len(messages[1].Attachments) != 1 {
		t.Fatalf("messages = %v, %v", messages, err)
	}
	public := file
	public.Path = ""
	if got := messages[1].Attachments[0]; got != public {
		t.Errorf("attachment = %v", got)
	}
	if got, err := s.Attachment(ctx, "f"); err != nil || *got != file {
		t.Errorf("attachment = %v, %v", got, err)
	}
	if got, err := s.Attachment(ctx, "/x/a.png"); err != nil || got != nil {
		t.Errorf("unknown attachment = %v, %v", got, err)
	}
	s.Close()
	if _, err := s.Attachment(ctx, "f"); err == nil {
		t.Error("read an attachment from a closed database")
	}
}

func TestAgentChats(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "lens.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ab, bc := Between("a", "b"), Between("c", "b")
	if ab != Between("b", "a") || ab == bc {
		t.Errorf("names = %q, %q", ab, bc)
	}
	event := Event{FromAgent: []*Message{
		{ID: "1", Conversation: ab, AgentID: "a"}, {ID: "2", Conversation: bc, AgentID: "b"},
		{ID: "3", Conversation: "a", AgentID: "a"}, {ID: "4", Conversation: ab, AgentID: "b"},
	}}
	if added, err := s.Apply(ctx, "d", 7, event); err != nil || len(added) != 4 {
		t.Errorf("added = %v, %v", added, err)
	}
	if chats, err := s.AgentChats(ctx); err != nil || !slices.Equal(chats, []string{ab, bc}) {
		t.Errorf("chats = %v, %v", chats, err)
	}

	// A database from before these chats reads agentd's events again, once.
	if _, err := s.db.Exec(undoChannels + `ALTER TABLE messages DROP COLUMN attachments; DROP TABLE attachments; PRAGMA user_version = 0`); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int64{0, 7} {
		s.Close()
		if s, err = Open(path); err != nil {
			t.Fatal(err)
		}
		if n, err := s.Cursor(ctx, "d"); n != want || err != nil {
			t.Errorf("cursor = %d, %v; want %d", n, err, want)
		}
		if again, err := s.Apply(ctx, "d", 7, event); err != nil || len(again) != 0 {
			t.Errorf("applied again = %v, %v", again, err)
		}
	}
	s.Close()
	if _, err := s.AgentChats(ctx); err == nil {
		t.Error("read chats from a closed database")
	}
}
