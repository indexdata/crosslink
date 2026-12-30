package events

import (
	"context"
	"errors"
	"testing"

	"github.com/indexdata/crosslink/broker/common"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
)

func TestProcessExclusiveTaskCompletesTaskWhenExclusivityCheckFails(t *testing.T) {
	repo := &exclusiveCheckErrorRepo{
		event: Event{
			ID:              "event-1",
			PatronRequestID: pgtype.Text{String: "pr-1", Valid: true},
			Timestamp:       pgtype.Timestamp{Valid: true},
			EventType:       EventTypeTask,
			EventName:       EventNameInvokeAction,
			EventStatus:     EventStatusNew,
		},
		checkErr: errors.New("DB error"),
	}
	eventBus := NewPostgresEventBus(repo, "")
	eventBus.ctx = common.CreateExtCtxWithArgs(context.Background(), nil)

	handlerCalled := false
	event, err := eventBus.ProcessExclusiveTask(eventBus.ctx, Event{ID: repo.event.ID}, SignalConsumers, func(common.ExtendedContext, Event) (EventStatus, *EventResult) {
		handlerCalled = true
		return EventStatusSuccess, &EventResult{}
	})

	assert.Error(t, err)
	assert.Equal(t, "DB error", err.Error())
	assert.False(t, handlerCalled)
	assert.Equal(t, EventStatusError, event.EventStatus)
	if assert.NotNil(t, event.ResultData.EventError) {
		assert.Equal(t, "failed to check exclusive task", event.ResultData.EventError.Message)
		assert.Equal(t, "DB error", event.ResultData.EventError.Cause)
	}
}

type exclusiveCheckErrorRepo struct {
	EventRepo
	event    Event
	checkErr error
}

func TestProcessExclusiveInlineTaskKeepsAlreadyCommittedCompletion(t *testing.T) {
	repo := &lostInlineCompletionReplyRepo{exclusiveCheckErrorRepo: exclusiveCheckErrorRepo{
		event: Event{ID: "inline-action", EventType: EventTypeTask, EventName: EventNameInvokeAction, EventStatus: EventStatusNew},
	}}
	bus := NewPostgresEventBus(repo, "")
	ctx := common.CreateExtCtxWithArgs(t.Context(), nil)
	bus.ctx = ctx
	calls := 0
	event, err := bus.processExclusiveTask(ctx, repo.event, SignalConsumers, func(common.ExtendedContext, Event) (EventStatus, *EventResult) {
		calls++
		return EventStatusSuccess, &EventResult{CommonEventData: CommonEventData{Note: "recorded result"}}
	}, true)
	assert.NoError(t, err)
	assert.Equal(t, 1, calls)
	assert.Equal(t, 1, repo.completionSignals)
	assert.Equal(t, EventStatusSuccess, event.EventStatus)
	assert.Equal(t, "recorded result", event.ResultData.Note)
}

type lostInlineCompletionReplyRepo struct {
	exclusiveCheckErrorRepo
	lostReply         bool
	completionSignals int
}

func (r *lostInlineCompletionReplyRepo) WithTxFunc(_ common.ExtendedContext, fn func(EventRepo) error) error {
	if err := fn(r); err != nil {
		return err
	}
	if r.event.EventStatus == EventStatusSuccess && !r.lostReply {
		r.lostReply = true
		return errors.New("connection lost after task completion commit")
	}
	return nil
}

func (r *lostInlineCompletionReplyRepo) MatchesEventResult(_ common.ExtendedContext, id string, result EventResult) (bool, error) {
	return r.event.ID == id && r.event.ResultData.Note == result.Note, nil
}

func (r *lostInlineCompletionReplyRepo) GetOlderIncompleteEvent(common.ExtendedContext, Event) (Event, error) {
	return Event{}, pgx.ErrNoRows
}

func (r *lostInlineCompletionReplyRepo) Notify(_ common.ExtendedContext, _ string, signal Signal, _ SignalTarget) error {
	if signal == SignalTaskComplete {
		r.completionSignals++
	}
	return nil
}

func (r *exclusiveCheckErrorRepo) WithTxFunc(ctx common.ExtendedContext, fn func(EventRepo) error) error {
	return fn(r)
}

func (r *exclusiveCheckErrorRepo) SaveEvent(ctx common.ExtendedContext, params SaveEventParams) (Event, error) {
	r.event = Event(params)
	return r.event, nil
}

func (r *exclusiveCheckErrorRepo) UpdateEventLifecycle(ctx common.ExtendedContext, params UpdateEventLifecycleParams) (Event, error) {
	r.event.EventStatus = params.EventStatus
	r.event.LastSignal = params.LastSignal
	return r.event, nil
}

