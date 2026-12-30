package prapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/indexdata/crosslink/broker/adapter"
	"github.com/indexdata/crosslink/broker/app"
	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/events"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	"github.com/indexdata/crosslink/broker/patron_request/proapi"
	prservice "github.com/indexdata/crosslink/broker/patron_request/service"
	apptest "github.com/indexdata/crosslink/broker/test/apputils"
	test "github.com/indexdata/crosslink/broker/test/utils"
	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequesterCancellationReasonPersistsThroughSupplierAcceptance(t *testing.T) {
	ctx := common.CreateExtCtxWithArgs(context.Background(), nil)
	requesterSymbol := "ISIL:REQ" + uuid.NewString()
	supplierSymbol := "ISIL:SUP" + uuid.NewString()
	// The requester owns the cancellation vocabulary. Its sent copy is described
	// from its own entry; behind an opaque broker the supplier cannot see the owner.
	cancellationReasons := []dirapi.IllConfigCodeDescription{{Code: "InvalidUser", DefaultDesc: "User account is invalid"}}
	apptest.CreatePeerWithModeAndVendor(t, illRepo, requesterSymbol, adapter.MOCK_PEER_URL, app.BROKER_MODE, dirapi.CrossLink, dirapi.Entry{IllConfig: &dirapi.IllConfig{CancellationReasons: &cancellationReasons}}, requesterSymbol)
	apptest.CreatePeerWithModeAndVendor(t, illRepo, supplierSymbol, adapter.MOCK_PEER_URL, app.BROKER_MODE, dirapi.CrossLink, dirapi.Entry{}, supplierSymbol)
	patron := "p1"
	body, err := json.Marshal(proapi.CreatePatronRequest{
		RequesterSymbol: &requesterSymbol,
		Patron:          &patron,
		IllRequest: iso18626.Request{
			BibliographicInfo: iso18626.BibliographicInfo{SupplierUniqueRecordId: "return-" + supplierSymbol + "::CANCEL-REASON", Title: "Requester cancellation reason regression"},
			ServiceInfo:       &iso18626.ServiceInfo{ServiceType: iso18626.TypeServiceTypeLoan},
		},
	})
	require.NoError(t, err)
	response := httpRequest(t, http.MethodPost, basePath, body, http.StatusCreated)
	var requester proapi.PatronRequest
	require.NoError(t, json.Unmarshal(response, &requester))
	requesterPath := basePath + "/" + requester.Id
	requesterParams := "?side=borrowing&symbol=" + requesterSymbol
	require.True(t, test.WaitForPredicateToBeTrue(func() bool {
		actions := httpRequest(t, http.MethodGet, requesterPath+"/actions"+requesterParams, nil, http.StatusOK)
		return strings.Contains(string(actions), `"name":"cancel-request"`)
	}), "requester cancellation action should become available")
	var supplier pr_db.PatronRequest
	require.True(t, test.WaitForPredicateToBeTrue(func() bool {
		supplier, err = prRepo.GetLendingRequestBySupplierSymbolAndRequesterReqId(ctx, supplierSymbol, requester.Id)
		return err == nil
	}), "supplier patron request should be created")

	supplierID := supplier.ID

	assertAPIReason := func(id, side, symbol string) {
		t.Helper()
		params := "?side=" + side + "&symbol=" + symbol
		response := httpRequest(t, http.MethodGet, basePath+"/"+id+params, nil, http.StatusOK)
		var request proapi.PatronRequest
		require.NoError(t, json.Unmarshal(response, &request))
		require.NotNil(t, request.CancellationReason)
		assert.Equal(t, "InvalidUser", *request.CancellationReason)

		response = httpRequest(t, http.MethodGet, basePath+params+"&cql="+url.QueryEscape(`id = "`+id+`"`), nil, http.StatusOK)
		var requests proapi.PatronRequests
		require.NoError(t, json.Unmarshal(response, &requests))
		require.Len(t, requests.Items, 1)
		assert.Equal(t, id, requests.Items[0].Id)
		require.NotNil(t, requests.Items[0].CancellationReason)
		assert.Equal(t, "InvalidUser", *requests.Items[0].CancellationReason)
	}

	invokeAction := func(path, action string, params map[string]any) {
		t.Helper()
		body, err := json.Marshal(proapi.ExecuteAction{Action: action, ActionParams: &params})
		require.NoError(t, err)
		response := httpRequest(t, http.MethodPost, path, body, http.StatusOK)
		var result proapi.ActionResult
		require.NoError(t, json.Unmarshal(response, &result))
		require.Equal(t, string(events.EventStatusSuccess), result.Result)
	}
	invokeAction(requesterPath+"/action"+requesterParams, string(prservice.BorrowerActionCancelRequest), map[string]any{
		"note": "Please cancel. #CancellationReason: InvalidUser#Ref: 123#",
	})
	borrowing, err := prRepo.GetPatronRequestById(ctx, requester.Id)
	require.NoError(t, err)
	assert.Equal(t, prservice.SideBorrowing, borrowing.Side)
	assert.Equal(t, prservice.BorrowerStateCancelPending, borrowing.State)
	assert.True(t, borrowing.CancellationReason.Valid)
	assert.Equal(t, "InvalidUser", borrowing.CancellationReason.String)

	require.True(t, test.WaitForPredicateToBeTrue(func() bool {
		supplier, err = prRepo.GetPatronRequestById(ctx, supplierID)
		return err == nil && supplier.State == prservice.LenderStateCancelRequested
	}), "supplier should receive cancellation")
	assert.Equal(t, "InvalidUser", supplier.CancellationReason.String)
	assertAPIReason(requester.Id, "borrowing", requesterSymbol)
	assertAPIReason(supplierID, "lending", supplierSymbol)
	assertReasonNotification := func(prID string, direction pr_db.NotificationDirection, fromSymbol, description string) {
		t.Helper()
		reasons, _, err := prRepo.GetNotificationsByPrId(ctx, pr_db.GetNotificationsByPrIdParams{PrID: prID, Kind: string(pr_db.NotificationKindCancellationReason), Limit: 100})
		require.NoError(t, err)
		require.Len(t, reasons, 1)
		assert.Equal(t, direction, reasons[0].Direction)
		assert.Equal(t, fromSymbol, reasons[0].FromSymbol)
		assert.Equal(t, "InvalidUser", reasons[0].Code.String)
		assert.Equal(t, description, reasons[0].CodeDescription.String)
		assert.Equal(t, description != "", reasons[0].CodeDescription.Valid)
		assert.Equal(t, "Please cancel. Ref: 123#", reasons[0].Note.String)
		notes, _, err := prRepo.GetNotificationsByPrId(ctx, pr_db.GetNotificationsByPrIdParams{PrID: prID, Kind: string(pr_db.NotificationKindNote), Limit: 100})
		require.NoError(t, err)
		assert.Empty(t, notes, "the reason's note text is stored once, on the cancellation_reason notification")
	}
	assertReasonNotification(supplierID, pr_db.NotificationDirectionReceived, "ISIL:BROKER", "")
	assertReasonNotification(requester.Id, pr_db.NotificationDirectionSent, requesterSymbol, "User account is invalid")

	// accept-cancel generates no note: the borrowing request must retain its reason
	// without relying on the supplier to echo the microformat.
	invokeAction(basePath+"/"+supplierID+"/action?side=lending&symbol="+supplierSymbol, string(prservice.LenderActionAcceptCancel), map[string]any{})
	require.True(t, test.WaitForPredicateToBeTrue(func() bool {
		borrowing, err = prRepo.GetPatronRequestById(ctx, requester.Id)
		return err == nil && borrowing.State == prservice.BorrowerStateCancelled
	}), "borrowing request should reach CANCELLED")
	assert.True(t, borrowing.CancellationReason.Valid)
	assert.Equal(t, "InvalidUser", borrowing.CancellationReason.String)
	assertAPIReason(requester.Id, "borrowing", requesterSymbol)
	assertAPIReason(supplierID, "lending", supplierSymbol)
}

