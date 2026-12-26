package store

import (
	"context"
	"database/sql"
	"encoding/json"
)

// Profile describes the user or an agent to everyone.
type Profile struct {
	AgentID     string   // agentd's ID of the agent, or empty for the user, as in Message.
	Tag         string   // Without "@". Only the user's: an agent's tag is its name in agentd.
	Name        string   // In full.
	CallNames   []string // What to call them.
	Description string
	Personality string
	BirthDate   string // As in 1990-04-05, or empty if none was set.
	PictureID   string // Changes with the picture. Empty while there is none.
}

// Picture is an image. ID changes with the content.
type Picture struct {
	ID, Type string // Type is the MIME type.
	Data     []byte
}

const profileColumns = `agent_id, tag, name, call_names, description, personality, birth_date, picture_id`

func scanProfile(row rowScanner) (*Profile, error) {
	p := &Profile{}
	var names string
	if err := row.Scan(&p.AgentID, &p.Tag, &p.Name, &names, &p.Description, &p.Personality, &p.BirthDate, &p.PictureID); err != nil {
		return nil, err
	}
	return p, json.Unmarshal([]byte(names), &p.CallNames)
}

// Profile returns an agent's profile, or the user's for "". It is nil if there is
// none, but the user always has one.
func (s *Store) Profile(ctx context.Context, agentID string) (*Profile, error) {
	p, err := scanProfile(s.db.QueryRowContext(ctx, `SELECT `+profileColumns+` FROM profiles WHERE agent_id = ?`, agentID))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return p, err
}

// Profiles returns all profiles by agent ID.
func (s *Store) Profiles(ctx context.Context) (map[string]*Profile, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+profileColumns+` FROM profiles`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := map[string]*Profile{}
	for rows.Next() {
		p, err := scanProfile(rows)
		if err != nil {
			return nil, err
		}
		all[p.AgentID] = p
	}
	return all, rows.Err()
}

// PutProfile creates or changes a profile, except for its picture.
func (s *Store) PutProfile(ctx context.Context, p *Profile) error {
	names, err := json.Marshal(p.CallNames)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO profiles (agent_id, tag, name, call_names, description, personality, birth_date) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT DO UPDATE SET tag = excluded.tag, name = excluded.name, call_names = excluded.call_names,
			description = excluded.description, personality = excluded.personality, birth_date = excluded.birth_date`,
		p.AgentID, p.Tag, p.Name, string(names), p.Description, p.Personality, p.BirthDate)
	return err
}

// SetPicture replaces the picture in an existing profile.
func (s *Store) SetPicture(ctx context.Context, agentID string, p Picture) error {
	_, err := s.db.ExecContext(ctx, `UPDATE profiles SET picture_id = ?, picture_type = ?, picture = ? WHERE agent_id = ?`, p.ID, p.Type, p.Data, agentID)
	return err
}

// Picture returns the picture in a profile, or nil if there is none.
func (s *Store) Picture(ctx context.Context, agentID string) (*Picture, error) {
	p := &Picture{}
	err := s.db.QueryRowContext(ctx, `SELECT picture_id, picture_type, picture FROM profiles WHERE agent_id = ? AND picture_id != ''`, agentID).Scan(&p.ID, &p.Type, &p.Data)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return p, err
}
