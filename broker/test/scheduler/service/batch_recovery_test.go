package sched_service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/indexdata/crosslink/broker/app"
	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/events"
	"github.com/indexdata/crosslink/broker/repo"
	schedapi "github.com/indexdata/crosslink/broker/scheduler/api"
	sched_db "github.com/indexdata/crosslink/broker/scheduler/db"
	schedoapi "github.com/indexdata/crosslink/broker/scheduler/oapi"
	"github.com/indexdata/crosslink/broker/tenant"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"
)

func runSavedBatch(t *testing.T, taskID string, status int) string {
	t.Helper()
	eventRepo := app.CreateEventRepo(schedRepo.(*sched_db.PgSchedRepo).Pool)
	handler := schedapi.NewSchedulerApiHandler(10, schedRepo, eventRepo, tenant.NewResolver(), nil)
	rr := httptest.NewRecorder()
	handler.PostBatchActionsIdRun(rr, httptest.NewRequest(http.MethodPost, "/batch_actions/"+taskID+"/run", nil), taskID, schedoapi.PostBatchActionsIdRunParams{})
	require.Equal(t, status, rr.Code, rr.Body.String())
	return rr.Body.String()
}

func startBatchTestBus(t *testing.T, register func(*events.PostgresEventBus)) *events.PostgresEventBus {
	t.Helper()
	e := app.CreateEventRepo(schedRepo.(*sched_db.PgSchedRepo).Pool)
	bus := events.NewPostgresEventBus(e, connString)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	register(bus)
	require.NoError(t, bus.Start(common.CreateExtCtxWithArgs(ctx, nil)))
	t.Cleanup(func() {
		deadline, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		require.NoError(t, bus.DrainBatchWorkers(deadline))
	})
	return bus
}

func waitForBatchLeaseExpiry(t *testing.T, eventID string) {
	t.Helper()
	pool := schedRepo.(*sched_db.PgSchedRepo).Pool
	require.Eventually(t, func() bool {
		var expired bool
		err := pool.QueryRow(appCtx, "SELECT lease_expires_at <= clock_timestamp() FROM batch_action_run_event WHERE event_id = $1", eventID).Scan(&expired)
		return err == nil && expired
	}, 5*time.Second, 10*time.Millisecond)
}

func requireBatchEventStatus(t *testing.T, id string, status events.EventStatus) {
	t.Helper()
	eventRepo := app.CreateEventRepo(schedRepo.(*sched_db.PgSchedRepo).Pool)
	require.Eventually(t, func() bool {
		event, err := eventRepo.GetEvent(appCtx, id)
		return err == nil && event.EventStatus == status
	}, 5*time.Second, 10*time.Millisecond)
}

func receiveBatchEvent(t *testing.T, started <-chan events.Event) events.Event {
	t.Helper()
	select {
	case event := <-started:
		return event
	case <-time.After(5 * time.Second):
		t.Fatal("batch worker did not receive an event")
		return events.Event{}
	}
}

