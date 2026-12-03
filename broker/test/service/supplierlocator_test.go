package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"encoding/json"

	"github.com/google/uuid"
	"github.com/indexdata/crosslink/broker/adapter"
	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/events"
	"github.com/indexdata/crosslink/broker/ill_db"
	"github.com/indexdata/crosslink/broker/service"
	apptest "github.com/indexdata/crosslink/broker/test/apputils"
	test "github.com/indexdata/crosslink/broker/test/utils"
	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var eventBus events.EventBus
var illRepo ill_db.IllRepo
var eventRepo events.EventRepo

func TestLocateSuppliersAndSelect(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	illTrId := createIllTransaction(t, illRepo, "return-ISIL:SUP-TEST-1")
	var completedLocateSuppliers []events.Event
	eventBus.HandleTaskCompleted(events.EventNameLocateSuppliers, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
		if illTrId == event.IllTransactionID.String {
			completedLocateSuppliers = append(completedLocateSuppliers, event)
		}
	})
	var completedSelectSupplier []events.Event
	eventBus.HandleTaskCompleted(events.EventNameSelectSupplier, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
		if illTrId == event.IllTransactionID.String {
			completedSelectSupplier = append(completedSelectSupplier, event)
		}
	})
	yesterday := time.Now().Add(-24 * time.Hour)
	toChange, err := illRepo.SavePeer(appCtx, ill_db.SavePeerParams{
		ID:            uuid.New().String(),
		Name:          "ISIL:SUP-TEST-1",
		RefreshPolicy: ill_db.RefreshPolicyTransaction,
		RefreshTime: pgtype.Timestamp{
			Time:  yesterday,
			Valid: true,
		},
		Url: "http://should-change.com",
	},
	)
	if err != nil {
		t.Error("Failed to create peer " + err.Error())
	}
	_, err = illRepo.SaveSymbol(appCtx, ill_db.SaveSymbolParams{
		SymbolValue: "ISIL:SUP-TEST-1",
		PeerID:      toChange.ID,
	})
	if err != nil {
		t.Error("Failed to create symbol " + err.Error())
	}
	eventId := apptest.GetEventId(t, eventRepo, illTrId, events.EventTypeTask, events.EventStatusNew, events.EventNameLocateSuppliers)
	err = eventRepo.Notify(appCtx, eventId, events.SignalTaskCreated, events.SignalConsumers)
	if err != nil {
		t.Error("Failed to notify with error " + err.Error())
	}

	if !test.WaitForPredicateToBeTrue(func() bool {
		if len(completedLocateSuppliers) == 1 {
			event, _ := eventRepo.GetEvent(appCtx, completedLocateSuppliers[0].ID)
			return event.EventStatus == events.EventStatusSuccess
		}
		return false
	}) {
		t.Error("Expected to have locate-suppliers event received and successfully processed")
	}

	var event events.Event
	if !test.WaitForPredicateToBeTrue(func() bool {
		if len(completedSelectSupplier) == 1 {
			event, _ = eventRepo.GetEvent(appCtx, completedSelectSupplier[0].ID)
			t.Log("Event: ", event)
			return event.EventStatus == events.EventStatusSuccess
		}
		return false
	}) {
		t.Error("Expected to have select-supplier event received and successfully processed")
	}

	supplierId, ok := event.ResultData.CustomData["supplierId"].(string)
	if !ok || supplierId == "" {
		t.Fatal("Expected to have supplierId")
	}
	selectedPeer, err := illRepo.GetPeerById(appCtx, supplierId)
	if err != nil {
		t.Error("Failed to get selected peer " + err.Error())
	}
	if selectedPeer.Url == toChange.Url {
		t.Error("Peer entry should be updated")
	}
}

func TestLocateSuppliersNoUpdate(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	var completedLocateSuppliers []events.Event
	illTrId := createIllTransaction(t, illRepo, "return-ISIL:NOCHANGE")
	eventBus.HandleTaskCompleted(events.EventNameLocateSuppliers, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
		if event.IllTransactionID.String == illTrId {
			completedLocateSuppliers = append(completedLocateSuppliers, event)
		}
	})
	var completedSelect []events.Event
	eventBus.HandleTaskCompleted(events.EventNameSelectSupplier, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
		if event.IllTransactionID.String == illTrId {
			completedSelect = append(completedSelect, event)
		}
	})

	noChange, err := illRepo.SavePeer(appCtx, ill_db.SavePeerParams{
		ID:            uuid.New().String(),
		Name:          "No Change",
		RefreshPolicy: ill_db.RefreshPolicyNever,
		RefreshTime: pgtype.Timestamp{
			Time:  time.Now(),
			Valid: true,
		},
		Url: "http://no-change.com",
	},
	)
	if err != nil {
		t.Error("Failed to create peer " + err.Error())
	}
	_, err = illRepo.SaveSymbol(appCtx, ill_db.SaveSymbolParams{
		SymbolValue: "ISIL:NOCHANGE",
		PeerID:      noChange.ID,
	})
	if err != nil {
		t.Error("Failed to create symbol " + err.Error())
	}
	eventId := apptest.GetEventId(t, eventRepo, illTrId, events.EventTypeTask, events.EventStatusNew, events.EventNameLocateSuppliers)
	err = eventRepo.Notify(appCtx, eventId, events.SignalTaskCreated, events.SignalConsumers)
	if err != nil {
		t.Error("Failed to notify with error " + err.Error())
	}

	if !test.WaitForPredicateToBeTrue(func() bool {
		if len(completedLocateSuppliers) == 1 {
			event, _ := eventRepo.GetEvent(appCtx, completedLocateSuppliers[0].ID)
			return event.EventStatus == events.EventStatusSuccess
		}
		return false
	}) {
		t.Error("Expected to have locate-suppliers event received and successfully processed")
	}

	var event events.Event
	if !test.WaitForPredicateToBeTrue(func() bool {
		if len(completedSelect) == 1 {
			event, _ = eventRepo.GetEvent(appCtx, completedSelect[0].ID)
			return event.EventStatus == events.EventStatusSuccess
		}
		return false
	}) {
		t.Error("Expected to have select-supplier event received and successfully processed")
	}

	supplierId, ok := event.ResultData.CustomData["supplierId"].(string)
	if !ok || supplierId == "" {
		t.Error("Expected to have supplierId")
	}
	selectedPeer, err := illRepo.GetPeerById(appCtx, supplierId)
	if err != nil {
		t.Error("Failed to get selected peer " + err.Error())
	}
	if selectedPeer.Url != noChange.Url {
		t.Error("Peer entry should not be updated")
	}
}

