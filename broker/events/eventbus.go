package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"time"

	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/repo"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const EVENT_BUS_CHANNEL = "crosslink_channel"
const EB_COMP = "event_bus"

type EventBus interface {
	Start(ctx common.ExtendedContext) error
	CreateTask(id string, eventName EventName, data EventData, eventDomain EventDomain, parentId *string, target SignalTarget) (string, error)
	CreateNotice(id string, eventName EventName, data EventData, status EventStatus, eventDomain EventDomain, target SignalTarget) (string, error)
	// CreateNoticeWithID publishes a notice using a caller-allocated event ID.
	CreateNoticeWithID(eventID string, id string, eventName EventName, data EventData, status EventStatus, eventDomain EventDomain, target SignalTarget) (string, error)
	// CreateNoticeWithParent creates a notice linked to a parent event.
	CreateNoticeWithParent(id string, eventName EventName, data EventData, status EventStatus, eventDomain EventDomain, parentId *string, target SignalTarget) (string, error)
	// BeginTask marks a task as processing and emits SignalTaskBegin to the selected target.
	BeginTask(eventId string, target SignalTarget) (Event, error)
	// CompleteTask marks a task as finished and emits SignalTaskComplete to the selected target.
	CompleteTask(eventId string, result *EventResult, status EventStatus, target SignalTarget) (Event, error)
	// HandleEventCreated registers a handler for task/notice creation signal.
	HandleEventCreated(eventName EventName, role HandlerRole, f func(ctx common.ExtendedContext, event Event))
	// HandleTaskStarted registers a handler for task start signal.
	HandleTaskStarted(eventName EventName, role HandlerRole, f func(ctx common.ExtendedContext, event Event))
	// HandleTaskCompleted registers a handler for task completion signal.
	HandleTaskCompleted(eventName EventName, role HandlerRole, f func(ctx common.ExtendedContext, event Event))
	// ProcessTask runs h inside BeginTask/CompleteTask block and signals the selected target.
	ProcessTask(ctx common.ExtendedContext, event Event, target SignalTarget, h func(common.ExtendedContext, Event) (EventStatus, *EventResult)) (Event, error)
	// ProcessExclusiveTask runs h only when no older incomplete task exists for the same domain object and event name.
	ProcessExclusiveTask(ctx common.ExtendedContext, event Event, target SignalTarget, h func(common.ExtendedContext, Event) (EventStatus, *EventResult)) (Event, error)
	// ProcessConditionalActionTask runs a state-entry action inline with durable recovery and no replay.
	ProcessConditionalActionTask(ctx common.ExtendedContext, requestID string, parentID *string, data EventData, h func(common.ExtendedContext, Event) (EventStatus, *EventResult)) (Event, error)
	// DeferConditionalCancellation runs a leased state-entry action after cancellation acknowledgement.
	DeferConditionalCancellation(ctx common.ExtendedContext, requestID string, parentID *string, data EventData, delivery CancellationDelivery, h func(common.ExtendedContext, Event) (EventStatus, *EventResult), complete func(common.ExtendedContext, Event, error)) error
	FindAncestor(descendant *Event, eventName EventName) *Event
	GetLatestRequestEventByAction(ctx common.ExtendedContext, illTransId string, action string) (Event, error)
}

type PostgresEventBus struct {
	repo                  EventRepo
	ctx                   common.ExtendedContext
	ConnectionString      string
	handlersMu            *sync.RWMutex
	handlers              map[Signal]map[HandlerRole]map[EventName][]func(ctx common.ExtendedContext, event Event)
	batch                 *batchWorkers
	deferredCancellations chan struct{}
	randGen               *rand.Rand // local random generator to avoid same seed for all instance, only needed in Go < 1.20
}

// WithContext binds calls on the returned bus to ctx. Its listener and consumer
// handlers continue using the context supplied to Start.
func WithContext(bus EventBus, ctx common.ExtendedContext) EventBus {
	if postgres, ok := bus.(*PostgresEventBus); ok {
		scoped := *postgres
		scoped.ctx = ctx
		return &scoped
	}
	return bus
}

