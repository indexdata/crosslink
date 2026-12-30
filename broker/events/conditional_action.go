package events

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/indexdata/crosslink/broker/common"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	"github.com/indexdata/crosslink/broker/repo"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const conditionalActionLeaseDuration = time.Minute

// CancellationDelivery identifies the forwarded Cancel and its optional local origin.
type CancellationDelivery struct {
	IllTransactionID  string
	SupplierTaskID    string
	RequesterActionID string
}

// ProcessConditionalActionTask creates and runs a conditional action inline.
// Batch children use their existing worker lease. Other invocations own a
// lease from task creation, so a replica can retire even an unstarted task.
func (p *PostgresEventBus) ProcessConditionalActionTask(ctx common.ExtendedContext, requestID string, parentID *string, data EventData, h func(common.ExtendedContext, Event) (EventStatus, *EventResult)) (Event, error) {
	initial := time.Now().Add(conditionalActionLeaseDuration)
	id, err := p.createTask(ctx, requestID, EventNameInvokeAction, data, EventDomainPatronRequest, parentID, SignalInline, true)
	if err != nil {
		return Event{}, err
	}
	event := Event{ID: id, EventName: EventNameInvokeAction, PatronRequestID: getPgText(&requestID), EventData: data}
	return p.runConditionalActionTask(ctx, event, initial, h)
}

func (p *PostgresEventBus) runConditionalActionTask(ctx common.ExtendedContext, event Event, initial time.Time, h func(common.ExtendedContext, Event) (EventStatus, *EventResult)) (Event, error) {
	if repo.BatchWorker(ctx) == "" {
		work, cancel := context.WithCancel(ctx)
		args := ctx.LoggerArgs()
		ctx = repo.WithConditionalActionTask(common.CreateExtCtxWithArgs(work, &args), event.ID)
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer cancel()
			keepWorkerLease(ctx, initial, conditionalActionLeaseDuration, func(renewCtx context.Context) (time.Time, error) {
				return p.repo.RenewConditionalActionLease(common.CreateExtCtxWithArgs(renewCtx, &args), event.ID)
			})
		}()
		defer func() {
			cancel()
			<-done
		}()
	}
	return p.processExclusiveTask(ctx, event, SignalConsumers, h, true)
}

// DeferConditionalCancellation persists the task before returning to the ISO
// forwarding handler. The lease owns recovery if the acknowledgement or owner is lost.
func (p *PostgresEventBus) DeferConditionalCancellation(ctx common.ExtendedContext, requestID string, parentID *string, data EventData, delivery CancellationDelivery, h func(common.ExtendedContext, Event) (EventStatus, *EventResult), complete func(common.ExtendedContext, Event, error)) error {
	select {
	case p.deferredCancellations <- struct{}{}:
	default:
		return errors.New("too many pending automatic cancellations")
	}
	initial := time.Now().Add(conditionalActionLeaseDuration)
	id, err := p.createTask(ctx, requestID, EventNameInvokeAction, data, EventDomainPatronRequest, parentID, SignalInline, true)
	if err != nil {
		<-p.deferredCancellations
		return err
	}
	event := Event{ID: id, EventName: EventNameInvokeAction, PatronRequestID: getPgText(&requestID), EventData: data}
	args := ctx.LoggerArgs()
	work := common.CreateExtCtxWithArgs(p.ctx, &args)
	go func() {
		defer func() { <-p.deferredCancellations }()
		completed, err := p.runConditionalActionTask(work, event, initial, func(ctx common.ExtendedContext, event Event) (EventStatus, *EventResult) {
			if err := p.waitForCancellationAcknowledgement(ctx, delivery); err != nil {
				return NewErrorResult("automatic cancellation could not start", err.Error())
			}
			return h(ctx, event)
		})
		complete(work, completed, err)
	}()
	return nil
}

func (p *PostgresEventBus) waitForCancellationAcknowledgement(ctx common.ExtendedContext, delivery CancellationDelivery) error {
	wait, cancel := context.WithTimeout(ctx, conditionalActionLeaseDuration)
	defer cancel()
	args := ctx.LoggerArgs()
	ctx = common.CreateExtCtxWithArgs(wait, &args)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		ready, err := p.cancellationAcknowledged(ctx, delivery)
		if err != nil || ready {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for cancellation acknowledgement: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func (p *PostgresEventBus) cancellationAcknowledged(ctx common.ExtendedContext, delivery CancellationDelivery) (bool, error) {
	// A local borrower applies its state transition after reading the ISO
	// confirmation. The originating action commits that transition before
	// completing its event, at which point the borrower can receive Cancelled.
	if delivery.RequesterActionID != "" {
		action, err := p.repo.GetEvent(ctx, delivery.RequesterActionID)
		if err != nil {
			return false, fmt.Errorf("read originating cancel action: %w", err)
		}
		switch action.EventStatus {
		case EventStatusNew, EventStatusProcessing:
			return false, nil
		case EventStatusSuccess:
			return true, nil
		default:
			return false, errors.New("originating cancel action did not succeed")
		}
	}
	confirmation, err := p.repo.GetRequesterConfirmationForSupplierTask(ctx, GetRequesterConfirmationForSupplierTaskParams{
		IllTransactionID: delivery.IllTransactionID, SupplierTaskID: delivery.SupplierTaskID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read requester cancellation confirmation: %w", err)
	}
	switch confirmation.EventStatus {
	case EventStatusNew, EventStatusProcessing:
		return false, nil
	case EventStatusSuccess:
		if message := confirmation.ResultData.IncomingMessage; message != nil && message.RequestingAgencyMessageConfirmation != nil &&
			message.RequestingAgencyMessageConfirmation.ConfirmationHeader.MessageStatus == iso18626.TypeMessageStatusOK {
			return true, nil
		}
	}
	return false, errors.New("requester cancellation confirmation did not succeed")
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
