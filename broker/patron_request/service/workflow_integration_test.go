package prservice

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/dbutil"
	"github.com/indexdata/crosslink/broker/events"
	"github.com/indexdata/crosslink/broker/lms"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	"github.com/indexdata/crosslink/broker/patron_request/proapi"
	"github.com/indexdata/crosslink/broker/repo"
	test "github.com/indexdata/crosslink/broker/test/utils"
	"github.com/indexdata/crosslink/testutil"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func startWorkflowTestDatabase(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	ctx := common.CreateExtCtxWithArgs(t.Context(), nil)
	postgres, err := testutil.RunPostgres(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, test.TerminatePGContainer(context.Background(), postgres)) })
	connection, err := postgres.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	connection += dbutil.SearchPath("crosslink_broker")
	require.NoError(t, dbutil.RunDbProvision(connection, "crosslink_broker"))
	_, _, _, err = dbutil.RunDbMigrations("file://../../migrations", connection)
	require.NoError(t, err)
	pool, err := dbutil.InitDbPool(connection)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool, connection
}

func TestConditionalWorkflowPostgresAttentionAndAudit(t *testing.T) {
	pool, connection := startWorkflowTestDatabase(t)
	requestRepo := pr_db.CreatePrRepo(pool, false)
	eventRepo := new(events.PgEventRepo)
	eventRepo.Pool = pool
	for _, tc := range []struct {
		name         string
		failStart    bool
		failComplete bool
		automaticErr string
	}{
		{name: "action failure", automaticErr: "failed with status ERROR"},
		{name: "task start write fails", failStart: true, automaticErr: "task lifecycle write failed"},
		{name: "task completion write fails", failComplete: true, automaticErr: "failed with status ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := common.CreateExtCtxWithArgs(t.Context(), nil)
			injected := &inlineTaskWriteFailures{}
			injected.start.Store(tc.failStart)
			injected.complete.Store(tc.failComplete)
			bus := events.NewPostgresEventBus(inlineTaskFailureRepo{EventRepo: eventRepo, failures: injected}, connection)
			completed := make(chan events.Event, 2)
			bus.HandleTaskCompleted(events.EventNameInvokeAction, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, e events.Event) {
				select {
				case completed <- e:
				case <-ctx.Done():
				}
			})
			require.NoError(t, bus.Start(ctx))
			pr, err := requestRepo.CreatePatronRequest(ctx, pr_db.CreatePatronRequestParams{
				ID: uuid.NewString(), State: LenderStateCancelRequested, Side: SideLending,
				CreatedAt: pgtype.Timestamp{Time: time.Now(), Valid: true}, StateModel: defaultStateModelName,
				SupplierSymbol: getDbText("ISIL:SUP1"), RequesterSymbol: getDbText("ISIL:REQ1"), RequesterReqID: getDbText(uuid.NewString()),
				NeedsAttention: true, Language: pr_db.LANGUAGE, Items: []pr_db.PrItem{},
			})
			require.NoError(t, err)
			parentID, err := bus.CreateNotice(pr.ID, events.EventNamePatronRequestMessage, events.EventData{}, events.EventStatusSuccess, events.EventDomainPatronRequest, events.SignalObservers)
			require.NoError(t, err)

			creator := new(MockLmsCreator)
			if !tc.failStart {
				creator.On("GetAdapter", "ISIL:SUP1").Run(func(_ mock.Arguments) {
					during, err := requestRepo.GetPatronRequestById(ctx, pr.ID)
					require.NoError(t, err)
					assert.False(t, during.NeedsAttention)
				}).Return(lms.CreateLmsAdapterMockOK(), errors.New("LMS unavailable")).Once()
			}
			actions := CreatePatronRequestActionService(requestRepo, nil, bus, new(MockIso18626Handler), creator, nil, nil, nil)
			actions.actionMappingService = ActionMappingService{
				SMService: &StateModelService{stateMap: map[string]*proapi.StateModel{defaultStateModelName: conditionalCancellationModel(t)}},
				lookupSettings: func(common.ExtendedContext, pr_db.PatronRequest) (workflowSettings, error) {
					return workflowSettings{AutoAcceptCancellation: true}, nil
				},
			}
			require.ErrorContains(t, actions.RunAutoActionsOnStateEntry(ctx, pr, &parentID, "requester"), tc.automaticErr)
			assert.False(t, injected.start.Load())
			assert.False(t, injected.complete.Load())
			creator.AssertExpectations(t)
			after, err := requestRepo.GetPatronRequestById(ctx, pr.ID)
			require.NoError(t, err)
			assert.True(t, after.NeedsAttention)
			assert.Equal(t, LenderStateCancelRequested, after.State)
			mapping, err := actions.actionMappingService.ForRequest(ctx, after)
			require.NoError(t, err)
			assert.True(t, mapping.IsActionAvailable(after, LenderActionAcceptCancel))
			select {
			case e := <-completed:
				assert.Equal(t, parentID, e.ParentID.String)
				assert.Equal(t, workflowSystemUser, e.EventData.User)
				assert.Equal(t, LenderActionAcceptCancel, *e.EventData.Action)
				assert.Equal(t, events.EventStatusError, e.EventStatus)
				if tc.failComplete {
					require.NotNil(t, e.ResultData.EventError)
					assert.Equal(t, "LMS unavailable", e.ResultData.EventError.Cause)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("conditional action completion notification was not delivered")
			}

			creator.On("GetAdapter", "ISIL:SUP1").Return(lms.CreateLmsAdapterMockOK(), nil).Once()
			manual := events.EventData{CommonEventData: events.CommonEventData{Action: ptr(LenderActionAcceptCancel), User: "staff"}}
			manualID, err := bus.CreateTask(pr.ID, events.EventNameInvokeAction, manual, events.EventDomainPatronRequest, nil, events.SignalInline)
			require.NoError(t, err)
			manualResult, err := actions.ProcessInvokeActionTask(ctx, events.Event{ID: manualID})
			require.NoError(t, err)
			require.Equal(t, events.EventStatusSuccess, manualResult.EventStatus, "%+v", manualResult.ResultData.EventError)
			recovered, err := requestRepo.GetPatronRequestById(ctx, pr.ID)
			require.NoError(t, err)
			assert.Equal(t, LenderStateCancelled, recovered.State)
			assert.False(t, recovered.NeedsAttention)
			creator.AssertExpectations(t)
		})
	}
}