func NewPostgresEventBus(repo EventRepo, connString string) *PostgresEventBus {
	return &PostgresEventBus{
		repo:                  repo,
		ConnectionString:      connString,
		handlersMu:            &sync.RWMutex{},
		handlers:              make(map[Signal]map[HandlerRole]map[EventName][]func(common.ExtendedContext, Event)),
		deferredCancellations: make(chan struct{}, 64),
		// #nosec G404 - math/rand is sufficient for connection jitter
		randGen: rand.New(rand.NewSource(time.Now().UnixNano())),
	}
}

func (p *PostgresEventBus) Start(ctx common.ExtendedContext) error {
	p.ctx = ctx.WithArgs(ctx.LoggerArgs().WithComponent(EB_COMP))
	conn, err := p.connectListener()
	if err != nil {
		return err
	}
	if db, ok := p.repo.(*PgEventRepo); ok {
		p.startBatchWorkers(db)
		go db.recoverInlineTasks(p.ctx)
	}
	go p.listen(conn)
	return nil
}

func (p *PostgresEventBus) connectListener() (*pgx.Conn, error) {
	ctx, cancel := context.WithTimeout(p.ctx, batchPollInterval)
	defer cancel()
	conn, err := pgx.Connect(ctx, p.ConnectionString)
	if err != nil {
		return nil, fmt.Errorf("connect event listener: %w", err)
	}
	if _, err = conn.Exec(ctx, "LISTEN "+EVENT_BUS_CHANNEL); err != nil {
		closeEventListener(conn)
		return nil, fmt.Errorf("listen on event channel: %w", err)
	}
	return conn, nil
}

func closeEventListener(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), batchPollInterval)
	defer cancel()
	_ = conn.Close(ctx)
}

func (p *PostgresEventBus) listen(conn *pgx.Conn) {
	for {
		notification, err := conn.WaitForNotification(p.ctx)
		if err != nil {
			closeEventListener(conn)
			if p.ctx.Err() != nil {
				return
			}
			p.ctx.Logger().Warn("event listener disconnected", "error", err)
			conn = p.reconnectListener()
			if conn == nil {
				return
			}
			p.wakeBatchWorkers()
			continue
		}
		var data NotifyData
		if err := json.Unmarshal([]byte(notification.Payload), &data); err != nil {
			p.ctx.Logger().Error("decode event notification", "error", err)
			continue
		}
		if data.Target == SignalBatchWorkers {
			p.wakeBatchWorkers()
			continue
		}
		go p.handleNotify(data)
	}
}

func (p *PostgresEventBus) reconnectListener() *pgx.Conn {
	delay := time.Second
	for {
		jitter := time.Duration(p.randGen.Intn(500)) * time.Millisecond
		select {
		case <-time.After(delay + jitter):
		case <-p.ctx.Done():
			return nil
		}
		conn, err := p.connectListener()
		if err == nil {
			return conn
		}
		p.ctx.Logger().Warn("reconnect event listener", "error", err)
		delay = min(delay+delay/2, 30*time.Second)
	}
}

func (p *PostgresEventBus) handleNotify(data NotifyData) {
	event, err := p.repo.GetEvent(p.ctx, data.Event)
	if err != nil {
		p.ctx.Logger().Error("failure loading event", "error", err, "eventId", data.Event, "signal", data.Signal, "target", data.Target)
		return
	}
	p.ctx.Logger().Debug("received event", "channel", EVENT_BUS_CHANNEL,
		"signal", data.Signal, "target", data.Target, "eventName", event.EventName, "eventType", event.EventType, "eventStatus", event.EventStatus)

	eventCtx := p.getEventContext(&event)
	if data.Target == SignalObservers || data.Target == SignalAll {
		triggerHandlers(eventCtx, event, p.getHandlers(data.Signal, HandlerRoleObserver, event.EventName), data.Signal)
	}

	if data.Target == SignalConsumers || data.Target == SignalAll {
		claimedEvent, err := p.repo.ClaimEventForSignal(eventCtx, data.Event, data.Signal)
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				eventCtx.Logger().Error("failure claiming event", "error", err, "signal", data.Signal, "target", data.Target)
			}
			return
		}
		triggerHandlers(eventCtx, claimedEvent, p.getHandlers(data.Signal, HandlerRoleConsumer, claimedEvent.EventName), data.Signal)
	}
}