func TestLocateSuppliersOrder(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	illTrId := createIllTransaction(t, illRepo, "LOANED;LOANED")
	var completedTask []events.Event
	eventBus.HandleTaskCompleted(events.EventNameLocateSuppliers, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
		if illTrId == event.IllTransactionID.String {
			completedTask = append(completedTask, event)
		}
	})
	sup1 := getOrCreatePeer(t, illRepo, "ISIL:SUP1", 3, 4)
	sup2 := getOrCreatePeer(t, illRepo, "ISIL:SUP2", 2, 4)

	eventId := apptest.GetEventId(t, eventRepo, illTrId, events.EventTypeTask, events.EventStatusNew, events.EventNameLocateSuppliers)
	err := eventRepo.Notify(appCtx, eventId, events.SignalTaskCreated, events.SignalConsumers)
	if err != nil {
		t.Error("Failed to notify with error " + err.Error())
	}
	var event events.Event
	if !test.WaitForPredicateToBeTrue(func() bool {
		if len(completedTask) == 1 {
			event, _ = eventRepo.GetEvent(appCtx, completedTask[0].ID)
			return event.EventStatus == events.EventStatusSuccess
		}
		return false
	}) {
		t.Error("Expected to have request event received and successfully processed")
	}
	customData := event.ResultData.CustomData
	assert.NotNil(t, customData, "Expected to have custom data in event result")

	jsonBytes, err := json.Marshal(customData[service.ROTA_INFO_KEY])
	assert.NoError(t, err, "Failed to marshal")

	var rotaInfo adapter.RotaInfo
	err = json.Unmarshal(jsonBytes, &rotaInfo)
	assert.NoError(t, err, "Failed to unmarshal")
	assert.Equal(t, "mock", rotaInfo.Request.Type, "Expected service type to be 'mock'")
	assert.Len(t, rotaInfo.Suppliers, 2)

	if supId := getSupplierId(0, customData); supId != sup2.ID {
		t.Errorf("Expected to sup2 be first supplier, expected %s, got %s", sup2.ID, supId)
	}
	if supId := getSupplierId(1, customData); supId != sup1.ID {
		t.Error("Expected to sup1 be second supplier")
	}
	// Clean
	getOrCreatePeer(t, illRepo, "ISIL:SUP1", 0, 0)
	getOrCreatePeer(t, illRepo, "ISIL:SUP2", 0, 0)
}

func TestLocateSupplierUnreachable(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	// Unique symbols keep loan counters independent of other tests and prior runs.
	suffix := uuid.NewString()
	failedSymbol := "ISIL:UNREACHABLE-" + suffix
	workingSymbol := "ISIL:REACHABLE-" + suffix
	failedPeer := getOrCreatePeer(t, illRepo, failedSymbol, 0, 1)
	workingPeer := getOrCreatePeer(t, illRepo, workingSymbol, 10, 1)
	illTrId := createIllTransaction(t, illRepo, "return-"+failedSymbol+"::ERROR;return-"+workingSymbol+"::LOANED")

	eventId := apptest.GetEventId(t, eventRepo, illTrId, events.EventTypeTask, events.EventStatusNew, events.EventNameLocateSuppliers)
	require.NoError(t, eventRepo.Notify(appCtx, eventId, events.SignalTaskCreated, events.SignalConsumers))

	// Poll persisted results instead of reading slices written by event callbacks.
	var completedEvents []events.Event
	require.True(t, test.WaitForPredicateToBeTrue(func() bool {
		var err error
		completedEvents, _, err = eventRepo.GetIllTransactionEvents(appCtx, illTrId)
		require.NoError(t, err)
		var located, selected, failedMessages, successfulMessages int
		selectedPeers := make(map[string]bool)
		for _, event := range completedEvents {
			if event.EventType != events.EventTypeTask {
				continue
			}
			switch event.EventName {
			case events.EventNameLocateSuppliers:
				if event.EventStatus == events.EventStatusSuccess {
					located++
				}
			case events.EventNameSelectSupplier:
				if event.EventStatus == events.EventStatusSuccess {
					selected++
					peerID, _ := event.ResultData.CustomData["supplierId"].(string)
					selectedPeers[peerID] = true
				}
			case events.EventNameMessageSupplier:
				switch event.EventStatus {
				case events.EventStatusProblem:
					failedMessages++
				case events.EventStatusSuccess:
					successfulMessages++
				}
			}
		}
		return located == 1 && selected == 2 && selectedPeers[failedPeer.ID] && selectedPeers[workingPeer.ID] && failedMessages == 1 && successfulMessages == 1
	}), "expected failed supplier followed by successful fallback; persisted events: %+v", completedEvents)

	suppliers, _, err := illRepo.GetLocatedSuppliersByIllTransaction(appCtx, illTrId)
	require.NoError(t, err)
	require.Len(t, suppliers, 2)
	assert.Equal(t, failedSymbol, suppliers[0].SupplierSymbol)
	assert.Equal(t, "ERROR", suppliers[0].LocalID.String)
	assert.Equal(t, workingSymbol, suppliers[1].SupplierSymbol)
	assert.Equal(t, "LOANED", suppliers[1].LocalID.String)
}

func TestLocateSuppliersTaskAlreadyInProgress(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	illTrId := createIllTransaction(t, illRepo, "sup-test-1")
	var completedTask []events.Event
	eventBus.HandleTaskCompleted(events.EventNameLocateSuppliers, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
		if illTrId == event.IllTransactionID.String {
			completedTask = append(completedTask, event)
		}
	})

	eventId := apptest.GetEventId(t, eventRepo, illTrId, events.EventTypeTask, events.EventStatusProcessing, events.EventNameLocateSuppliers)
	err := eventRepo.Notify(appCtx, eventId, events.SignalTaskCreated, events.SignalConsumers)
	if err != nil {
		t.Error("failed to notify with error " + err.Error())
	}

	time.Sleep(1 * time.Second)

	if !test.WaitForPredicateToBeTrue(func() bool {
		return len(completedTask) == 0
	}) {
		t.Error("task was in progress so should not be finished")
	}
}

