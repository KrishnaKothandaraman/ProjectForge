package store

import "context"

// SharedInstructions returns the text for every agent, or ErrNotFound.
func (q *Queries) SharedInstructions(ctx context.Context) (text string, err error) {
	err = q.q.QueryRowContext(ctx, `SELECT text FROM shared_instructions`).Scan(&text)
	return text, translate(err)
}

func (q *Queries) PutSharedInstructions(ctx context.Context, text string) error {
	_, err := q.q.ExecContext(ctx, `INSERT INTO shared_instructions VALUES (1, ?) ON CONFLICT DO UPDATE SET text = excluded.text`, text)
	return err
}