func triggerHandlers(eventCtx common.ExtendedContext, event Event, handlers []func(ctx common.ExtendedContext, event Event), signal Signal) {
	var wg sync.WaitGroup
	if len(handlers) > 0 {
		eventCtx.Logger().Debug("found handlers for event", "count", len(handlers), "eventName", event.EventName, "signal", signal)
		for _, handler := range handlers {
			wg.Add(1)
			go func(h func(common.ExtendedContext, Event), e Event) {
				defer wg.Done()
				defer func() {
					if r := recover(); r != nil {
						eventCtx.Logger().Error("event handler panicked", "panic", r, "eventName", event.EventName, "signal", signal)
					}
				}()
				h(eventCtx.WithArgs(&common.LoggerArgs{TransactionId: event.IllTransactionID.String, EventId: event.ID}), e)
			}(handler, event)
		}
	} else {
		eventCtx.Logger().Debug("no handlers found for event", "eventName", event.EventName, "signal", signal)
	}
	wg.Wait() // Wait for all goroutines to finish
	eventCtx.Logger().Debug("all handlers finished", "eventName", event.EventName, "signal", signal)
}

func (p *PostgresEventBus) CreateTask(classId string, eventName EventName, data EventData, eventDomain EventDomain, parentId *string, target SignalTarget) (string, error) {
	return p.createTask(p.ctx, classId, eventName, data, eventDomain, parentId, target, false)
}

func (p *PostgresEventBus) createTask(ctx common.ExtendedContext, classId string, eventName EventName, data EventData, eventDomain EventDomain, parentId *string, target SignalTarget, conditional bool) (string, error) {
	illTransactionID, patronRequestID, err := eventParentIDs(classId, eventDomain)
	if err != nil {
		return "", err
	}
	id := uuid.New().String()
	return id, p.repo.WithTxFunc(ctx, func(eventRepo EventRepo) error {
		parent, err := batchParent(ctx, eventRepo, parentId)
		if err != nil {
			return err
		}
		lastSignal := string(SignalTaskCreated)
		if target == SignalInline {
			lastSignal = ""
		}
		if conditional && repo.BatchWorker(ctx) != parent.WorkerEventID {
			return repo.ErrBatchLeaseLost
		}
		data.ConditionalAction = conditional && parent.ID == ""
		_, err = eventRepo.SaveEvent(ctx, SaveEventParams{
			ID:               id,
			IllTransactionID: illTransactionID,
			Timestamp:        getPgNow(),
			EventType:        EventTypeTask,
			EventName:        eventName,
			EventStatus:      EventStatusNew,
			EventData:        data,
			ParentID:         getPgText(parentId),
			LastSignal:       lastSignal,
			PatronRequestID:  patronRequestID,
		})
		if err != nil {
			return err
		}
		if data.ConditionalAction {
			return eventRepo.CreateConditionalActionLease(ctx, id)
		}
		if parent.ID != "" {
			workerID := parent.WorkerEventID
			// Directly queued children get independent leases. Inline work,
			// observer-affine tasks, and their continuations stay with the
			// owner, which may be waiting for them in a batch worker slot.
			if workerID == *parentId && (target == SignalConsumers || target == SignalAll) {
				workerID = id
			}
			if err := eventRepo.(*PgEventRepo).addBatchEvent(ctx, id, parent.ID, workerID); err != nil {
				return err
			}
			if workerID == id {
				if target == SignalAll {
					if err := eventRepo.Notify(ctx, id, SignalTaskCreated, SignalObservers); err != nil {
						return err
					}
				}
				return eventRepo.Notify(ctx, id, SignalTaskCreated, SignalBatchWorkers)
			}
		}
		if target == SignalInline {
			return nil
		}
		return eventRepo.Notify(ctx, id, SignalTaskCreated, target)
	})
}

