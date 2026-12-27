// Package store keeps agentd's durable state in SQLite.
//
// Records are stored as protobuf JSON next to the few columns that queries
// need, so the database stays readable with the sqlite3 shell.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("already exists")
)

const schema = `
CREATE TABLE IF NOT EXISTS agents (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	parent_id TEXT NOT NULL,
	state INTEGER NOT NULL,
	deleted INTEGER NOT NULL,
	data TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS agents_name ON agents (name COLLATE NOCASE) WHERE deleted = 0;
CREATE TABLE IF NOT EXISTS sessions (
	number INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL UNIQUE,
	agent_id TEXT NOT NULL REFERENCES agents (id),
	data TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS messages (
	id TEXT PRIMARY KEY,
	idempotency_key TEXT UNIQUE,
	data TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS deliveries (
	number INTEGER PRIMARY KEY AUTOINCREMENT,
	message_id TEXT NOT NULL REFERENCES messages (id),
	agent_id TEXT NOT NULL REFERENCES agents (id),
	state INTEGER NOT NULL,
	error TEXT NOT NULL DEFAULT '',
	updated INTEGER NOT NULL,
	UNIQUE (message_id, agent_id)
);
CREATE INDEX IF NOT EXISTS deliveries_agent ON deliveries (agent_id, state);
CREATE TABLE IF NOT EXISTS events (
	sequence INTEGER PRIMARY KEY AUTOINCREMENT,
	session_update INTEGER NOT NULL,
	data TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS account_limits (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	data TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS shared_instructions (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	text TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS schedules (
	number INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL UNIQUE,
	agent_id TEXT NOT NULL REFERENCES agents (id),
	next INTEGER,
	next_set INTEGER NOT NULL,
	data TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS runs (
	number INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL UNIQUE,
	schedule_id TEXT NOT NULL REFERENCES schedules (id) ON DELETE CASCADE,
	agent_id TEXT NOT NULL REFERENCES agents (id),
	message_id TEXT UNIQUE,
	due INTEGER,
	state INTEGER NOT NULL,
	data TEXT NOT NULL,
	UNIQUE (schedule_id, due)
);
CREATE INDEX IF NOT EXISTS runs_agent ON runs (agent_id, state);
`

type querier interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// Queries reads and writes records, inside or outside a transaction.
type Queries struct{ q querier }

// Store is an open database.
type Store struct {
	Queries
	db *sql.DB
}

// Open opens the database at path, creating it when missing. It fails if that would
// lose the values of removed fields, see SavedFields.
func Open(path string) (*Store, error) {
	dsn := fileURL(path) + "?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection serializes access, so a Store must not be used inside Tx.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	s := &Store{Queries{db}, db}
	ctx := context.Background()
	if err := s.Tx(ctx, func(q *Queries) error { return dropRemoved(ctx, q.q, savedFile(path)) }); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Tx runs fn in a transaction. fn must use only the Queries it is given.
func (s *Store) Tx(ctx context.Context, fn func(*Queries) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(&Queries{tx}); err != nil {
		return err
	}
	return tx.Commit()
}

func encode(m proto.Message) (string, error) {
	data, err := protojson.Marshal(m)
	return string(data), err
}

func decode[M proto.Message](data string, m M) (M, error) {
	return m, protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal([]byte(data), m)
}

func translate(err error) error {
	var sqliteErr *sqlite.Error
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNotFound
	case errors.As(err, &sqliteErr) && sqliteErr.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE:
		return ErrConflict
	}
	return err
}

