package repo

import (
	"context"
	"errors"

	"github.com/indexdata/crosslink/broker/common"
)

type conditionalActionTaskKey struct{}

// WithConditionalActionTask carries the unique event ID of an inline task.
// The lease belongs to its creator for its lifetime and is never reassigned.
func WithConditionalActionTask(ctx common.ExtendedContext, eventID string) common.ExtendedContext {
	args := ctx.LoggerArgs()
	return common.CreateExtCtxWithArgs(context.WithValue(ctx, conditionalActionTaskKey{}, eventID), &args)
}

// ConditionalActionTask returns the conditional task owned by this invocation.
func ConditionalActionTask(ctx context.Context) string {
	eventID, _ := ctx.Value(conditionalActionTaskKey{}).(string)
	return eventID
}

// ErrConditionalActionLeaseLost means an inline task can no longer mutate its event or request.
var ErrConditionalActionLeaseLost = errors.New("conditional action lease expired")