func (p *PostgresEventBus) CreateNotice(classId string, eventName EventName, data EventData, status EventStatus, eventDomain EventDomain, target SignalTarget) (string, error) {
	return p.CreateNoticeWithID(uuid.NewString(), classId, eventName, data, status, eventDomain, target)
}

func (p *PostgresEventBus) CreateNoticeWithParent(classId string, eventName EventName, data EventData, status EventStatus, eventDomain EventDomain, parentId *string, target SignalTarget) (string, error) {
	return p.createNotice(uuid.NewString(), classId, eventName, data, status, eventDomain, parentId, target)
}

// CreateNoticeWithID publishes a notice using a caller-allocated event ID.
func (p *PostgresEventBus) CreateNoticeWithID(id string, classId string, eventName EventName, data EventData, status EventStatus, eventDomain EventDomain, target SignalTarget) (string, error) {
	return p.createNotice(id, classId, eventName, data, status, eventDomain, nil, target)
}

func (p *PostgresEventBus) createNotice(id string, classId string, eventName EventName, data EventData, status EventStatus, eventDomain EventDomain, parentId *string, target SignalTarget) (string, error) {
	illTransactionID, patronRequestID, err := eventParentIDs(classId, eventDomain)
	if err != nil {
		return "", err
	}
	return id, p.repo.WithTxFunc(p.ctx, func(eventRepo EventRepo) error {
		_, err := eventRepo.SaveEvent(p.ctx, SaveEventParams{
			ID:               id,
			IllTransactionID: illTransactionID,
			Timestamp:        getPgNow(),
			EventType:        EventTypeNotice,
			EventName:        eventName,
			EventStatus:      status,
			EventData:        data,
			LastSignal:       string(SignalNoticeCreated),
			PatronRequestID:  patronRequestID,
			ParentID:         getPgText(parentId),
		})
		if err != nil {
			return err
		}
		return eventRepo.Notify(p.ctx, id, SignalNoticeCreated, target)
	})
}

func (p *PostgresEventBus) BeginTask(eventId string, target SignalTarget) (Event, error) {
	return p.beginTask(p.ctx, eventId, target)
}

// Persist ordinary task state even if the caller disconnects. Batch tasks
// keep the worker context so lease cancellation still stops their writes.
func taskLifecycleContext(ctx common.ExtendedContext) (common.ExtendedContext, context.CancelFunc) {
	if repo.BatchWorker(ctx) != "" {
		return ctx, func() {}
	}
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	args := ctx.LoggerArgs()
	return common.CreateExtCtxWithArgs(bounded, &args), cancel
}

func (p *PostgresEventBus) beginTask(ctx common.ExtendedContext, eventId string, target SignalTarget) (Event, error) {
	ctx, cancel := taskLifecycleContext(ctx)
	defer cancel()
	var event Event
	err := p.repo.WithTxFunc(ctx, func(eventRepo EventRepo) error {
		if _, err := lockOwnedBatchEvent(ctx, eventRepo, eventId); err != nil {
			return err
		}
		inlineOwner := eventId != "" && repo.ConditionalActionTask(ctx) == eventId
		if inlineOwner {
			active, err := eventRepo.LockConditionalActionLease(ctx, eventId)
			if err != nil {
				return err
			}
			if !active {
				return repo.ErrConditionalActionLeaseLost
			}
		}
		var err error
		event, err = eventRepo.GetEventForUpdate(ctx, eventId)
		if err != nil {
			return err
		}
		if event.EventType != EventTypeTask {
			return fmt.Errorf("cannot begin task processing, event is not a TASK but %s", event.EventType)
		}
		if event.EventData.ConditionalAction && !inlineOwner {
			return repo.ErrConditionalActionLeaseLost
		}
		if event.EventStatus != EventStatusNew {
			return fmt.Errorf("cannot begin task processing, event is not in state NEW but %s", event.EventStatus)
		}
		event, err = eventRepo.UpdateEventLifecycle(ctx, UpdateEventLifecycleParams{
			ID: eventId, EventStatus: EventStatusProcessing, LastSignal: string(SignalTaskBegin),
		})
		if err != nil {
			return err
		}
		return eventRepo.Notify(ctx, eventId, SignalTaskBegin, target)
	})
	return event, err
}

