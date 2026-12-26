package store

import "context"

// Unread counts the messages from agents that the user has not seen, for each
// conversation that has some. Replies in threads are not among them.
func (s *Store) Unread(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT conversation, COUNT(*) FROM messages LEFT JOIN reading USING (conversation)
		WHERE agent_id != '' AND thread = '' AND number > COALESCE(read, 0) GROUP BY conversation`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	unread := map[string]int{}
	for rows.Next() {
		var conversation string
		var count int
		if err := rows.Scan(&conversation, &count); err != nil {
			return nil, err
		}
		unread[conversation] = count
	}
	return unread, rows.Err()
}

// ReadChat notes that the user has seen a conversation up to one of its messages.
func (s *Store) ReadChat(ctx context.Context, conversation string, number int64) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO reading (conversation, read)
		SELECT conversation, number FROM messages WHERE conversation = ? AND number = ?
		ON CONFLICT DO UPDATE SET read = MAX(read, excluded.read)`, conversation, number)
	return err
}