// column collects a single-column result.
func column[T any](ctx context.Context, q querier, query string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []T
	for rows.Next() {
		var value T
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

func decodeAll[M proto.Message](data []string, err error, make func() M) ([]M, error) {
	if err != nil {
		return nil, err
	}
	var out []M
	for _, d := range data {
		m, err := decode(d, make())
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// PutAgent inserts or updates an agent. A taken name gives ErrConflict.
func (s *Queries) PutAgent(ctx context.Context, a *pb.Agent) error {
	data, err := encode(a)
	if err != nil {
		return err
	}
	_, err = s.q.ExecContext(ctx, `
		INSERT INTO agents (id, name, parent_id, state, deleted, data) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET name = excluded.name, state = excluded.state,
			deleted = excluded.deleted, data = excluded.data`,
		a.Id, a.Name, a.ParentId, a.State, a.DeleteTime != nil, data)
	return translate(err)
}

// Agent returns an agent, deleted ones included.
func (s *Queries) Agent(ctx context.Context, id string) (*pb.Agent, error) {
	var data string
	if err := s.q.QueryRowContext(ctx, `SELECT data FROM agents WHERE id = ?`, id).Scan(&data); err != nil {
		return nil, translate(err)
	}
	return decode(data, &pb.Agent{})
}

// Agents returns all agents, oldest first.
func (s *Queries) Agents(ctx context.Context, includeDeleted bool) ([]*pb.Agent, error) {
	data, err := column[string](ctx, s.q, `SELECT data FROM agents WHERE deleted = 0 OR ? ORDER BY rowid`, includeDeleted)
	return decodeAll(data, err, func() *pb.Agent { return &pb.Agent{} })
}

// CountAgents returns how many agents are in a state.
func (s *Queries) CountAgents(ctx context.Context, state pb.AgentState) (n int, err error) {
	err = s.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM agents WHERE state = ?`, state).Scan(&n)
	return n, err
}

func (s *Queries) PutSession(ctx context.Context, session *pb.Session) error {
	data, err := encode(session)
	if err != nil {
		return err
	}
	_, err = s.q.ExecContext(ctx, `
		INSERT INTO sessions (id, agent_id, data) VALUES (?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET data = excluded.data`, session.Id, session.AgentId, data)
	return translate(err)
}

func (s *Queries) Session(ctx context.Context, id string) (*pb.Session, error) {
	var data string
	if err := s.q.QueryRowContext(ctx, `SELECT data FROM sessions WHERE id = ?`, id).Scan(&data); err != nil {
		return nil, translate(err)
	}
	return decode(data, &pb.Session{})
}

// Sessions returns a page of sessions, newest first, of one agent or of all
// when agentID is empty. Pass the returned cursor to get the next page; it is 0
// on the last one.
func (s *Queries) Sessions(ctx context.Context, agentID string, before int64, limit int) ([]*pb.Session, int64, error) {
	const where = ` FROM sessions WHERE (? = '' OR agent_id = ?) AND (? = 0 OR number < ?) ORDER BY number DESC LIMIT ?`
	args := []any{agentID, agentID, before, before, limit + 1}
	numbers, err := column[int64](ctx, s.q, `SELECT number`+where, args...)
	if err != nil {
		return nil, 0, err
	}
	data, err := column[string](ctx, s.q, `SELECT data`+where, args...)
	sessions, err := decodeAll(data, err, func() *pb.Session { return &pb.Session{} })
	if err != nil || len(sessions) <= limit {
		return sessions, 0, err
	}
	return sessions[:limit], numbers[limit-1], nil
}

// AddMessage stores a message and its deliveries. A non-empty idempotency key
// that was used before gives ErrConflict.
func (s *Queries) AddMessage(ctx context.Context, m *pb.Message, idempotencyKey string) error {
	bare := proto.CloneOf(m)
	bare.Deliveries = nil
	data, err := encode(bare)
	if err != nil {
		return err
	}
	key := sql.NullString{String: idempotencyKey, Valid: idempotencyKey != ""}
	if _, err := s.q.ExecContext(ctx, `INSERT INTO messages (id, idempotency_key, data) VALUES (?, ?, ?)`, m.Id, key, data); err != nil {
		return translate(err)
	}
	for _, d := range m.Deliveries {
		if _, err := s.q.ExecContext(ctx, `INSERT INTO deliveries (message_id, agent_id, state, updated) VALUES (?, ?, ?, ?)`,
			m.Id, d.AgentId, d.State, d.UpdateTime.AsTime().UnixMicro()); err != nil {
			return translate(err)
		}
	}
	return nil
}

// Message returns a message with its deliveries.
func (s *Queries) Message(ctx context.Context, id string) (*pb.Message, error) {
	return s.message(ctx, `SELECT data FROM messages WHERE id = ?`, id)
}

func (s *Queries) MessageByKey(ctx context.Context, idempotencyKey string) (*pb.Message, error) {
	return s.message(ctx, `SELECT data FROM messages WHERE idempotency_key = ?`, idempotencyKey)
}

func (s *Queries) message(ctx context.Context, query string, arg any) (*pb.Message, error) {
	var data string
	if err := s.q.QueryRowContext(ctx, query, arg).Scan(&data); err != nil {
		return nil, translate(err)
	}
	m, err := decode(data, &pb.Message{})
	if err != nil {
		return nil, err
	}
	rows, err := s.q.QueryContext(ctx, `SELECT agent_id, state, error, updated FROM deliveries WHERE message_id = ? ORDER BY number`, m.Id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		d := &pb.Delivery{}
		var updated int64
		if err := rows.Scan(&d.AgentId, &d.State, &d.Error, &updated); err != nil {
			return nil, err
		}
		d.UpdateTime = timestamppb.New(time.UnixMicro(updated))
		m.Deliveries = append(m.Deliveries, d)
	}
	return m, rows.Err()
}

// SetDelivery records a delivery's new state.
func (s *Queries) SetDelivery(ctx context.Context, messageID string, d *pb.Delivery) error {
	_, err := s.q.ExecContext(ctx, `UPDATE deliveries SET state = ?, error = ?, updated = ? WHERE message_id = ? AND agent_id = ?`,
		d.State, d.Error, d.UpdateTime.AsTime().UnixMicro(), messageID, d.AgentId)
	return err
}

// MessageIDs returns an agent's messages in a delivery state, oldest first.
func (s *Queries) MessageIDs(ctx context.Context, agentID string, state pb.DeliveryState) ([]string, error) {
	return column[string](ctx, s.q, `SELECT message_id FROM deliveries WHERE agent_id = ? AND state = ? ORDER BY number`, agentID, state)
}

// AgentsWithQueued returns agents that have queued messages, longest wait first.
func (s *Queries) AgentsWithQueued(ctx context.Context) ([]string, error) {
	return column[string](ctx, s.q, `SELECT agent_id FROM deliveries WHERE state = ? GROUP BY agent_id ORDER BY MIN(number)`,
		pb.DeliveryState_DELIVERY_STATE_QUEUED)
}

// AddEvent appends an event and sets its sequence.
func (s *Queries) AddEvent(ctx context.Context, e *pb.Event) error {
	data, err := encode(e)
	if err != nil {
		return err
	}
	result, err := s.q.ExecContext(ctx, `INSERT INTO events (session_update, data) VALUES (?, ?)`, e.GetSessionUpdate() != nil, data)
	if err != nil {
		return err
	}
	e.Sequence, err = result.LastInsertId()
	return err
}

// Events returns up to limit events after a sequence.
func (s *Queries) Events(ctx context.Context, after int64, sessionUpdates bool, limit int) ([]*pb.Event, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT sequence, data FROM events WHERE sequence > ? AND (? OR session_update = 0) ORDER BY sequence LIMIT ?`,
		after, sessionUpdates, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []*pb.Event
	for rows.Next() {
		var sequence int64
		var data string
		if err := rows.Scan(&sequence, &data); err != nil {
			return nil, err
		}
		e, err := decode(data, &pb.Event{})
		if err != nil {
			return nil, err
		}
		e.Sequence = sequence
		events = append(events, e)
	}
	return events, rows.Err()
}

// LastSequence returns the newest event's sequence, or 0.
func (s *Queries) LastSequence(ctx context.Context) (n int64, err error) {
	err = s.q.QueryRowContext(ctx, `SELECT COALESCE(MAX(sequence), 0) FROM events`).Scan(&n)
	return n, err
}

// IdempotencyKey scopes a caller's key to that caller.
func IdempotencyKey(sender *pb.Participant, key string) string {
	if key == "" {
		return ""
	}
	return strings.Join([]string{sender.GetAgentId(), sender.GetClient(), key}, "\x1f")
}