func TestAutomaticCancellationWaitsForRequesterAcknowledgement(t *testing.T) {
	for _, mode := range []common.BrokerMode{common.BrokerModeOpaque, common.BrokerModeTransparent} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := common.CreateExtCtxWithArgs(t.Context(), nil)
			requesterSymbol := "ISIL:REQ" + uuid.NewString()
			supplierSymbol := "ISIL:SUP" + uuid.NewString()
			apptest.CreatePeerWithModeAndVendor(t, illRepo, requesterSymbol, adapter.MOCK_PEER_URL, string(mode), dirapi.CrossLink, dirapi.Entry{}, requesterSymbol)
			apptest.CreatePeerWithModeAndVendor(t, illRepo, supplierSymbol, adapter.MOCK_PEER_URL, string(mode), dirapi.CrossLink,
				dirapi.Entry{IllConfig: &dirapi.IllConfig{AutoAcceptCancellation: new(true)}}, supplierSymbol)
			body, err := json.Marshal(proapi.CreatePatronRequest{
				RequesterSymbol: &requesterSymbol,
				Patron:          new("p1"),
				IllRequest: iso18626.Request{
					BibliographicInfo: iso18626.BibliographicInfo{
						SupplierUniqueRecordId: "return-" + supplierSymbol + "::AUTO-CANCEL",
						Title:                  "Automatic cancellation ordering",
					},
					ServiceInfo: &iso18626.ServiceInfo{ServiceType: iso18626.TypeServiceTypeLoan},
				},
			})
			require.NoError(t, err)
			var requester proapi.PatronRequest
			require.NoError(t, json.Unmarshal(httpRequest(t, http.MethodPost, basePath, body, http.StatusCreated), &requester))
			requestPath := basePath + "/" + requester.Id
			params := "?side=borrowing&symbol=" + requesterSymbol
			require.True(t, test.WaitForPredicateToBeTrue(func() bool {
				borrower, err := prRepo.GetPatronRequestById(ctx, requester.Id)
				if err != nil || borrower.State != prservice.BorrowerStateWillSupply {
					return false
				}
				supplier, err := prRepo.GetLendingRequestBySupplierSymbolAndRequesterReqId(ctx, supplierSymbol, requester.Id)
				if err != nil || supplier.State != prservice.LenderStateWillSupply {
					return false
				}
				transaction, err := illRepo.GetIllTransactionByRequesterRequestId(ctx, pgtype.Text{String: requester.Id, Valid: true})
				if err != nil {
					return false
				}
				selected, err := illRepo.GetSelectedSupplierForIllTransaction(ctx, transaction.ID)
				return err == nil && selected.LastAction.Valid && selected.LastAction.String != ""
			}), "the original request reaches WillSupply and the original delivery is recorded")

			body, err = json.Marshal(proapi.ExecuteAction{Action: string(prservice.BorrowerActionCancelRequest)})
			require.NoError(t, err)
			var result proapi.ActionResult
			require.NoError(t, json.Unmarshal(httpRequest(t, http.MethodPost, requestPath+"/action"+params, body, http.StatusOK), &result))
			require.Equal(t, string(events.EventStatusSuccess), result.Result)
			require.NotNil(t, result.ToState)
			require.Equal(t, string(prservice.BorrowerStateCancelPending), *result.ToState)

			require.True(t, test.WaitForPredicateToBeTrue(func() bool {
				borrower, err := prRepo.GetPatronRequestById(ctx, requester.Id)
				if err != nil || borrower.State != prservice.BorrowerStateCancelled {
					return false
				}
				supplier, err := prRepo.GetLendingRequestBySupplierSymbolAndRequesterReqId(ctx, supplierSymbol, requester.Id)
				return err == nil && supplier.State == prservice.LenderStateCancelled &&
					supplier.LastAction.String == string(prservice.LenderActionAcceptCancel) &&
					supplier.LastActionResult.String == string(events.EventStatusSuccess)
			}), "the supplier accepts automatically and the borrower applies the reply")
		})
	}
}
