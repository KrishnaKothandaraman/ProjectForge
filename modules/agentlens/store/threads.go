package store

import (
	"context"
	"encoding/json"
	"time"
)

// Thread sums up the replies to a message.
type Thread struct {
	Replies  int       `json:"replies"`
	LastTime time.Time `json:"lastTime"`
	// AgentIDs are those who replied. The user is "".
	AgentIDs []string `json:"agentIds"`
	// Unread is set while there is an agent's reply the user has not seen.
	Unread bool `json:"unread"`
}

// UnreadThread is a message whose thread has unread replies.
type UnreadThread struct {
	ID           string `json:"id"`
	Conversation string `json:"conversation"`
	// Text is the start of the message, enough for a title.
	Text string `json:"text"`
	// LastTime is when the last reply came.
	LastTime time.Time `json:"lastTime"`
}

// threadColumn sums up the thread of a row of messages, as JSON.
const threadColumn = `(SELECT CASE COUNT(*) WHEN 0 THEN '' ELSE json_object(
	'replies', COUNT(*), 'micros', MAX(reply.time), 'agentIds', json_group_array(DISTINCT reply.agent_id),
	'unreadReplies', COUNT(CASE WHEN reply.agent_id != '' AND reply.number > messages.thread_read THEN 1 END)) END
	FROM messages AS reply WHERE reply.thread = messages.id AND reply.thread != '')`

func parseThread(text string) (*Thread, error) {
	var row struct {
		Thread
		Micros        int64
		UnreadReplies int
	}
	err := json.Unmarshal([]byte(text), &row)
	row.LastTime = time.UnixMicro(row.Micros).UTC()
	row.Unread = row.UnreadReplies > 0
	return &row.Thread, err
}

// touch gives a message a new revision, because its thread has changed.
func touch(ctx context.Context, q querier, id string) (*Message, error) {
	return optional(scan(q.QueryRowContext(ctx, `
		UPDATE messages SET revision = `+nextRevision+` WHERE id = ? RETURNING `+columns, id)))
}

// Message returns a message by ID, or nil if there is none.
func (s *Store) Message(ctx context.Context, id string) (*Message, error) {
	return optional(scan(s.db.QueryRowContext(ctx, `SELECT `+columns+` FROM messages WHERE id = ?`, id)))
}

// AddReply stores the user's reply in the thread of root, waiting to be sent. It
// returns the reply and the changed root.
func (s *Store) AddReply(ctx context.Context, root *Message, d Draft) (reply, changed *Message, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	if reply, err = addOwn(ctx, tx, root.Conversation, root.ID, d); err != nil {
		return nil, nil, err
	}
	if changed, err = touch(ctx, tx, root.ID); err != nil {
		return nil, nil, err
	}
	return reply, changed, tx.Commit()
}

// Thread returns a message and the replies to it, oldest first.
func (s *Store) Thread(ctx context.Context, root string) ([]*Message, error) {
	return s.list(ctx, `SELECT `+columns+` FROM messages WHERE id = ? OR (thread = ? AND thread != '') ORDER BY number`, root, root)
}

// ReadThread notes that the user has seen the replies up to a message number. It
// returns the root, or nil if that was known.
func (s *Store) ReadThread(ctx context.Context, root string, number int64) (*Message, error) {
	return optional(scan(s.db.QueryRowContext(ctx, `
		UPDATE messages SET thread_read = ?, revision = `+nextRevision+`
		WHERE id = ? AND thread_read < ? RETURNING `+columns, number, root, number)))
}

// UnreadThreads returns the threads with unread replies, the one with the
// latest reply first.
func (s *Store) UnreadThreads(ctx context.Context) ([]UnreadThread, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT root.id, root.conversation, substr(root.text, 1, 300), MAX(reply.time) AS last
		FROM messages AS reply JOIN messages AS root ON root.id = reply.thread
		WHERE reply.thread != '' GROUP BY root.id
		HAVING MAX(CASE WHEN reply.agent_id != '' THEN reply.number END) > root.thread_read
		ORDER BY last DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	threads := []UnreadThread{}
	for rows.Next() {
		var t UnreadThread
		var micros int64
		if err := rows.Scan(&t.ID, &t.Conversation, &t.Text, &micros); err != nil {
			return nil, err
		}
		t.LastTime = time.UnixMicro(micros).UTC()
		threads = append(threads, t)
	}
	return threads, rows.Err()
}