func TestLocateSuppliersErrors(t *testing.T) {
	tests := []struct {
		name        string
		supReqId    string
		eventStatus events.EventStatus
		message     string
		problem     string
	}{
		{
			name:        "MissingRequestId",
			supReqId:    "",
			eventStatus: events.EventStatusProblem,
			problem:     "failed to perform lookup: missing lookup parameter: identifier",
		},
		{
			name:        "FailedToLookup",
			supReqId:    "error",
			eventStatus: events.EventStatusError,
			message:     "failed to perform lookup for query 'error'",
		},
		{
			name:        "FailedToLookupHoldings",
			supReqId:    "error-holdings",
			eventStatus: events.EventStatusError,
			message:     "failed to get holdings for query 'error-holdings'",
		},
		{
			name:        "NoHoldingsFound",
			supReqId:    "not-found",
			eventStatus: events.EventStatusProblem,
			problem:     "no holdings located",
		},
		{
			name:        "FailedToGetDirectories",
			supReqId:    "return-error",
			eventStatus: events.EventStatusProblem,
			problem:     "no suppliers located",
		},
		{
			name:        "NoDirectoriesFound",
			supReqId:    "return-d-not-found",
			eventStatus: events.EventStatusProblem,
			problem:     "no suppliers located",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
			illTrId := createIllTransaction(t, illRepo, tt.supReqId)
			var completedTask []events.Event
			eventBus.HandleTaskCompleted(events.EventNameLocateSuppliers, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
				if illTrId == event.IllTransactionID.String {
					completedTask = append(completedTask, event)
				}
			})
			var messageRequester []events.Event
			eventBus.HandleEventCreated(events.EventNameMessageRequester, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
				if illTrId == event.IllTransactionID.String {
					messageRequester = append(messageRequester, event)
				}
			})

			eventId := apptest.GetEventId(t, eventRepo, illTrId, events.EventTypeTask, events.EventStatusNew, events.EventNameLocateSuppliers)
			err := eventRepo.Notify(appCtx, eventId, events.SignalTaskCreated, events.SignalConsumers)
			if err != nil {
				t.Error("Failed to notify with error " + err.Error())
			}

			var event events.Event
			if !test.WaitForPredicateToBeTrue(func() bool {
				if len(completedTask) == 1 {
					event, _ = eventRepo.GetEvent(appCtx, completedTask[0].ID)
					return event.EventStatus == tt.eventStatus
				}
				return false
			}) {
				t.Error("Expected to have request event received and processed")
			}
			if tt.message != "" {
				if event.ResultData.EventError == nil {
					t.Error("Expected to have error in event result")
				} else if event.ResultData.EventError.Message != tt.message {
					t.Errorf("Expected error '%s' got :'%s'", tt.message, event.ResultData.EventError.Message)
				}
			}

			if tt.problem != "" {
				if event.ResultData.Problem == nil {
					t.Error("Expected problem to be set")
				} else if event.ResultData.Problem.Details != tt.problem {
					t.Errorf("Expected problem '%s' got :'%s'", tt.problem, event.ResultData.Problem.Details)
				}
			}

			if !test.WaitForPredicateToBeTrue(func() bool {
				return len(messageRequester) == 1
			}) {
				t.Error("expected to have unfilled message send to requester")
			}
		})
	}
}

func TestSelectSupplierErrors(t *testing.T) {
	tests := []struct {
		name        string
		eventStatus events.EventStatus
		message     string
	}{
		{
			name:        "NotFoundLocatedSupplier",
			eventStatus: events.EventStatusProblem,
			message:     "no suppliers with new status",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
			illTrId := apptest.GetIllTransId(t, illRepo)
			var completedTask []events.Event
			eventBus.HandleTaskCompleted(events.EventNameSelectSupplier, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
				if illTrId == event.IllTransactionID.String {
					completedTask = append(completedTask, event)
				}
			})
			var messageRequester []events.Event
			eventBus.HandleEventCreated(events.EventNameMessageRequester, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
				if illTrId == event.IllTransactionID.String {
					messageRequester = append(messageRequester, event)
				}
			})

			eventId := apptest.GetEventId(t, eventRepo, illTrId, events.EventTypeTask, events.EventStatusNew, events.EventNameSelectSupplier)
			err := eventRepo.Notify(appCtx, eventId, events.SignalTaskCreated, events.SignalConsumers)
			if err != nil {
				t.Error("failed to notify with error " + err.Error())
			}

			var event events.Event
			if !test.WaitForPredicateToBeTrue(func() bool {
				if len(completedTask) == 1 {
					event, _ = eventRepo.GetEvent(appCtx, completedTask[0].ID)
					return event.EventStatus == tt.eventStatus
				}
				return false
			}) {
				t.Error("expected to have request event received and processed")
			}

			if event.ResultData.Problem.Details != tt.message {
				t.Errorf("expected message '%s' got :'%v'", tt.message, event.ResultData.Problem.Details)
			}

			if !test.WaitForPredicateToBeTrue(func() bool {
				return len(messageRequester) == 1
			}) {
				t.Error("expected to have unfilled message send to requester")
			}
		})
	}
}

func TestCreatePeerFromDirectoryResponse(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	supSymbol := "ISIL:NEWSUPPLIER" + uuid.NewString()
	illTrId := createIllTransaction(t, illRepo, "return-"+supSymbol)
	var completedTask []events.Event
	eventBus.HandleTaskCompleted(events.EventNameLocateSuppliers, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
		if illTrId == event.IllTransactionID.String {
			completedTask = append(completedTask, event)
		}
	})

	eventId := apptest.GetEventId(t, eventRepo, illTrId, events.EventTypeTask, events.EventStatusNew, events.EventNameLocateSuppliers)
	err := eventRepo.Notify(appCtx, eventId, events.SignalTaskCreated, events.SignalConsumers)
	if err != nil {
		t.Error("failed to notify with error " + err.Error())
	}

	var event events.Event
	if !test.WaitForPredicateToBeTrue(func() bool {
		if len(completedTask) == 1 {
			event, _ = eventRepo.GetEvent(appCtx, completedTask[0].ID)
			return event.EventStatus == events.EventStatusSuccess
		}
		return false
	}) {
		t.Error("expected to have request event received and processed")
	}

	_, err = illRepo.GetPeerBySymbol(appCtx, supSymbol)
	if err != nil {
		t.Error("expected to have new peer created")
	}
}

