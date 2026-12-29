package repo

import (
	"context"
	"errors"
	"fmt"

	"github.com/indexdata/crosslink/broker/common"
	"github.com/jackc/pgx/v5"
)

type batchWorkerKey struct{}

// WithBatchWorker associates a handler and its inline children with a leased event.
func WithBatchWorker(ctx common.ExtendedContext, eventID string) common.ExtendedContext {
	args := ctx.LoggerArgs()
	return common.CreateExtCtxWithArgs(context.WithValue(ctx, batchWorkerKey{}, eventID), &args)
}

// BatchWorker returns the leased event ID, if the context belongs to a batch worker.
func BatchWorker(ctx context.Context) string {
	eventID, _ := ctx.Value(batchWorkerKey{}).(string)
	return eventID
}

// ErrBatchLeaseLost indicates that a worker's lease can no longer authorize work.
var ErrBatchLeaseLost = errors.New("batch worker lease expired")

// LockBatchWorker checks the lease and holds the worker row lock through commit.
func LockBatchWorker(ctx context.Context, tx pgx.Tx, eventID string) error {
	var current bool
	if err := tx.QueryRow(ctx, "SELECT lock_batch_worker($1)", eventID).Scan(&current); err != nil {
		return fmt.Errorf("check batch worker lease: %w", err)
	}
	if !current {
		return ErrBatchLeaseLost
	}
	return nil
}