func (r *exclusiveCheckErrorRepo) GetEvent(ctx common.ExtendedContext, id string) (Event, error) {
	return r.event, nil
}

func (r *exclusiveCheckErrorRepo) GetEventForUpdate(ctx common.ExtendedContext, id string) (Event, error) {
	return r.event, nil
}

func (r *exclusiveCheckErrorRepo) GetOlderIncompleteEvent(ctx common.ExtendedContext, event Event) (Event, error) {
	return Event{}, r.checkErr
}

func (r *exclusiveCheckErrorRepo) ClaimEventForSignal(ctx common.ExtendedContext, id string, signal Signal) (Event, error) {
	return Event{}, nil
}

func (r *exclusiveCheckErrorRepo) Notify(ctx common.ExtendedContext, eventId string, signal Signal, target SignalTarget) error {
	return nil
}

func (r *exclusiveCheckErrorRepo) GetIllTransactionEvents(ctx common.ExtendedContext, id string) ([]Event, int64, error) {
	return nil, 0, nil
}

func (r *exclusiveCheckErrorRepo) GetBatchActionEvents(ctx common.ExtendedContext, taskID string) ([]Event, error) {
	return nil, nil
}

func (r *exclusiveCheckErrorRepo) GetLatestRequestEventByAction(ctx common.ExtendedContext, illTransId string, action string) (Event, error) {
	return Event{}, nil
}

func (r *exclusiveCheckErrorRepo) GetPatronRequestEvents(ctx common.ExtendedContext, id string) ([]Event, error) {
	return nil, nil
}

func TestCreateNoticeWithID(t *testing.T) {
	repo := &noticeIDRepo{}
	bus := NewPostgresEventBus(repo, "")
	bus.ctx = common.CreateExtCtxWithArgs(context.Background(), nil)
	id, err := bus.CreateNoticeWithID("allocated-event", "transaction", EventNameRequesterMsgReceived, EventData{}, EventStatusSuccess, EventDomainIllTransaction, SignalConsumers)
	assert.NoError(t, err)
	assert.Equal(t, "allocated-event", id)
	assert.Equal(t, id, repo.saved.ID)
	assert.Equal(t, "transaction", repo.saved.IllTransactionID.String)
	assert.Equal(t, EventTypeNotice, repo.saved.EventType)
	assert.Equal(t, EventNameRequesterMsgReceived, repo.saved.EventName)
	assert.Equal(t, EventStatusSuccess, repo.saved.EventStatus)
	assert.Equal(t, id, repo.notifiedID)
	assert.Equal(t, SignalNoticeCreated, repo.signal)
	assert.Equal(t, SignalConsumers, repo.target)
}

type noticeIDRepo struct {
	EventRepo
	saved      Event
	notifiedID string
	signal     Signal
	target     SignalTarget
}

func (r *noticeIDRepo) WithTxFunc(_ common.ExtendedContext, fn func(EventRepo) error) error {
	return fn(r)
}
func (r *noticeIDRepo) SaveEvent(_ common.ExtendedContext, params SaveEventParams) (Event, error) {
	r.saved = Event(params)
	return r.saved, nil
}
func (r *noticeIDRepo) Notify(_ common.ExtendedContext, id string, signal Signal, target SignalTarget) error {
	r.notifiedID, r.signal, r.target = id, signal, target
	return nil
}

// Failed scans return a zero event, including a null ParentID. The insert error
// must be returned before Notify can replace it with an aborted-transaction error.
func TestCreateTaskReturnsInsertErrorWithoutNotifying(t *testing.T) {
	for _, parent := range []*string{nil, new("parent-event")} {
		repo := &taskInsertErrorRepo{saveErr: errors.New("event insert failed")}
		bus := NewPostgresEventBus(repo, "")
		bus.ctx = common.CreateExtCtxWithArgs(context.Background(), nil)
		_, err := bus.CreateTask("pr-1", EventNameInvokeBackgroundAction, EventData{}, EventDomainPatronRequest, parent, SignalConsumers)
		assert.ErrorIs(t, err, repo.saveErr)
		assert.False(t, repo.notified)
	}
}

type taskInsertErrorRepo struct {
	EventRepo
	saveErr  error
	notified bool
}

func (r *taskInsertErrorRepo) WithTxFunc(_ common.ExtendedContext, fn func(EventRepo) error) error {
	return fn(r)
}
func (r *taskInsertErrorRepo) SaveEvent(common.ExtendedContext, SaveEventParams) (Event, error) {
	return Event{}, r.saveErr
}
func (r *taskInsertErrorRepo) Notify(common.ExtendedContext, string, Signal, SignalTarget) error {
	r.notified = true
	return errors.New("current transaction is aborted")
}