func TestInterruptedBatchRequiresManualRerunAfterRestart(t *testing.T) {
	t.Setenv("BATCH_WORKER_LEASE", "1s")
	task := saveEmailBatchRunTask(t)

	// Queue before starting any listener. Startup must discover the durable task
	// after the original NOTIFY is gone.
	runSavedBatch(t, task.ID, http.StatusAccepted)
	started := make(chan events.Event, 1)
	type inlineTasks struct {
		queued, processing string
		err                error
	}
	children := make(chan inlineTasks, 1)
	first := startBatchTestBus(t, func(bus *events.PostgresEventBus) {
		bus.HandleEventCreated(events.EventNameInvokeBatchAction, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
			started <- event
			scoped := events.WithContext(bus, ctx)
			queued, err := scoped.CreateTask(events.DEFAULT_PATRON_REQUEST_ID, events.EventNameInvokeAction, events.EventData{}, events.EventDomainPatronRequest, &event.ID, events.SignalInline)
			if err != nil {
				children <- inlineTasks{err: err}
				return
			}
			processing, err := scoped.CreateTask(events.DEFAULT_PATRON_REQUEST_ID, events.EventNameInvokeAction, events.EventData{}, events.EventDomainPatronRequest, &event.ID, events.SignalInline)
			if err == nil {
				_, err = scoped.BeginTask(processing, events.SignalObservers)
			}
			children <- inlineTasks{queued: queued, processing: processing, err: err}
			// Simulate interruption between claim and completion.
		})
	})
	interrupted := receiveBatchEvent(t, started)
	require.Equal(t, events.EventStatusProcessing, interrupted.EventStatus)
	body := runSavedBatch(t, task.ID, http.StatusConflict)
	require.Contains(t, body, interrupted.ID)
	require.Contains(t, body, interrupted.Timestamp.Time.UTC().Format(time.RFC3339Nano))
	drainCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	require.NoError(t, first.DrainBatchWorkers(drainCtx))
	tasks := <-children
	require.NoError(t, tasks.err)
	t.Cleanup(func() {
		queries := events.Queries{}
		pool := schedRepo.(*sched_db.PgSchedRepo).Pool
		for _, id := range []string{tasks.queued, tasks.processing} {
			require.NoError(t, queries.DeleteEvent(appCtx, pool, id))
		}
	})
	waitForBatchLeaseExpiry(t, interrupted.ID)

	rerun := make(chan events.Event, 1)
	completedInline := make(chan events.Event, 2)
	startBatchTestBus(t, func(bus *events.PostgresEventBus) {
		bus.HandleTaskCompleted(events.EventNameInvokeAction, events.HandlerRoleConsumer, func(_ common.ExtendedContext, event events.Event) {
			completedInline <- event
		})
		bus.HandleEventCreated(events.EventNameInvokeBatchAction, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
			rerun <- event
			_, _ = bus.ProcessTask(ctx, event, events.SignalConsumers, succeedBatchEvent)
		})
	})
	requireBatchEventStatus(t, interrupted.ID, events.EventStatusError)
	eventRepo := app.CreateEventRepo(schedRepo.(*sched_db.PgSchedRepo).Pool)
	for _, id := range []string{tasks.queued, tasks.processing} {
		event, err := eventRepo.GetEvent(appCtx, id)
		require.NoError(t, err)
		require.Equal(t, events.EventStatusError, event.EventStatus)
		require.Empty(t, event.LastSignal)
		require.NotNil(t, event.ResultData.EventError)
	}
	select {
	case event := <-completedInline:
		t.Fatalf("abandoned inline task %s emitted a completion signal", event.ID)
	case <-time.After(100 * time.Millisecond):
	}
	history, err := eventRepo.GetBatchActionEvents(appCtx, task.ID)
	require.NoError(t, err)
	require.Len(t, history, 1, "recovery only records the interruption")
	runSavedBatch(t, task.ID, http.StatusAccepted)
	manual := receiveBatchEvent(t, rerun)
	require.NotEqual(t, interrupted.ID, manual.ID)
	requireBatchEventStatus(t, manual.ID, events.EventStatusSuccess)
	saved, err := schedRepo.GetScheduledTaskById(appCtx, task.ID, nil)
	require.NoError(t, err)
	require.Equal(t, task, saved)
}

func succeedBatchEvent(common.ExtendedContext, events.Event) (events.EventStatus, *events.EventResult) {
	return events.EventStatusSuccess, nil
}