func (p *PostgresEventBus) CompleteTask(eventId string, result *EventResult, status EventStatus, target SignalTarget) (Event, error) {
	return p.completeTask(p.ctx, eventId, result, status, target, false)
}

func (p *PostgresEventBus) completeTask(ctx common.ExtendedContext, eventId string, result *EventResult, status EventStatus, target SignalTarget, recoverInline bool) (Event, error) {
	ctx, cancel := taskLifecycleContext(ctx)
	defer cancel()
	var event Event
	err := p.repo.WithTxFunc(ctx, func(eventRepo EventRepo) error {
		member, leaseErr := lockOwnedBatchEvent(ctx, eventRepo, eventId)
		// A finished member retains its owner ID even after the active lease
		// is released. Only that owner can recognize its committed result.
		canRecognizeBatchCompletion := recoverInline && errors.Is(leaseErr, repo.ErrBatchLeaseLost) &&
			member.Finished && member.WorkerEventID == repo.BatchWorker(ctx)
		if leaseErr != nil && !canRecognizeBatchCompletion {
			return leaseErr
		}
		inlineOwner := eventId != "" && repo.ConditionalActionTask(ctx) == eventId
		if inlineOwner {
			active, err := eventRepo.LockConditionalActionLease(ctx, eventId)
			if err != nil {
				return err
			}
			if !active {
				leaseErr = repo.ErrConditionalActionLeaseLost
			}
		}
		var err error
		event, err = eventRepo.GetEventForUpdate(ctx, eventId)
		if err != nil {
			return err
		}
		if event.EventType != EventTypeTask {
			return fmt.Errorf("cannot complete task processing, event is not a TASK but %s", event.EventType)
		}
		if event.EventData.ConditionalAction && !inlineOwner {
			return repo.ErrConditionalActionLeaseLost
		}
		if recoverInline && event.EventStatus == status {
			// The previous completion may have committed even if the caller got an error.
			expected := EventResult{}
			if result != nil {
				expected = *result
			}
			matches, err := eventRepo.MatchesEventResult(ctx, eventId, expected)
			if err != nil {
				return err
			}
			if matches {
				return nil
			}
		}
		if leaseErr != nil {
			return leaseErr
		}
		canRetireUnstarted := recoverInline && event.EventStatus == EventStatusNew && status == EventStatusError
		if event.EventStatus != EventStatusProcessing && !canRetireUnstarted {
			return fmt.Errorf("cannot complete task processing, event is not in state PROCESSING but %s", event.EventStatus)
		}
		event.EventStatus = status
		if result != nil {
			event.ResultData = *result
		}
		event.LastSignal = string(SignalTaskComplete)
		if member.ID != "" {
			event.LastSignal = ""
		}
		if event.EventData.ConditionalAttentionState != nil {
			// Finalization and recovery settle attention before releasing ownership.
			workerID := pgtype.Text{String: member.WorkerEventID, Valid: member.ID != ""}
			if err := eventRepo.RestoreConditionalAttention(ctx, workerID, getPgText(&eventId)); err != nil {
				return err
			}
			event.EventData.ConditionalAttentionState = nil
			event.EventData.ConditionalAttentionTypes = nil
		}
		event, err = eventRepo.SaveEvent(ctx, SaveEventParams(event))
		if err != nil {
			return err
		}
		if member.ID == "" {
			if inlineOwner {
				if err := eventRepo.ReleaseConditionalActionLease(ctx, eventId); err != nil {
					return err
				}
			}
			return eventRepo.Notify(ctx, eventId, SignalTaskComplete, target)
		}
		if err := eventRepo.(*PgEventRepo).finishBatchEvent(ctx, eventId, member); err != nil {
			return err
		}
		if target == SignalObservers || target == SignalAll {
			return eventRepo.Notify(ctx, eventId, SignalTaskComplete, SignalObservers)
		}
		return nil
	})
	return event, err
}

