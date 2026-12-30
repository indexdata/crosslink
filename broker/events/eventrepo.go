package events

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/repo"
	"github.com/jackc/pgx/v5/pgtype"
)

type EventRepo interface {
	repo.Transactional[EventRepo]
	SaveEvent(ctx common.ExtendedContext, params SaveEventParams) (Event, error)
	UpdateEventLifecycle(ctx common.ExtendedContext, params UpdateEventLifecycleParams) (Event, error)
	GetEvent(ctx common.ExtendedContext, id string) (Event, error)
	GetEventForUpdate(ctx common.ExtendedContext, id string) (Event, error)
	GetRequesterConfirmationForSupplierTask(ctx common.ExtendedContext, args GetRequesterConfirmationForSupplierTaskParams) (Event, error)
	MatchesEventResult(ctx common.ExtendedContext, id string, result EventResult) (bool, error)
	GetOlderIncompleteEvent(ctx common.ExtendedContext, event Event) (Event, error)
	// CreateConditionalActionLease persists ownership in the task creation transaction.
	CreateConditionalActionLease(ctx common.ExtendedContext, id string) error
	// LockConditionalActionLease reports whether the locked lease is still active.
	LockConditionalActionLease(ctx common.ExtendedContext, id string) (bool, error)
	// RenewConditionalActionLease extends an active lease and returns its local deadline.
	RenewConditionalActionLease(ctx common.ExtendedContext, id string) (time.Time, error)
	// ReleaseConditionalActionLease removes the locked lease after task settlement.
	ReleaseConditionalActionLease(ctx common.ExtendedContext, id string) error
	RestoreConditionalAttention(ctx common.ExtendedContext, workerID, taskID pgtype.Text) error
	// ClaimEventForSignal atomically clears and claims one pending lifecycle signal.
	ClaimEventForSignal(ctx common.ExtendedContext, id string, signal Signal) (Event, error)
	Notify(ctx common.ExtendedContext, eventId string, signal Signal, target SignalTarget) error
	GetIllTransactionEvents(ctx common.ExtendedContext, id string) ([]Event, int64, error)
	GetBatchActionEvents(ctx common.ExtendedContext, taskID string) ([]Event, error)
	GetLatestRequestEventByAction(ctx common.ExtendedContext, illTransId string, action string) (Event, error)
	GetPatronRequestEvents(ctx common.ExtendedContext, id string) ([]Event, error)
}

type PgEventRepo struct {
	repo.PgBaseRepo[EventRepo]
	queries Queries
}

// delegate transaction handling to Base
func (r *PgEventRepo) WithTxFunc(ctx common.ExtendedContext, fn func(EventRepo) error) error {
	return r.PgBaseRepo.WithTxFunc(ctx, r, fn)
}

// DerivedRepo
func (r *PgEventRepo) CreateWithPgBaseRepo(base *repo.PgBaseRepo[EventRepo]) EventRepo {
	eventRepo := new(PgEventRepo)
	eventRepo.PgBaseRepo = *base
	return eventRepo
}

func (r *PgEventRepo) SaveEvent(ctx common.ExtendedContext, params SaveEventParams) (Event, error) {
	row, err := r.queries.SaveEvent(ctx, r.GetConnOrTx(), params)
	return row.Event, err
}

func (r *PgEventRepo) GetEvent(ctx common.ExtendedContext, id string) (Event, error) {
	row, err := r.queries.GetEvent(ctx, r.GetConnOrTx(), id)
	return row.Event, err
}

func (r *PgEventRepo) GetEventForUpdate(ctx common.ExtendedContext, id string) (Event, error) {
	row, err := r.queries.GetEventForUpdate(ctx, r.GetConnOrTx(), id)
	return row.Event, err
}

func (r *PgEventRepo) GetRequesterConfirmationForSupplierTask(ctx common.ExtendedContext, args GetRequesterConfirmationForSupplierTaskParams) (Event, error) {
	row, err := r.queries.GetRequesterConfirmationForSupplierTask(ctx, r.GetConnOrTx(), args)
	return row.Event, err
}