func TestBatchRunTracksGenericChildren(t *testing.T) {
	t.Setenv("BATCH_WORKER_LEASE", "1s")
	task := saveBatchRunTask(t, "ISIL:GENERIC", schedoapi.BatchActionName("new-batch-action"))
	childStarted := make(chan events.Event, 1)
	noticeReceived := make(chan events.Event, 1)
	observerCompleted := make(chan events.Event, 1)
	consumerCompleted := make(chan events.Event, 1)
	finish := make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })

	startBatchTestBus(t, func(bus *events.PostgresEventBus) {
		bus.HandleEventCreated(events.EventNameInvokeBatchAction, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
			_, _ = bus.ProcessTask(ctx, event, events.SignalConsumers, func(ctx common.ExtendedContext, event events.Event) (events.EventStatus, *events.EventResult) {
				_, err := events.WithContext(bus, ctx).CreateTask(event.IllTransactionID, events.EventNameSendNotification, events.EventData{}, events.EventDomainIllTransaction, &event.ID, events.SignalConsumers)
				if err != nil {
					return events.NewErrorResult("create test child", err.Error())
				}
				return succeedBatchEvent(ctx, event)
			})
		})
		bus.HandleEventCreated(events.EventNameSendNotification, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
			_, _ = bus.ProcessTask(ctx, event, events.SignalAll, func(ctx common.ExtendedContext, event events.Event) (events.EventStatus, *events.EventResult) {
				childStarted <- event
				_, err := events.WithContext(bus, ctx).CreateNoticeWithParent(event.IllTransactionID, events.EventNameRequestReceived, events.EventData{}, events.EventStatusSuccess, events.EventDomainIllTransaction, &event.ID, events.SignalConsumers)
				if err != nil {
					return events.NewErrorResult("create test notice", err.Error())
				}
				select {
				case <-finish:
				case <-ctx.Done():
				}
				return succeedBatchEvent(ctx, event)
			})
		})
		bus.HandleEventCreated(events.EventNameRequestReceived, events.HandlerRoleConsumer, func(_ common.ExtendedContext, event events.Event) {
			noticeReceived <- event
		})
		bus.HandleTaskCompleted(events.EventNameSendNotification, events.HandlerRoleObserver, func(_ common.ExtendedContext, event events.Event) {
			observerCompleted <- event
		})
		bus.HandleTaskCompleted(events.EventNameSendNotification, events.HandlerRoleConsumer, func(_ common.ExtendedContext, event events.Event) {
			consumerCompleted <- event
		})
	})
	t.Cleanup(release)

	runSavedBatch(t, task.ID, http.StatusAccepted)
	child := receiveBatchEvent(t, childStarted)
	notice := receiveBatchEvent(t, noticeReceived)
	pool := schedRepo.(*sched_db.PgSchedRepo).Pool
	queries := events.Queries{}
	for _, id := range []string{notice.ID, child.ID} {
		t.Cleanup(func() { require.NoError(t, queries.DeleteEvent(appCtx, pool, id)) })
	}
	require.Equal(t, child.ID, notice.ParentID.String)
	_, err := queries.GetBatchRunEvent(appCtx, pool, notice.ID)
	require.ErrorIs(t, err, pgx.ErrNoRows)
	row, err := queries.GetBatchRunEvent(appCtx, pool, child.ID)
	require.NoError(t, err)
	require.Equal(t, child.ParentID.String, row.BatchActionRunEvent.RunID)
	require.Equal(t, child.ID, row.BatchActionRunEvent.WorkerEventID)
	requireBatchEventStatus(t, child.ParentID.String, events.EventStatusSuccess)
	runSavedBatch(t, task.ID, http.StatusConflict)

	release()
	completed := receiveBatchEvent(t, observerCompleted)
	require.Equal(t, child.ID, completed.ID)
	require.Equal(t, events.EventStatusSuccess, completed.EventStatus)
	require.Empty(t, completed.LastSignal)
	select {
	case event := <-consumerCompleted:
		t.Fatalf("batch member %s notified a completion consumer", event.ID)
	default:
	}
	worker, err := queries.GetBatchRunEvent(appCtx, pool, child.ID)
	require.NoError(t, err)
	require.True(t, worker.BatchActionRunEvent.Finished)
	require.False(t, worker.BatchActionRunEvent.LeaseExpiresAt.Valid)
	var completedAt pgtype.Timestamptz
	require.NoError(t, pool.QueryRow(appCtx, "SELECT completed_at FROM batch_action_run WHERE id = $1", worker.BatchActionRunEvent.RunID).Scan(&completedAt))
	require.True(t, completedAt.Valid)

	// Older brokers could leave an expired lease on a completed run.
	_, err = pool.Exec(appCtx, "UPDATE batch_action_run_event SET lease_expires_at = clock_timestamp() WHERE event_id = $1", child.ID)
	require.NoError(t, err)
	interrupted, err := queries.GetInterruptedBatchWorkers(appCtx, pool, 100)
	require.NoError(t, err)
	for _, entry := range interrupted {
		require.NotEqual(t, child.ID, entry.WorkerID)
	}
}

