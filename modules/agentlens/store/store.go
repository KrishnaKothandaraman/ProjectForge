// Package store keeps AgentLens's conversations in SQLite.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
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
	// Conversation is the agent's ID for the user's direct chat with it, a
	// channel's ID, or Between's result for a chat between two agents.
	Conversation string `json:"conversation"`
	// AgentID is the sender, or empty when the message is from the user.
	AgentID string    `json:"agentId"`
	Text    string    `json:"text"`
	Status  Status    `json:"status,omitempty"`
	Error   string    `json:"error,omitempty"`
	Time    time.Time `json:"time"`
	// Number orders messages. Revision grows with every change to any message,
	// so a client can tell which of two copies is newer.
	Number      int64        `json:"number"`
	Revision    int64        `json:"revision"`
	Attachments []Attachment `json:"attachments,omitempty"`
	// Todos are those that the user handed over with the message.
	Todos []HandedItem `json:"todos,omitempty"`
	// ThreadID is set on replies in a thread. It is the ID of the message that
	// the thread belongs to, and that message has Thread.
	ThreadID string  `json:"threadId,omitempty"`
	Thread   *Thread `json:"thread,omitempty"`
}

// Attachment is a file that came with a message.
type Attachment struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"` // MIME type.
	Size int64  `json:"size"`
	// Path is agentd's copy, or ours for a file from the user. It never changes.
	// Browsers do not see it.
	Path string `json:"-"`
}

// Between names the conversation of two agents, whoever writes.
func Between(a, b string) string { return min(a, b) + "~" + max(a, b) }

// schema is version 0 of the database.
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

// upgrades lead from each version to the next. Each runs once per database.
var upgrades = []string{
	// Chats between agents. Reading all of agentd's events again fills in the
	// earlier ones. Applying an event twice is harmless.
	`UPDATE cursor SET sequence = 0;`,
	// Attachments. A message holds what browsers see of them, as JSON. The table
	// finds the file; one attachment can be in several conversations.
	`ALTER TABLE messages ADD COLUMN attachments TEXT NOT NULL DEFAULT '';
	CREATE TABLE attachments (id TEXT PRIMARY KEY, name TEXT NOT NULL, type TEXT NOT NULL, size INTEGER NOT NULL, path TEXT NOT NULL);`,
	// Channels and threads. thread_read is the number of the last reply that the
	// user has seen. Deliveries are those of our own messages, by recipient.
	`ALTER TABLE messages ADD COLUMN thread TEXT NOT NULL DEFAULT '';
	ALTER TABLE messages ADD COLUMN thread_read INTEGER NOT NULL DEFAULT 0;
	CREATE INDEX messages_thread ON messages (thread, number) WHERE thread != '';
	CREATE TABLE channels (id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, todo_id TEXT NOT NULL, time INTEGER NOT NULL);
	CREATE TABLE channel_members (channel TEXT NOT NULL, agent_id TEXT NOT NULL, PRIMARY KEY (channel, agent_id));
	CREATE TABLE deliveries (message TEXT NOT NULL, agent_id TEXT NOT NULL, agent_name TEXT NOT NULL,
		status TEXT NOT NULL, error TEXT NOT NULL, PRIMARY KEY (message, agent_id));`,
	// The user's own picture, in at most one row.
	`CREATE TABLE my_picture (one INTEGER PRIMARY KEY CHECK (one = 1), id TEXT NOT NULL, type TEXT NOT NULL, data BLOB NOT NULL);`,
	// How far the user has read each conversation. So far, all of it.
	`CREATE TABLE reading (conversation TEXT PRIMARY KEY, read INTEGER NOT NULL);
	INSERT INTO reading SELECT conversation, MAX(number) FROM messages GROUP BY conversation;`,
	// The number of the last message before agents need a channel explained, again.
	// This time they learn the user's name.
	`ALTER TABLE channels ADD COLUMN introduced INTEGER NOT NULL DEFAULT 0;
	UPDATE channels SET introduced = (SELECT COALESCE(MAX(number), 0) FROM messages);`,
	// Agents that do not want a thread, by its first message, or a channel. All
	// need channels explained again, to learn that they can choose this.
	`CREATE TABLE unsubscribed (conversation TEXT NOT NULL, agent_id TEXT NOT NULL, PRIMARY KEY (conversation, agent_id));
	UPDATE channels SET introduced = (SELECT COALESCE(MAX(number), 0) FROM messages);`,
	// Profiles of the user, whose agent_id is empty, and of agents. call_names is a
	// JSON list. The user's picture moves here; agents' come from agentd.
	`CREATE TABLE profiles (agent_id TEXT PRIMARY KEY, tag TEXT NOT NULL, name TEXT NOT NULL, call_names TEXT NOT NULL,
		description TEXT NOT NULL, personality TEXT NOT NULL,
		picture_id TEXT NOT NULL DEFAULT '', picture_type TEXT NOT NULL DEFAULT '', picture BLOB);
	INSERT INTO profiles (agent_id, tag, name, call_names, description, personality) VALUES ('', '', '', '[]', '', '');
	UPDATE profiles SET (picture_id, picture_type, picture) = (SELECT id, type, data FROM my_picture) WHERE EXISTS (SELECT 1 FROM my_picture);
	DROP TABLE my_picture;`,
	`ALTER TABLE profiles ADD COLUMN birth_date TEXT NOT NULL DEFAULT '';`,
	// To-dos of each conversation. Not the agendas of channels, which are files.
	`CREATE TABLE checklist_items (id INTEGER PRIMARY KEY AUTOINCREMENT, conversation TEXT NOT NULL, title TEXT NOT NULL,
		added_by TEXT NOT NULL, added_at INTEGER NOT NULL, done_by TEXT, done_at INTEGER);
	CREATE INDEX checklist_items_conversation ON checklist_items (conversation);`,
	// To-dos that came with a message, as JSON.
	`ALTER TABLE messages ADD COLUMN todos TEXT NOT NULL DEFAULT '';`,
}

