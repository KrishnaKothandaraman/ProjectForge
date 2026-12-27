package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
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

// HandedItem is a to-do that came with a message: its title at that time, and the
// conversation whose list it was on before.
type HandedItem struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
	From  string `json:"from"`
}

// ItemGoneError says that a to-do is no longer open on the list it should be on.
type ItemGoneError struct{ Title string } // The title is empty if it does not exist.

func (e *ItemGoneError) Error() string {
	return fmt.Sprintf("the to-do %q was done or moved in the meantime", e.Title)
}

// moveItems puts open items on another conversation's list, and returns what the
// message that hands them over keeps of them.
func moveItems(ctx context.Context, tx *sql.Tx, to string, items []HandedItem) (string, error) {
	if len(items) == 0 {
		return "", nil
	}
	moved := make([]HandedItem, len(items))
	for i, item := range items {
		moved[i] = item
		err := tx.QueryRowContext(ctx, `UPDATE checklist_items SET conversation = ?
			WHERE id = ? AND conversation = ? AND done_at IS NULL RETURNING title`, to, item.ID, item.From).Scan(&moved[i].Title)
		if err == sql.ErrNoRows {
			gone := &ItemGoneError{}
			if err = tx.QueryRowContext(ctx, `SELECT title FROM checklist_items WHERE id = ?`, item.ID).Scan(&gone.Title); err == nil || err == sql.ErrNoRows {
				err = gone
			}
		}
		if err != nil {
			return "", err
		}
	}
	text, err := json.Marshal(moved)
	return string(text), err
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