func TestExpiredChildIsFencedWhileSiblingFinishes(t *testing.T) {
	t.Setenv("BATCH_WORKER_LEASE", "1s")
	task := saveEmailBatchRunTask(t)
	rootStarted := make(chan events.Event, 1)
	deadStarted := make(chan events.Event, 1)
	liveStarted := make(chan events.Event, 1)
	type interruptedChild struct {
		inline string
		ctx    common.ExtendedContext
		err    error
	}
	inlineCreated := make(chan interruptedChild, 1)
	finishSibling := make(chan struct{})

	register := func(bus *events.PostgresEventBus) {
		bus.HandleEventCreated(events.EventNameInvokeBatchAction, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
			rootStarted <- event
			_, _ = bus.ProcessTask(ctx, event, events.SignalConsumers, func(ctx common.ExtendedContext, e events.Event) (events.EventStatus, *events.EventResult) {
				for _, note := range []string{"expired", "slow"} {
					data := e.EventData
					data.Note = note
					_, err := bus.CreateTask(events.DEFAULT_PATRON_REQUEST_ID, events.EventNameInvokeBackgroundAction, data, events.EventDomainPatronRequest, &e.ID, events.SignalConsumers)
					if err != nil {
						return events.NewErrorResult("create test child", err.Error())
					}
				}
				return succeedBatchEvent(ctx, e)
			})
		})
		bus.HandleEventCreated(events.EventNameInvokeBackgroundAction, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
			if event.EventData.Note == "expired" {
				deadStarted <- event
				inline, err := bus.CreateTask(event.PatronRequestID, events.EventNameInvokeAction, event.EventData, events.EventDomainPatronRequest, &event.ID, events.SignalInline)
				args := ctx.LoggerArgs()
				staleCtx := common.CreateExtCtxWithArgs(context.WithoutCancel(ctx), &args)
				inlineCreated <- interruptedChild{inline: inline, ctx: staleCtx, err: err}
				return
			}
			_, _ = bus.ProcessTask(ctx, event, events.SignalConsumers, func(ctx common.ExtendedContext, e events.Event) (events.EventStatus, *events.EventResult) {
				liveStarted <- e
				select {
				case <-finishSibling:
				case <-ctx.Done():
				}
				return succeedBatchEvent(ctx, e)
			})
		})
	}
	first := startBatchTestBus(t, register)
	t.Cleanup(func() {
		select {
		case <-finishSibling:
		default:
			close(finishSibling)
		}
	})
	runSavedBatch(t, task.ID, http.StatusAccepted)
	root := receiveBatchEvent(t, rootStarted)
	dead := receiveBatchEvent(t, deadStarted)
	live := receiveBatchEvent(t, liveStarted)
	var child interruptedChild
	select {
	case child = <-inlineCreated:
		require.NoError(t, child.err)
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not create its inline child")
	}
	requireBatchEventStatus(t, root.ID, events.EventStatusSuccess)
	runSavedBatch(t, task.ID, http.StatusConflict)
	waitForBatchLeaseExpiry(t, dead.ID)

	// A second replica recovers just the expired worker and its inline child.
	startBatchTestBus(t, func(bus *events.PostgresEventBus) {
		bus.HandleEventCreated(events.EventNameInvokeBatchAction, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, e events.Event) {
			_, _ = bus.ProcessTask(ctx, e, events.SignalConsumers, succeedBatchEvent)
		})
	})
	requireBatchEventStatus(t, dead.ID, events.EventStatusError)
	requireBatchEventStatus(t, child.inline, events.EventStatusError)
	runSavedBatch(t, task.ID, http.StatusConflict)
	requireBatchEventStatus(t, live.ID, events.EventStatusProcessing)

	_, err := first.CreateTask(dead.PatronRequestID, events.EventNameInvokeAction, dead.EventData, events.EventDomainPatronRequest, &dead.ID, events.SignalInline)
	require.ErrorIs(t, err, repo.ErrBatchLeaseLost)
	_, err = events.WithContext(first, child.ctx).CompleteTask(dead.ID, nil, events.EventStatusSuccess, events.SignalConsumers)
	require.ErrorIs(t, err, repo.ErrBatchLeaseLost)
	requireBatchEventStatus(t, dead.ID, events.EventStatusError)
	close(finishSibling)
	requireBatchEventStatus(t, live.ID, events.EventStatusSuccess)

	eventRepo := app.CreateEventRepo(schedRepo.(*sched_db.PgSchedRepo).Pool)
	history, err := eventRepo.GetBatchActionEvents(appCtx, task.ID)
	require.NoError(t, err)
	require.Len(t, history, 3, "no automatic replay of the parent or children")
}