func TestUnfilledMessageWithReason(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	supSymbol := "ISIL:NEWSUPPLIER" + uuid.NewString()
	requester := apptest.CreatePeerWithMode(t, illRepo, "ISIL:REQ"+uuid.NewString(), adapter.MOCK_PEER_URL, string(common.BrokerModeTransparent))
	data := ill_db.IllTransactionData{
		BibliographicInfo: iso18626.BibliographicInfo{
			SupplierUniqueRecordId: "return-" + supSymbol,
		},
	}
	illTrId := uuid.New().String()
	reqReqId := uuid.New().String()
	_, err := illRepo.SaveIllTransaction(common.CreateExtCtxWithArgs(context.Background(), nil), ill_db.SaveIllTransactionParams{
		ID:                 illTrId,
		Timestamp:          test.GetNow(),
		IllTransactionData: data,
		RequesterID:        getPgText(requester.ID),
		RequesterRequestID: getPgText(reqReqId),
		LastSupplierStatus: getPgText(string(iso18626.TypeStatusUnfilled)),
	})
	if err != nil {
		t.Errorf("Failed to create ILL transaction: %s", err)
	}
	sup := apptest.CreatePeerWithMode(t, illRepo, supSymbol, adapter.MOCK_PEER_URL, string(common.BrokerModeTransparent))
	apptest.CreateLocatedSupplier(t, illRepo, illTrId, sup.ID, supSymbol, string(iso18626.TypeStatusUnfilled))
	var completedTask []events.Event
	eventBus.HandleTaskCompleted(events.EventNameMessageRequester, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
		if illTrId == event.IllTransactionID.String {
			appCtx.Logger().Info("Added completed task")
			completedTask = append(completedTask, event)
		}
	})
	var message = iso18626.NewISO18626Message()
	message.SupplyingAgencyMessage = &iso18626.SupplyingAgencyMessage{
		Header: iso18626.Header{
			SupplyingAgencyId: iso18626.TypeAgencyId{
				AgencyIdType: iso18626.TypeSchemeValuePair{
					Text: strings.Split(supSymbol, ":")[0],
				},
				AgencyIdValue: strings.Split(supSymbol, ":")[1],
			},
		},
		StatusInfo: iso18626.StatusInfo{
			Status: iso18626.TypeStatusUnfilled,
		},
		MessageInfo: iso18626.MessageInfo{
			Note:             "All books reserved",
			ReasonForMessage: iso18626.TypeReasonForMessageRequestResponse,
			ReasonUnfilled: &iso18626.TypeSchemeValuePair{
				Text: "Currently no books available",
			},
		},
	}
	eventData := events.EventData{
		CommonEventData: events.CommonEventData{
			IncomingMessage: message,
		},
	}
	eventId := apptest.GetEventIdWithData(t, eventRepo, illTrId, events.EventTypeNotice, events.EventStatusSuccess, events.EventNameSupplierMsgReceived, eventData)
	err = eventRepo.Notify(appCtx, eventId, events.SignalTaskCreated, events.SignalConsumers)
	if err != nil {
		t.Error("failed to notify with error " + err.Error())
	}

	var event events.Event
	if !test.WaitForPredicateToBeTrue(func() bool {
		if len(completedTask) > 1 {
			event, _ = eventRepo.GetEvent(appCtx, completedTask[0].ID)
			return event.EventStatus == events.EventStatusProblem // Problem because mock does not know about request
		}
		return false
	}) {
		t.Error("expected to have request event received and processed")
	}
	assert.Equal(t, events.EventStatusProblem, event.EventStatus)
	supMess := event.ResultData.OutgoingMessage.SupplyingAgencyMessage
	assert.Equal(t, iso18626.TypeReasonForMessageNotification, supMess.MessageInfo.ReasonForMessage)
	assert.Equal(t, "All books reserved", supMess.MessageInfo.Note)
	assert.Equal(t, "Currently no books available", supMess.MessageInfo.ReasonUnfilled.Text)
	assert.Equal(t, iso18626.TypeStatusUnfilled, supMess.StatusInfo.Status)
}

func TestUnfilledMessageWithReason_BrokerModeOpaque(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	supSymbol := "ISIL:NEWSUPPLIER" + uuid.NewString()
	requester := apptest.CreatePeerWithMode(t, illRepo, "ISIL:REQ"+uuid.NewString(), adapter.MOCK_PEER_URL, string(common.BrokerModeOpaque))
	data := ill_db.IllTransactionData{
		BibliographicInfo: iso18626.BibliographicInfo{
			SupplierUniqueRecordId: "return-" + supSymbol,
		},
	}
	illTrId := uuid.New().String()
	reqReqId := uuid.New().String()
	_, err := illRepo.SaveIllTransaction(common.CreateExtCtxWithArgs(context.Background(), nil), ill_db.SaveIllTransactionParams{
		ID:                 illTrId,
		Timestamp:          test.GetNow(),
		IllTransactionData: data,
		RequesterID:        getPgText(requester.ID),
		RequesterRequestID: getPgText(reqReqId),
		LastSupplierStatus: getPgText(string(iso18626.TypeStatusUnfilled)),
	})
	if err != nil {
		t.Errorf("Failed to create ILL transaction: %s", err)
	}
	sup := apptest.CreatePeerWithMode(t, illRepo, supSymbol, adapter.MOCK_PEER_URL, string(common.BrokerModeOpaque))
	apptest.CreateLocatedSupplier(t, illRepo, illTrId, sup.ID, supSymbol, string(iso18626.TypeStatusUnfilled))
	var completedTask []events.Event
	eventBus.HandleTaskCompleted(events.EventNameMessageRequester, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
		if illTrId == event.IllTransactionID.String {
			appCtx.Logger().Info("Added completed task")
			completedTask = append(completedTask, event)
		}
	})
	var message = iso18626.NewISO18626Message()
	message.SupplyingAgencyMessage = &iso18626.SupplyingAgencyMessage{
		Header: iso18626.Header{
			SupplyingAgencyId: iso18626.TypeAgencyId{
				AgencyIdType: iso18626.TypeSchemeValuePair{
					Text: strings.Split(supSymbol, ":")[0],
				},
				AgencyIdValue: strings.Split(supSymbol, ":")[1],
			},
		},
		StatusInfo: iso18626.StatusInfo{
			Status: iso18626.TypeStatusUnfilled,
		},
		MessageInfo: iso18626.MessageInfo{
			Note:             "All books reserved",
			ReasonForMessage: iso18626.TypeReasonForMessageRequestResponse,
			ReasonUnfilled: &iso18626.TypeSchemeValuePair{
				Text: "Currently no books available",
			},
		},
	}
	eventData := events.EventData{
		CommonEventData: events.CommonEventData{
			IncomingMessage: message,
		},
	}
	eventId := apptest.GetEventIdWithData(t, eventRepo, illTrId, events.EventTypeNotice, events.EventStatusSuccess, events.EventNameSupplierMsgReceived, eventData)
	err = eventRepo.Notify(appCtx, eventId, events.SignalTaskCreated, events.SignalConsumers)
	if err != nil {
		t.Error("failed to notify with error " + err.Error())
	}

	var event events.Event
	if !test.WaitForPredicateToBeTrue(func() bool {
		if len(completedTask) > 1 {
			event, _ = eventRepo.GetEvent(appCtx, completedTask[0].ID)
			return event.EventStatus == events.EventStatusProblem // Transaction created in db and ill mock does not know about it
		}
		return false
	}) {
		t.Error("expected to have request event received and processed")
	}
	assert.Equal(t, events.EventStatusProblem, event.EventStatus)
	doNotSend, ok := event.ResultData.CustomData[common.DO_NOT_SEND].(bool)
	assert.False(t, doNotSend)
	assert.False(t, ok)
}