const columns = `id, conversation, agent_id, text, status, error, time, number, revision, attachments, todos, thread, ` + threadColumn

// nextRevision is evaluated inside each write.
const nextRevision = `(SELECT COALESCE(MAX(revision), 0) + 1 FROM messages)`

type Store struct {
	db    *sql.DB
	files string // Directory of files from the user.
}

// Open opens the database at path. Files from the user are kept next to it.
func Open(path string) (*Store, error) {
	path, err := filepath.Abs(path) // agentd gets the paths of files.
	if err != nil {
		return nil, err
	}
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := prepare(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return &Store{db, filepath.Join(filepath.Dir(path), "attachments")}, nil
}

func prepare(db *sql.DB) error {
	if _, err := db.Exec(schema); err != nil {
		return err
	}
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	for ; version < len(upgrades); version++ {
		if err := upgrade(db, version); err != nil {
			return err
		}
	}
	return nil
}

func upgrade(db *sql.DB, version int) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(upgrades[version] + fmt.Sprintf("PRAGMA user_version = %d;", version+1)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Close() error { return s.db.Close() }

type rowScanner interface{ Scan(...any) error }

func scan(row rowScanner) (*Message, error) {
	m := &Message{}
	var micros int64
	var attachments, handed, thread string
	err := row.Scan(&m.ID, &m.Conversation, &m.AgentID, &m.Text, &m.Status, &m.Error, &micros, &m.Number, &m.Revision, &attachments, &handed, &m.ThreadID, &thread)
	m.Time = time.UnixMicro(micros).UTC()
	if attachments != "" {
		err = json.Unmarshal([]byte(attachments), &m.Attachments)
	}
	if err == nil && handed != "" {
		err = json.Unmarshal([]byte(handed), &m.Todos)
	}
	if err == nil && thread != "" {
		m.Thread, err = parseThread(thread)
	}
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

// Draft is what the user puts into a message. Of its to-dos, only ID and From count.
type Draft struct {
	Text  string
	Files []Attachment
	Todos []HandedItem
}

// AddOwn stores a message from the user, waiting to be sent, and moves its to-dos to
// the list of the conversation.
func (s *Store) AddOwn(ctx context.Context, conversation string, d Draft) (*Message, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	m, err := addOwn(ctx, tx, conversation, "", d)
	if err != nil {
		return nil, err
	}
	return m, tx.Commit()
}

func newID(prefix string) string { return prefix + strings.ToLower(rand.Text()[:12]) }

func addOwn(ctx context.Context, tx *sql.Tx, conversation, thread string, d Draft) (*Message, error) {
	attachments, err := addAttachments(ctx, tx, d.Files)
	if err != nil {
		return nil, err
	}
	handed, err := moveItems(ctx, tx, conversation, d.Todos)
	if err != nil {
		return nil, err
	}
	return scan(tx.QueryRowContext(ctx, `
		INSERT INTO messages (id, conversation, thread, agent_id, text, status, time, attachments, todos, revision)
		VALUES (?, ?, ?, '', ?, ?, ?, ?, ?, `+nextRevision+`) RETURNING `+columns,
		newID("l_"), conversation, thread, d.Text, Pending, time.Now().UnixMicro(), attachments, handed))
}

// Messages returns the newest messages of a conversation, oldest first, without
// the replies in threads. before is a message number to page back from, or 0.
func (s *Store) Messages(ctx context.Context, conversation string, before int64, limit int) ([]*Message, error) {
	messages, err := s.list(ctx, `SELECT `+columns+` FROM messages
		WHERE conversation = ? AND thread = '' AND (? = 0 OR number < ?) ORDER BY number DESC LIMIT ?`, conversation, before, before, limit)
	slices.Reverse(messages)
	return messages, err
}

// AgentChats returns the conversations between agents, the latest one first.
func (s *Store) AgentChats(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT conversation FROM messages
		WHERE conversation LIKE '%~%' GROUP BY conversation ORDER BY MAX(number) DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var chats []string
	for rows.Next() {
		var chat string
		if err := rows.Scan(&chat); err != nil {
			return nil, err
		}
		chats = append(chats, chat)
	}
	return chats, rows.Err()
}

// Attachment returns an attachment by ID, or nil if there is none.
func (s *Store) Attachment(ctx context.Context, id string) (*Attachment, error) {
	a := &Attachment{}
	err := s.db.QueryRowContext(ctx, `SELECT id, name, type, size, path FROM attachments WHERE id = ?`, id).
		Scan(&a.ID, &a.Name, &a.Type, &a.Size, &a.Path)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return a, err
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
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func accept(ctx context.Context, q querier, id, agentdID string, recipients []Recipient) (*Message, error) {
	if err := addDeliveries(ctx, q, id, recipients); err != nil {
		return nil, err
	}
	return optional(scan(q.QueryRowContext(ctx, `
		UPDATE messages SET agentd_id = ?, status = 'sent', error = '', revision = `+nextRevision+`
		WHERE id = ? AND agentd_id IS NULL RETURNING `+columns, agentdID, id)))
}

// Accept links our message to agentd's and marks it as sent. agentd's answer and
// its event both report this; the second one returns nil.
func (s *Store) Accept(ctx context.Context, id, agentdID string, recipients []Recipient) (*Message, error) {
	return accept(ctx, s.db, id, agentdID, recipients)
}

// Check reads from the database and says what is wrong with it, if anything.
func (s *Store) Check(ctx context.Context) error {
	return s.db.QueryRowContext(ctx, `SELECT sequence FROM cursor`).Scan(new(int64))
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
	// Accepted is the ID of our message that became AgentdID, for Recipients.
	Accepted, AgentdID string
	Recipients         []Recipient
	// FromAgent are messages to add, with their IDs. There is one for each
	// conversation that an agent's message belongs to.
	FromAgent []*Message
	// Status is how far the message known to agentd as AgentdID got with one
	// recipient.
	Status    Status
	Error     string
	Recipient Recipient
}

// addAttachments stores where the files of a message are. It returns what the
// message itself keeps.
func addAttachments(ctx context.Context, tx *sql.Tx, attachments []Attachment) (string, error) {
	if len(attachments) == 0 {
		return "", nil
	}
	for _, a := range attachments {
		if _, err := tx.ExecContext(ctx, `INSERT INTO attachments (id, name, type, size, path)
			VALUES (?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`, a.ID, a.Name, a.Type, a.Size, a.Path); err != nil {
			return "", err
		}
	}
	text, err := json.Marshal(attachments)
	return string(text), err
}

// Apply records an event together with its position, so that after a crash each
// one is applied exactly once. It returns the changed messages.
func (s *Store) Apply(ctx context.Context, agentd string, sequence int64, e Event) ([]*Message, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var changed []*Message
	add := func(m *Message, err error) error {
		if m != nil && err == nil {
			changed = append(changed, m)
		}
		return err
	}
	if e.Accepted != "" {
		err = add(accept(ctx, tx, e.Accepted, e.AgentdID, e.Recipients))
	}
	for _, m := range e.FromAgent {
		attachments, addErr := addAttachments(ctx, tx, m.Attachments)
		// A reply whose thread is unknown goes to the conversation itself.
		added, insertErr := optional(scan(tx.QueryRowContext(ctx, `
			INSERT INTO messages (id, conversation, thread, agent_id, text, status, time, attachments, revision)
			VALUES (?1, ?2, COALESCE((SELECT id FROM messages WHERE id = ?3 AND conversation = ?2 AND thread = ''), ''),
				?4, ?5, '', ?6, ?7, `+nextRevision+`) ON CONFLICT DO NOTHING RETURNING `+columns,
			m.ID, m.Conversation, m.ThreadID, m.AgentID, m.Text, m.Time.UnixMicro(), attachments)))
		err = errors.Join(err, addErr, add(added, insertErr))
		if err == nil && added != nil && added.ThreadID != "" {
			err = add(touch(ctx, tx, added.ThreadID))
		}
	}
	if e.Status != "" {
		err = errors.Join(err, add(setDelivery(ctx, tx, e)))
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE cursor SET agentd = ?, sequence = ?`, agentd, sequence); err != nil {
		return nil, err
	}
	return changed, tx.Commit()
}
