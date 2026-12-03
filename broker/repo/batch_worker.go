package repo

import (
	"context"
	"errors"

	"github.com/indexdata/crosslink/broker/common"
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
