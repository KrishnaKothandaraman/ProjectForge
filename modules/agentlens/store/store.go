// Package store keeps AgentLens's conversations in SQLite.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Status is how far a message of ours has got. The UI shows it as ticks.
type Status string

const (
	Pending   Status = "pending"   // Stored here, not yet accepted by agentd.
	Sent      Status = "sent"      // One tick: stored by agentd.
	Delivered Status = "delivered" // Two ticks: handed to the agent.
	Read      Status = "read"      // Two blue ticks: in the agent's context.
	Failed    Status = "failed"
)

type Message struct {
	ID string `json:"id"`
	// Conversation is the agent's ID for a direct chat.
	Conversation string `json:"conversation"`
	// AgentID is the sender, or empty when the message is from the user.
	AgentID string    `json:"agentId"`
	Text    string    `json:"text"`
	Status  Status    `json:"status,omitempty"`
	Error   string    `json:"error,omitempty"`
	Time    time.Time `json:"time"`
	// Number orders messages. Revision grows with every change to any message,
	// so a client can tell which of two copies is newer.
	Number   int64 `json:"number"`
	Revision int64 `json:"revision"`
}

const schema = `
CREATE TABLE IF NOT EXISTS messages (
	number INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL UNIQUE,
	conversation TEXT NOT NULL,
	agent_id TEXT NOT NULL,
	text TEXT NOT NULL,
	status TEXT NOT NULL,
	error TEXT NOT NULL DEFAULT '',
	time INTEGER NOT NULL,
	revision INTEGER NOT NULL,
	agentd_id TEXT UNIQUE
);
CREATE INDEX IF NOT EXISTS messages_conversation ON messages (conversation, number);
CREATE INDEX IF NOT EXISTS messages_pending ON messages (number) WHERE status = 'pending';
-- One row: which agentd we follow and the last event we applied.
CREATE TABLE IF NOT EXISTS cursor (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	agentd TEXT NOT NULL,
	sequence INTEGER NOT NULL
);
INSERT OR IGNORE INTO cursor VALUES (1, '', 0);
`

const columns = `id, conversation, agent_id, text, status, error, time, number, revision`

// nextRevision is evaluated inside each write.
const nextRevision = `(SELECT COALESCE(MAX(revision), 0) + 1 FROM messages)`

type Store struct{ db *sql.DB }

func Open(path string) (*Store, error) {
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return &Store{db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

type rowScanner interface{ Scan(...any) error }

func scan(row rowScanner) (*Message, error) {
	m := &Message{}
	var micros int64
	err := row.Scan(&m.ID, &m.Conversation, &m.AgentID, &m.Text, &m.Status, &m.Error, &micros, &m.Number, &m.Revision)
	m.Time = time.UnixMicro(micros).UTC()
	return m, err
}

// optional turns "no row" into a nil message.
func optional(m *Message, err error) (*Message, error) {
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return m, err
}

func (s *Store) list(ctx context.Context, query string, args ...any) ([]*Message, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages := []*Message{}
	for rows.Next() {
		m, err := scan(rows)
		if err != nil {
			return nil, err
		}
		messages = append(messages, m)
	}
	return messages, rows.Err()
}

// AddOwn stores a message from the user, waiting to be sent.
func (s *Store) AddOwn(ctx context.Context, conversation, text string) (*Message, error) {
	return scan(s.db.QueryRowContext(ctx, `
		INSERT INTO messages (id, conversation, agent_id, text, status, time, revision)
		VALUES (?, ?, '', ?, ?, ?, `+nextRevision+`) RETURNING `+columns,
		"l_"+strings.ToLower(rand.Text()[:12]), conversation, text, Pending, time.Now().UnixMicro()))
}

// Messages returns the newest messages of a conversation, oldest first. before
// is a message number to page back from, or 0.
func (s *Store) Messages(ctx context.Context, conversation string, before int64, limit int) ([]*Message, error) {
	messages, err := s.list(ctx, `SELECT `+columns+` FROM messages
		WHERE conversation = ? AND (? = 0 OR number < ?) ORDER BY number DESC LIMIT ?`, conversation, before, before, limit)
	slices.Reverse(messages)
	return messages, err
}

// Pending returns messages that agentd has not accepted, oldest first.
func (s *Store) Pending(ctx context.Context) ([]*Message, error) {
	return s.list(ctx, `SELECT `+columns+` FROM messages WHERE status = 'pending' ORDER BY number`)
}

// Fail marks a pending message as refused. It returns nil if the message has
// moved on.
func (s *Store) Fail(ctx context.Context, id, reason string) (*Message, error) {
	return optional(scan(s.db.QueryRowContext(ctx, `
		UPDATE messages SET status = 'failed', error = ?, revision = `+nextRevision+`
		WHERE id = ? AND status = 'pending' RETURNING `+columns, reason, id)))
}

type querier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func accept(ctx context.Context, q querier, id, agentdID string) (*Message, error) {
	return optional(scan(q.QueryRowContext(ctx, `
		UPDATE messages SET agentd_id = ?, status = 'sent', error = '', revision = `+nextRevision+`
		WHERE id = ? AND agentd_id IS NULL RETURNING `+columns, agentdID, id)))
}

// Accept links our message to agentd's and marks it as sent. agentd's answer and
// its event both report this; the second one returns nil.
func (s *Store) Accept(ctx context.Context, id, agentdID string) (*Message, error) {
	return accept(ctx, s.db, id, agentdID)
}

// Cursor returns the last applied event for an agentd, or 0 when it is not the
// one we followed before.
func (s *Store) Cursor(ctx context.Context, agentd string) (sequence int64, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT CASE agentd WHEN ? THEN sequence ELSE 0 END FROM cursor`, agentd).Scan(&sequence)
	return sequence, err
}

// Event is an agentd event reduced to what it changes here. At most one of the
// groups is set.
type Event struct {
	// Accepted is the ID of our message that became AgentdID.
	Accepted, AgentdID string
	// Reply is a message from an agent. AgentdID is set as well.
	Reply *Message
	// Status changes the message known to agentd as AgentdID.
	Status Status
	Error  string
}

// Apply records an event together with its position, so that after a crash each
// one is applied exactly once. It returns the changed message, if any.
func (s *Store) Apply(ctx context.Context, agentd string, sequence int64, e Event) (*Message, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var changed *Message
	switch {
	case e.Accepted != "":
		changed, err = accept(ctx, tx, e.Accepted, e.AgentdID)
	case e.Reply != nil:
		r := e.Reply
		changed, err = optional(scan(tx.QueryRowContext(ctx, `
			INSERT INTO messages (id, conversation, agent_id, text, status, time, agentd_id, revision)
			VALUES (?, ?, ?, ?, '', ?, ?, `+nextRevision+`) ON CONFLICT DO NOTHING RETURNING `+columns,
			e.AgentdID, r.Conversation, r.AgentID, r.Text, r.Time.UnixMicro(), e.AgentdID)))
	case e.Status != "":
		changed, err = optional(scan(tx.QueryRowContext(ctx, `
			UPDATE messages SET status = ?, error = ?, revision = `+nextRevision+`
			WHERE agentd_id = ? AND agent_id = '' RETURNING `+columns, e.Status, e.Error, e.AgentdID)))
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE cursor SET agentd = ?, sequence = ?`, agentd, sequence); err != nil {
		return nil, err
	}
	return changed, tx.Commit()
}
