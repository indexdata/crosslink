package sched_service

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/indexdata/crosslink/broker/app"
	"github.com/indexdata/crosslink/broker/client"
	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/events"
	"github.com/indexdata/crosslink/broker/handler"
	"github.com/indexdata/crosslink/broker/ill_db"
	"github.com/indexdata/crosslink/broker/lms"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	prservice "github.com/indexdata/crosslink/broker/patron_request/service"
	sched_db "github.com/indexdata/crosslink/broker/scheduler/db"
	schedoapi "github.com/indexdata/crosslink/broker/scheduler/oapi"
	sched_service "github.com/indexdata/crosslink/broker/scheduler/service"
	"github.com/indexdata/crosslink/broker/service"
	apptest "github.com/indexdata/crosslink/broker/test/apputils"
	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"
)

func TestOverdueBatchLeavesLocalISOEventsOutsideRun(t *testing.T) {
	t.Run("confirmation received", func(t *testing.T) { testOverdueBatchLocalISO(t, false) })
	t.Run("worker lost while waiting", func(t *testing.T) { testOverdueBatchLocalISO(t, true) })
}

func testOverdueBatchLocalISO(t *testing.T, interrupt bool) {
	t.Helper()
	t.Setenv("BATCH_WORKER_LEASE", "1s")
	pool := schedRepo.(*sched_db.PgSchedRepo).Pool
	eventRepo := app.CreateEventRepo(pool)
	illRepo := ill_db.CreateIllRepo(pool)
	prRepo := pr_db.CreatePrRepo(pool, false)
	queries := events.Queries{}

	requesterSymbol, supplierSymbol := "ISIL:REQ-"+uuid.NewString(), "ISIL:SUP-"+uuid.NewString()
	requester := apptest.CreatePeerWithModeAndVendor(t, illRepo, requesterSymbol, "", string(common.BrokerModeTransparent), dirapi.CrossLink, dirapi.Entry{}, requesterSymbol)
	supplier := apptest.CreatePeerWithModeAndVendor(t, illRepo, supplierSymbol, "", string(common.BrokerModeTransparent), dirapi.CrossLink, dirapi.Entry{}, supplierSymbol)
	t.Cleanup(func() {
		for _, peer := range []ill_db.Peer{requester, supplier} {
			require.NoError(t, illRepo.DeleteSymbolByPeerId(appCtx, peer.ID))
			require.NoError(t, illRepo.DeletePeer(appCtx, peer.ID))
		}
	})

	now := time.Now().UTC()
	requestParams := pr_db.CreatePatronRequestParams{
		ID: uuid.NewString(), StateModel: "default", Language: "english", Items: []pr_db.PrItem{},
		Side: prservice.SideBorrowing, State: prservice.BorrowerStateReceived,
		CreatedAt:       pgtype.Timestamp{Time: now, Valid: true},
		DueAt:           pgtype.Timestamptz{Time: now.Add(-time.Hour), Valid: true},
		RequesterSymbol: apptest.CreatePgText(requesterSymbol), SupplierSymbol: apptest.CreatePgText(supplierSymbol),
		IllRequest: iso18626.Request{ServiceInfo: &iso18626.ServiceInfo{ServiceType: iso18626.TypeServiceTypeLoan}},
	}
	borrowing, err := prRepo.CreatePatronRequest(appCtx, requestParams)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prRepo.DeletePatronRequest(appCtx, borrowing.ID)) })
	requestParams.ID = uuid.NewString()
	requestParams.Side = prservice.SideLending
	requestParams.State = prservice.LenderStateReceived
	requestParams.RequesterReqID = apptest.CreatePgText(borrowing.ID)
	lending, err := prRepo.CreatePatronRequest(appCtx, requestParams)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prRepo.DeletePatronRequest(appCtx, lending.ID)) })

	transaction, err := illRepo.SaveIllTransaction(appCtx, ill_db.SaveIllTransactionParams{
		ID: uuid.NewString(), Timestamp: requestParams.CreatedAt,
		RequesterID: apptest.CreatePgText(requester.ID), RequesterRequestID: requestParams.RequesterReqID,
		RequesterSymbol:    requestParams.RequesterSymbol,
		IllTransactionData: ill_db.IllTransactionData{ServiceInfo: requestParams.IllRequest.ServiceInfo},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, illRepo.DeleteIllTransaction(appCtx, transaction.ID)) })
	apptest.CreateLocatedSupplier(t, illRepo, transaction.ID, supplier.ID, supplierSymbol, string(iso18626.TypeStatusLoaned))

	task := saveBatchRunTask(t, supplierSymbol, schedoapi.Overdue)
	task.ActionData.BatchActionData.Selector = `id = "` + lending.ID + `"`
	_, err = schedRepo.SaveScheduledTask(appCtx, sched_db.SaveScheduledTaskParams(task))
	require.NoError(t, err)

	messageStarted := make(chan events.Event, 1)
	resumeMessage := make(chan struct{})
	resume := sync.OnceFunc(func() { close(resumeMessage) })
	actionReturned := make(chan events.Event, 1)
	registerISO := func(bus *events.PostgresEventBus, pause bool) handler.Iso18626Handler {
		isoHandler := handler.CreateIso18626Handler(bus, eventRepo, illRepo, nil)
		prHandler := prservice.CreatePatronRequestMessageHandler(prRepo, eventRepo, illRepo, bus)
		isoClient := client.CreateIso18626Client(bus, illRepo, prHandler, 1<<20, 0)
		workflow := service.CreateWorkflowManager(bus, illRepo, service.WorkflowConfig{})
		bus.HandleEventCreated(events.EventNameSupplierMsgReceived, events.HandlerRoleConsumer, workflow.SupplierMessageReceived)
		bus.HandleEventCreated(events.EventNameMessageRequester, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
			if pause {
				messageStarted <- event
				select {
				case <-resumeMessage:
				case <-ctx.Done():
					return
				}
			}
			isoClient.MessageRequester(ctx, event)
		})
		bus.HandleTaskCompleted(events.EventNameMessageRequester, events.HandlerRoleConsumer, workflow.OnMessageRequesterComplete)
		bus.HandleEventCreated(events.EventNameConfirmSupplierMsg, events.HandlerRoleObserver, isoHandler.ConfirmSupplierMsg)
		return isoHandler
	}
	worker := startBatchTestBus(t, func(bus *events.PostgresEventBus) {
		isoHandler := registerISO(bus, true)
		actions := prservice.CreatePatronRequestActionService(prRepo, illRepo, bus, &isoHandler, lms.NewLmsCreator(illRepo, nil), nil, nil, nil)
		batch := sched_service.NewBatchActionService(bus, prRepo, schedRepo, nil)
		bus.HandleEventCreated(events.EventNameInvokeBatchAction, events.HandlerRoleConsumer, batch.BatchAction)
		bus.HandleEventCreated(events.EventNameInvokeBackgroundAction, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
			actions.InvokeAction(ctx, event)
			actionReturned <- event
		})
	})
	t.Cleanup(resume)
	runSavedBatch(t, task.ID, http.StatusAccepted)
	message := receiveBatchEvent(t, messageStarted)
	require.True(t, message.ParentID.Valid)
	notice, err := eventRepo.GetEvent(appCtx, message.ParentID.String)
	require.NoError(t, err)
	require.Equal(t, events.EventNameSupplierMsgReceived, notice.EventName)
	require.Equal(t, events.EventStatusSuccess, notice.EventStatus)
	require.False(t, notice.ParentID.Valid)

	history, err := eventRepo.GetBatchActionEvents(appCtx, task.ID)
	require.NoError(t, err)
	require.Len(t, history, 2)
	var background events.Event
	for _, event := range history {
		if event.EventName == events.EventNameInvokeBackgroundAction {
			background = event
		}
	}
	require.NotEmpty(t, background.ID)
	require.Equal(t, events.EventStatusProcessing, background.EventStatus)
	runSavedBatch(t, task.ID, http.StatusConflict)

	requireRunReleased := func() {
		t.Helper()
		var completedAt pgtype.Timestamptz
		require.NoError(t, pool.QueryRow(appCtx, "SELECT completed_at FROM batch_action_run WHERE id = $1", background.ParentID.String).Scan(&completedAt))
		require.True(t, completedAt.Valid)
	}
	if interrupt {
		drainCtx, cancel := context.WithCancel(context.Background())
		cancel()
		require.ErrorIs(t, worker.DrainBatchWorkers(drainCtx), context.Canceled)
		require.Equal(t, background.ID, receiveBatchEvent(t, actionReturned).ID)
		waitForBatchLeaseExpiry(t, background.ID)
		startBatchTestBus(t, func(bus *events.PostgresEventBus) { registerISO(bus, false) })
		requireBatchEventStatus(t, background.ID, events.EventStatusError)
		requireRunReleased()
	}

	resume()
	requireBatchEventStatus(t, message.ID, events.EventStatusSuccess)
	var confirmation events.Event
	require.Eventually(t, func() bool {
		rows, _, err := eventRepo.GetIllTransactionEvents(appCtx, transaction.ID)
		if err != nil {
			return false
		}
		for _, event := range rows {
			if event.EventName == events.EventNameConfirmSupplierMsg {
				confirmation = event
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, message.ID, confirmation.ParentID.String)

	if interrupt {
		require.Equal(t, events.EventStatusNew, confirmation.EventStatus)
		_, err = pool.Exec(appCtx, "UPDATE message_confirmation_expiry SET expires_at = clock_timestamp() WHERE event_id = $1", confirmation.ID)
		require.NoError(t, err)
		// The confirmation sweep runs at listener startup.
		startBatchTestBus(t, func(*events.PostgresEventBus) {})
		requireBatchEventStatus(t, confirmation.ID, events.EventStatusError)
		expired, err := eventRepo.GetEvent(appCtx, confirmation.ID)
		require.NoError(t, err)
		require.Empty(t, expired.LastSignal)
		require.NotNil(t, expired.ResultData.EventError)
		require.Equal(t, "ISO 18626 confirmation expired", expired.ResultData.EventError.Message)
	} else {
		require.Equal(t, background.ID, receiveBatchEvent(t, actionReturned).ID)
		requireBatchEventStatus(t, confirmation.ID, events.EventStatusSuccess)
		requireBatchEventStatus(t, background.ID, events.EventStatusSuccess)
		requireRunReleased()
		sent, err := prRepo.GetPatronRequestById(appCtx, lending.ID)
		require.NoError(t, err)
		require.Equal(t, prservice.LenderStateOverdue, sent.State)
	}

	received, err := prRepo.GetPatronRequestById(appCtx, borrowing.ID)
	require.NoError(t, err)
	require.Equal(t, prservice.BorrowerStateOverdue, received.State)
	receivedEvents, err := eventRepo.GetPatronRequestEvents(appCtx, borrowing.ID)
	require.NoError(t, err)
	require.Len(t, receivedEvents, 1)
	localMessage := receivedEvents[0]
	require.Equal(t, events.EventNamePatronRequestMessage, localMessage.EventName)
	require.Equal(t, events.EventStatusSuccess, localMessage.EventStatus)
	require.False(t, localMessage.ParentID.Valid)

	for _, event := range []events.Event{notice, message, confirmation, localMessage} {
		_, err := queries.GetBatchRunEvent(appCtx, pool, event.ID)
		require.ErrorIs(t, err, pgx.ErrNoRows, "%s must stay outside the batch run", event.EventName)
	}
	var members []string
	require.NoError(t, pool.QueryRow(appCtx, `SELECT array_agg(event_name ORDER BY event_name)
		FROM batch_action_run_event JOIN event ON event_id = event.id WHERE run_id = $1`,
		background.ParentID.String).Scan(&members))
	require.Equal(t, []string{string(events.EventNameInvokeBackgroundAction), string(events.EventNameInvokeBatchAction)}, members)
}