func TestConditionalBatchAttentionRecovery(t *testing.T) {
	pool, connection := startWorkflowTestDatabase(t)
	requestRepo := pr_db.CreatePrRepo(pool, false)
	eventRepo := &events.PgEventRepo{}
	eventRepo.Pool = pool
	for _, tc := range []struct {
		name          string
		abandon       bool
		moveRequest   bool
		failBeforeEnd bool
	}{
		{name: "second replica recovers abandoned action", abandon: true},
		{name: "abandonment preserves newer request state", abandon: true, moveRequest: true},
		{name: "early failure restores attention at task completion", failBeforeEnd: true},
		{name: "finalized action leaves no attention to restore"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := common.CreateExtCtxWithArgs(t.Context(), nil)
			pr, err := requestRepo.CreatePatronRequest(ctx, pr_db.CreatePatronRequestParams{
				ID: uuid.NewString(), State: LenderStateCancelRequested, Side: SideLending,
				CreatedAt: pgtype.Timestamp{Time: time.Now(), Valid: true}, StateModel: defaultStateModelName,
				SupplierSymbol: getDbText("ISIL:SUP1"), RequesterSymbol: getDbText("ISIL:REQ1"), RequesterReqID: getDbText(uuid.NewString()),
				NeedsAttention: true, Language: pr_db.LANGUAGE, Items: []pr_db.PrItem{},
			})
			require.NoError(t, err)
			bus := events.NewPostgresEventBus(eventRepo, connection)
			rootID := queueConditionalBatchTestRun(t, ctx, pool, bus, events.EventNameInvokeBatchAction)
			started := make(chan struct{}, 1)
			var creator lms.LmsCreator
			if !tc.failBeforeEnd {
				creator = workflowLmsCreator(func(ctx common.ExtendedContext, _ string) (lms.LmsAdapter, error) {
					if tc.abandon {
						started <- struct{}{}
						<-ctx.Done()
						return nil, ctx.Err()
					}
					return lms.CreateLmsAdapterMockOK(), nil
				})
			}
			model := conditionalCancellationModel(t)
			if !tc.abandon && !tc.failBeforeEnd {
				// Successful operations may remain in their current state, so a
				// stale marker would still match during task completion.
				for i := range model.States {
					state := &model.States[i]
					if state.Side == proapi.SUPPLIER && state.Name == string(pr.State) {
						state.NeedsAttention = ptr(false)
						(*state.Actions)[0].Transitions = nil
					}
				}
				require.NoError(t, ValidateStateModel(model))
			}
			actions := CreatePatronRequestActionService(requestRepo, nil, bus, new(MockIso18626Handler), creator, nil, nil, nil)
			actions.actionMappingService = ActionMappingService{
				SMService: &StateModelService{stateMap: map[string]*proapi.StateModel{defaultStateModelName: model}},
				lookupSettings: func(common.ExtendedContext, pr_db.PatronRequest) (workflowSettings, error) {
					return workflowSettings{AutoAcceptCancellation: true}, nil
				},
			}
			done := make(chan error, 1)
			bus.HandleEventCreated(events.EventNameInvokeBatchAction, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
				_, err := bus.ProcessTask(ctx, event, events.SignalConsumers, func(ctx common.ExtendedContext, event events.Event) (events.EventStatus, *events.EventResult) {
					if err := actions.RunAutoActionsOnStateEntry(ctx, pr, &event.ID, "requester"); err != nil {
						return events.NewErrorResult("conditional action failed", err.Error())
					}
					return events.EventStatusSuccess, nil
				})
				done <- err
			})
			firstCtx, cancelFirst := context.WithCancel(ctx)
			defer cancelFirst()
			require.NoError(t, bus.Start(common.CreateExtCtxWithArgs(firstCtx, nil)))
			if tc.abandon {
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					t.Fatal("conditional action did not start")
				}
				during, err := requestRepo.GetPatronRequestById(ctx, pr.ID)
				require.NoError(t, err)
				require.False(t, during.NeedsAttention)
				task := getConditionalBatchTestTask(t, ctx, eventRepo, pr.ID)
				require.Equal(t, events.EventStatusProcessing, task.EventStatus)
				require.Equal(t, &pr.State, task.EventData.ConditionalAttentionState)
				if !tc.moveRequest {
					wrongWorker := queueConditionalBatchTestRun(t, ctx, pool, bus, events.EventNameInvokeBackgroundAction)
					queries := events.Queries{}
					lease := pgtype.Interval{Microseconds: time.Minute.Microseconds(), Valid: true}
					_, err := queries.StartBatchWorkerLease(ctx, pool, events.StartBatchWorkerLeaseParams{
						EventID: wrongWorker, LeaseDuration: lease, LeaseCap: lease,
					})
					require.NoError(t, err)
					_, err = queries.BeginBatchWorkerEvent(ctx, pool, wrongWorker)
					require.NoError(t, err)
					wrongCtx := repo.WithBatchWorker(ctx, wrongWorker)
					err = requestRepo.WithTxFunc(wrongCtx, func(tx pr_db.PrRepo) error {
						return tx.SetBatchAttentionRecoveryState(wrongCtx, task.ID, pr.ID, nil)
					})
					require.ErrorIs(t, err, repo.ErrBatchLeaseLost)
					stillMarked, err := eventRepo.GetEvent(ctx, task.ID)
					require.NoError(t, err)
					require.Equal(t, &pr.State, stillMarked.EventData.ConditionalAttentionState)
					_, err = events.WithContext(bus, wrongCtx).CompleteTask(wrongWorker, nil, events.EventStatusSuccess, events.SignalObservers)
					require.NoError(t, err)
				}
				cancelFirst()
				select {
				case err := <-done:
					require.ErrorIs(t, err, context.Canceled)
				case <-time.After(5 * time.Second):
					t.Fatal("first replica did not stop")
				}
				if tc.moveRequest {
					during.State = LenderStateWillSupply
					_, err := requestRepo.UpdatePatronRequest(ctx, pr_db.UpdatePatronRequestParams(during))
					require.NoError(t, err)
				}
				_, err = pool.Exec(ctx, "UPDATE batch_action_run_event SET lease_expires_at = clock_timestamp() WHERE event_id = $1", rootID)
				require.NoError(t, err)
				recovered := events.NewPostgresEventBus(eventRepo, connection)
				recovered.HandleEventCreated(events.EventNameInvokeBatchAction, events.HandlerRoleConsumer, func(_ common.ExtendedContext, _ events.Event) {
					t.Error("an abandoned batch must not be replayed")
				})
				require.NoError(t, recovered.Start(ctx))
				require.Eventually(t, func() bool {
					event, err := eventRepo.GetEvent(ctx, task.ID)
					return err == nil && event.EventStatus == events.EventStatusError
				}, 5*time.Second, 10*time.Millisecond)
				staleWorker := repo.WithBatchWorker(ctx, rootID)
				err = requestRepo.WithTxFunc(staleWorker, func(tx pr_db.PrRepo) error {
					return tx.SetBatchAttentionRecoveryState(staleWorker, task.ID, pr.ID, &pr.State)
				})
				require.ErrorIs(t, err, repo.ErrBatchLeaseLost)
			} else {
				select {
				case err := <-done:
					require.NoError(t, err)
				case <-time.After(5 * time.Second):
					t.Fatal("batch action did not finish")
				}
			}

			task := getConditionalBatchTestTask(t, ctx, eventRepo, pr.ID)
			assert.Nil(t, task.EventData.ConditionalAttentionState)
			assert.Equal(t, rootID, task.ParentID.String)
			updated, err := requestRepo.GetPatronRequestById(ctx, pr.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.failBeforeEnd || (tc.abandon && !tc.moveRequest), updated.NeedsAttention)
			if tc.moveRequest {
				assert.Equal(t, LenderStateWillSupply, updated.State)
				assert.False(t, updated.LastAction.Valid)
			} else {
				assert.Equal(t, pr.State, updated.State)
			}
			if tc.abandon || tc.failBeforeEnd {
				assert.Equal(t, events.EventStatusError, task.EventStatus)
			} else {
				assert.Equal(t, events.EventStatusSuccess, task.EventStatus)
			}
			if updated.NeedsAttention {
				assert.Equal(t, string(LenderActionAcceptCancel), updated.LastAction.String)
				assert.Equal(t, string(events.EventStatusError), updated.LastActionResult.String)
			}
		})
	}
}