func (p *PostgresEventBus) HandleEventCreated(eventName EventName, role HandlerRole, f func(ctx common.ExtendedContext, event Event)) {
	p.registerHandler(SignalTaskCreated, role, eventName, f)
	p.registerHandler(SignalNoticeCreated, role, eventName, f)
}

func (p *PostgresEventBus) HandleTaskStarted(eventName EventName, role HandlerRole, f func(ctx common.ExtendedContext, event Event)) {
	p.registerHandler(SignalTaskBegin, role, eventName, f)
}

func (p *PostgresEventBus) HandleTaskCompleted(eventName EventName, role HandlerRole, f func(ctx common.ExtendedContext, event Event)) {
	p.registerHandler(SignalTaskComplete, role, eventName, f)
}

func (p *PostgresEventBus) ProcessTask(ctx common.ExtendedContext, event Event, target SignalTarget, h func(common.ExtendedContext, Event) (EventStatus, *EventResult)) (Event, error) {
	return p.processTask(ctx, event, target, h, false)
}

func (p *PostgresEventBus) processTask(ctx common.ExtendedContext, event Event, target SignalTarget, h func(common.ExtendedContext, Event) (EventStatus, *EventResult), recoverInline bool) (Event, error) {
	inEvent := event
	workerID := repo.BatchWorker(ctx)
	var err error
	if event.ID == workerID && event.EventStatus == EventStatusProcessing {
		if !consumeBatchClaim(ctx) {
			return event, repo.ErrBatchLeaseLost
		}
	} else {
		event, err = p.beginTask(ctx, event.ID, target)
	}
	if err != nil {
		p.getEventContext(&inEvent).Logger().Warn("failed to start processing TASK event", "error", err, "eventName", inEvent.EventName)
		if recoverInline && !errors.Is(err, repo.ErrBatchLeaseLost) && !errors.Is(err, repo.ErrConditionalActionLeaseLost) {
			// Inline tasks have one caller. Close the task without running its action,
			// whether the start transaction left the task NEW or PROCESSING.
			status, result := NewErrorResult("inline task could not start", err.Error())
			closed, closeErr := p.completeTask(ctx, inEvent.ID, result, status, target, true)
			return closed, errors.Join(err, closeErr)
		}
		return event, err
	}

	var status EventStatus
	var result *EventResult
	var actionErr error
	if workerID == "" {
		actionErr = ctx.Err()
	}
	if actionErr != nil {
		status, result = NewErrorResult("task canceled before action started", actionErr.Error())
	} else {
		status, result = h(ctx, event)
	}

	event, err = p.completeTask(ctx, inEvent.ID, result, status, target, false)
	if err != nil {
		p.getEventContext(&inEvent).Logger().Warn("failed to complete processing TASK event", "error", err, "eventName", inEvent.EventName)
		if !recoverInline || errors.Is(err, repo.ErrBatchLeaseLost) || errors.Is(err, repo.ErrConditionalActionLeaseLost) {
			return event, err
		}
		completed, retryErr := p.completeTask(ctx, inEvent.ID, result, status, target, true)
		if retryErr != nil {
			return completed, errors.Join(err, retryErr)
		}
		event = completed
	}
	return event, actionErr
}

func (p *PostgresEventBus) ProcessExclusiveTask(ctx common.ExtendedContext, event Event, target SignalTarget, h func(common.ExtendedContext, Event) (EventStatus, *EventResult)) (Event, error) {
	return p.processExclusiveTask(ctx, event, target, h, false)
}