func TestLocalSupplyToAlmaPeer(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	reqSymbol := "ISIL:REQ" + uuid.NewString()
	requester := apptest.CreatePeerWithModeAndVendor(t, illRepo, reqSymbol, adapter.MOCK_PEER_URL, string(common.BrokerModeOpaque), dirapi.Alma, dirapi.Entry{}, reqSymbol)
	data := ill_db.IllTransactionData{
		BibliographicInfo: iso18626.BibliographicInfo{
			SupplierUniqueRecordId: "return-" + reqSymbol,
		},
	}
	illTrId := uuid.New().String()
	reqReqId := uuid.New().String()
	_, err := illRepo.SaveIllTransaction(common.CreateExtCtxWithArgs(context.Background(), nil), ill_db.SaveIllTransactionParams{
		ID:                 illTrId,
		Timestamp:          test.GetNow(),
		IllTransactionData: data,
		RequesterID:        getPgText(requester.ID),
		RequesterRequestID: getPgText(reqReqId),
		LastSupplierStatus: getPgText(string(iso18626.TypeStatusUnfilled)),
		RequesterSymbol:    getPgText(reqSymbol),
	})

	if err != nil {
		t.Errorf("Failed to create ILL transaction: %s", err)
	}
	var completedTask []events.Event
	eventBus.HandleTaskCompleted(events.EventNameLocateSuppliers, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
		if illTrId == event.IllTransactionID.String {
			appCtx.Logger().Info("Added completed task")
			completedTask = append(completedTask, event)
		}
	})
	eventId := apptest.GetEventIdWithData(t, eventRepo, illTrId, events.EventTypeTask, events.EventStatusNew, events.EventNameLocateSuppliers, events.EventData{})
	err = eventRepo.Notify(appCtx, eventId, events.SignalTaskCreated, events.SignalConsumers)
	if err != nil {
		t.Error("failed to notify with error " + err.Error())
	}

	var event events.Event
	if !test.WaitForPredicateToBeTrue(func() bool {
		if len(completedTask) > 0 {
			event, _ = eventRepo.GetEvent(appCtx, completedTask[0].ID)
			return event.EventStatus == events.EventStatusSuccess
		}
		return false
	}) {
		t.Error("expected to have request event received and processed")
	}
	assert.Equal(t, events.EventStatusSuccess, event.EventStatus)
	suppliers, ok := event.ResultData.CustomData["suppliers"].([]interface{})
	assert.True(t, ok)
	assert.Equal(t, 1, len(suppliers))
	supMap, ok := suppliers[0].(map[string]interface{})
	assert.True(t, ok)
	assert.Equal(t, ill_db.SupplierStateSkipped, supMap["SupplierStatus"])
}

func TestSupplyMainAndBranch(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	reqSymbol := "ISIL:REQ" + uuid.NewString()
	requester := apptest.CreatePeerWithMode(t, illRepo, reqSymbol, adapter.MOCK_PEER_URL, string(common.BrokerModeTransparent))
	supSymbol := "ISIL:SUP" + uuid.NewString()
	supplier := apptest.CreatePeerWithMode(t, illRepo, supSymbol, adapter.MOCK_PEER_URL, string(common.BrokerModeTransparent))
	branchSymbol := "ISIL:SUP-B-" + uuid.NewString()
	_, err := illRepo.SaveBranchSymbol(appCtx, ill_db.SaveBranchSymbolParams{
		PeerID:      supplier.ID,
		SymbolValue: branchSymbol,
	})
	if err != nil {
		t.Errorf("Failed to create branch symbol: %s", err)
	}
	branch := apptest.CreatePeerWithMode(t, illRepo, branchSymbol, adapter.MOCK_PEER_URL, string(common.BrokerModeTransparent))
	data := ill_db.IllTransactionData{
		BibliographicInfo: iso18626.BibliographicInfo{
			SupplierUniqueRecordId: "return-" + supSymbol + ";return-" + branchSymbol,
		},
	}
	illTrId := uuid.New().String()
	reqReqId := uuid.New().String()
	_, err = illRepo.SaveIllTransaction(common.CreateExtCtxWithArgs(context.Background(), nil), ill_db.SaveIllTransactionParams{
		ID:                 illTrId,
		Timestamp:          test.GetNow(),
		IllTransactionData: data,
		RequesterID:        getPgText(requester.ID),
		RequesterRequestID: getPgText(reqReqId),
		LastSupplierStatus: getPgText(string(iso18626.TypeStatusUnfilled)),
		RequesterSymbol:    getPgText(reqSymbol),
	})

	if err != nil {
		t.Errorf("Failed to create ILL transaction: %s", err)
	}
	var completedTask []events.Event
	eventBus.HandleTaskCompleted(events.EventNameLocateSuppliers, events.HandlerRoleConsumer, func(ctx common.ExtendedContext, event events.Event) {
		if illTrId == event.IllTransactionID.String {
			appCtx.Logger().Info("Added completed task")
			completedTask = append(completedTask, event)
		}
	})
	eventId := apptest.GetEventIdWithData(t, eventRepo, illTrId, events.EventTypeTask, events.EventStatusNew, events.EventNameLocateSuppliers, events.EventData{})
	err = eventRepo.Notify(appCtx, eventId, events.SignalTaskCreated, events.SignalConsumers)
	if err != nil {
		t.Error("failed to notify with error " + err.Error())
	}

	var event events.Event
	if !test.WaitForPredicateToBeTrue(func() bool {
		if len(completedTask) > 0 {
			event, _ = eventRepo.GetEvent(appCtx, completedTask[0].ID)
			return event.EventStatus == events.EventStatusSuccess
		}
		return false
	}) {
		t.Error("expected to have request event received and processed")
	}
	assert.Equal(t, events.EventStatusSuccess, event.EventStatus)
	suppliers, ok := event.ResultData.CustomData["suppliers"].([]interface{})
	assert.True(t, ok)
	assert.Equal(t, 2, len(suppliers))
	supMap, ok := suppliers[0].(map[string]interface{})
	assert.True(t, ok)
	assert.Equal(t, ill_db.SupplierStateNew, supMap["SupplierStatus"])
	assert.Equal(t, supSymbol, supMap["SupplierSymbol"])
	assert.Equal(t, supplier.ID, supMap["SupplierID"])
	branchMap, ok := suppliers[1].(map[string]interface{})
	assert.True(t, ok)
	assert.Equal(t, ill_db.SupplierStateNew, branchMap["SupplierStatus"])
	assert.Equal(t, branchSymbol, branchMap["SupplierSymbol"])
	assert.Equal(t, branch.ID, branchMap["SupplierID"])
	var illTrans ill_db.IllTransaction
	test.WaitForPredicateToBeTrue(func() bool { // Need to wait till all events are processed otherwise tests fail with panic
		illTrans, err = illRepo.GetIllTransactionByRequesterRequestId(appCtx, getPgText(reqReqId))
		if err != nil {
			t.Errorf("failed to find ill transaction by requester request id %v", reqReqId)
		}
		return illTrans.LastSupplierStatus.String == string(iso18626.TypeStatusUnfilled)
	})
	assert.Equal(t, string(iso18626.TypeStatusUnfilled), illTrans.LastSupplierStatus.String)
}

