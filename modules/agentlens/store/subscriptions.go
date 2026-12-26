package store

import "context"

// SetSubscribed notes whether an agent wants the messages of a thread or a
// channel. Everyone does at first. A thread has the ID of its first message.
func (s *Store) SetSubscribed(ctx context.Context, id, agent string, subscribed bool) error {
	query := `INSERT INTO unsubscribed VALUES (?, ?) ON CONFLICT DO NOTHING`
	if subscribed {
		query = `DELETE FROM unsubscribed WHERE conversation = ? AND agent_id = ?`
	}
	_, err := s.db.ExecContext(ctx, query, id, agent)
	return err
}

// Unsubscribed returns the agents that do not want a message in a channel, and in
// a thread if there is one.
func (s *Store) Unsubscribed(ctx context.Context, channel, thread string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT agent_id FROM unsubscribed WHERE conversation IN (?, ?)`, channel, thread)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	agents := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		agents[id] = true
	}
	return agents, rows.Err()
}
