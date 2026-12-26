package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/types/known/timestamppb"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
)

func open(t *testing.T) *Store {
	s, err := Open(filepath.Join(t.TempDir(), "with space?#.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestTxRollsBack(t *testing.T) {
	s, ctx, boom := open(t), context.Background(), errors.New("boom")
	err := s.Tx(ctx, func(q *Queries) error {
		if err := q.PutAgent(ctx, &pb.Agent{Id: "a", Name: "A"}); err != nil {
			return err
		}
		if err := q.AddEvent(ctx, &pb.Event{}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if _, err := s.Agent(ctx, "a"); !errors.Is(err, ErrNotFound) {
		t.Errorf("agent survived: %v", err)
	}
	if n, err := s.LastSequence(ctx); n != 0 || err != nil {
		t.Errorf("event survived: %d, %v", n, err)
	}
}

func TestConflictsAndMissing(t *testing.T) {
	s, ctx := open(t), context.Background()
	put := func(a *pb.Agent, want error) {
		t.Helper()
		if err := s.PutAgent(ctx, a); !errors.Is(err, want) {
			t.Errorf("got %v, want %v", err, want)
		}
	}
	put(&pb.Agent{Id: "a", Name: "Lead"}, nil)
	put(&pb.Agent{Id: "b", Name: "LEAD"}, ErrConflict)
	put(&pb.Agent{Id: "a", Name: "Lead", DeleteTime: timestamppb.Now()}, nil)
	put(&pb.Agent{Id: "b", Name: "LEAD"}, nil)

	if err := s.AddMessage(ctx, &pb.Message{Id: "m1"}, "k"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMessage(ctx, &pb.Message{Id: "m2"}, "k"); !errors.Is(err, ErrConflict) {
		t.Errorf("reused key: %v", err)
	}
	unknown := &pb.Message{Id: "m3", Deliveries: []*pb.Delivery{{AgentId: "nobody"}}}
	if err := s.AddMessage(ctx, unknown, ""); err == nil {
		t.Error("stored a delivery to an unknown agent")
	}
	if _, err := s.Message(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
	if _, err := s.Session(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
}

func TestClosedDatabaseReportsErrors(t *testing.T) {
	s, ctx := open(t), context.Background()
	s.Close()
	calls := map[string]error{
		"Tx":         s.Tx(ctx, func(*Queries) error { return nil }),
		"PutAgent":   s.PutAgent(ctx, &pb.Agent{}),
		"PutSession": s.PutSession(ctx, &pb.Session{}),
		"AddMessage": s.AddMessage(ctx, &pb.Message{}, ""),
		"AddEvent":   s.AddEvent(ctx, &pb.Event{}),
	}
	_, calls["Agents"] = s.Agents(ctx, true)
	_, _, calls["Sessions"] = s.Sessions(ctx, "", 0, 1)
	_, calls["Events"] = s.Events(ctx, 0, true, 1)
	_, calls["Message"] = s.Message(ctx, "")
	for name, err := range calls {
		if err == nil {
			t.Errorf("%s returned no error", name)
		}
	}
	if _, err := Open(filepath.Join(t.TempDir(), "missing", "x.db")); err == nil {
		t.Error("opened a database in a missing directory")
	}
}