func createIllTransaction(t *testing.T, illRepo ill_db.IllRepo, supplierRecordId string) string {
	requester := getOrCreatePeer(t, illRepo, "ISIL:REQ", 4, 2)
	data := ill_db.IllTransactionData{
		BibliographicInfo: iso18626.BibliographicInfo{
			SupplierUniqueRecordId: supplierRecordId,
		},
	}
	illId := uuid.New().String()
	reqReqId := uuid.New().String()
	_, err := illRepo.SaveIllTransaction(common.CreateExtCtxWithArgs(context.Background(), nil), ill_db.SaveIllTransactionParams{
		ID:                  illId,
		Timestamp:           test.GetNow(),
		IllTransactionData:  data,
		RequesterSymbol:     getPgText("ISIL:REQ"),
		LastRequesterAction: getPgText(string(ill_db.RequestAction)),
		RequesterID: pgtype.Text{
			String: requester.ID,
			Valid:  true,
		},
		RequesterRequestID: pgtype.Text{
			String: reqReqId,
			Valid:  true,
		},
	})
	if err != nil {
		t.Errorf("Failed to create ILL transaction: %s", err)
	}
	return illId
}

func getOrCreatePeer(t *testing.T, illRepo ill_db.IllRepo, symbol string, loans int, borrows int) ill_db.Peer {
	ctx := common.CreateExtCtxWithArgs(context.Background(), nil)
	peer, err := illRepo.GetPeerBySymbol(ctx, symbol)
	if err != nil {
		peer, err := illRepo.SavePeer(ctx, ill_db.SavePeerParams{
			ID:            uuid.NewString(),
			Name:          symbol,
			RefreshPolicy: ill_db.RefreshPolicyTransaction,
			RefreshTime: pgtype.Timestamp{
				Time:  time.Now().Add(-24 * time.Hour),
				Valid: true,
			},
			Url:          adapter.MOCK_PEER_URL,
			LoansCount:   common.ToInt32(loans),
			BorrowsCount: common.ToInt32(borrows),
		})
		if err != nil {
			t.Errorf("Failed to save peer: %s", err)
		}

		_, err = illRepo.SaveSymbol(ctx, ill_db.SaveSymbolParams{
			SymbolValue: symbol,
			PeerID:      peer.ID,
		})
		if err != nil {
			t.Error("Failed to create symbol " + err.Error())
		}
		return peer
	} else {
		peer.LoansCount = common.ToInt32(loans)
		peer.BorrowsCount = common.ToInt32(borrows)
		peer, err := illRepo.SavePeer(ctx, ill_db.SavePeerParams(peer))
		if err != nil {
			t.Errorf("Failed to update peer: %s", err)
		}
		return peer
	}
}

func getSupplierId(i int, result map[string]interface{}) string {
	suppliers, ok := result["suppliers"].([]interface{})
	if ok {
		record, ok := suppliers[i].(map[string]interface{})
		if ok {
			supId, ok := record["SupplierID"].(string)
			if ok {
				return supId
			}
		}
	}
	return ""
}

func waitForTransactionEvent(t *testing.T, illTrId string, eventName events.EventName, eventStatus events.EventStatus) events.Event {
	t.Helper()
	var found events.Event
	var lastErr error
	ok := test.WaitForPredicateToBeTrue(func() bool {
		eventsList, _, err := eventRepo.GetIllTransactionEvents(common.CreateExtCtxWithArgs(context.Background(), nil), illTrId)
		if err != nil {
			lastErr = err
			return false
		}
		lastErr = nil
		for _, transactionEvent := range eventsList {
			if transactionEvent.EventName == eventName && (eventStatus == "" || transactionEvent.EventStatus == eventStatus) {
				found = transactionEvent
				return true
			}
		}
		return false
	})
	if !ok && lastErr != nil {
		require.NoError(t, lastErr, "failed to find events for ill transaction id %v", illTrId)
	}
	require.True(t, ok, "expected %s event with status %s", eventName, eventStatus)
	return found
}

func TestCheckAvailability_MetadataOnlyBypassed(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	mode := dirapi.Merge
	customData := dirapi.Entry{CatalogConfig: &dirapi.CatalogConfig{MetadataUpdateMode: &mode}}
	peer := apptest.CreatePeerWithModeAndVendor(t, illRepo, "ISIL:METADATA-SUP", adapter.MOCK_PEER_URL, string(common.BrokerModeOpaque), dirapi.CrossLink, customData, "ISIL:METADATA-SUP")
	illTrId := createIllTransaction(t, illRepo, "metadata-only")
	supplier := apptest.CreateLocatedSupplier(t, illRepo, illTrId, peer.ID, "ISIL:METADATA-SUP", "")
	assert.NotNil(t, supplier)

	eventId := apptest.GetEventId(t, eventRepo, illTrId, events.EventTypeTask, events.EventStatusNew, events.EventNameCheckAvailability)
	err := eventRepo.Notify(appCtx, eventId, events.SignalTaskCreated, events.SignalConsumers)
	assert.NoError(t, err)

	availabilityEvent := waitForTransactionEvent(t, illTrId, events.EventNameCheckAvailability, events.EventStatusSuccess)
	assert.Equal(t, string(service.AvailabilityUnknown), availabilityEvent.ResultData.CustomData[service.AvailabilityKey])
	waitForTransactionEvent(t, illTrId, events.EventNameMessageSupplier, events.EventStatusSuccess)
}

