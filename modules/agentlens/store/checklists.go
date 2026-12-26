package store

import (
	"context"
	"database/sql"
	"time"
)

// Item is one line of a chat's checklist. It has nothing to do with the agenda of a
// channel, which is a file.
type Item struct {
	ID      int64     `json:"id"`
	Title   string    `json:"title"`
	AddedBy string    `json:"addedBy"` // An agent's ID, or empty for the user.
	AddedAt time.Time `json:"addedAt"`
	// Both are nil while it is open.
	DoneBy *string    `json:"doneBy,omitempty"` // Like AddedBy.
	DoneAt *time.Time `json:"doneAt,omitempty"`
}

// AddItem puts an open item on a conversation's checklist.
func (s *Store) AddItem(ctx context.Context, conversation, title, by string) (int64, error) {
	result, err := s.db.ExecContext(ctx, `INSERT INTO checklist_items (conversation, title, added_by, added_at) VALUES (?, ?, ?, ?)`,
		conversation, title, by, time.Now().UnixMilli())
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

// SetDone ticks an item off or opens it again, and reports whether it exists. An
// item that is done already keeps who did it.
func (s *Store) SetDone(ctx context.Context, conversation string, id int64, done bool, by string) (bool, error) {
	query, args := `done_by = NULL, done_at = NULL`, []any{}
	if done {
		query, args = `done_by = COALESCE(done_by, ?), done_at = COALESCE(done_at, ?)`, []any{by, time.Now().UnixMilli()}
	}
	result, err := s.db.ExecContext(ctx, `UPDATE checklist_items SET `+query+` WHERE conversation = ? AND id = ?`, append(args, conversation, id)...)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// Checklists returns the items by conversation: open ones in the order in which they
// were added, then done ones, latest first. Without a conversation it returns all.
func (s *Store) Checklists(ctx context.Context, conversation string) (map[string][]Item, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT conversation, id, title, added_by, added_at, done_by, done_at FROM checklist_items
		WHERE ?1 IN ('', conversation) ORDER BY done_at IS NOT NULL, done_at DESC, id`, conversation)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	lists := map[string][]Item{}
	for rows.Next() {
		var in string
		var item Item
		var added int64
		var done sql.NullInt64
		if err := rows.Scan(&in, &item.ID, &item.Title, &item.AddedBy, &added, &item.DoneBy, &done); err != nil {
			return nil, err
		}
		item.AddedAt = time.UnixMilli(added).UTC()
		if done.Valid {
			at := time.UnixMilli(done.Int64).UTC()
			item.DoneAt = &at
		}
		lists[in] = append(lists[in], item)
	}
	return lists, rows.Err()
}
