package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
)

// Channel is a conversation of the user with several agents. Its ID is the
// conversation of its messages.
type Channel struct {
	ID     string
	Name   string
	TodoID string // The agenda.
	// Members are agent IDs.
	Members []string
}

// Recipient is an agent that gets a message of ours.
type Recipient struct{ AgentID, Name string }

// ErrNameTaken means that there is a channel with that name.
var ErrNameTaken = errors.New("there is already a channel with that name")

// AddChannel stores a new channel and sets its ID.
func (s *Store) AddChannel(ctx context.Context, c *Channel) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	c.ID = newID("c_")
	result, err := tx.ExecContext(ctx, `INSERT INTO channels (id, name, todo_id, time) VALUES (?, ?, ?, ?)
		ON CONFLICT (name) DO NOTHING`, c.ID, c.Name, c.TodoID, time.Now().UnixMicro())
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return ErrNameTaken
	}
	if err := setMembers(ctx, tx, c.ID, c.Members); err != nil {
		return err
	}
	return tx.Commit()
}

// SetMembers replaces the members of a channel.
func (s *Store) SetMembers(ctx context.Context, channel string, members []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := setMembers(ctx, tx, channel, members); err != nil {
		return err
	}
	return tx.Commit()
}

func setMembers(ctx context.Context, tx *sql.Tx, channel string, members []string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM channel_members WHERE channel = ?`, channel)
	for _, id := range members {
		if err == nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO channel_members VALUES (?, ?) ON CONFLICT DO NOTHING`, channel, id)
		}
	}
	return err
}

// Channels returns all channels by name.
func (s *Store) Channels(ctx context.Context) ([]Channel, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, todo_id, COALESCE(agent_id, '')
		FROM channels LEFT JOIN channel_members ON channel = id ORDER BY name, channel_members.rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	channels := []Channel{}
	for rows.Next() {
		c := Channel{Members: []string{}}
		var member string
		if err := rows.Scan(&c.ID, &c.Name, &c.TodoID, &member); err != nil {
			return nil, err
		}
		if len(channels) == 0 || channels[len(channels)-1].ID != c.ID {
			channels = append(channels, c)
		}
		if member != "" {
			last := &channels[len(channels)-1]
			last.Members = append(last.Members, member)
		}
	}
	return channels, rows.Err()
}

// Reached returns the agents that have been sent a message of ours in a channel
// since it needed explaining.
func (s *Store) Reached(ctx context.Context, channel string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT deliveries.agent_id FROM deliveries
		JOIN messages ON messages.id = message JOIN channels ON channels.id = conversation
		WHERE channels.id = ? AND number > introduced`, channel)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func addDeliveries(ctx context.Context, q querier, message string, recipients []Recipient) error {
	for _, r := range recipients {
		if _, err := q.ExecContext(ctx, `INSERT INTO deliveries VALUES (?, ?, ?, ?, '') ON CONFLICT DO NOTHING`,
			message, r.AgentID, r.Name, Sent); err != nil {
			return err
		}
	}
	return nil
}

// order lists the states of a delivery from the lowest.
var order = []Status{Failed, Sent, Delivered, Read}

// setDelivery records how far one of our messages got with a recipient. The
// message itself shows the lowest state of all its deliveries. It returns nil
// when the message is not ours.
func setDelivery(ctx context.Context, tx *sql.Tx, e Event) (*Message, error) {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT id FROM messages WHERE agentd_id = ? AND agent_id = ''`, e.AgentdID).Scan(&id)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO deliveries VALUES (?, ?, ?, ?, ?)
		ON CONFLICT DO UPDATE SET agent_name = excluded.agent_name, status = excluded.status, error = excluded.error`,
		id, e.Recipient.AgentID, e.Recipient.Name, e.Status, e.Error); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT agent_name, status, error FROM deliveries WHERE message = ? ORDER BY rowid`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	lowest, count := Read, 0
	var failures []string
	for rows.Next() {
		var name, reason string
		var status Status
		if err := rows.Scan(&name, &status, &reason); err != nil {
			return nil, err
		}
		count++
		if slices.Index(order, status) < slices.Index(order, lowest) {
			lowest = status
		}
		if reason != "" {
			failures = append(failures, name+": "+reason)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	reason := strings.Join(failures, "; ")
	if count == 1 {
		reason = e.Error
	}
	return scan(tx.QueryRowContext(ctx, `
		UPDATE messages SET status = ?, error = ?, revision = `+nextRevision+`
		WHERE id = ? RETURNING `+columns, lowest, reason, id))
}