func TestCheckAvailability_MissingConfigurationUnknown(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	peer := apptest.CreatePeerWithModeAndVendor(
		t,
		illRepo,
		"ISIL:NO-AVAILABILITY-CONFIG",
		adapter.MOCK_PEER_URL,
		string(common.BrokerModeOpaque),
		dirapi.CrossLink,
		dirapi.Entry{},
		"ISIL:NO-AVAILABILITY-CONFIG",
	)

	illTrId := createIllTransaction(t, illRepo, "missing-availability-config")
	supplier := apptest.CreateLocatedSupplier(t, illRepo, illTrId, peer.ID, "ISIL:NO-AVAILABILITY-CONFIG", "")
	assert.NotNil(t, supplier)

	eventId := apptest.GetEventId(t, eventRepo, illTrId, events.EventTypeTask, events.EventStatusNew, events.EventNameCheckAvailability)
	err := eventRepo.Notify(appCtx, eventId, events.SignalTaskCreated, events.SignalConsumers)
	assert.NoError(t, err)

	availabilityEvent := waitForTransactionEvent(t, illTrId, events.EventNameCheckAvailability, events.EventStatusSuccess)
	assert.Equal(t, string(service.AvailabilityUnknown), availabilityEvent.ResultData.CustomData[service.AvailabilityKey])
	waitForTransactionEvent(t, illTrId, events.EventNameMessageSupplier, events.EventStatusSuccess)
}

func TestCheckAvailability_Z3950AdapterUnavailable(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	// Create a peer with Catalog config in CustomData
	customData := dirapi.Entry{CatalogConfig: &dirapi.CatalogConfig{
		Zoom: &dirapi.ZoomConfig{Address: "a"},
	}}
	peer := apptest.CreatePeerWithModeAndVendor(t, illRepo, "ISIL:Z3950-SUP", adapter.MOCK_PEER_URL, string(common.BrokerModeOpaque), dirapi.CrossLink, customData, "ISIL:Z3950-SUP")

	// Create an ILL transaction and a located supplier for it
	illTrId := createIllTransaction(t, illRepo, "unavailable")
	supplier := apptest.CreateLocatedSupplier(t, illRepo, illTrId, peer.ID, "ISIL:Z3950-SUP", "")
	assert.NotNil(t, supplier)

	// Create and notify the check-availability event
	eventId := apptest.GetEventId(t, eventRepo, illTrId, events.EventTypeTask, events.EventStatusNew, events.EventNameCheckAvailability)
	err := eventRepo.Notify(appCtx, eventId, events.SignalTaskCreated, events.SignalConsumers)
	assert.NoError(t, err)

	// Wait for the event to be processed and check the supplier status
	var updatedSupplier ill_db.LocatedSupplier
	test.WaitForPredicateToBeTrue(func() bool {
		supList, _, err := illRepo.GetLocatedSuppliersByIllTransaction(appCtx, illTrId)
		if err != nil {
			t.Errorf("failed to find located supplier by ill transaction id %v", illTrId)
		}
		if len(supList) == 0 {
			return false
		}
		updatedSupplier = supList[0]
		return updatedSupplier.SupplierStatus == ill_db.SupplierStateSkippedPg
	})
	assert.Equal(t, ill_db.SupplierStateSkippedPg, updatedSupplier.SupplierStatus)

	// Check that the event log contains the availability outcome
	eventsList, _, err := eventRepo.GetIllTransactionEvents(appCtx, illTrId)
	assert.NoError(t, err)
	found := false
	for _, ev := range eventsList {
		if ev.EventName == events.EventNameCheckAvailability && ev.ResultData.CustomData[service.AvailabilityKey] == string(service.AvailabilityUnavailable) {
			found = true
			break
		}
	}
	assert.True(t, found, "Expected check-availability event with availability=unavailable in CustomData")
}

func TestCheckAvailability_Z3950AdapterAvailable(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	customData := dirapi.Entry{CatalogConfig: &dirapi.CatalogConfig{
		Zoom: &dirapi.ZoomConfig{
			Address: "a",
			Options: &map[string]string{
				"location": "1234", // ensures that holdings lookup returns a result and supplier is not skipped
			},
		},
	}}
	peer := apptest.CreatePeerWithModeAndVendor(t, illRepo, "ISIL:Z3950-SUP", adapter.MOCK_PEER_URL, string(common.BrokerModeOpaque), dirapi.CrossLink, customData, "ISIL:Z3950-SUP")

	// Create an ILL transaction and a located supplier for it
	illTrId := createIllTransaction(t, illRepo, "available")
	supplier := apptest.CreateLocatedSupplier(t, illRepo, illTrId, peer.ID, "ISIL:Z3950-SUP", "")
	assert.NotNil(t, supplier)

	// Create and notify the check-availability event
	eventData := events.EventData{
		CustomData: map[string]interface{}{
			"localSupplier": false,
		},
	}
	eventId := apptest.GetEventIdWithData(t, eventRepo, illTrId, events.EventTypeTask, events.EventStatusNew, events.EventNameCheckAvailability, eventData)
	err := eventRepo.Notify(appCtx, eventId, events.SignalTaskCreated, events.SignalConsumers)
	assert.NoError(t, err)

	// Wait for the event to be processed and check the supplier status
	test.WaitForPredicateToBeTrue(func() bool {
		eventsList, _, err := eventRepo.GetIllTransactionEvents(appCtx, illTrId)
		if err != nil {
			t.Errorf("failed to find events for ill transaction for id %v", illTrId)
		}
		for _, ev := range eventsList {
			if ev.EventName == events.EventNameCheckAvailability && ev.ResultData.CustomData[service.AvailabilityKey] == string(service.AvailabilityAvailable) {
				return true
			}
		}
		return false
	})
	eventsList, _, err := eventRepo.GetIllTransactionEvents(appCtx, illTrId)
	assert.NoError(t, err)
	found := false
	for _, ev := range eventsList {
		if ev.EventName == events.EventNameCheckAvailability && ev.ResultData.CustomData[service.AvailabilityKey] == string(service.AvailabilityAvailable) {
			found = true
			break
		}
	}
	assert.True(t, found, "Expected check-availability event with availability=available in CustomData")
}