func queueConditionalBatchTestRun(t *testing.T, ctx common.ExtendedContext, pool *pgxpool.Pool, bus *events.PostgresEventBus, eventName events.EventName) string {
	t.Helper()
	id, err := events.WithContext(bus, ctx).CreateTask("", eventName, events.EventData{}, events.EventDomainScheduler, nil, events.SignalInline)
	require.NoError(t, err)
	queries := events.Queries{}
	require.NoError(t, queries.AddBatchActionRun(ctx, pool, events.AddBatchActionRunParams{ID: id, ScheduledTaskID: uuid.NewString(), Owner: "ISIL:SUP1", ActionName: "close"}))
	require.NoError(t, queries.AddBatchActionRunEvent(ctx, pool, events.AddBatchActionRunEventParams{EventID: id, RunID: id, WorkerEventID: id}))
	return id
}

func getConditionalBatchTestTask(t *testing.T, ctx common.ExtendedContext, eventRepo events.EventRepo, requestID string) events.Event {
	t.Helper()
	requestEvents, err := eventRepo.GetPatronRequestEvents(ctx, requestID)
	require.NoError(t, err)
	for _, event := range requestEvents {
		if event.EventName == events.EventNameInvokeAction {
			return event
		}
	}
	t.Fatal("conditional action task was not recorded")
	return events.Event{}
}