// MatchesEventResult compares committed JSON values independently of object field order.
func (r *PgEventRepo) MatchesEventResult(ctx common.ExtendedContext, id string, result EventResult) (bool, error) {
	expected, err := json.Marshal(result)
	if err != nil {
		return false, fmt.Errorf("encode expected event result: %w", err)
	}
	return r.queries.MatchesEventResult(ctx, r.GetConnOrTx(), MatchesEventResultParams{ID: id, Expected: expected})
}

func (r *PgEventRepo) GetOlderIncompleteEvent(ctx common.ExtendedContext, event Event) (Event, error) {
	row, err := r.queries.GetOlderIncompleteEvent(ctx, r.GetConnOrTx(), GetOlderIncompleteEventParams{
		ID:               event.ID,
		EventType:        event.EventType,
		EventName:        event.EventName,
		Timestamp:        event.Timestamp,
		PatronRequestID:  event.PatronRequestID,
		IllTransactionID: event.IllTransactionID,
	})
	return row.Event, err
}

func (r *PgEventRepo) ClaimEventForSignal(ctx common.ExtendedContext, id string, signal Signal) (Event, error) {
	params := ClaimEventForSignalParams{
		ID:         id,
		LastSignal: string(signal),
	}
	row, err := r.queries.ClaimEventForSignal(ctx, r.GetConnOrTx(), params)
	return row.Event, err
}

func (r *PgEventRepo) UpdateEventLifecycle(ctx common.ExtendedContext, params UpdateEventLifecycleParams) (Event, error) {
	row, err := r.queries.UpdateEventLifecycle(ctx, r.GetConnOrTx(), params)
	return row.Event, err
}

func (r *PgEventRepo) Notify(ctx common.ExtendedContext, eventId string, signal Signal, target SignalTarget) error {
	data := NotifyData{Event: eventId, Signal: signal, Target: target}
	jsonData, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("encode event notification: %w", err)
	}
	if _, err = r.GetConnOrTx().Exec(ctx, "SELECT pg_notify($1, $2)", EVENT_BUS_CHANNEL, string(jsonData)); err != nil {
		return fmt.Errorf("publish event notification: %w", err)
	}
	return nil
}

func (r *PgEventRepo) GetIllTransactionEvents(ctx common.ExtendedContext, id string) ([]Event, int64, error) {
	rows, err := r.queries.GetIllTransactionEvents(ctx, r.GetConnOrTx(), id)
	var events []Event
	var fullCount int64
	if err == nil {
		for _, r := range rows {
			fullCount = r.FullCount
			events = append(events, r.Event)
		}
	}
	return events, fullCount, err
}

func (r *PgEventRepo) GetPatronRequestEvents(ctx common.ExtendedContext, id string) ([]Event, error) {
	rows, err := r.queries.GetPatronRequestEvents(ctx, r.GetConnOrTx(), id)
	var events []Event
	if err == nil {
		for _, r := range rows {
			events = append(events, r.Event)
		}
	}
	return events, err
}

func (r *PgEventRepo) GetBatchActionEvents(ctx common.ExtendedContext, taskID string) ([]Event, error) {
	rows, err := r.queries.GetBatchActionEvents(ctx, r.GetConnOrTx(), taskID)
	var eventList []Event
	if err == nil {
		for _, row := range rows {
			eventList = append(eventList, row.Event)
		}
	}
	return eventList, err
}

func (r *PgEventRepo) GetLatestRequestEventByAction(ctx common.ExtendedContext, illTransId string, action string) (Event, error) {
	row, err := r.queries.GetLatestRequestEventByAction(ctx, r.GetConnOrTx(), GetLatestRequestEventByActionParams{
		Illtransactionid: illTransId,
		Action:           action,
	})
	return row.Event, err
}
