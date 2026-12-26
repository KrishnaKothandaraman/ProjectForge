package store

import (
	"context"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
)

// AccountLimits returns the last ones saved, or ErrNotFound.
func (q *Queries) AccountLimits(ctx context.Context) (*pb.AccountLimits, error) {
	var data string
	if err := q.q.QueryRowContext(ctx, `SELECT data FROM account_limits`).Scan(&data); err != nil {
		return nil, translate(err)
	}
	return decode(data, &pb.AccountLimits{})
}

func (q *Queries) PutAccountLimits(ctx context.Context, limits *pb.AccountLimits) error {
	data, err := encode(limits)
	if err != nil {
		return err
	}
	_, err = q.q.ExecContext(ctx, `INSERT INTO account_limits VALUES (1, ?) ON CONFLICT DO UPDATE SET data = excluded.data`, data)
	return err
}