func (p *PostgresEventBus) processExclusiveTask(ctx common.ExtendedContext, event Event, target SignalTarget, h func(common.ExtendedContext, Event) (EventStatus, *EventResult), recoverInline bool) (Event, error) {
	var exclusivityCheckErr error
	event, err := p.processTask(ctx, event, target, func(ctx common.ExtendedContext, event Event) (EventStatus, *EventResult) {
		conflict, err := p.repo.GetOlderIncompleteEvent(ctx, event)
		if err == nil {
			p.getEventContext(&event).Logger().Warn("exclusive task blocked by older incomplete task",
				"eventName", event.EventName,
				"conflictingEventId", conflict.ID,
				"conflictingEventStatus", conflict.EventStatus)
			return NewErrorResult(fmt.Sprintf("another %s task in progress", event.EventName), fmt.Sprintf("conflicting event %s", conflict.ID))
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			p.getEventContext(&event).Logger().Warn("failed to check exclusive TASK event", "error", err, "eventName", event.EventName)
			exclusivityCheckErr = err
			return NewErrorResult("failed to check exclusive task", err.Error())
		}

		return h(ctx, event)
	}, recoverInline)
	if err != nil {
		return event, err
	}
	return event, exclusivityCheckErr
}

func (p *PostgresEventBus) registerHandler(signal Signal, role HandlerRole, eventName EventName, f func(ctx common.ExtendedContext, event Event)) {
	p.handlersMu.Lock()
	defer p.handlersMu.Unlock()
	if p.handlers[signal] == nil {
		p.handlers[signal] = make(map[HandlerRole]map[EventName][]func(ctx common.ExtendedContext, event Event))
	}
	if p.handlers[signal][role] == nil {
		p.handlers[signal][role] = make(map[EventName][]func(ctx common.ExtendedContext, event Event))
	}
	p.handlers[signal][role][eventName] = append(p.handlers[signal][role][eventName], f)
}

func (p *PostgresEventBus) getHandlers(signal Signal, role HandlerRole, eventName EventName) []func(ctx common.ExtendedContext, event Event) {
	p.handlersMu.RLock()
	defer p.handlersMu.RUnlock()
	signalHandlers, ok := p.handlers[signal]
	if !ok {
		return nil
	}
	roleHandlers, ok := signalHandlers[role]
	if !ok {
		return nil
	}
	return roleHandlers[eventName]
}

func (p *PostgresEventBus) FindAncestor(descendant *Event, ancestorName EventName) *Event {
	var event *Event
	parentId := getParentId(descendant)
	for parentId != nil {
		found, err := p.repo.GetEvent(p.ctx, *parentId)
		if err != nil {
			p.getEventContext(descendant).Logger().Warn("failed to get parent event", "eventName", ancestorName, "parentId", parentId, "error", err)
		} else if found.EventName == ancestorName {
			event = &found
			break
		} else {
			parentId = getParentId(&found)
		}
	}
	return event
}

func (p *PostgresEventBus) GetLatestRequestEventByAction(ctx common.ExtendedContext, illTransId string, action string) (Event, error) {
	return p.repo.GetLatestRequestEventByAction(ctx, illTransId, action)
}

func (p *PostgresEventBus) getEventContext(event *Event) common.ExtendedContext {
	//TODO extend context with event name and status
	return p.ctx.WithArgs(&common.LoggerArgs{
		TransactionId: event.IllTransactionID.String,
		EventId:       event.ID,
		Component:     EB_COMP,
	})
}

func getParentId(event *Event) *string {
	if event != nil && event.ParentID.Valid {
		return &event.ParentID.String
	} else {
		return nil
	}
}
func getPgNow() pgtype.Timestamp {
	return pgtype.Timestamp{
		Time:  time.Now(),
		Valid: true,
	}
}

func getPgText(value *string) pgtype.Text {
	stringValue := ""
	if value != nil {
		stringValue = *value
	}
	return pgtype.Text{
		Valid:  value != nil,
		String: stringValue,
	}
}

func eventParentIDs(id string, domain EventDomain) (illTransactionID, patronRequestID pgtype.Text, err error) {
	if domain == EventDomainScheduler {
		return illTransactionID, patronRequestID, nil
	}
	if id == "" {
		return illTransactionID, patronRequestID, fmt.Errorf("missing parent ID for %s event", domain)
	}
	switch domain {
	case EventDomainIllTransaction:
		illTransactionID = getPgText(&id)
	case EventDomainPatronRequest:
		patronRequestID = getPgText(&id)
	default:
		err = fmt.Errorf("unknown event domain %q", domain)
	}
	return illTransactionID, patronRequestID, err
}