func TestBatchWorkersLeaveQueuedWorkForTheNextReplicaWhenDraining(t *testing.T) {
	const workers = 8
	queued := make([]sched_db.ScheduledTask, workers+2)
	for i := range queued {
		queued[i] = saveBatchRunTask(t, fmt.Sprintf("ISIL:CAPACITY-%d", i), schedoapi.EmailPullslips)
		runSavedBatch(t, queued[i].ID, http.StatusAccepted)
	}

	started := make(chan events.Event, len(queued))
	finish := make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	first := startBatchTestBus(t, func(bus *events.PostgresEventBus) {
		bus.HandleEventCreated(events.EventNameInvokeBatchAction, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, e events.Event) {
			_, _ = bus.ProcessTask(ctx, e, events.SignalConsumers, func(ctx common.ExtendedContext, e events.Event) (events.EventStatus, *events.EventResult) {
				started <- e
				select {
				case <-ctx.Done():
				case <-finish:
				}
				return succeedBatchEvent(ctx, e)
			})
		})
	})
	t.Cleanup(release)
	claimed := make(map[string]bool)
	for range workers {
		event := receiveBatchEvent(t, started)
		require.False(t, claimed[event.ID], "a task is claimed once")
		claimed[event.ID] = true
	}
	pool := schedRepo.(*sched_db.PgSchedRepo).Pool
	var processing, pending int
	require.NoError(t, pool.QueryRow(appCtx, "SELECT count(*) FILTER (WHERE lease_expires_at IS NOT NULL), count(*) FILTER (WHERE ready_at IS NOT NULL) FROM batch_action_run_event").Scan(&processing, &pending))
	require.Equal(t, workers, processing)
	require.Equal(t, len(queued)-workers, pending)

	drainCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	timer := time.AfterFunc(50*time.Millisecond, release)
	defer timer.Stop()
	require.NoError(t, first.DrainBatchWorkers(drainCtx))
	for id := range claimed {
		requireBatchEventStatus(t, id, events.EventStatusSuccess)
	}

	startBatchTestBus(t, func(bus *events.PostgresEventBus) {
		bus.HandleEventCreated(events.EventNameInvokeBatchAction, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
			started <- event
			_, _ = bus.ProcessTask(ctx, event, events.SignalConsumers, succeedBatchEvent)
		})
	})
	for range len(queued) - workers {
		event := receiveBatchEvent(t, started)
		require.False(t, claimed[event.ID])
		requireBatchEventStatus(t, event.ID, events.EventStatusSuccess)
	}
}

func TestBatchLeaseRenewalStaysWithinTheHardCap(t *testing.T) {
	task := saveEmailBatchRunTask(t)
	runSavedBatch(t, task.ID, http.StatusAccepted)
	pool := schedRepo.(*sched_db.PgSchedRepo).Pool
	history, err := app.CreateEventRepo(pool).GetBatchActionEvents(appCtx, task.ID)
	require.NoError(t, err)
	require.Len(t, history, 1)
	event := history[0]
	queries := events.Queries{}
	initial, err := queries.StartBatchWorkerLease(appCtx, pool, events.StartBatchWorkerLeaseParams{
		EventID: event.ID, LeaseDuration: pgtype.Interval{Microseconds: time.Second.Microseconds(), Valid: true},
		LeaseCap: pgtype.Interval{Microseconds: (1500 * time.Millisecond).Microseconds(), Valid: true},
	})
	require.NoError(t, err)
	var capAt time.Time
	require.NoError(t, pool.QueryRow(appCtx, "SELECT lease_cap_at FROM batch_action_run_event WHERE event_id = $1", event.ID).Scan(&capAt))
	require.True(t, initial.LeaseExpiresAt.Time.Before(capAt))
	params := events.RenewBatchWorkerLeaseParams{EventID: event.ID, LeaseDuration: pgtype.Interval{Microseconds: time.Minute.Microseconds(), Valid: true}}
	renewed, err := queries.RenewBatchWorkerLease(appCtx, pool, params)
	require.NoError(t, err)
	require.True(t, capAt.Equal(renewed.LeaseExpiresAt.Time))

	waitForBatchLeaseExpiry(t, event.ID)
	_, err = queries.RenewBatchWorkerLease(appCtx, pool, params)
	require.ErrorIs(t, err, pgx.ErrNoRows)
}
