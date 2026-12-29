package events

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/indexdata/crosslink/broker/common"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	"github.com/indexdata/crosslink/broker/repo"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const conditionalActionLeaseDuration = time.Minute

// ProcessConditionalActionTask creates and runs a conditional action inline.
// Batch children use their existing worker lease. Other invocations own a
// lease from task creation, so a replica can retire even an unstarted task.
func (p *PostgresEventBus) ProcessConditionalActionTask(ctx common.ExtendedContext, requestID string, parentID *string, data EventData, h func(common.ExtendedContext, Event) (EventStatus, *EventResult)) (Event, error) {
	initial := time.Now().Add(conditionalActionLeaseDuration)
	id, err := p.createTask(ctx, requestID, EventNameInvokeAction, data, EventDomainPatronRequest, parentID, SignalInline, true)
	if err != nil {
		return Event{}, err
	}
	if repo.BatchWorker(ctx) == "" {
		work, cancel := context.WithCancel(ctx)
		args := ctx.LoggerArgs()
		ctx = repo.WithConditionalActionTask(common.CreateExtCtxWithArgs(work, &args), id)
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer cancel()
			keepWorkerLease(ctx, initial, conditionalActionLeaseDuration, func(renewCtx context.Context) (time.Time, error) {
				return p.repo.RenewConditionalActionLease(common.CreateExtCtxWithArgs(renewCtx, &args), id)
			})
		}()
		defer func() {
			cancel()
			<-done
		}()
	}

	event := Event{ID: id, EventName: EventNameInvokeAction, PatronRequestID: getPgText(&requestID), EventData: data}
	return p.processExclusiveTask(ctx, event, SignalConsumers, h, true)
}

func (r *PgEventRepo) CreateConditionalActionLease(ctx common.ExtendedContext, id string) error {
	return r.queries.CreateConditionalActionLease(ctx, r.Tx, CreateConditionalActionLeaseParams{
		EventID: id, LeaseDuration: batchInterval(conditionalActionLeaseDuration),
	})
}

func (r *PgEventRepo) LockConditionalActionLease(ctx common.ExtendedContext, id string) (bool, error) {
	return pr_db.LockConditionalActionLease(ctx, r.Tx, id)
}

func (r *PgEventRepo) RenewConditionalActionLease(ctx common.ExtendedContext, id string) (time.Time, error) {
	start := time.Now()
	renewed, err := r.queries.RenewConditionalActionLease(ctx, r.Pool, RenewConditionalActionLeaseParams{
		EventID: id, LeaseDuration: batchInterval(conditionalActionLeaseDuration),
	})
	if err != nil {
		return time.Time{}, err
	}
	return start.Add(renewed.ExpiresAt.Time.Sub(renewed.DatabaseNow.Time)), nil
}

func (r *PgEventRepo) ReleaseConditionalActionLease(ctx common.ExtendedContext, id string) error {
	return r.queries.ReleaseConditionalActionLease(ctx, r.Tx, id)
}

// RestoreConditionalAttention settles recovery owned by a locked worker or inline task.
func (r *PgEventRepo) RestoreConditionalAttention(ctx common.ExtendedContext, workerID, taskID pgtype.Text) error {
	queries := pr_db.Queries{}
	if err := queries.RestoreConditionalAttention(ctx, r.Tx, pr_db.RestoreConditionalAttentionParams{
		WorkerID: workerID, TaskID: taskID,
	}); err != nil {
		return fmt.Errorf("restore staff attention for conditional actions: %w", err)
	}
	return nil
}

func (r *PgEventRepo) recoverConditionalActions(ctx common.ExtendedContext, limit int32) error {
	ids, err := r.queries.ListExpiredConditionalActionLeases(ctx, r.Pool, limit)
	if err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		err := r.WithTxFunc(ctx, func(bound EventRepo) error {
			tx := bound.(*PgEventRepo)
			if _, err := tx.queries.LockExpiredConditionalActionLease(ctx, tx.Tx, id); errors.Is(err, pgx.ErrNoRows) {
				return nil // A live owner renewed, or another replica is settling the task.
			} else if err != nil {
				return err
			}
			if err := tx.RestoreConditionalAttention(ctx, pgtype.Text{}, getPgText(&id)); err != nil {
				return err
			}
			if err := tx.queries.RetireConditionalActionTask(ctx, tx.Tx, id); err != nil {
				return err
			}
			// Publish no consumer signal, since the action's effects may already
			// have occurred before the owner stopped.
			return tx.ReleaseConditionalActionLease(ctx, id)
		})
		if err != nil {
			failures = append(failures, fmt.Errorf("expire conditional action %s: %w", id, err))
		}
	}
	return errors.Join(failures...)
}
