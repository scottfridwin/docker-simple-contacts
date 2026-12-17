package db

import (
	"context"

	"github.com/jackc/pgx/v5"
)

type transactionKey struct{}

// WithTransaction makes a transaction available to repositories in a mutation.
func WithTransaction(ctx context.Context, tx pgx.Tx) context.Context {
	return context.WithValue(ctx, transactionKey{}, tx)
}

// Transaction returns the transaction attached to ctx, if any.
func Transaction(ctx context.Context) (pgx.Tx, bool) {
	tx, ok := ctx.Value(transactionKey{}).(pgx.Tx)
	return tx, ok
}
