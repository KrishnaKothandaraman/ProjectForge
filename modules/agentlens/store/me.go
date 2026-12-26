package store

import (
	"context"
	"database/sql"
)

// Picture is an image. ID changes with the content.
type Picture struct {
	ID, Type string // Type is the MIME type.
	Data     []byte
}

// SetMyPicture replaces the user's own picture.
func (s *Store) SetMyPicture(ctx context.Context, p Picture) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO my_picture (one, id, type, data) VALUES (1, ?, ?, ?)`, p.ID, p.Type, p.Data)
	return err
}

// MyPicture returns the user's own picture, or nil if there is none.
func (s *Store) MyPicture(ctx context.Context) (*Picture, error) {
	p := &Picture{}
	err := s.db.QueryRowContext(ctx, `SELECT id, type, data FROM my_picture`).Scan(&p.ID, &p.Type, &p.Data)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return p, err
}

// MyPictureID returns the ID of the user's own picture, or "" if there is none.
func (s *Store) MyPictureID(ctx context.Context) (id string, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), '') FROM my_picture`).Scan(&id)
	return id, err
}
