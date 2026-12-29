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
	test "github.com/indexdata/crosslink/broker/test/utils"
	"github.com/indexdata/crosslink/testutil"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestConditionalWorkflowPostgresAttentionAndAudit(t *testing.T) {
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