type workflowLmsCreator func(common.ExtendedContext, string) (lms.LmsAdapter, error)

func (c workflowLmsCreator) GetAdapter(ctx common.ExtendedContext, symbol string) (lms.LmsAdapter, error) {
	return c(ctx, symbol)
}

type inlineTaskWriteFailures struct {
	start    atomic.Bool
	complete atomic.Bool
}

type inlineTaskFailureRepo struct {
	events.EventRepo
	failures *inlineTaskWriteFailures
}

func (r inlineTaskFailureRepo) WithTxFunc(ctx common.ExtendedContext, fn func(events.EventRepo) error) error {
	return r.EventRepo.WithTxFunc(ctx, func(tx events.EventRepo) error {
		return fn(inlineTaskFailureRepo{EventRepo: tx, failures: r.failures})
	})
}

func (r inlineTaskFailureRepo) UpdateEventLifecycle(ctx common.ExtendedContext, params events.UpdateEventLifecycleParams) (events.Event, error) {
	if params.EventStatus == events.EventStatusProcessing && r.failures.start.CompareAndSwap(true, false) {
		return events.Event{}, errors.New("task lifecycle write failed")
	}
	return r.EventRepo.UpdateEventLifecycle(ctx, params)
}

func (r inlineTaskFailureRepo) SaveEvent(ctx common.ExtendedContext, params events.SaveEventParams) (events.Event, error) {
	if params.EventName == events.EventNameInvokeAction && params.EventStatus == events.EventStatusError &&
		params.EventData.User == workflowSystemUser && r.failures.complete.CompareAndSwap(true, false) {
		return events.Event{}, errors.New("task lifecycle write failed")
	}
	return r.EventRepo.SaveEvent(ctx, params)
}