func TestCheckAvailability_Z3950AdapterError(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	customData := dirapi.Entry{
		CatalogConfig: &dirapi.CatalogConfig{
			Zoom: &dirapi.ZoomConfig{
				Address: "a",
				Options: &map[string]string{
					"adapter-error": "true",
				},
			},
		},
	}
	peer := apptest.CreatePeerWithModeAndVendor(t, illRepo, "ISIL:Z3950-SUP", adapter.MOCK_PEER_URL, string(common.BrokerModeOpaque), dirapi.CrossLink, customData, "ISIL:Z3950-SUP")

	// Create an ILL transaction and a located supplier for it
	illTrId := createIllTransaction(t, illRepo, "adapter-error")
	supplier := apptest.CreateLocatedSupplier(t, illRepo, illTrId, peer.ID, "ISIL:Z3950-SUP", "")
	assert.NotNil(t, supplier)

	// Create and notify the check-availability event
	eventId := apptest.GetEventId(t, eventRepo, illTrId, events.EventTypeTask, events.EventStatusNew, events.EventNameCheckAvailability)
	err := eventRepo.Notify(appCtx, eventId, events.SignalTaskCreated, events.SignalConsumers)
	assert.NoError(t, err)

	found := waitForTransactionEvent(t, illTrId, events.EventNameCheckAvailability, events.EventStatusError)
	assert.Contains(t, found.ResultData.EventError.Message, "could not create availability adapter")
	assert.Equal(t, string(service.AvailabilityUnknown), found.ResultData.CustomData[service.AvailabilityKey])
	assert.Equal(t, false, found.ResultData.CustomData["localSupplier"])
	waitForTransactionEvent(t, illTrId, events.EventNameMessageSupplier, events.EventStatusSuccess)
}

func TestCheckAvailability_Z3950LookupError(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	customData := dirapi.Entry{
		CatalogConfig: &dirapi.CatalogConfig{
			Zoom: &dirapi.ZoomConfig{
				Address: "a",
				Options: &map[string]string{
					"lookup-error": "true",
				},
			},
		},
	}
	peer := apptest.CreatePeerWithModeAndVendor(t, illRepo, "ISIL:Z3950-SUP", adapter.MOCK_PEER_URL, string(common.BrokerModeOpaque), dirapi.CrossLink, customData, "ISIL:Z3950-SUP")

	// Create an ILL transaction and a located supplier for it
	illTrId := createIllTransaction(t, illRepo, "lookup-error")
	supplier := apptest.CreateLocatedSupplier(t, illRepo, illTrId, peer.ID, "ISIL:Z3950-SUP", "")
	assert.NotNil(t, supplier)

	// Create and notify the check-availability event
	eventId := apptest.GetEventId(t, eventRepo, illTrId, events.EventTypeTask, events.EventStatusNew, events.EventNameCheckAvailability)
	err := eventRepo.Notify(appCtx, eventId, events.SignalTaskCreated, events.SignalConsumers)
	assert.NoError(t, err)

	found := waitForTransactionEvent(t, illTrId, events.EventNameCheckAvailability, events.EventStatusError)
	assert.Contains(t, found.ResultData.EventError.Message, "failed to perform availability lookup")
	assert.Equal(t, string(service.AvailabilityUnknown), found.ResultData.CustomData[service.AvailabilityKey])
	assert.Equal(t, false, found.ResultData.CustomData["localSupplier"])
	waitForTransactionEvent(t, illTrId, events.EventNameMessageSupplier, events.EventStatusSuccess)
}

func TestCheckAvailability_HoldingsErrorFailsOpen(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	customData := dirapi.Entry{CatalogConfig: &dirapi.CatalogConfig{
		Zoom: &dirapi.ZoomConfig{
			Address: "a",
			Options: &map[string]string{"holdings-error": "true"},
		},
	}}
	peer := apptest.CreatePeerWithModeAndVendor(t, illRepo, "ISIL:HOLDINGS-ERROR-SUP", adapter.MOCK_PEER_URL, string(common.BrokerModeOpaque), dirapi.CrossLink, customData, "ISIL:HOLDINGS-ERROR-SUP")
	illTrId := createIllTransaction(t, illRepo, "holdings-error")
	supplier := apptest.CreateLocatedSupplier(t, illRepo, illTrId, peer.ID, "ISIL:HOLDINGS-ERROR-SUP", "")
	assert.NotNil(t, supplier)

	eventId := apptest.GetEventId(t, eventRepo, illTrId, events.EventTypeTask, events.EventStatusNew, events.EventNameCheckAvailability)
	err := eventRepo.Notify(appCtx, eventId, events.SignalTaskCreated, events.SignalConsumers)
	assert.NoError(t, err)

	found := waitForTransactionEvent(t, illTrId, events.EventNameCheckAvailability, events.EventStatusError)
	assert.Contains(t, found.ResultData.EventError.Message, "failed to get holdings for availability lookup")
	assert.Equal(t, string(service.AvailabilityUnknown), found.ResultData.CustomData[service.AvailabilityKey])
	waitForTransactionEvent(t, illTrId, events.EventNameMessageSupplier, events.EventStatusSuccess)
}

func TestCheckAvailability_FailureSkipsHoldingsPolicy(t *testing.T) {
	for _, failure := range []string{"lookup-error", "holdings-error"} {
		t.Run(failure, func(t *testing.T) {
			ctx := common.CreateExtCtxWithArgs(context.Background(), nil)
			entry := dirapi.Entry{
				CatalogConfig: &dirapi.CatalogConfig{Zoom: &dirapi.ZoomConfig{
					Address: "a", Options: &map[string]string{failure: "true"},
				}},
				HoldingsPolicy: &dirapi.HoldingsPolicy{},
			}
			symbol := "ISIL:POLICY-" + failure
			peer := apptest.CreatePeerWithModeAndVendor(t, illRepo, symbol, adapter.MOCK_PEER_URL, string(common.BrokerModeOpaque), dirapi.CrossLink, entry, symbol)
			illTrID := createIllTransaction(t, illRepo, failure)
			apptest.CreateLocatedSupplier(t, illRepo, illTrID, peer.ID, symbol, "")
			eventID := apptest.GetEventId(t, eventRepo, illTrID, events.EventTypeTask, events.EventStatusNew, events.EventNameCheckAvailability)
			require.NoError(t, eventRepo.Notify(ctx, eventID, events.SignalTaskCreated, events.SignalConsumers))

			found := waitForTransactionEvent(t, illTrID, events.EventNameCheckAvailability, events.EventStatusError)
			require.NotNil(t, found.ResultData.EventError)
			require.Equal(t, string(service.AvailabilityUnknown), found.ResultData.CustomData[service.AvailabilityKey])
			require.Equal(t, false, found.ResultData.CustomData["holdingsPolicyUnresolved"])
			require.Contains(t, found.ResultData.Note, "Holdings policy skipped")
			waitForTransactionEvent(t, illTrID, events.EventNameMessageSupplier, events.EventStatusSuccess)
		})
	}
}
