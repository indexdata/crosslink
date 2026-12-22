package prapi

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/carlos7ags/folio/reader"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/oapi"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	"github.com/indexdata/crosslink/broker/patron_request/proapi"
	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/google/uuid"
	"github.com/indexdata/crosslink/broker/adapter"
	"github.com/indexdata/crosslink/broker/app"
	"github.com/indexdata/crosslink/broker/events"
	"github.com/indexdata/crosslink/broker/ill_db"
	prservice "github.com/indexdata/crosslink/broker/patron_request/service"
	apptest "github.com/indexdata/crosslink/broker/test/apputils"
	test "github.com/indexdata/crosslink/broker/test/utils"
	"github.com/indexdata/crosslink/testutil"
	"github.com/indexdata/go-utils/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var basePath = "/patron_requests"
var illRepo ill_db.IllRepo
var prRepo pr_db.PrRepo
var ncipMockUrl string

func TestMain(m *testing.M) {
	app.TENANT_TO_SYMBOL = ""
	ctx := context.Background()
	app.DB_PROVISION = true
	app.DB_EXPLAIN_ANALYZE = false

	pgContainer, err := testutil.RunPostgres(ctx)
	test.Expect(err, "failed to start db container")

	connStr, err := pgContainer.ConnectionString(ctx, "sslmode=disable")
	test.Expect(err, "failed to get conn string")

	app.ConnectionString = connStr
	app.MigrationsFolder = "file://../../../migrations"
	brokerListener := utils.Must(test.ListenLocal())
	app.HTTP_PORT = test.ListenerPort(brokerListener)
	mockListener := utils.Must(test.ListenLocal())
	mockPort := test.ListenerPort(mockListener)
	localAddress := "http://localhost:" + strconv.Itoa(app.HTTP_PORT) + "/iso18626"
	test.Expect(os.Setenv("PEER_URL", localAddress), "failed to set peer URL")

	adapter.MOCK_PEER_URL = "http://localhost:" + strconv.Itoa(mockPort) + "/iso18626"
	ncipMockUrl = "http://localhost:" + strconv.Itoa(mockPort) + "/ncip"

	apptest.StartMockApp(mockListener)

	ctx, cancel := context.WithCancel(context.Background())
	_, illRepo, _, prRepo = apptest.StartApp(ctx, brokerListener)
	test.WaitForServiceUp(app.HTTP_PORT)

	defer cancel()
	code := m.Run()

	test.Expect(test.TerminatePGContainer(ctx, pgContainer), "failed to stop db container")
	os.Exit(code)
}

func TestCrud(t *testing.T) {
	requesterSymbol := "localISIL:REQ" + uuid.NewString()
	supplierSymbol := "ISIL:SUP" + uuid.NewString()

	lmsConfig := &dirapi.LmsConfig{
		FromAgency: "from-agency",
		Address:    ncipMockUrl,
	}
	reqPeer := apptest.CreatePeerWithModeAndVendor(t, illRepo, requesterSymbol, adapter.MOCK_PEER_URL, app.BROKER_MODE, dirapi.CrossLink,
		dirapi.Entry{
			LmsConfig: lmsConfig,
		}, requesterSymbol)
	assert.NotNil(t, reqPeer)
	supPeer := apptest.CreatePeer(t, illRepo, supplierSymbol, adapter.MOCK_PEER_URL)
	assert.NotNil(t, supPeer)

	// POST
	patron := "p1"
	request := iso18626.Request{
		BibliographicInfo: iso18626.BibliographicInfo{
			SupplierUniqueRecordId: "WILLSUPPLY_LOANED",
			Title:                  "Typed request round trip",
			Author:                 "John Wick",
		},
		ServiceInfo: &iso18626.ServiceInfo{
			ServiceLevel: &iso18626.TypeSchemeValuePair{
				Text: "Copy",
			},
			ServiceType: iso18626.TypeServiceTypeLoan,
			NeedBeforeDate: &utils.XSDDateTime{
				Time: time.Now().Add(24 * time.Hour),
			},
		},
		PatronInfo: &iso18626.PatronInfo{
			GivenName: "John",
			Surname:   "Wick",
		},
	}
	id := "REQ-" + strings.ToUpper(uuid.NewString())
	newPr := proapi.CreatePatronRequest{
		Id:              &id,
		RequesterSymbol: &requesterSymbol,
		Patron:          &patron,
		IllRequest:      request,
	}
	newPrBytes, err := json.Marshal(newPr)
	assert.NoError(t, err, "failed to marshal patron request")

	hres, respBytes := httpRequest2(t, "POST", basePath, newPrBytes, 201)
	// Check Location header
	location := hres.Header.Get("Location")
	assert.NotEmpty(t, location, "Location header should be set")
	assert.Equal(t, getLocalhostWithPort()+"/patron_requests/"+id, location)

	var foundPr proapi.PatronRequest
	err = json.Unmarshal(respBytes, &foundPr)
	assert.NoError(t, err, "failed to unmarshal patron request")

	assert.Equal(t, *newPr.Id, foundPr.Id)
	require.NotNil(t, foundPr.BibRecordId)
	assert.Equal(t, "WILLSUPPLY_LOANED", *foundPr.BibRecordId)
	assert.True(t, foundPr.State != "")
	assert.Equal(t, "default", foundPr.StateModel)
	assert.Equal(t, proapi.PatronRequestSide(prservice.SideBorrowing), foundPr.Side)
	if !assert.NotNil(t, foundPr.RequesterSymbol) {
		t.FailNow()
	}
	assert.Equal(t, *newPr.RequesterSymbol, *foundPr.RequesterSymbol)
	assert.Nil(t, foundPr.SupplierSymbol)
	if !assert.NotNil(t, foundPr.Patron) {
		t.FailNow()
	}
	assert.Equal(t, *newPr.Patron, *foundPr.Patron)
	assertPatronRequestIllRequest(t, foundPr.IllRequest, func(r iso18626.Request) {
		assert.Equal(t, "WILLSUPPLY_LOANED", r.BibliographicInfo.SupplierUniqueRecordId)
		assert.Equal(t, "Typed request round trip", r.BibliographicInfo.Title)
		assert.Equal(t, *newPr.Id, r.Header.RequestingAgencyRequestId)
		assert.False(t, r.Header.Timestamp.IsZero())
	})
	if !assert.NotNil(t, foundPr.LastAction) {
		t.FailNow()
	}
	assert.Equal(t, "send-request", *foundPr.LastAction)
	if !assert.NotNil(t, foundPr.LastActionOutcome) {
		t.FailNow()
	}
	assert.Equal(t, "success", *foundPr.LastActionOutcome)
	assert.Equal(t, "SUCCESS", *foundPr.LastActionResult)
	assert.NotNil(t, foundPr.NotificationsLink)
	assert.Equal(t, "/patron_requests/"+*newPr.Id+"/notifications?symbol="+url.QueryEscape(*newPr.RequesterSymbol), *foundPr.NotificationsLink)
	assert.NotNil(t, foundPr.ItemsLink)
	assert.Equal(t, "/patron_requests/"+*newPr.Id+"/items?symbol="+url.QueryEscape(*newPr.RequesterSymbol), *foundPr.ItemsLink)
	assert.NotNil(t, foundPr.AvailableActionsLink)
	assert.Equal(t, "/patron_requests/"+*newPr.Id+"/actions?symbol="+url.QueryEscape(*newPr.RequesterSymbol), *foundPr.AvailableActionsLink)
	assert.NotNil(t, foundPr.EventsLink)
	assert.Equal(t, "/patron_requests/"+*newPr.Id+"/events?symbol="+url.QueryEscape(*newPr.RequesterSymbol), *foundPr.EventsLink)
	assert.NotNil(t, foundPr.IllTransactionLink)
	assert.Equal(t, "/ill_transactions?requester_req_id="+url.QueryEscape(*newPr.Id), *foundPr.IllTransactionLink)

	assert.Equal(t, false, foundPr.NeedsAttention)

	respBytes = httpRequest(t, "POST", basePath, newPrBytes, 400)
	assert.Contains(t, string(respBytes), "a patron request with this ID already exists")

	// GET list
	queryParams := "?side=borrowing&symbol=" + *foundPr.RequesterSymbol
	respBytes = httpRequest(t, "GET", basePath+queryParams, []byte{}, 200)
	var foundPrs proapi.PatronRequests
	err = json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err, "failed to unmarshal patron request")

	assert.Equal(t, int64(1), foundPrs.About.Count)
	assert.Equal(t, *newPr.Id, foundPrs.Items[0].Id)
	require.NotNil(t, foundPrs.Items[0].BibRecordId)
	assert.Equal(t, "WILLSUPPLY_LOANED", *foundPrs.Items[0].BibRecordId)
	assert.Nil(t, foundPrs.About.LastLink)
	assert.NotNil(t, foundPrs.Items[0].NotificationsLink)
	assert.Equal(t, "/patron_requests/"+*newPr.Id+"/notifications?symbol="+url.QueryEscape(*newPr.RequesterSymbol), *foundPrs.Items[0].NotificationsLink)
	assert.NotNil(t, foundPrs.Items[0].ItemsLink)
	assert.Equal(t, "/patron_requests/"+*newPr.Id+"/items?symbol="+url.QueryEscape(*newPr.RequesterSymbol), *foundPrs.Items[0].ItemsLink)
	assert.NotNil(t, foundPrs.Items[0].AvailableActionsLink)
	assert.Equal(t, "/patron_requests/"+*newPr.Id+"/actions?symbol="+url.QueryEscape(*newPr.RequesterSymbol), *foundPrs.Items[0].AvailableActionsLink)
	assert.NotNil(t, foundPrs.Items[0].EventsLink)
	assert.Equal(t, "/patron_requests/"+*newPr.Id+"/events?symbol="+url.QueryEscape(*newPr.RequesterSymbol), *foundPrs.Items[0].EventsLink)
	assert.NotNil(t, foundPrs.Items[0].IllTransactionLink)
	assert.Equal(t, "/ill_transactions?requester_req_id="+url.QueryEscape(*newPr.Id), *foundPrs.Items[0].IllTransactionLink)
	assertPatronRequestIllRequest(t, foundPrs.Items[0].IllRequest, func(r iso18626.Request) {
		assert.Equal(t, "WILLSUPPLY_LOANED", r.BibliographicInfo.SupplierUniqueRecordId)
		assert.Equal(t, "Typed request round trip", r.BibliographicInfo.Title)
		assert.Equal(t, *newPr.Id, r.Header.RequestingAgencyRequestId)
	})

	// GET list symbol/requester_req_id params are translated to exact CQL fields.
	respBytes = httpRequest(t, "GET", basePath+"?side=borrowing&symbol="+url.QueryEscape(strings.ToLower(*foundPr.RequesterSymbol)), []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err, "failed to unmarshal patron request")
	assert.Equal(t, int64(0), foundPrs.About.Count)
	assert.Len(t, foundPrs.Items, 0)

	respBytes = httpRequest(t, "GET", basePath+"?requester_req_id="+url.QueryEscape(*newPr.Id), []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err, "failed to unmarshal patron request")
	assert.Equal(t, int64(1), foundPrs.About.Count)
	assert.Len(t, foundPrs.Items, 1)
	assert.Equal(t, *newPr.Id, foundPrs.Items[0].Id)

	respBytes = httpRequest(t, "GET", basePath+"?requester_req_id="+url.QueryEscape(strings.ToLower(*newPr.Id)), []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err, "failed to unmarshal patron request")
	assert.Equal(t, int64(0), foundPrs.About.Count)
	assert.Len(t, foundPrs.Items, 0)

	// GET list with offset in
	respBytes = httpRequest(t, "GET", basePath+queryParams+"&offset=100000", []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err, "failed to unmarshal patron request")

	assert.Equal(t, int64(1), foundPrs.About.Count)
	assert.Len(t, foundPrs.Items, 0)

	// Poll until the PR is in SHIPPED state and the basic CQL filters match.
	// The full set of CQL filters (has_notification, needs_attention, etc.) cannot be used here
	// because the mock's Loaned SupplyingAgencyMessage arrives asynchronously and permanently
	// flips has_notification to true, making those filters unmatchable.
	assert.True(t, test.WaitForPredicateToBeTrue(func() bool {
		respBytes = httpRequest(t, "GET", basePath+queryParams+"&cql=state%3DSHIPPED%20and%20"+
			"side%3Dborrowing%20and%20requester_symbol%3D"+*foundPr.RequesterSymbol+
			"%20and%20requester_req_id%3D"+*foundPr.RequesterRequestId+"%20and%20has_cost%3Dfalse%20and%20"+
			"service_type%3DLoan%20and%20service_level%3DCopy%20and%20created_at%3E2026-03-16%20and%20needed_at%3E2026-03-16"+
			"%20and%20title%3D%22Typed%20request%20round%20trip%22%20and%20patron%3Dp1%20and%20cql.serverChoice%20all%20round%20and%20"+
			"terminal_state%3Dfalse%20and%20title%20%3D%20trip%20and%20author%20%3D%20john%20and%20updated_at%3E2026-03-16%20and%20"+
			"given_name%20%3D%20john%20and%20surname%20%3D%20wick%20sortby%20created_at%2Fsort.descending", []byte{}, 200)
		err = json.Unmarshal(respBytes, &foundPrs)
		return err != nil || len(foundPrs.Items) > 0
	}), "timed out waiting for patron request to reach SHIPPED and match the basic CQL filters")
	assert.NoError(t, err, "failed to unmarshal patron request")
	assert.Len(t, foundPrs.Items, 1)

	// GET by id with symbol and side
	thisPrPath := basePath + "/" + *newPr.Id

	respBytes = httpRequest(t, "GET", thisPrPath+queryParams, []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPr)
	assert.NoError(t, err, "failed to unmarshal patron request")
	if assert.NotNil(t, foundPr.LastAction) {
		assert.Equal(t, "send-request", *foundPr.LastAction)
	}
	assert.Equal(t, *newPr.Id, foundPr.Id)
	assertPatronRequestIllRequest(t, foundPr.IllRequest, func(r iso18626.Request) {
		assert.Equal(t, "Typed request round trip", r.BibliographicInfo.Title)
		assert.Equal(t, *newPr.Id, r.Header.RequestingAgencyRequestId)
	})
	if assert.NotNil(t, foundPr.LastActionOutcome) {
		assert.Equal(t, "success", *foundPr.LastActionOutcome)
	}
	if assert.NotNil(t, foundPr.LastActionResult) {
		assert.Equal(t, "SUCCESS", *foundPr.LastActionResult)
	}

	// GET by id with symbol
	respBytes = httpRequest(t, "GET", thisPrPath+"?symbol="+*foundPr.RequesterSymbol, []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPr)
	assert.NoError(t, err, "failed to unmarshal patron request")
	assert.Equal(t, *newPr.Id, foundPr.Id)
	assertPatronRequestIllRequest(t, foundPr.IllRequest, func(r iso18626.Request) {
		assert.Equal(t, "Typed request round trip", r.BibliographicInfo.Title)
		assert.Equal(t, *newPr.Id, r.Header.RequestingAgencyRequestId)
	})

	// A supplier may omit deliveryInfo.itemId. CrossLink still creates the
	// requester-side item needed by the receive action.
	respBytes = httpRequest(t, "GET", thisPrPath+"/items"+queryParams, []byte{}, 200)
	var initialPrItems proapi.PrItems
	err = json.Unmarshal(respBytes, &initialPrItems)
	assert.NoError(t, err, "failed to unmarshal initial patron request items")
	assert.Equal(t, int64(1), initialPrItems.About.Count)
	if assert.Len(t, initialPrItems.Items, 1) {
		assert.Equal(t, *newPr.Id, initialPrItems.Items[0].Barcode)
		assert.Nil(t, initialPrItems.Items[0].ItemId)
	}

	var action proapi.ExecuteAction
	var pResult proapi.ActionResult

	// Wait till requester response processed
	assert.True(t, test.WaitForPredicateToBeTrue(func() bool {
		respBytes = httpRequest(t, "GET", thisPrPath+"/actions"+queryParams, []byte{}, 200)
		var allowedActions proapi.AllowedActions
		err = json.Unmarshal(respBytes, &allowedActions)
		if err != nil {
			return false
		}
		for _, a := range allowedActions.Actions {
			if a.Name == string(prservice.BorrowerActionReceive) && a.Available {
				return true
			}
		}
		return false
	}), "timed out waiting for BorrowerActionReceive to become available")

	// POST blocking action
	// Retry while the send-request invoke-action task is still marked in-progress;
	// the state transition (LOANED) can become visible before that task is marked complete.
	action = proapi.ExecuteAction{
		Action: "receive",
	}
	actionBytes, err := json.Marshal(action)
	assert.NoError(t, err, "failed to marshal patron request action")
	assert.True(t, test.WaitForPredicateToBeTrue(func() bool {
		respBytes = httpRequest(t, "POST", thisPrPath+"/action"+queryParams, actionBytes, 200)
		err = json.Unmarshal(respBytes, &pResult)
		if err != nil {
			return false
		}
		return pResult.Message == nil || *pResult.Message != "another invoke-action task in progress"
	}), "timed out waiting for receive to run without task conflict")
	assert.Equal(t, "SUCCESS", pResult.Result)
	assert.Nil(t, pResult.Message)
	assert.Equal(t, "success", pResult.Outcome)

	respBytes = httpRequest(t, "GET", thisPrPath+queryParams, []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPr)
	assert.NoError(t, err, "failed to unmarshal patron request")
	assert.Equal(t, *newPr.Id, foundPr.Id)
	assert.Equal(t, string(prservice.BorrowerStateReceived), foundPr.State)
	if assert.NotNil(t, foundPr.LastAction) {
		// Entering RECEIVED triggers the configured patron notification.
		assert.Equal(t, "send-notification", *foundPr.LastAction)
	}
	if assert.NotNil(t, foundPr.LastActionOutcome) {
		assert.Equal(t, "failure", *foundPr.LastActionOutcome)
	}
	if assert.NotNil(t, foundPr.LastActionResult) {
		assert.Equal(t, "PROBLEM", *foundPr.LastActionResult)
	}
	assert.True(t, foundPr.NeedsAttention, "unavailable email requires attention without failing receive")

	// TODO Do we really want to delete from DB or just add DELETED status ?
	//// DELETE patron request
	//httpRequest(t, "DELETE", thisPrPath, []byte{}, 204)
	//
	//// GET patron request which is deleted
	//httpRequest(t, "DELETE", thisPrPath, []byte{}, 404)
}

func assertPatronRequestIllRequest(t *testing.T, payload iso18626.Request, assertFn func(iso18626.Request)) {
	t.Helper()
	assertFn(payload)
}

func TestNeedsReviewAndUpdate(t *testing.T) {
	requesterSymbol := "ISIL:REQ" + uuid.NewString()
	supplierSymbol := "ISIL:SUP" + uuid.NewString()

	lmsConfig := &dirapi.LmsConfig{
		FromAgency: "from-agency",
		Address:    ncipMockUrl,
	}
	reqPeer := apptest.CreatePeerWithModeAndVendor(t, illRepo, requesterSymbol, adapter.MOCK_PEER_URL, app.BROKER_MODE, dirapi.CrossLink,
		dirapi.Entry{LmsConfig: lmsConfig}, requesterSymbol)
	assert.NotNil(t, reqPeer)
	supPeer := apptest.CreatePeer(t, illRepo, supplierSymbol, adapter.MOCK_PEER_URL)
	assert.NotNil(t, supPeer)

	// POST without SupplierUniqueRecordId: update-metadata returns 'review' outcome → NEEDS_REVIEW
	patron := "p1"
	request := iso18626.Request{
		BibliographicInfo: iso18626.BibliographicInfo{
			Title: "Needs review title",
		},
		ServiceInfo: &iso18626.ServiceInfo{
			ServiceType: iso18626.TypeServiceTypeCopy,
		},
	}
	newPr := proapi.CreatePatronRequest{
		RequesterSymbol: &requesterSymbol,
		Patron:          &patron,
		IllRequest:      request,
	}
	newPrBytes, err := json.Marshal(newPr)
	assert.NoError(t, err)

	respBytes := httpRequest(t, "POST", basePath, newPrBytes, 201)
	var foundPr proapi.PatronRequest
	err = json.Unmarshal(respBytes, &foundPr)
	assert.NoError(t, err)
	assert.NotEmpty(t, foundPr.Id)

	prPath := basePath + "/" + foundPr.Id
	queryParams := "?side=borrowing&symbol=" + requesterSymbol

	// Validate auto-action runs synchronously; state should already be NEEDS_REVIEW.
	assert.True(t, test.WaitForPredicateToBeTrue(func() bool {
		respBytes = httpRequest(t, "GET", prPath+queryParams, []byte{}, 200)
		err = json.Unmarshal(respBytes, &foundPr)
		return err == nil && foundPr.State == string(prservice.BorrowerStateNeedsReview)
	}), "timed out waiting for NEEDS_REVIEW state")
	assert.Equal(t, string(prservice.BorrowerStateNeedsReview), foundPr.State)
	if assert.NotNil(t, foundPr.LastAction) {
		assert.Equal(t, string(prservice.BorrowerActionUpdateMetadata), *foundPr.LastAction)
	}
	if assert.NotNil(t, foundPr.LastActionOutcome) {
		assert.Equal(t, prservice.ActionOutcomeReview, *foundPr.LastActionOutcome)
	}
	assert.True(t, foundPr.NeedsAttention)
	assert.Nil(t, foundPr.BibRecordId)

	// PUT without SupplierUniqueRecordId: state must remain NEEDS_REVIEW
	prId := foundPr.Id
	updateNoId := proapi.CreatePatronRequest{
		Id:              &prId,
		RequesterSymbol: &requesterSymbol,
		IllRequest: iso18626.Request{
			BibliographicInfo: iso18626.BibliographicInfo{
				Title: "Updated title, still no item ID",
			},
			ServiceInfo: &iso18626.ServiceInfo{
				ServiceType: iso18626.TypeServiceTypeCopy,
			},
		},
	}
	updateNoIdBytes, err := json.Marshal(updateNoId)
	assert.NoError(t, err)
	respBytes = httpRequest(t, "PUT", prPath, updateNoIdBytes, 200)
	err = json.Unmarshal(respBytes, &foundPr)
	assert.NoError(t, err)
	assert.Equal(t, string(prservice.BorrowerStateNeedsReview), foundPr.State)
	assert.Equal(t, "default", foundPr.StateModel)
	assertPatronRequestIllRequest(t, foundPr.IllRequest, func(r iso18626.Request) {
		assert.Equal(t, "Updated title, still no item ID", r.BibliographicInfo.Title)
		assert.Empty(t, r.BibliographicInfo.SupplierUniqueRecordId)
	})

	// Retrying metadata update without an identifier keeps the request in review.
	updateAction := proapi.ExecuteAction{Action: string(prservice.BorrowerActionUpdateMetadata)}
	updateActionBytes, err := json.Marshal(updateAction)
	require.NoError(t, err)
	respBytes = httpRequest(t, "POST", prPath+"/action"+queryParams, updateActionBytes, 200)
	var pResult proapi.ActionResult
	require.NoError(t, json.Unmarshal(respBytes, &pResult))
	assert.Equal(t, "SUCCESS", pResult.Result)
	respBytes = httpRequest(t, "GET", prPath+queryParams, []byte{}, 200)
	require.NoError(t, json.Unmarshal(respBytes, &foundPr))
	assert.Equal(t, string(prservice.BorrowerStateNeedsReview), foundPr.State)
	require.NotNil(t, foundPr.LastActionOutcome)
	assert.Equal(t, prservice.ActionOutcomeReview, *foundPr.LastActionOutcome)
	assert.True(t, foundPr.NeedsAttention)
	assert.Nil(t, foundPr.BibRecordId)

	// PUT with SupplierUniqueRecordId: PUT only persists data, state stays NEEDS_REVIEW
	updateWithId := proapi.CreatePatronRequest{
		Id:              &prId,
		RequesterSymbol: &requesterSymbol,
		IllRequest: iso18626.Request{
			BibliographicInfo: iso18626.BibliographicInfo{
				Title:                  "Updated title with item ID",
				SupplierUniqueRecordId: "WILLSUPPLY_LOANED",
			},
			ServiceInfo: &iso18626.ServiceInfo{
				ServiceType: iso18626.TypeServiceTypeCopy,
			},
		},
	}
	updateWithIdBytes, err := json.Marshal(updateWithId)
	assert.NoError(t, err)
	respBytes = httpRequest(t, "PUT", prPath, updateWithIdBytes, 200)
	err = json.Unmarshal(respBytes, &foundPr)
	assert.NoError(t, err)
	assert.Equal(t, string(prservice.BorrowerStateNeedsReview), foundPr.State)
	assert.Equal(t, "default", foundPr.StateModel)
	require.NotNil(t, foundPr.BibRecordId)
	assert.Equal(t, "WILLSUPPLY_LOANED", *foundPr.BibRecordId)
	assertPatronRequestIllRequest(t, foundPr.IllRequest, func(r iso18626.Request) {
		assert.Equal(t, "WILLSUPPLY_LOANED", r.BibliographicInfo.SupplierUniqueRecordId)
	})

	// Clearing the source ID also clears the derived API field after persistence.
	respBytes = httpRequest(t, "PUT", prPath, updateNoIdBytes, 200)
	foundPr = proapi.PatronRequest{}
	require.NoError(t, json.Unmarshal(respBytes, &foundPr))
	assert.Nil(t, foundPr.BibRecordId)
	respBytes = httpRequest(t, "GET", prPath+queryParams, nil, 200)
	require.NoError(t, json.Unmarshal(respBytes, &foundPr))
	assert.Nil(t, foundPr.BibRecordId)
	respBytes = httpRequest(t, "PUT", prPath, updateWithIdBytes, 200)
	require.NoError(t, json.Unmarshal(respBytes, &foundPr))
	require.NotNil(t, foundPr.BibRecordId)
	assert.Equal(t, "WILLSUPPLY_LOANED", *foundPr.BibRecordId)

	// Retrying metadata update uses the saved identifier and resumes the pre-send chain.
	respBytes = httpRequest(t, "POST", prPath+"/action"+queryParams, updateActionBytes, 200)
	err = json.Unmarshal(respBytes, &pResult)
	assert.NoError(t, err)
	assert.Equal(t, "SUCCESS", pResult.Result)

	// Wait for state to advance beyond NEEDS_REVIEW (mock responds asynchronously)
	assert.True(t, test.WaitForPredicateToBeTrue(func() bool {
		respBytes = httpRequest(t, "GET", prPath+queryParams, []byte{}, 200)
		err = json.Unmarshal(respBytes, &foundPr)
		return err == nil && foundPr.State != string(prservice.BorrowerStateNeedsReview)
	}), "timed out waiting for state to advance past NEEDS_REVIEW after update-metadata")
	assert.NotEqual(t, string(prservice.BorrowerStateNeedsReview), foundPr.State)
	assert.NotEqual(t, string(prservice.BorrowerStateMetadataUpdated), foundPr.State)
	assert.NotEqual(t, string(prservice.BorrowerStateReadyToSend), foundPr.State)
	assert.Equal(t, "WILLSUPPLY_LOANED", foundPr.IllRequest.BibliographicInfo.SupplierUniqueRecordId)
	require.NotNil(t, foundPr.BibRecordId)
	assert.Equal(t, "WILLSUPPLY_LOANED", *foundPr.BibRecordId)
}

func TestActionsToCompleteState(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	requesterSymbol := "ISIL:REQ" + uuid.NewString()
	supplierSymbol := "ISIL:SUP" + uuid.NewString()

	reqPeer := apptest.CreatePeerWithModeAndVendor(t, illRepo, requesterSymbol, adapter.MOCK_PEER_URL, app.BROKER_MODE, dirapi.CrossLink, dirapi.Entry{}, requesterSymbol)
	assert.NotNil(t, reqPeer)

	lmsConfig := &dirapi.LmsConfig{
		FromAgency: "from-agency",
		Address:    ncipMockUrl,
	}
	supPeer := apptest.CreatePeerWithModeAndVendor(t, illRepo, supplierSymbol, adapter.MOCK_PEER_URL, app.BROKER_MODE, dirapi.CrossLink,
		dirapi.Entry{
			LmsConfig: lmsConfig,
			Addresses: &[]dirapi.Address{{Type: dirapi.AddressTypeShipping, AddressComponents: &[]dirapi.AddressComponent{
				{Type: dirapi.AddressComponentTypeThoroughfare, Value: "1 Main Street"},
			}}},
		}, supplierSymbol)
	assert.NotNil(t, supPeer)

	// POST
	patron := "p1"
	request := iso18626.Request{
		BibliographicInfo: iso18626.BibliographicInfo{
			SupplierUniqueRecordId: "return-" + supplierSymbol + "::WILLSUPPLY_LOANED",
		},
		ServiceInfo: &iso18626.ServiceInfo{
			ServiceType: iso18626.TypeServiceTypeLoan,
		},
	}
	newPr := proapi.CreatePatronRequest{
		RequesterSymbol: &requesterSymbol,
		Patron:          &patron,
		IllRequest:      request,
	}
	newPrBytes, err := json.Marshal(newPr)
	assert.NoError(t, err, "failed to marshal patron request")

	respBytes := httpRequest(t, "POST", basePath, newPrBytes, 201)

	var foundPr proapi.PatronRequest
	err = json.Unmarshal(respBytes, &foundPr)
	assert.NoError(t, err, "failed to unmarshal patron request")

	assert.Equal(t, strings.ToUpper(strings.Split(requesterSymbol, ":")[1]+"-1"), foundPr.Id)
	assert.Equal(t, "default", foundPr.StateModel)
	requesterPrPath := basePath + "/" + foundPr.Id
	queryParams := "?side=borrowing&symbol=" + *foundPr.RequesterSymbol

	// Wait till action available
	test.WaitForPredicateToBeTrue(func() bool {
		respBytes = httpRequest(t, "GET", requesterPrPath+"/actions"+queryParams, []byte{}, 200)
		return strings.Contains(string(respBytes), "\"name\":\""+string(prservice.BorrowerActionSendRequest)+"\"")
	})

	// Find supplier patron request
	test.WaitForPredicateToBeTrue(func() bool {
		supPr, _ := prRepo.GetLendingRequestBySupplierSymbolAndRequesterReqId(appCtx, supplierSymbol, foundPr.Id)
		return supPr.ID != ""
	})
	supPr, err := prRepo.GetLendingRequestBySupplierSymbolAndRequesterReqId(appCtx, supplierSymbol, foundPr.Id)
	assert.NoError(t, err)
	assert.NotNil(t, supPr.ID)

	// Wait for pull-slip printing
	supplierPrPath := basePath + "/" + supPr.ID
	supQueryParams := "?side=lending&symbol=" + supplierSymbol
	test.WaitForPredicateToBeTrue(func() bool {
		respBytes = httpRequest(t, "GET", supplierPrPath+"/actions"+supQueryParams, []byte{}, 200)
		return strings.Contains(string(respBytes), "\"name\":\""+string(prservice.LenderActionPullslipPrinted)+"\"")
	})

	// Send notification
	notification := proapi.CreatePrNotification{
		Note: "Will ship",
	}
	notificationBytes, err := json.Marshal(notification)
	assert.NoError(t, err, "failed to marshal patron request notification")
	httpRequest(t, "POST", supplierPrPath+"/notifications"+supQueryParams, notificationBytes, 201)

	// Check notification supplier side
	var notifications proapi.PrNotifications
	test.WaitForPredicateToBeTrue(func() bool {
		respBytes = httpRequest(t, "GET", supplierPrPath+"/notifications"+supQueryParams, []byte{}, 200)
		err = json.Unmarshal(respBytes, &notifications)
		assert.NoError(t, err, "failed to unmarshal patron request notifications")
		return notifications.About.Count > 0
	})
	assert.Equal(t, proapi.SENT, *notifications.Items[0].Receipt)
	assert.Equal(t, "Will ship", *notifications.Items[0].Note)

	// Check notification requester side
	forwardedWillShipNote := "Will ship"
	findNotificationByNote := func(list []proapi.PrNotification, note string) *proapi.PrNotification {
		for i := range list {
			if list[i].Note != nil && *list[i].Note == note {
				return &list[i]
			}
		}
		return nil
	}

	test.WaitForPredicateToBeTrue(func() bool {
		respBytes = httpRequest(t, "GET", requesterPrPath+"/notifications"+queryParams, []byte{}, 200)
		err = json.Unmarshal(respBytes, &notifications)
		assert.NoError(t, err, "failed to unmarshal patron request notifications")
		return findNotificationByNote(notifications.Items, forwardedWillShipNote) != nil
	})
	willShipNotification := findNotificationByNote(notifications.Items, forwardedWillShipNote)
	assert.NotNil(t, willShipNotification)

	// Set seen notification
	receipt := proapi.UpdateNotificationReceipt{
		Receipt: proapi.SEEN,
	}
	receiptBytes, err := json.Marshal(receipt)
	assert.NoError(t, err, "failed to marshal patron request notification")
	httpRequest(t, "PUT", requesterPrPath+"/notifications/"+willShipNotification.Id+"/receipt"+queryParams, receiptBytes, 204)

	// Check notification requester side
	test.WaitForPredicateToBeTrue(func() bool {
		respBytes = httpRequest(t, "GET", requesterPrPath+"/notifications"+queryParams, []byte{}, 200)
		err = json.Unmarshal(respBytes, &notifications)
		assert.NoError(t, err, "failed to unmarshal patron request notifications")
		found := findNotificationByNote(notifications.Items, forwardedWillShipNote)
		return found != nil && found.Receipt != nil && *found.Receipt == "SEEN" && found.AcknowledgedAt != nil
	})
	willShipNotification = findNotificationByNote(notifications.Items, forwardedWillShipNote)
	if assert.NotNil(t, willShipNotification) {
		assert.Equal(t, proapi.SEEN, *willShipNotification.Receipt)
		assert.NotNil(t, willShipNotification.AcknowledgedAt)
	}

	// Record pull-slip printing before shipping.
	httpRequest(t, "POST", supplierPrPath+"/action"+supQueryParams, []byte(`{"action":"pullslip-printed"}`), 200)

	// Ship
	action := proapi.ExecuteAction{
		Action:       string(prservice.LenderActionShip),
		ActionParams: &map[string]any{"dueDate": "2020-01-01T23:59:59Z"},
	}
	actionBytes, err := json.Marshal(action)
	assert.NoError(t, err, "failed to marshal patron request action")
	respBytes = httpRequest(t, "POST", supplierPrPath+"/action"+supQueryParams, actionBytes, 200)
	var pResult proapi.ActionResult
	err = json.Unmarshal(respBytes, &pResult)
	assert.NoError(t, err, "failed to unmarshal patron request action result")
	assert.Equal(t, "SUCCESS", pResult.Result)
	assert.Nil(t, pResult.Message)

	// Wait for action
	test.WaitForPredicateToBeTrue(func() bool {
		respBytes = httpRequest(t, "GET", requesterPrPath+"/actions"+queryParams, []byte{}, 200)
		return strings.Contains(string(respBytes), "\"name\":\""+string(prservice.BorrowerActionReceive)+"\"")
	})

	// Both sides store the same return name and address.
	readSearchView := func(path string) pr_db.PatronRequestSearchView {
		view, err := prRepo.GetPatronRequestSearchView(common.CreateExtCtxWithArgs(context.Background(), nil), path[strings.LastIndex(path, "/")+1:])
		require.NoError(t, err)
		return view
	}
	supplierView := readSearchView(supplierPrPath)
	require.NotNil(t, supplierView.IllResponse.ReturnInfo)
	assert.Equal(t, "1 Main Street", supplierView.IllResponse.ReturnInfo.PhysicalAddress.Line1)
	assert.Equal(t, supplierView.LoanReturnInfo(), supplierView.IllResponse.ReturnInfo)
	assert.Equal(t, supplierView.IllResponse.ReturnInfo, readSearchView(requesterPrPath).IllResponse.ReturnInfo)

	// Receive
	action = proapi.ExecuteAction{
		Action: string(prservice.BorrowerActionReceive),
	}
	actionBytes, err = json.Marshal(action)
	assert.NoError(t, err, "failed to marshal patron request action")
	respBytes = httpRequest(t, "POST", requesterPrPath+"/action"+queryParams, actionBytes, 200)
	err = json.Unmarshal(respBytes, &pResult)
	assert.NoError(t, err, "failed to unmarshal patron request action result")
	assert.Equal(t, "SUCCESS", pResult.Result)
	assert.Nil(t, pResult.Message)

	// Wait for action
	test.WaitForPredicateToBeTrue(func() bool {
		respBytes = httpRequest(t, "GET", requesterPrPath+"/actions"+queryParams, []byte{}, 200)
		return strings.Contains(string(respBytes), "\"name\":\""+string(prservice.BorrowerActionCheckOut)+"\"")
	})

	// Check out
	action = proapi.ExecuteAction{
		Action: string(prservice.BorrowerActionCheckOut),
	}
	actionBytes, err = json.Marshal(action)
	assert.NoError(t, err, "failed to marshal patron request action")
	respBytes = httpRequest(t, "POST", requesterPrPath+"/action"+queryParams, actionBytes, 200)
	err = json.Unmarshal(respBytes, &pResult)
	assert.NoError(t, err, "failed to unmarshal patron request action result")
	assert.Equal(t, "SUCCESS", pResult.Result)
	assert.Nil(t, pResult.Message)

	// Wait for action
	test.WaitForPredicateToBeTrue(func() bool {
		respBytes = httpRequest(t, "GET", requesterPrPath+"/actions"+queryParams, []byte{}, 200)
		return strings.Contains(string(respBytes), "\"name\":\""+string(prservice.BorrowerActionCheckIn)+"\"")
	})

	// Check in
	action = proapi.ExecuteAction{
		Action: string(prservice.BorrowerActionCheckIn),
	}
	actionBytes, err = json.Marshal(action)
	assert.NoError(t, err, "failed to marshal patron request action")
	respBytes = httpRequest(t, "POST", requesterPrPath+"/action"+queryParams, actionBytes, 200)
	err = json.Unmarshal(respBytes, &pResult)
	assert.NoError(t, err, "failed to unmarshal patron request action result")
	assert.Equal(t, "SUCCESS", pResult.Result)
	assert.Nil(t, pResult.Message)

	// Wait for action
	test.WaitForPredicateToBeTrue(func() bool {
		respBytes = httpRequest(t, "GET", requesterPrPath+"/actions"+queryParams, []byte{}, 200)
		return strings.Contains(string(respBytes), "\"name\":\""+string(prservice.BorrowerActionShipReturn)+"\"")
	})

	// Circulation helpers leave the request state unchanged. Exercise early and
	// overdue renewals through the actual broker relay before returning the loan.
	invokeLoanAction := func(path, query, name string, params map[string]any) {
		if params == nil {
			params = map[string]any{}
		}
		payload, marshalErr := json.Marshal(proapi.ExecuteAction{Action: name, ActionParams: &params})
		require.NoError(t, marshalErr)
		body := httpRequest(t, "POST", path+"/action"+query, payload, 200)
		var result proapi.ActionResult
		require.NoError(t, json.Unmarshal(body, &result))
		require.Equal(t, "SUCCESS", result.Result, string(body))
	}
	waitLoanState := func(path, query, state string) {
		require.Eventually(t, func() bool {
			body := httpRequest(t, "GET", path+query, nil, 200)
			var request proapi.PatronRequest
			require.NoError(t, json.Unmarshal(body, &request))
			return request.State == state
		}, 5*time.Second, 20*time.Millisecond)
	}
	waitLoanState(requesterPrPath, queryParams, "RECEIVED")
	waitLoanState(supplierPrPath, supQueryParams, "RECEIVED")
	invokeLoanAction(requesterPrPath, queryParams, "renew", nil)
	waitLoanState(supplierPrPath, supQueryParams, "RENEWAL_PENDING")
	waitLoanState(requesterPrPath, queryParams, "RENEWAL_PENDING")
	invokeLoanAction(supplierPrPath, supQueryParams, "reject-renewal", nil)
	waitLoanState(supplierPrPath, supQueryParams, "RENEWAL_REJECTED")
	waitLoanState(requesterPrPath, queryParams, "RENEWAL_REJECTED")
	var allowed proapi.AllowedActions
	require.NoError(t, json.Unmarshal(httpRequest(t, "GET", supplierPrPath+"/actions"+supQueryParams, nil, 200), &allowed))
	assert.False(t, slices.ContainsFunc(allowed.Actions, func(action proapi.AllowedAction) bool { return action.Name == "overdue" }))
	for _, payload := range []string{`{"action":"overdue"}`, `{"action":"overdue","actionParams":{"trigger":"manual"}}`} {
		response := httpRequest(t, "POST", supplierPrPath+"/action"+supQueryParams, []byte(payload), 400)
		assert.Contains(t, string(response), "not allowed")
	}
	// Use the scheduler's real background action path; the staff API cannot
	// invoke overdue, even when its state-model declaration supports it.
	batchBody, err := json.Marshal(map[string]any{
		"title": "Overdue " + supPr.ID, "actionName": "overdue",
		"schedule": "FREQ=SECONDLY;INTERVAL=1", "batchQuery": "id = \"" + supPr.ID + "\"",
	})
	require.NoError(t, err)
	batchQuery := "?symbol=" + url.QueryEscape(supplierSymbol)
	var batch struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(httpRequest(t, "POST", "/batch_actions"+batchQuery, batchBody, 201), &batch))
	require.NotEmpty(t, batch.ID)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("overdue batch: %s", httpRequest(t, "GET", "/batch_actions/"+batch.ID+batchQuery, nil, 200))
			t.Logf("overdue batch events: %s", httpRequest(t, "GET", "/batch_actions/"+batch.ID+"/events"+batchQuery, nil, 200))
		}
		httpRequest(t, "DELETE", "/batch_actions/"+batch.ID+batchQuery, nil, 204)
	})
	waitLoanState(supplierPrPath, supQueryParams, "OVERDUE")
	waitLoanState(requesterPrPath, queryParams, "OVERDUE")
	httpRequest(t, "POST", "/batch_actions/"+batch.ID+"/disable"+batchQuery, nil, 204)
	invokeLoanAction(requesterPrPath, queryParams, "renew", nil)
	waitLoanState(supplierPrPath, supQueryParams, "RENEWAL_PENDING")
	invokeLoanAction(supplierPrPath, supQueryParams, "accept-renewal", map[string]any{"dueDate": time.Now().UTC().AddDate(0, 0, 14).Format(time.RFC3339)})
	waitLoanState(requesterPrPath, queryParams, "RENEWED")
	invokeLoanAction(requesterPrPath, queryParams, "renew", nil)
	waitLoanState(supplierPrPath, supQueryParams, "RENEWAL_PENDING")
	waitLoanState(requesterPrPath, queryParams, "RENEWAL_PENDING")
	invokeLoanAction(supplierPrPath, supQueryParams, "reject-renewal", nil)
	waitLoanState(supplierPrPath, supQueryParams, "RENEWAL_REJECTED")
	waitLoanState(requesterPrPath, queryParams, "RENEWAL_REJECTED")
	// Ship return
	action = proapi.ExecuteAction{
		Action: string(prservice.BorrowerActionShipReturn),
	}
	actionBytes, err = json.Marshal(action)
	assert.NoError(t, err, "failed to marshal patron request action")
	respBytes = httpRequest(t, "POST", requesterPrPath+"/action"+queryParams, actionBytes, 200)
	err = json.Unmarshal(respBytes, &pResult)
	assert.NoError(t, err, "failed to unmarshal patron request action result")
	assert.Equal(t, "SUCCESS", pResult.Result)
	assert.Nil(t, pResult.Message)

	// Wait for action
	test.WaitForPredicateToBeTrue(func() bool {
		respBytes = httpRequest(t, "GET", supplierPrPath+"/actions"+supQueryParams, []byte{}, 200)
		return strings.Contains(string(respBytes), "\"name\":\""+string(prservice.LenderActionMarkReceived)+"\"")
	})

	// Ship return
	action = proapi.ExecuteAction{
		Action: string(prservice.LenderActionMarkReceived),
	}
	actionBytes, err = json.Marshal(action)
	assert.NoError(t, err, "failed to marshal patron request action")
	respBytes = httpRequest(t, "POST", supplierPrPath+"/action"+supQueryParams, actionBytes, 200)
	err = json.Unmarshal(respBytes, &pResult)
	assert.NoError(t, err, "failed to unmarshal patron request action result")
	assert.Equal(t, "SUCCESS", pResult.Result)
	assert.Nil(t, pResult.Message)

	// Check requester patron request done
	respBytes = httpRequest(t, "GET", requesterPrPath+queryParams, []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPr)
	assert.NoError(t, err, "failed to unmarshal patron request")
	assert.Equal(t, string(prservice.BorrowerStateCompleted), foundPr.State)
	assert.True(t, foundPr.TerminalState)

	// Check requester patron request event count
	respBytes = httpRequest(t, "GET", requesterPrPath+"/events"+queryParams, []byte{}, 200)
	var events oapi.Events
	err = json.Unmarshal(respBytes, &events)
	assert.NoError(t, err, "failed to unmarshal patron request events")
	assert.True(t, len(events.Items) > 5)
	assert.Equal(t, int64(len(events.Items)), events.About.Count)

	// Check requester patron request item count
	respBytes = httpRequest(t, "GET", requesterPrPath+"/items"+queryParams, []byte{}, 200)
	var prItems proapi.PrItems
	err = json.Unmarshal(respBytes, &prItems)
	assert.NoError(t, err, "failed to unmarshal patron request items")
	assert.Equal(t, int64(1), prItems.About.Count)
	assert.Len(t, prItems.Items, 1)

	// Check requester patron request item count
	respBytes = httpRequest(t, "GET", requesterPrPath+"/notifications"+queryParams, []byte{}, 200)
	var prNotifications proapi.PrNotifications
	err = json.Unmarshal(respBytes, &prNotifications)
	assert.NoError(t, err, "failed to unmarshal patron request notifications")
	assert.True(t, prNotifications.About.Count >= 1)
	finalWillShipNotification := findNotificationByNote(prNotifications.Items, forwardedWillShipNote)
	if assert.NotNil(t, finalWillShipNotification) {
		assert.NotNil(t, finalWillShipNotification.Receipt)
		assert.Equal(t, proapi.SEEN, *finalWillShipNotification.Receipt)
	}

	// Check supplier patron request done
	respBytes = httpRequest(t, "GET", supplierPrPath+supQueryParams, []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPr)
	assert.NoError(t, err, "failed to unmarshal patron request")
	assert.Equal(t, supPr.ID, foundPr.Id)
	assert.Equal(t, string(prservice.LenderStateCompleted), foundPr.State)
	assert.True(t, foundPr.TerminalState)

	// Check supplier patron request event count
	respBytes = httpRequest(t, "GET", supplierPrPath+"/events"+supQueryParams, []byte{}, 200)
	err = json.Unmarshal(respBytes, &events)
	assert.NoError(t, err, "failed to unmarshal patron request events")
	assert.True(t, len(events.Items) > 5)
	assert.Equal(t, int64(len(events.Items)), events.About.Count)
}

func TestCopySupplyDocumentCompletesRequesterAndSupplier(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	requesterSymbol := "ISIL:REQ" + uuid.NewString()
	supplierSymbol := "ISIL:SUP" + uuid.NewString()

	reqPeer := apptest.CreatePeerWithModeAndVendor(t, illRepo, requesterSymbol, adapter.MOCK_PEER_URL, app.BROKER_MODE, dirapi.CrossLink, dirapi.Entry{}, requesterSymbol)
	require.NotNil(t, reqPeer)
	supPeer := apptest.CreatePeerWithModeAndVendor(t, illRepo, supplierSymbol, adapter.MOCK_PEER_URL, app.BROKER_MODE, dirapi.CrossLink, dirapi.Entry{}, supplierSymbol)
	require.NotNil(t, supPeer)

	request := iso18626.Request{
		BibliographicInfo: iso18626.BibliographicInfo{
			SupplierUniqueRecordId: "return-" + supplierSymbol + "::COPY-DOCUMENT",
			Title:                  "Copy delivery integration test",
		},
		ServiceInfo: &iso18626.ServiceInfo{ServiceType: iso18626.TypeServiceTypeCopy},
	}
	patron := "p1"
	requestBytes, err := json.Marshal(proapi.CreatePatronRequest{
		RequesterSymbol: &requesterSymbol,
		Patron:          &patron,
		IllRequest:      request,
	})
	require.NoError(t, err)

	responseBytes := httpRequest(t, "POST", basePath, requestBytes, http.StatusCreated)
	var requesterPr proapi.PatronRequest
	require.NoError(t, json.Unmarshal(responseBytes, &requesterPr))
	requesterPath := basePath + "/" + requesterPr.Id
	requesterParams := "?side=borrowing&symbol=" + requesterSymbol

	require.True(t, test.WaitForPredicateToBeTrue(func() bool {
		supplierPr, lookupErr := prRepo.GetLendingRequestBySupplierSymbolAndRequesterReqId(appCtx, supplierSymbol, requesterPr.Id)
		return lookupErr == nil && supplierPr.ID != ""
	}), "timed out waiting for supplier patron request")
	supplierPr, err := prRepo.GetLendingRequestBySupplierSymbolAndRequesterReqId(appCtx, supplierSymbol, requesterPr.Id)
	require.NoError(t, err)
	supplierPath := basePath + "/" + supplierPr.ID
	supplierParams := "?side=lending&symbol=" + supplierSymbol

	require.True(t, test.WaitForPredicateToBeTrue(func() bool {
		responseBytes = httpRequest(t, "GET", supplierPath+"/actions"+supplierParams, nil, http.StatusOK)
		return strings.Contains(string(responseBytes), `"name":"`+string(prservice.LenderActionSupplyDocument)+`"`)
	}), "timed out waiting for supply-document action")

	deliveryURL := "https://documents.example.org/requests/" + requesterPr.Id
	actionParams := map[string]any{"deliveryUrl": deliveryURL, "note": "Document ready"}
	actionBytes, err := json.Marshal(proapi.ExecuteAction{
		Action:       string(prservice.LenderActionSupplyDocument),
		ActionParams: &actionParams,
	})
	require.NoError(t, err)
	var actionResult proapi.ActionResult
	// The action can become available before the previous invoke-action task
	// completes. Retry only the exclusivity rejection, which did not execute it.
	require.True(t, test.WaitForPredicateToBeTrue(func() bool {
		responseBytes = httpRequest(t, "POST", supplierPath+"/action"+supplierParams, actionBytes, http.StatusOK)
		actionResult = proapi.ActionResult{}
		require.NoError(t, json.Unmarshal(responseBytes, &actionResult))
		return actionResult.Result != string(events.EventStatusError) ||
			actionResult.Message == nil || *actionResult.Message != "another invoke-action task in progress"
	}), "timed out waiting for supply-document to run without task conflict")
	require.Equal(t, string(events.EventStatusSuccess), actionResult.Result)

	require.True(t, test.WaitForPredicateToBeTrue(func() bool {
		responseBytes = httpRequest(t, "GET", requesterPath+requesterParams, nil, http.StatusOK)
		if json.Unmarshal(responseBytes, &requesterPr) != nil {
			return false
		}
		return requesterPr.State == string(prservice.BorrowerStateCompleted)
	}), "timed out waiting for requester Copy completion")
	assert.True(t, requesterPr.TerminalState)
	if assert.NotNil(t, requesterPr.IllResponse) && assert.NotNil(t, requesterPr.IllResponse.DeliveryInfo) {
		assert.Equal(t, deliveryURL, requesterPr.IllResponse.DeliveryInfo.ItemId)
		assert.Equal(t, string(iso18626.SentViaUrl), requesterPr.IllResponse.DeliveryInfo.SentVia.Text)
	}

	responseBytes = httpRequest(t, "GET", supplierPath+supplierParams, nil, http.StatusOK)
	var completedSupplierPr proapi.PatronRequest
	require.NoError(t, json.Unmarshal(responseBytes, &completedSupplierPr))
	assert.Equal(t, string(prservice.LenderStateCompleted), completedSupplierPr.State)
	assert.True(t, completedSupplierPr.TerminalState)

	// Verify the resolved label survives PostgreSQL persistence and API encoding.
	var completionEvent *oapi.Event
	require.True(t, test.WaitForPredicateToBeTrue(func() bool {
		responseBytes = httpRequest(t, "GET", requesterPath+"/events"+requesterParams, nil, http.StatusOK)
		var eventLog oapi.Events
		require.NoError(t, json.Unmarshal(responseBytes, &eventLog))
		for i := range eventLog.Items {
			event := &eventLog.Items[i]
			if event.EventName == string(events.EventNamePatronRequestMessage) &&
				event.ResultData != nil && event.ResultData.StateModelEvent == string(prservice.SupplierCompleted) {
				completionEvent = event
				return true
			}
		}
		return false
	}), "CopyCompleted should be logged with its state-model event label")
	assert.Equal(t, string(events.EventStatusSuccess), completionEvent.EventStatus)
	require.NotNil(t, completionEvent.ResultData.IncomingMessage)
	require.NotNil(t, completionEvent.ResultData.IncomingMessage.SupplyingAgencyMessage)
	assert.Equal(t, iso18626.TypeStatusCopyCompleted, completionEvent.ResultData.IncomingMessage.SupplyingAgencyMessage.StatusInfo.Status)
	require.NotNil(t, completionEvent.ResultData.OutgoingMessage)
	require.NotNil(t, completionEvent.ResultData.OutgoingMessage.SupplyingAgencyMessageConfirmation)
	assert.Equal(t, iso18626.TypeMessageStatusOK, completionEvent.ResultData.OutgoingMessage.SupplyingAgencyMessageConfirmation.ConfirmationHeader.MessageStatus)
}

// The broker does not relay local-supply messages back to the requester, so
// the local action's invoke-action event carries the audit label.
func TestLocalSupplyDocumentRecordsAuditLabelOnAction(t *testing.T) {
	requesterSymbol := "ISIL:REQ" + uuid.NewString()
	// Opaque requesters skip themselves as suppliers; local supply needs transparent mode.
	reqPeer := apptest.CreatePeerWithModeAndVendor(t, illRepo, requesterSymbol, adapter.MOCK_PEER_URL, string(common.BrokerModeTransparent), dirapi.CrossLink, dirapi.Entry{}, requesterSymbol)
	require.NotNil(t, reqPeer)

	request := iso18626.Request{
		BibliographicInfo: iso18626.BibliographicInfo{
			SupplierUniqueRecordId: "return-" + requesterSymbol + "::LOCAL-COPY",
			Title:                  "Local copy integration test",
		},
		ServiceInfo: &iso18626.ServiceInfo{ServiceType: iso18626.TypeServiceTypeCopy},
	}
	patron := "p1"
	requestBytes, err := json.Marshal(proapi.CreatePatronRequest{
		RequesterSymbol: &requesterSymbol,
		Patron:          &patron,
		IllRequest:      request,
	})
	require.NoError(t, err)

	responseBytes := httpRequest(t, "POST", basePath, requestBytes, http.StatusCreated)
	var requesterPr proapi.PatronRequest
	require.NoError(t, json.Unmarshal(responseBytes, &requesterPr))
	requesterPath := basePath + "/" + requesterPr.Id
	requesterParams := "?side=borrowing&symbol=" + requesterSymbol

	require.True(t, test.WaitForPredicateToBeTrue(func() bool {
		responseBytes = httpRequest(t, "GET", requesterPath+"/actions"+requesterParams, nil, http.StatusOK)
		return strings.Contains(string(responseBytes), `"name":"`+string(prservice.BorrowerActionSupplyDocument)+`"`)
	}), "timed out waiting for local supply-document action")

	actionParams := map[string]any{"deliveryUrl": "https://documents.example.org/local/" + requesterPr.Id}
	actionBytes, err := json.Marshal(proapi.ExecuteAction{
		Action:       string(prservice.BorrowerActionSupplyDocument),
		ActionParams: &actionParams,
	})
	require.NoError(t, err)
	var actionResult proapi.ActionResult
	require.True(t, test.WaitForPredicateToBeTrue(func() bool {
		responseBytes = httpRequest(t, "POST", requesterPath+"/action"+requesterParams, actionBytes, http.StatusOK)
		actionResult = proapi.ActionResult{}
		require.NoError(t, json.Unmarshal(responseBytes, &actionResult))
		return actionResult.Result != string(events.EventStatusError) ||
			actionResult.Message == nil || *actionResult.Message != "another invoke-action task in progress"
	}), "timed out waiting for supply-document to run without task conflict")
	require.Equal(t, string(events.EventStatusSuccess), actionResult.Result)

	responseBytes = httpRequest(t, "GET", requesterPath+requesterParams, nil, http.StatusOK)
	require.NoError(t, json.Unmarshal(responseBytes, &requesterPr))
	assert.Equal(t, string(prservice.BorrowerStateCompleted), requesterPr.State)

	var actionEvent *oapi.Event
	require.True(t, test.WaitForPredicateToBeTrue(func() bool {
		responseBytes = httpRequest(t, "GET", requesterPath+"/events"+requesterParams, nil, http.StatusOK)
		var eventLog oapi.Events
		require.NoError(t, json.Unmarshal(responseBytes, &eventLog))
		for i := range eventLog.Items {
			event := &eventLog.Items[i]
			if event.EventName == string(events.EventNameInvokeAction) &&
				event.ResultData != nil && event.ResultData.StateModelEvent == prservice.LocalSupplyCompleted {
				actionEvent = event
				return true
			}
		}
		return false
	}), "local supply-document should be logged with the completed-local audit label")
	assert.Equal(t, string(events.EventStatusSuccess), actionEvent.EventStatus)
}

func TestRejectRetry(t *testing.T) {
	requesterSymbol := "localISIL:REQ" + uuid.NewString()
	supplierSymbol := "ISIL:SUP" + uuid.NewString()

	lmsConfig := &dirapi.LmsConfig{
		FromAgency: "from-agency",
		Address:    ncipMockUrl,
	}
	reqPeer := apptest.CreatePeerWithModeAndVendor(t, illRepo, requesterSymbol, adapter.MOCK_PEER_URL, app.BROKER_MODE, dirapi.CrossLink,
		dirapi.Entry{
			LmsConfig: lmsConfig,
		}, requesterSymbol)
	assert.NotNil(t, reqPeer)
	supPeer := apptest.CreatePeer(t, illRepo, supplierSymbol, adapter.MOCK_PEER_URL)
	assert.NotNil(t, supPeer)

	// POST
	patron := "p1"
	request := iso18626.Request{
		BibliographicInfo: iso18626.BibliographicInfo{
			SupplierUniqueRecordId: "RETRY:NOTFOUNDASCITED",
		},
		ServiceInfo: &iso18626.ServiceInfo{
			ServiceLevel: &iso18626.TypeSchemeValuePair{
				Text: "Copy",
			},
			ServiceType: iso18626.TypeServiceTypeCopy,
		},
	}
	id := "REQ-" + strings.ToUpper(uuid.NewString())
	newPr := proapi.CreatePatronRequest{
		Id:              &id,
		RequesterSymbol: &requesterSymbol,
		Patron:          &patron,
		IllRequest:      request,
	}
	newPrBytes, err := json.Marshal(newPr)
	assert.NoError(t, err, "failed to marshal patron request")

	hres, respBytes := httpRequest2(t, "POST", basePath, newPrBytes, 201)
	// Check Location header
	location := hres.Header.Get("Location")
	assert.NotEmpty(t, location, "Location header should be set")
	assert.Equal(t, getLocalhostWithPort()+"/patron_requests/"+id, location)

	var foundPr proapi.PatronRequest
	err = json.Unmarshal(respBytes, &foundPr)
	assert.NoError(t, err, "failed to unmarshal patron request")

	assert.Equal(t, *newPr.Id, foundPr.Id)
	assert.True(t, foundPr.State != "")
	assert.Equal(t, proapi.PatronRequestSide(prservice.SideBorrowing), foundPr.Side)
	assert.Equal(t, *newPr.RequesterSymbol, *foundPr.RequesterSymbol)
	assert.Nil(t, foundPr.SupplierSymbol)
	assert.Equal(t, *newPr.Patron, *foundPr.Patron)
	assertPatronRequestIllRequest(t, foundPr.IllRequest, func(r iso18626.Request) {
		assert.Equal(t, "RETRY:NOTFOUNDASCITED", r.BibliographicInfo.SupplierUniqueRecordId)
		assert.Equal(t, *newPr.Id, r.Header.RequestingAgencyRequestId)
		assert.False(t, r.Header.Timestamp.IsZero())
	})
	assert.Equal(t, "send-request", *foundPr.LastAction)
	assert.Equal(t, "success", *foundPr.LastActionOutcome)
	assert.Equal(t, "SUCCESS", *foundPr.LastActionResult)
	assert.NotNil(t, foundPr.NotificationsLink)

	// GET list
	queryParams := "?side=borrowing&symbol=" + *foundPr.RequesterSymbol
	respBytes = httpRequest(t, "GET", basePath+queryParams, []byte{}, 200)
	var foundPrs proapi.PatronRequests
	err = json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err, "failed to unmarshal patron request")

	thisPrPath := basePath + "/" + *newPr.Id

	var pResult proapi.ActionResult

	respBytes = httpRequest(t, "GET", thisPrPath+queryParams, []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPr)
	assert.NoError(t, err, "failed to unmarshal patron request")
	assert.Equal(t, *newPr.Id, foundPr.Id)
	assert.Equal(t, "send-request", *foundPr.LastAction)
	assert.Equal(t, "success", *foundPr.LastActionOutcome)
	assert.Equal(t, "SUCCESS", *foundPr.LastActionResult)

	// Wait until we can see possible action reject-retry
	assert.True(t, test.WaitForPredicateToBeTrue(func() bool {
		respBytes = httpRequest(t, "GET", thisPrPath+"/actions"+queryParams, []byte{}, 200)
		return strings.Contains(string(respBytes), "\"name\":\"reject-retry\"")
	}), "reject-retry action did not appear in time")
	respBytes = httpRequest(t, "GET", thisPrPath+"/actions"+queryParams, []byte{}, 200)
	assert.Contains(t, string(respBytes), "\"name\":\"reject-retry\"")

	// POST blocking action
	action := proapi.ExecuteAction{
		Action: "reject-retry",
	}
	actionBytes, err := json.Marshal(action)
	assert.NoError(t, err, "failed to marshal patron request action")
	respBytes = httpRequest(t, "POST", thisPrPath+"/action"+queryParams, actionBytes, 200)
	err = json.Unmarshal(respBytes, &pResult)
	assert.NoError(t, err, "failed to unmarshal patron request action result")
	assert.Equal(t, "SUCCESS", pResult.Result)

	respBytes = httpRequest(t, "GET", thisPrPath+queryParams, []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPr)
	assert.NoError(t, err, "failed to unmarshal patron request")
	assert.Equal(t, *newPr.Id, foundPr.Id)
	assert.Equal(t, "reject-retry", *foundPr.LastAction)
	assert.Equal(t, "success", *foundPr.LastActionOutcome)
	assert.Equal(t, "SUCCESS", *foundPr.LastActionResult)

	// reject again - should fail as the request state it terminated
	respBytes = httpRequest(t, "POST", thisPrPath+"/action"+queryParams, actionBytes, 400)
	assert.Contains(t, string(respBytes), "Action reject-retry is not allowed for patron request")
}

func TestAcceptRetry(t *testing.T) {
	requesterSymbol := "localISIL:REQ" + uuid.NewString()
	supplierSymbol := "ISIL:SUP" + uuid.NewString()

	lmsConfig := &dirapi.LmsConfig{
		FromAgency: "from-agency",
		Address:    ncipMockUrl,
	}
	reqPeer := apptest.CreatePeerWithModeAndVendor(t, illRepo, requesterSymbol, adapter.MOCK_PEER_URL, app.BROKER_MODE, dirapi.CrossLink,
		dirapi.Entry{
			LmsConfig: lmsConfig,
		}, requesterSymbol)
	assert.NotNil(t, reqPeer)
	supPeer := apptest.CreatePeer(t, illRepo, supplierSymbol, adapter.MOCK_PEER_URL)
	assert.NotNil(t, supPeer)

	// POST
	patron := "p1"
	request := iso18626.Request{
		BibliographicInfo: iso18626.BibliographicInfo{
			SupplierUniqueRecordId: "RETRY:NOTFOUNDASCITED",
			BibliographicItemId: []iso18626.BibliographicItemId{
				{
					BibliographicItemIdentifierCode: iso18626.TypeSchemeValuePair{
						Text: "ISBN",
					},
					BibliographicItemIdentifier: "1234567890",
				},
			},
		},
		ServiceInfo: &iso18626.ServiceInfo{
			ServiceLevel: &iso18626.TypeSchemeValuePair{
				Text: "Copy",
			},
			ServiceType: iso18626.TypeServiceTypeCopy,
		},
	}
	id := "REQ-" + strings.ToUpper(uuid.NewString())
	newPr := proapi.CreatePatronRequest{
		Id:              &id,
		RequesterSymbol: &requesterSymbol,
		Patron:          &patron,
		IllRequest:      request,
	}
	newPrBytes, err := json.Marshal(newPr)
	assert.NoError(t, err, "failed to marshal patron request")

	hres, respBytes := httpRequest2(t, "POST", basePath, newPrBytes, 201)
	// Check Location header
	location := hres.Header.Get("Location")
	assert.NotEmpty(t, location, "Location header should be set")
	assert.Equal(t, getLocalhostWithPort()+"/patron_requests/"+id, location)

	var foundPr proapi.PatronRequest
	err = json.Unmarshal(respBytes, &foundPr)
	assert.NoError(t, err, "failed to unmarshal patron request")

	assert.Equal(t, id, foundPr.Id)
	assert.True(t, foundPr.State != "")
	assert.Equal(t, proapi.PatronRequestSide(prservice.SideBorrowing), foundPr.Side)
	assert.Equal(t, *newPr.RequesterSymbol, *foundPr.RequesterSymbol)
	assert.Nil(t, foundPr.SupplierSymbol)
	assert.Equal(t, *newPr.Patron, *foundPr.Patron)
	assertPatronRequestIllRequest(t, foundPr.IllRequest, func(r iso18626.Request) {
		assert.Equal(t, "RETRY:NOTFOUNDASCITED", r.BibliographicInfo.SupplierUniqueRecordId)
		assert.Equal(t, id, r.Header.RequestingAgencyRequestId)
		assert.False(t, r.Header.Timestamp.IsZero())
	})
	assert.Equal(t, "send-request", *foundPr.LastAction)
	assert.Equal(t, "success", *foundPr.LastActionOutcome)
	assert.Equal(t, "SUCCESS", *foundPr.LastActionResult)
	assert.NotNil(t, foundPr.NotificationsLink)

	// GET list
	queryParams := "?side=borrowing&symbol=" + *foundPr.RequesterSymbol
	respBytes = httpRequest(t, "GET", basePath+queryParams, []byte{}, 200)
	var foundPrs proapi.PatronRequests
	err = json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err, "failed to unmarshal patron request")

	thisPrPath := basePath + "/" + *newPr.Id

	respBytes = httpRequest(t, "GET", thisPrPath+queryParams, []byte{}, 200)
	foundPr = proapi.PatronRequest{}
	err = json.Unmarshal(respBytes, &foundPr)
	assert.NoError(t, err, "failed to unmarshal patron request")
	assert.Equal(t, *newPr.Id, foundPr.Id)
	assert.Equal(t, "send-request", *foundPr.LastAction)
	assert.Equal(t, "success", *foundPr.LastActionOutcome)
	assert.Equal(t, "SUCCESS", *foundPr.LastActionResult)

	// Wait until we can see possible action accept-retry
	assert.True(t, test.WaitForPredicateToBeTrue(func() bool {
		respBytes = httpRequest(t, "GET", thisPrPath+"/actions"+queryParams, []byte{}, 200)
		return strings.Contains(string(respBytes), "\"name\":\"accept-retry\"")
	}), "accept-retry action did not appear in time")
	respBytes = httpRequest(t, "GET", thisPrPath+"/actions"+queryParams, []byte{}, 200)
	assert.Contains(t, string(respBytes), "\"name\":\"accept-retry\"")

	// POST blocking action
	action := proapi.ExecuteAction{
		Action: "accept-retry",
	}
	actionBytes, err := json.Marshal(action)
	assert.NoError(t, err, "failed to marshal patron request action")
	respBytes = httpRequest(t, "POST", thisPrPath+"/action"+queryParams, actionBytes, 200)
	var pResult proapi.ActionResult
	err = json.Unmarshal(respBytes, &pResult)
	assert.NoError(t, err, "failed to unmarshal patron request action result")
	assert.Equal(t, "SUCCESS", pResult.Result)

	// check the original request is updated with retry info and new request is created
	respBytes = httpRequest(t, "GET", thisPrPath+queryParams, []byte{}, 200)
	foundPr = proapi.PatronRequest{}
	err = json.Unmarshal(respBytes, &foundPr)
	assert.NoError(t, err, "failed to unmarshal patron request")
	assert.Equal(t, *newPr.Id, foundPr.Id)
	assert.Equal(t, "accept-retry", *foundPr.LastAction)
	assert.Equal(t, "success", *foundPr.LastActionOutcome)
	assert.Equal(t, "SUCCESS", *foundPr.LastActionResult)
	assert.NotNil(t, foundPr.NextReqId, "got pr "+string(respBytes))
	assert.Nil(t, foundPr.PrevReqId, "got pr "+string(respBytes))
	assert.Equal(t, "123456789", foundPr.RetryBibInfo.SupplierUniqueRecordId)

	// accept again - should fail as the request state it terminated
	respBytes = httpRequest(t, "POST", thisPrPath+"/action"+queryParams, actionBytes, 400)
	assert.Contains(t, string(respBytes), "Action accept-retry is not allowed for patron request")

	// check cloned request
	newId := *foundPr.NextReqId
	assert.NotEqual(t, newId, id)
	_, requesterHridPrefix := common.SplitSymbolLenient(requesterSymbol)
	assert.True(t, strings.HasPrefix(newId, strings.ToUpper(requesterHridPrefix)+"-"), "retry request should use requester HRID, got %q", newId)

	thisPrPath = basePath + "/" + newId

	respBytes = httpRequest(t, "GET", thisPrPath+queryParams, []byte{}, 200)
	foundPr = proapi.PatronRequest{}
	err = json.Unmarshal(respBytes, &foundPr)
	assert.NoError(t, err, "failed to unmarshal patron request")
	assert.Equal(t, newId, foundPr.Id)
	assert.Equal(t, "send-request", *foundPr.LastAction)
	assert.Equal(t, "success", *foundPr.LastActionOutcome)
	assert.Equal(t, "SUCCESS", *foundPr.LastActionResult)
	assert.Equal(t, id, *foundPr.PrevReqId)
	assert.Nil(t, foundPr.NextReqId)
	assert.Nil(t, foundPr.RetryBibInfo)
	assert.Equal(t, "123456789", foundPr.IllRequest.BibliographicInfo.SupplierUniqueRecordId)
}

func TestPostPatronRequestRejectsInvalidIllRequest(t *testing.T) {
	requesterSymbol := "localISIL:REQ" + uuid.NewString()

	reqPeer := apptest.CreatePeerWithModeAndVendor(t, illRepo, requesterSymbol, adapter.MOCK_PEER_URL, app.BROKER_MODE, dirapi.CrossLink,
		dirapi.Entry{
			LmsConfig: &dirapi.LmsConfig{
				FromAgency: "from-agency",
				Address:    ncipMockUrl,
			},
		}, requesterSymbol)
	assert.NotNil(t, reqPeer)

	newPr := proapi.CreatePatronRequest{
		RequesterSymbol: &requesterSymbol,
		IllRequest: iso18626.Request{
			BibliographicInfo: iso18626.BibliographicInfo{
				Title: "Invalid request",
			},
			ServiceInfo: &iso18626.ServiceInfo{
				ServiceType: iso18626.TypeServiceType("Broken"),
			},
		},
	}
	newPrBytes, err := json.Marshal(newPr)
	assert.NoError(t, err, "failed to marshal patron request")

	respBytes := httpRequest(t, "POST", basePath, newPrBytes, 400)
	assert.Contains(t, string(respBytes), "invalid illRequest")
	assert.Contains(t, string(respBytes), "ServiceType")
}

func TestGetDefaultStateModel(t *testing.T) {
	respBytes := httpRequest(t, "GET", "/state_model/models/default", []byte{}, 200)
	var retrievedStateModel proapi.StateModel
	err := json.Unmarshal(respBytes, &retrievedStateModel)
	assert.NoError(t, err, "failed to unmarshal state model")
	defaultStateModel, _ := prservice.LoadStateModelByName("default")
	assert.Equal(t, defaultStateModel.Name, retrievedStateModel.Name)
	assert.Equal(t, defaultStateModel.Desc, retrievedStateModel.Desc)
	assert.Equal(t, len(defaultStateModel.States), len(retrievedStateModel.States))
}

func TestGetLegacyReturnablesStateModelAlias(t *testing.T) {
	respBytes := httpRequest(t, "GET", "/state_model/models/returnables", []byte{}, 200)
	var retrievedStateModel proapi.StateModel
	err := json.Unmarshal(respBytes, &retrievedStateModel)
	assert.NoError(t, err, "failed to unmarshal legacy state model alias")
	defaultStateModel, _ := prservice.LoadStateModelByName("default")
	assert.Equal(t, defaultStateModel.Name, retrievedStateModel.Name)
}

func TestGetStateModelCapabilities(t *testing.T) {
	respBytes := httpRequest(t, "GET", "/state_model/capabilities", []byte{}, 200)
	var capabilities proapi.StateModelCapabilities
	err := json.Unmarshal(respBytes, &capabilities)
	assert.NoError(t, err, "failed to unmarshal state model capabilities")
	assert.True(t, slices.Contains(capabilities.RequesterStates, string(prservice.BorrowerStateValidated)))
	assert.True(t, slices.Contains(capabilities.SupplierMessageEvents, string(prservice.SupplierWillSupply)))
	assert.True(t, slices.Contains(capabilities.RequesterMessageEvents, string(prservice.RequesterCancelRequest)))
	assert.True(t, slices.Contains(capabilities.RequesterMessageEvents, string(prservice.RequesterReceived)))
	assert.True(t, slices.Contains(capabilities.SupplierMessageEvents, string(prservice.SupplierCancelRejected)))
	skipPatronValidationIndex := slices.IndexFunc(capabilities.RequesterActions, func(action proapi.ActionCapability) bool {
		return action.Name == string(prservice.BorrowerActionSkipPatronValidation)
	})
	if assert.NotEqual(t, -1, skipPatronValidationIndex, "skip-patron-validation capability not found") {
		skipPatronValidation := capabilities.RequesterActions[skipPatronValidationIndex]
		if assert.NotNil(t, skipPatronValidation.Kind) {
			assert.Equal(t, proapi.Transition, *skipPatronValidation.Kind)
		}
	}
}

func TestLendingItemLocations(t *testing.T) {
	ctx := common.CreateExtCtxWithArgs(t.Context(), nil)
	supplierSymbol := "ISIL:SUP-" + uuid.NewString()
	prID := uuid.NewString()
	createdAt := pgtype.Timestamp{Time: time.Now(), Valid: true}
	_, err := prRepo.CreatePatronRequest(ctx, pr_db.CreatePatronRequestParams{
		ID:             prID,
		CreatedAt:      createdAt,
		Side:           prservice.SideLending,
		SupplierSymbol: pgtype.Text{String: supplierSymbol, Valid: true},
		State:          prservice.LenderStateWillSupply,
		Language:       "english",
		Items:          []pr_db.PrItem{},
	})
	require.NoError(t, err)
	itemID := uuid.NewString()
	location, shelvingLocation := "NORTHTOWN", "AV"
	_, err = prRepo.SaveItem(ctx, pr_db.SaveItemParams{
		ID:               itemID,
		PrID:             prID,
		Barcode:          "32085030036027",
		CreatedAt:        createdAt,
		Location:         pgtype.Text{String: location, Valid: true},
		ShelvingLocation: pgtype.Text{String: shelvingLocation, Valid: true},
	})
	require.NoError(t, err)

	query := "?side=lending&symbol=" + url.QueryEscape(supplierSymbol)
	prPath := basePath + "/" + prID
	var requests proapi.PatronRequests
	require.NoError(t, json.Unmarshal(httpRequest(t, "GET", basePath+query, nil, 200), &requests))
	require.Len(t, requests.Items, 1)
	require.Equal(t, prID, requests.Items[0].Id)
	require.NotNil(t, requests.Items[0].Items)
	var request proapi.PatronRequest
	require.NoError(t, json.Unmarshal(httpRequest(t, "GET", prPath+query, nil, 200), &request))
	require.NotNil(t, request.Items)
	var items proapi.PrItems
	require.NoError(t, json.Unmarshal(httpRequest(t, "GET", prPath+"/items"+query, nil, 200), &items))

	for _, response := range [][]proapi.PrItem{*requests.Items[0].Items, *request.Items, items.Items} {
		require.Len(t, response, 1)
		item := response[0]
		assert.Equal(t, itemID, item.Id)
		assert.Equal(t, &location, item.Location)
		assert.Equal(t, &shelvingLocation, item.ShelvingLocation)
	}
}

func TestServerChoice(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	prId := uuid.NewString()
	_, err := prRepo.CreatePatronRequest(appCtx, pr_db.CreatePatronRequestParams{
		ID: prId,
		CreatedAt: pgtype.Timestamp{
			Time:  time.Now(),
			Valid: true,
		},
		Side: prservice.SideBorrowing,
		RequesterSymbol: pgtype.Text{
			String: "ISIL:REQ",
			Valid:  true,
		},
		State:    prservice.BorrowerStateValidated,
		Language: "english",
		RequesterReqID: pgtype.Text{
			String: "REQ-123",
			Valid:  true,
		},
		Patron: pgtype.Text{
			String: "P456",
			Valid:  true,
		},
		IllRequest: iso18626.Request{
			BibliographicInfo: iso18626.BibliographicInfo{
				Title:  "Do Androids Dream of Electric Sheep?",
				Author: "Ray Bradbury",
			},
			PatronInfo: &iso18626.PatronInfo{
				GivenName: "John",
				Surname:   "Doe",
				PatronId:  "PP-789",
			},
		},
		Items:         []pr_db.PrItem{},
		TerminalState: false,
	})
	assert.NoError(t, err)
	itemId := uuid.NewString()
	_, err = prRepo.SaveItem(appCtx, pr_db.SaveItemParams{
		ID:      itemId,
		PrID:    prId,
		Barcode: "BAR-321",
		CallNumber: pgtype.Text{
			String: "CAL-321",
			Valid:  true,
		},
		ItemID: pgtype.Text{
			String: "ITEM-321",
			Valid:  true,
		},
		CreatedAt: pgtype.Timestamp{
			Time:  time.Now(),
			Valid: true,
		},
	})
	assert.NoError(t, err)

	respBytes := httpRequest(t, "GET", basePath+"?symbol=ISIL:REQ&side=borrowing&cql=cql.serverChoice%20all%20%22REQ-123%20P456%20Dream%20Ray%20Bradbury%20BAR-321%20CAL-321%20ITEM-321%22", []byte{}, 200)
	var foundPrs proapi.PatronRequests
	err = json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err)
	assert.Equal(t, int64(1), foundPrs.About.Count)
	assert.Equal(t, prId, foundPrs.Items[0].Id)

	respBytes = httpRequest(t, "GET", basePath+"?symbol=ISIL:REQ&side=borrowing&cql=cql.serverChoice%20all%20%22REQ-123%20P456%20ddream%20Ray%20Bradbury%20BAR-321%20CAL-321%20ITEM-321%22", []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err)
	assert.Equal(t, int64(0), foundPrs.About.Count)
}

func TestItemLocationCQL(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	tag := uuid.NewString()
	supSymbol := "ISIL:SUP-" + tag
	type itemLoc struct{ location, shelving, callNumber string }
	create := func(items ...itemLoc) string {
		prId := uuid.NewString()
		_, err := prRepo.CreatePatronRequest(appCtx, pr_db.CreatePatronRequestParams{
			ID:             prId,
			CreatedAt:      pgtype.Timestamp{Time: time.Now(), Valid: true},
			Side:           prservice.SideLending,
			SupplierSymbol: pgtype.Text{String: supSymbol, Valid: true},
			State:          prservice.LenderStateValidated,
			Language:       "english",
			IllRequest:     iso18626.Request{},
			Items:          []pr_db.PrItem{},
		})
		require.NoError(t, err)
		for _, it := range items {
			_, err = prRepo.SaveItem(appCtx, pr_db.SaveItemParams{
				ID:               uuid.NewString(),
				PrID:             prId,
				Barcode:          uuid.NewString(),
				Location:         pgtype.Text{String: it.location, Valid: it.location != ""},
				ShelvingLocation: pgtype.Text{String: it.shelving, Valid: it.shelving != ""},
				CallNumber:       pgtype.Text{String: it.callNumber, Valid: it.callNumber != ""},
				CreatedAt:        pgtype.Timestamp{Time: time.Now(), Valid: true},
			})
			require.NoError(t, err)
		}
		return prId
	}
	pick := func(code string) string { return code + "-" + tag }
	// For every sort key, b falls between a's two values. Using the maximum would reverse their order.
	a := create(itemLoc{pick("Zulu"), pick("Stack-Z"), "Z-9"}, itemLoc{pick("alpha"), pick("Stack-A"), "A-1"})
	b := create(itemLoc{pick("Gamma"), pick("Stack-M"), "M-5"})
	none := create()

	list := func(cql string) []string {
		var found proapi.PatronRequests
		respBytes := httpRequest(t, "GET", basePath+"?symbol="+url.QueryEscape(supSymbol)+"&side=lending&cql="+url.QueryEscape(cql), nil, 200)
		require.NoError(t, json.Unmarshal(respBytes, &found))
		ids := []string{}
		for _, pr := range found.Items {
			ids = append(ids, pr.Id)
		}
		return ids
	}

	// Without wildcards, the entire code must match, ignoring case.
	assert.Equal(t, []string{b}, list("pick_location_code="+strings.ToLower(pick("GAMMA"))))
	assert.ElementsMatch(t, []string{a}, list("pick_location_code="+pick("ZULU")))
	assert.Empty(t, list("pick_location_code=Gam-"+tag))
	assert.ElementsMatch(t, []string{a, b}, list("pick_location_code=*-"+tag))
	assert.Equal(t, []string{a}, list("pick_location_code=alp*"))
	assert.Equal(t, []string{b}, list("shelving_location="+strings.ToUpper(pick("stack-m"))))
	assert.Equal(t, []string{a}, list("shelving_location=stack-a*"))

	// Descending order reverses the sort but still uses each request's minimum value.
	assert.Equal(t, []string{a, b, none}, list("cql.allRecords=1 sortby pick_location_code"))
	assert.Equal(t, []string{none, b, a}, list("cql.allRecords=1 sortby pick_location_code/sort.descending"))
	assert.Equal(t, []string{a, b, none}, list("cql.allRecords=1 sortby shelving_location"))
	assert.Equal(t, []string{a, b, none}, list("cql.allRecords=1 sortby call_number"))
	assert.Equal(t, []string{none, b, a}, list("cql.allRecords=1 sortby call_number/sort.descending"))
}

func TestPickLocationList(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	tag := uuid.NewString()
	supSymbol := "ISIL:SUP-" + tag
	component := func(typ dirapi.AddressComponentType, value string) dirapi.AddressComponent {
		return dirapi.AddressComponent{Type: typ, Value: value}
	}
	defaultAddress := dirapi.Address{Type: dirapi.AddressTypeDefault, AddressComponents: &[]dirapi.AddressComponent{
		component(dirapi.AddressComponentTypeThoroughfare, "2 High Street"),
		component(dirapi.AddressComponentTypeLocality, "Oxford"),
	}}
	cache := func(name string, addresses ...dirapi.Address) uuid.UUID {
		id := uuid.New()
		_, err := illRepo.CacheDirectoryEntry(appCtx, adapter.DirectoryEntry{
			Name:       name,
			CustomData: dirapi.Entry{Id: &id, Name: name, Addresses: &addresses},
		})
		require.NoError(t, err)
		return id
	}
	northName := "North " + tag
	sameName := "Same " + tag
	north := cache(northName,
		dirapi.Address{Type: dirapi.AddressTypeShipping, AddressComponents: &[]dirapi.AddressComponent{
			component(dirapi.AddressComponentTypeThoroughfare, "1 Dock Road"),
			component(dirapi.AddressComponentTypeLocality, "Portsmouth"),
		}},
		defaultAddress)
	emptyShipping := cache(sameName, dirapi.Address{Type: dirapi.AddressTypeShipping, AddressComponents: &[]dirapi.AddressComponent{}}, defaultAddress)
	defaultOnly := cache(sameName, defaultAddress)
	noPeer := uuid.New()

	create := func(pickLocation *uuid.UUID) string {
		prId := uuid.NewString()
		params := pr_db.CreatePatronRequestParams{
			ID:             prId,
			CreatedAt:      pgtype.Timestamp{Time: time.Now(), Valid: true},
			Side:           prservice.SideLending,
			SupplierSymbol: pgtype.Text{String: supSymbol, Valid: true},
			State:          prservice.LenderStateValidated,
			Language:       "english",
			IllRequest:     iso18626.Request{},
			Items:          []pr_db.PrItem{},
		}
		if pickLocation != nil {
			params.SupplierPickLocationID = pgtype.UUID{Bytes: *pickLocation, Valid: true}
		}
		_, err := prRepo.CreatePatronRequest(appCtx, params)
		require.NoError(t, err)
		return prId
	}
	northA := create(&north)
	northB := create(&north)
	viaDefault := create(&emptyShipping)
	viaDefaultOnly := create(&defaultOnly)
	orphan := create(&noPeer)
	unmapped := create(nil)

	list := func(cql string, facets string) proapi.PatronRequests {
		var found proapi.PatronRequests
		query := "?symbol=" + url.QueryEscape(supSymbol) + "&side=lending&cql=" + url.QueryEscape(cql)
		if facets != "" {
			query += "&facets=" + facets
		}
		require.NoError(t, json.Unmarshal(httpRequest(t, "GET", basePath+query, nil, 200), &found))
		return found
	}
	ids := func(prs proapi.PatronRequests) []string {
		result := []string{}
		for _, pr := range prs.Items {
			result = append(result, pr.Id)
		}
		return result
	}
	byId := map[string]proapi.PatronRequest{}
	for _, pr := range list("cql.allRecords=1", "").Items {
		byId[pr.Id] = pr
	}
	require.Len(t, byId, 6)

	// Use the Default address when Shipping is empty or missing.
	shipping := "1 Dock Road, Portsmouth"
	fallback := "2 High Street, Oxford"
	for _, tc := range []struct {
		id, name, address string
	}{
		{northA, northName, shipping},
		{viaDefault, sameName, fallback},
		{viaDefaultOnly, sameName, fallback},
	} {
		assert.Equal(t, &tc.name, byId[tc.id].PickLocationName, tc.id)
		assert.Equal(t, &tc.address, byId[tc.id].PickLocationAddress, tc.id)
	}
	var single proapi.PatronRequest
	require.NoError(t, json.Unmarshal(httpRequest(t, "GET", basePath+"/"+northA+"?symbol="+url.QueryEscape(supSymbol), nil, 200), &single))
	assert.Equal(t, &northName, single.PickLocationName)
	assert.Equal(t, &shipping, single.PickLocationAddress)

	// The pick location ID survives a cache miss. Only the name and address depend on the cache.
	assert.Nil(t, byId[unmapped].SupplierPickLocationId)
	assert.Nil(t, byId[unmapped].PickLocationName)
	assert.Nil(t, byId[unmapped].PickLocationAddress)
	assert.Equal(t, &noPeer, byId[orphan].SupplierPickLocationId)
	assert.Nil(t, byId[orphan].PickLocationName)
	assert.Nil(t, byId[orphan].PickLocationAddress)

	assert.ElementsMatch(t, []string{northA, northB}, ids(list("pick_location_id="+north.String(), "")))
	assert.Equal(t, []string{orphan}, ids(list("pick_location_id="+noPeer.String(), "")))
	assert.ElementsMatch(t, []string{northA, northB}, ids(list("pick_location_name="+strings.ToLower(northName[:8])+"*", "")))
	assert.ElementsMatch(t, []string{viaDefault, viaDefaultOnly}, ids(list("pick_location_name=\""+sameName+"\"", "")))

	// An empty search term tests for the presence of an ID, even if the cache has no entry.
	assert.ElementsMatch(t, []string{northA, northB, viaDefault, viaDefaultOnly, orphan}, ids(list(`pick_location_id=""`, "")))
	assert.Equal(t, []string{unmapped}, ids(list(`cql.allRecords=1 not pick_location_id=""`, "")))

	names := func(prs proapi.PatronRequests) []string {
		result := []string{}
		for _, pr := range prs.Items {
			name := ""
			if pr.PickLocationName != nil {
				name = *pr.PickLocationName
			}
			result = append(result, name)
		}
		return result
	}
	assert.Equal(t, []string{northName, northName, sameName, sameName, "", ""},
		names(list("cql.allRecords=1 sortby pick_location_name", "")))
	assert.Equal(t, []string{"", "", sameName, sameName, northName, northName},
		names(list("cql.allRecords=1 sortby pick_location_name/sort.descending", "")))

	// Group by ID so locations with the same name stay separate. Omit requests without an ID.
	found := list("cql.allRecords=1", "pick_location_id")
	require.NotNil(t, found.About.Facets)
	require.Len(t, *found.About.Facets, 1)
	facet := (*found.About.Facets)[0]
	assert.Equal(t, "pick_location_id", facet.Name)
	buckets := map[string]proapi.FacetResultValue{}
	for _, value := range facet.Values {
		buckets[value.Value] = value
	}
	require.Len(t, buckets, 4)
	for _, tc := range []struct {
		id    uuid.UUID
		label *string
		count int64
	}{
		{north, &northName, 2},
		{emptyShipping, &sameName, 1},
		{defaultOnly, &sameName, 1},
		{noPeer, nil, 1},
	} {
		assert.Equal(t, tc.label, buckets[tc.id.String()].Label, tc.id)
		assert.Equal(t, tc.count, buckets[tc.id.String()].Count, tc.id)
	}
}

func TestRequesterSupplierNameCQL(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	reqSymbol := "ISIL:REQ-" + uuid.NewString()
	reqName := strings.Replace(reqSymbol, "ISIL:", "NAME:", 1)
	supSymbol := "ISIL:SUP-" + uuid.NewString()
	supName := strings.Replace(supSymbol, "ISIL:", "NAME:", 1)

	// CreatePeerWithModeAndVendor registers the symbol record (reqSymbol/supSymbol) and sets
	// peer.Name to the provided name, so requester_name / supplier_name resolve via the view JOIN.
	apptest.CreatePeerWithModeAndVendor(t, illRepo, reqSymbol, adapter.MOCK_PEER_URL, app.BROKER_MODE, dirapi.ReShare, dirapi.Entry{}, reqName)
	apptest.CreatePeerWithModeAndVendor(t, illRepo, supSymbol, adapter.MOCK_PEER_URL, app.BROKER_MODE, dirapi.ReShare, dirapi.Entry{}, supName)

	prId := uuid.NewString()
	_, err := prRepo.CreatePatronRequest(appCtx, pr_db.CreatePatronRequestParams{
		ID:              prId,
		CreatedAt:       pgtype.Timestamp{Time: time.Now(), Valid: true},
		Side:            prservice.SideBorrowing,
		RequesterSymbol: pgtype.Text{String: reqSymbol, Valid: true},
		SupplierSymbol:  pgtype.Text{String: supSymbol, Valid: true},
		State:           prservice.BorrowerStateValidated,
		Language:        "english",
		IllRequest:      iso18626.Request{},
		Items:           []pr_db.PrItem{},
		TerminalState:   false,
	})
	assert.NoError(t, err)

	var foundPrs proapi.PatronRequests

	// requester_name matches → 1 result
	respBytes := httpRequest(t, "GET", basePath+"?cql=requester_name%3D"+url.QueryEscape(reqName), []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err)
	assert.Equal(t, int64(1), foundPrs.About.Count)
	assert.Equal(t, prId, foundPrs.Items[0].Id)

	// requester_name no match → 0 results
	respBytes = httpRequest(t, "GET", basePath+"?cql=requester_name%3DNoSuchLibrary", []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err)
	assert.Equal(t, int64(0), foundPrs.About.Count)

	// supplier_name matches → 1 result
	respBytes = httpRequest(t, "GET", basePath+"?cql=supplier_name%3D"+url.QueryEscape(supName), []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err)
	assert.Equal(t, int64(1), foundPrs.About.Count)
	assert.Equal(t, prId, foundPrs.Items[0].Id)

	// Use WithLikeOps mask → 1 result
	prefixLen := 10
	if len(supName) < prefixLen {
		prefixLen = len(supName)
	}
	prefix := supName[:prefixLen] + "*"
	respBytes = httpRequest(t, "GET", basePath+"?cql=supplier_name%3D"+url.QueryEscape(prefix), []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err)
	assert.Equal(t, int64(1), foundPrs.About.Count)
	assert.Equal(t, prId, foundPrs.Items[0].Id)

	// Use lowercase → 1 result
	lower := strings.ToLower(supName)
	respBytes = httpRequest(t, "GET", basePath+"?cql=supplier_name%3D"+url.QueryEscape(lower), []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err)
	assert.Equal(t, int64(1), foundPrs.About.Count)
	assert.Equal(t, prId, foundPrs.Items[0].Id)

	// supplier_name no match → 0 results
	respBytes = httpRequest(t, "GET", basePath+"?cql=supplier_name%3DNoSuchLibrary", []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err)
	assert.Equal(t, int64(0), foundPrs.About.Count)

	// get requester_symbol and supplier_symbol facets → 1 result, 2 facets;
	// each value carries the symbol as Value and the peer name as Label.
	respBytes = httpRequest(t, "GET", basePath+"?cql=requester_name%3D"+url.QueryEscape(reqName)+
		"&facets=requester_symbol,supplier_symbol", []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err)
	assert.Equal(t, int64(1), foundPrs.About.Count)
	assert.Equal(t, prId, foundPrs.Items[0].Id)

	require.NotNil(t, foundPrs.About.Facets)
	require.Len(t, *foundPrs.About.Facets, 2)
	assert.Equal(t, "requester_symbol", (*foundPrs.About.Facets)[0].Name)
	require.Len(t, (*foundPrs.About.Facets)[0].Values, 1)
	assert.Equal(t, reqSymbol, (*foundPrs.About.Facets)[0].Values[0].Value)
	require.NotNil(t, (*foundPrs.About.Facets)[0].Values[0].Label)
	assert.Equal(t, reqName, *(*foundPrs.About.Facets)[0].Values[0].Label)
	assert.Equal(t, int64(1), (*foundPrs.About.Facets)[0].Values[0].Count)
	assert.Equal(t, "supplier_symbol", (*foundPrs.About.Facets)[1].Name)
	require.Len(t, (*foundPrs.About.Facets)[1].Values, 1)
	assert.Equal(t, supSymbol, (*foundPrs.About.Facets)[1].Values[0].Value)
	require.NotNil(t, (*foundPrs.About.Facets)[1].Values[0].Label)
	assert.Equal(t, supName, *(*foundPrs.About.Facets)[1].Values[0].Label)
	assert.Equal(t, int64(1), (*foundPrs.About.Facets)[1].Values[0].Count)
}

func httpRequest2(t *testing.T, method string, uriPath string, reqbytes []byte, expectStatus int) (*http.Response, []byte) {
	client := http.DefaultClient
	hreq, err := http.NewRequest(method, getLocalhostWithPort()+uriPath, bytes.NewBuffer(reqbytes))
	assert.NoError(t, err)
	hreq.Header.Set("X-Okapi-Tenant", "testlib")

	if method == "POST" || method == "PUT" {
		hreq.Header.Set("Content-Type", "application/json")
	}
	hres, err := client.Do(hreq)
	assert.NoError(t, err)
	defer hres.Body.Close()
	body, err := io.ReadAll(hres.Body)
	assert.Equal(t, expectStatus, hres.StatusCode, string(body))
	assert.NoError(t, err)
	return hres, body
}

func httpRequest(t *testing.T, method string, uriPath string, reqbytes []byte, expectStatus int) []byte {
	_, respBytes := httpRequest2(t, method, uriPath, reqbytes, expectStatus)
	return respBytes
}

func getLocalhostWithPort() string {
	return "http://localhost:" + strconv.Itoa(app.HTTP_PORT)
}

func TestFacetsOK(t *testing.T) {
	requesterSymbols := []string{"ISIL:REQ" + uuid.NewString(), "ISIL:REQ" + uuid.NewString()}

	for _, requesterSymbol := range requesterSymbols {
		reqPeer := apptest.CreatePeerWithModeAndVendor(t, illRepo, requesterSymbol, adapter.MOCK_PEER_URL, app.BROKER_MODE, dirapi.CrossLink,
			dirapi.Entry{
				LmsConfig: &dirapi.LmsConfig{
					FromAgency: "from-agency",
					Address:    ncipMockUrl,
				},
			}, requesterSymbol)
		assert.NotNil(t, reqPeer)
	}

	for i := 0; i < 10; i++ {
		serviceType := "Copy"
		if i%2 == 0 {
			serviceType = "Loan"
		}
		j := 0
		if i >= 7 {
			j = 1
		}
		// POST
		patron := "p1"
		request := iso18626.Request{
			ServiceInfo: &iso18626.ServiceInfo{
				ServiceType: iso18626.TypeServiceType(serviceType),
			},
			BibliographicInfo: iso18626.BibliographicInfo{
				SupplierUniqueRecordId: uuid.NewString(),
				Title:                  "Facets title " + strconv.Itoa(i),
			},
		}
		newPr := proapi.CreatePatronRequest{
			RequesterSymbol: &requesterSymbols[j],
			Patron:          &patron,
			IllRequest:      request,
		}
		newPrBytes, err := json.Marshal(newPr)
		assert.NoError(t, err, "failed to marshal patron request")

		respBytes := httpRequest(t, "POST", basePath, newPrBytes, 201)

		var foundPr proapi.PatronRequest
		err = json.Unmarshal(respBytes, &foundPr)
		assert.NoError(t, err, "failed to unmarshal patron request")
	}

	var foundPrs proapi.PatronRequests
	respBytes := httpRequest(t, "GET", basePath+"?cql=title%3Dfacets%20title&offset=0&limit=1", []byte{}, 200)
	err := json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err)
	assert.Equal(t, int64(10), foundPrs.About.Count)
	assert.Len(t, foundPrs.Items, 1)
	assert.Nil(t, foundPrs.About.Facets)

	httpRequest(t, "GET", basePath+"?cql=title%3Dfacets%20title&offset=0&limit=1&facets=", []byte{}, 400)

	respBytes = httpRequest(t, "GET", basePath+"?facets=requester_symbol&cql=service_type%3DCopy+and+title%3Dfacets%20title&offset=0&limit=0", []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err)
	assert.Equal(t, int64(5), foundPrs.About.Count)
	assert.Len(t, foundPrs.Items, 0)
	require.NotNil(t, foundPrs.About.Facets)
	require.Len(t, *foundPrs.About.Facets, 1)
	assert.Equal(t, "requester_symbol", (*foundPrs.About.Facets)[0].Name)
	require.Len(t, (*foundPrs.About.Facets)[0].Values, 2)
	assert.Equal(t, requesterSymbols[0], (*foundPrs.About.Facets)[0].Values[0].Value)
	require.NotNil(t, (*foundPrs.About.Facets)[0].Values[0].Label)
	assert.Equal(t, requesterSymbols[0], *(*foundPrs.About.Facets)[0].Values[0].Label)
	assert.Equal(t, int64(3), (*foundPrs.About.Facets)[0].Values[0].Count)
	assert.Equal(t, requesterSymbols[1], (*foundPrs.About.Facets)[0].Values[1].Value)
	require.NotNil(t, (*foundPrs.About.Facets)[0].Values[1].Label)
	assert.Equal(t, requesterSymbols[1], *(*foundPrs.About.Facets)[0].Values[1].Label)
	assert.Equal(t, int64(2), (*foundPrs.About.Facets)[0].Values[1].Count)

	respBytes = httpRequest(t, "GET", basePath+"?facets=requester_symbol&cql=title%3Dfacets%20title&offset=0&limit=0", []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err)
	assert.Equal(t, int64(10), foundPrs.About.Count)
	assert.Len(t, foundPrs.Items, 0)
	require.NotNil(t, foundPrs.About.Facets)
	require.Len(t, *foundPrs.About.Facets, 1)
	assert.Equal(t, "requester_symbol", (*foundPrs.About.Facets)[0].Name)
	require.Len(t, (*foundPrs.About.Facets)[0].Values, 2)
	assert.Equal(t, requesterSymbols[0], (*foundPrs.About.Facets)[0].Values[0].Value)
	require.NotNil(t, (*foundPrs.About.Facets)[0].Values[0].Label)
	assert.Equal(t, requesterSymbols[0], *(*foundPrs.About.Facets)[0].Values[0].Label)
	assert.Equal(t, int64(7), (*foundPrs.About.Facets)[0].Values[0].Count)
	assert.Equal(t, requesterSymbols[1], (*foundPrs.About.Facets)[0].Values[1].Value)
	require.NotNil(t, (*foundPrs.About.Facets)[0].Values[1].Label)
	assert.Equal(t, requesterSymbols[1], *(*foundPrs.About.Facets)[0].Values[1].Label)
	assert.Equal(t, int64(3), (*foundPrs.About.Facets)[0].Values[1].Count)

	respBytes = httpRequest(t, "GET", basePath+"?facets=requester_symbol%2Csupplier_symbol&cql=title%3Dfacets%20title&offset=0&limit=0", []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err)
	assert.Equal(t, int64(10), foundPrs.About.Count)
	assert.Len(t, foundPrs.Items, 0)
	require.NotNil(t, foundPrs.About.Facets)
	require.Len(t, *foundPrs.About.Facets, 2)
	assert.Equal(t, "requester_symbol", (*foundPrs.About.Facets)[0].Name)
	require.Len(t, (*foundPrs.About.Facets)[0].Values, 2)
	assert.Equal(t, requesterSymbols[0], (*foundPrs.About.Facets)[0].Values[0].Value)
	require.NotNil(t, (*foundPrs.About.Facets)[0].Values[0].Label)
	assert.Equal(t, requesterSymbols[0], *(*foundPrs.About.Facets)[0].Values[0].Label)
	assert.Equal(t, int64(7), (*foundPrs.About.Facets)[0].Values[0].Count)
	assert.Equal(t, requesterSymbols[1], (*foundPrs.About.Facets)[0].Values[1].Value)
	require.NotNil(t, (*foundPrs.About.Facets)[0].Values[1].Label)
	assert.Equal(t, requesterSymbols[1], *(*foundPrs.About.Facets)[0].Values[1].Label)
	assert.Equal(t, int64(3), (*foundPrs.About.Facets)[0].Values[1].Count)
	assert.Equal(t, "supplier_symbol", (*foundPrs.About.Facets)[1].Name)
	if len((*foundPrs.About.Facets)[1].Values) == 1 {
		assert.Equal(t, "ISIL:BROKER", (*foundPrs.About.Facets)[1].Values[0].Value) // if sent and received by supplier
	} else {
		assert.Empty(t, (*foundPrs.About.Facets)[1].Values) // if not received by supplier yet
	}

	// supplier_symbol values may be empty until the supplier-side request has been created/processed

	// omit CQL (all records), we might get more results than in earlier tests
	respBytes = httpRequest(t, "GET", basePath+"?facets=requester_symbol%2Csupplier_symbol&offset=0&limit=0", []byte{}, 200)
	err = json.Unmarshal(respBytes, &foundPrs)
	assert.NoError(t, err)
	assert.GreaterOrEqual(t, foundPrs.About.Count, int64(10))
	assert.Len(t, foundPrs.Items, 0)
	require.NotNil(t, foundPrs.About.Facets)
	assert.GreaterOrEqual(t, len(*foundPrs.About.Facets), 2)
}

func TestFacetsUnknownField(t *testing.T) {
	respBytes := httpRequest(t, "GET", basePath+"?facets=nosuch", []byte{}, 400)
	assert.Contains(t, string(respBytes), "parameter \\\"facets\\\" in query")
}

func TestFacetsEmptyField(t *testing.T) {
	respBytes := httpRequest(t, "GET", basePath+"?facets=", []byte{}, 400)
	assert.Contains(t, string(respBytes), "parameter \\\"facets\\\" in query")
}

func TestCRUDTemplate(t *testing.T) {
	symbol := "ISIL:TMPL" + uuid.NewString()
	apptest.CreatePeerWithModeAndVendor(t, illRepo, symbol, adapter.MOCK_PEER_URL, app.BROKER_MODE, dirapi.CrossLink, dirapi.Entry{}, symbol)

	templatePath := "/templates"
	queryParams := "?symbol=" + url.QueryEscape(symbol)

	// POST – create a template
	audience := proapi.TemplateAudiencePatron
	subject := "Your ILL request {{.Title}} is ready"
	newTemplate := proapi.CreateTemplate{
		Title:       "Ready notification",
		Purpose:     proapi.Email,
		ContentType: proapi.Text,
		Audience:    &audience,
		Subject:     &subject,
		Labels:      []string{"borrower-loaned"},
		Body:        "Dear {{.PatronName}}, your item {{.Title}} has arrived.",
	}
	newTemplateBytes, err := json.Marshal(newTemplate)
	assert.NoError(t, err)

	respBytes := httpRequest(t, "POST", templatePath+queryParams, newTemplateBytes, 201)
	var createdTemplate proapi.Template
	err = json.Unmarshal(respBytes, &createdTemplate)
	assert.NoError(t, err)
	assert.NotEmpty(t, createdTemplate.Id)
	assert.Equal(t, newTemplate.Title, createdTemplate.Title)
	assert.Equal(t, newTemplate.Purpose, createdTemplate.Purpose)
	assert.Equal(t, newTemplate.ContentType, createdTemplate.ContentType)
	assert.Equal(t, audience, *createdTemplate.Audience)
	assert.Equal(t, subject, *createdTemplate.Subject)
	assert.Equal(t, newTemplate.Labels, createdTemplate.Labels)
	assert.Equal(t, newTemplate.Body, createdTemplate.Body)
	assert.False(t, createdTemplate.CreatedAt.IsZero())
	if assert.NotNil(t, createdTemplate.UpdatedAt) {
		assert.Equal(t, createdTemplate.CreatedAt, *createdTemplate.UpdatedAt)
	}

	templateId := createdTemplate.Id
	thisTemplatePath := templatePath + "/" + templateId

	// GET list – template appears in list for correct symbol
	respBytes = httpRequest(t, "GET", templatePath+queryParams, []byte{}, 200)
	var templates proapi.Templates
	err = json.Unmarshal(respBytes, &templates)
	assert.NoError(t, err)
	assert.Equal(t, int64(1), templates.About.Count)
	assert.Len(t, templates.Items, 1)
	assert.Equal(t, templateId, templates.Items[0].Id)

	// GET list – template is NOT visible for a different symbol
	otherSymbol := "ISIL:OTHER" + uuid.NewString()
	apptest.CreatePeerWithModeAndVendor(t, illRepo, otherSymbol, adapter.MOCK_PEER_URL, app.BROKER_MODE, dirapi.CrossLink, dirapi.Entry{}, otherSymbol)
	respBytes = httpRequest(t, "GET", templatePath+"?symbol="+url.QueryEscape(otherSymbol), []byte{}, 200)
	var otherTemplates proapi.Templates
	err = json.Unmarshal(respBytes, &otherTemplates)
	assert.NoError(t, err)
	assert.Equal(t, int64(0), otherTemplates.About.Count)
	assert.Len(t, otherTemplates.Items, 0)

	// GET by id
	respBytes = httpRequest(t, "GET", thisTemplatePath+queryParams, []byte{}, 200)
	var foundTemplate proapi.Template
	err = json.Unmarshal(respBytes, &foundTemplate)
	assert.NoError(t, err)
	assert.Equal(t, templateId, foundTemplate.Id)
	assert.Equal(t, newTemplate.Title, foundTemplate.Title)

	// GET by id – 404 for wrong owner
	httpRequest(t, "GET", thisTemplatePath+"?symbol="+url.QueryEscape(otherSymbol), []byte{}, 404)

	// PUT – update the template
	updatedAudience := proapi.TemplateAudienceStaff
	updatedSubject := "Staff: ILL item {{.Title}} ready for {{.PatronName}}"
	updateTemplate := proapi.UpdateTemplate{
		Title:       "Ready notification – updated",
		ContentType: proapi.Html,
		Audience:    &updatedAudience,
		Subject:     &updatedSubject,
		Labels:      []string{"borrower-loaned", "staff"},
		Body:        "<p>Dear {{.PatronName}}, your item is ready.</p>",
	}
	updateBytes, err := json.Marshal(updateTemplate)
	assert.NoError(t, err)

	respBytes = httpRequest(t, "PUT", thisTemplatePath+queryParams, updateBytes, 200)
	var updatedTemplate proapi.Template
	err = json.Unmarshal(respBytes, &updatedTemplate)
	assert.NoError(t, err)
	assert.Equal(t, templateId, updatedTemplate.Id)
	assert.Equal(t, updateTemplate.Title, updatedTemplate.Title)
	assert.Equal(t, proapi.Html, updatedTemplate.ContentType)
	assert.Equal(t, updatedAudience, *updatedTemplate.Audience)
	assert.Equal(t, updatedSubject, *updatedTemplate.Subject)
	assert.Equal(t, updateTemplate.Labels, updatedTemplate.Labels)
	assert.Equal(t, updateTemplate.Body, updatedTemplate.Body)
	assert.NotNil(t, updatedTemplate.UpdatedAt)

	// PUT – omit optional fields to clear them
	clearBytes, err := json.Marshal(proapi.UpdateTemplate{
		Title:       updateTemplate.Title,
		ContentType: updateTemplate.ContentType,
		Labels:      updateTemplate.Labels,
		Body:        updateTemplate.Body,
	})
	assert.NoError(t, err)
	respBytes = httpRequest(t, "PUT", thisTemplatePath+queryParams, clearBytes, 200)
	var clearedTemplate proapi.Template
	err = json.Unmarshal(respBytes, &clearedTemplate)
	assert.NoError(t, err)
	assert.Nil(t, clearedTemplate.Audience)
	assert.Nil(t, clearedTemplate.Subject)

	// GET – cleared fields were persisted
	respBytes = httpRequest(t, "GET", thisTemplatePath+queryParams, []byte{}, 200)
	var reReadTemplate proapi.Template
	err = json.Unmarshal(respBytes, &reReadTemplate)
	assert.NoError(t, err)
	assert.Nil(t, reReadTemplate.Audience)
	assert.Nil(t, reReadTemplate.Subject)
	assert.Equal(t, updateTemplate.Title, reReadTemplate.Title)

	// PUT – 404 for wrong owner
	httpRequest(t, "PUT", thisTemplatePath+"?symbol="+url.QueryEscape(otherSymbol), updateBytes, 404)

	// DELETE – 404 for wrong owner
	httpRequest(t, "DELETE", thisTemplatePath+"?symbol="+url.QueryEscape(otherSymbol), []byte{}, 404)

	// DELETE
	httpRequest(t, "DELETE", thisTemplatePath+queryParams, []byte{}, 204)

	// GET by id after delete – 404
	httpRequest(t, "GET", thisTemplatePath+queryParams, []byte{}, 404)

	// GET list after delete – empty
	respBytes = httpRequest(t, "GET", templatePath+queryParams, []byte{}, 200)
	err = json.Unmarshal(respBytes, &templates)
	assert.NoError(t, err)
	assert.Equal(t, int64(0), templates.About.Count)
	assert.Len(t, templates.Items, 0)
}

func TestTemplateLabelConflictsReturn409(t *testing.T) {
	symbol := "ISIL:TMPL" + uuid.NewString()
	apptest.CreatePeerWithModeAndVendor(t, illRepo, symbol, adapter.MOCK_PEER_URL, app.BROKER_MODE, dirapi.CrossLink, dirapi.Entry{}, symbol)
	path := "/templates?symbol=" + url.QueryEscape(symbol)
	audience := proapi.TemplateAudiencePatron
	first := proapi.CreateTemplate{
		Title:       "First",
		Purpose:     proapi.Email,
		ContentType: proapi.Text,
		Audience:    &audience,
		Labels:      []string{"shared-label"},
		Body:        "First body",
	}
	firstBytes, err := json.Marshal(first)
	require.NoError(t, err)
	httpRequest(t, http.MethodPost, path, firstBytes, http.StatusCreated)

	conflictBody := httpRequest(t, http.MethodPost, path, firstBytes, http.StatusConflict)
	assert.Contains(t, string(conflictBody), "template labels already exist")

	second := first
	second.Title = "Second"
	second.Labels = []string{"second-label"}
	secondBytes, err := json.Marshal(second)
	require.NoError(t, err)
	createdBody := httpRequest(t, http.MethodPost, path, secondBytes, http.StatusCreated)
	var created proapi.Template
	require.NoError(t, json.Unmarshal(createdBody, &created))

	updateBytes, err := json.Marshal(proapi.UpdateTemplate{
		Title:       second.Title,
		ContentType: second.ContentType,
		Audience:    &audience,
		Labels:      first.Labels,
		Body:        second.Body,
	})
	require.NoError(t, err)
	conflictBody = httpRequest(t, http.MethodPut, "/templates/"+created.Id+"?symbol="+url.QueryEscape(symbol), updateBytes, http.StatusConflict)
	assert.Contains(t, string(conflictBody), "template labels already exist")
}

func TestTemplatePreview(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	symbol := "ISIL:PREV" + uuid.NewString()
	apptest.CreatePeerWithModeAndVendor(t, illRepo, symbol, adapter.MOCK_PEER_URL, app.BROKER_MODE, dirapi.CrossLink, dirapi.Entry{}, symbol)
	otherSymbol := "ISIL:OTHER" + uuid.NewString()
	apptest.CreatePeerWithModeAndVendor(t, illRepo, otherSymbol, adapter.MOCK_PEER_URL, app.BROKER_MODE, dirapi.CrossLink, dirapi.Entry{}, otherSymbol)

	prId := uuid.NewString()
	_, err := prRepo.CreatePatronRequest(appCtx, pr_db.CreatePatronRequestParams{
		ID:              prId,
		CreatedAt:       pgtype.Timestamp{Time: time.Now(), Valid: true},
		Side:            prservice.SideLending,
		RequesterSymbol: pgtype.Text{String: otherSymbol, Valid: true},
		SupplierSymbol:  pgtype.Text{String: symbol, Valid: true},
		State:           prservice.LenderStateWillSupply,
		Language:        "english",
		RequesterReqID:  pgtype.Text{String: "REQ-PREVIEW", Valid: true},
		IllRequest: iso18626.Request{
			BibliographicInfo: iso18626.BibliographicInfo{Title: "Preview Title"},
		},
		Items: []pr_db.PrItem{},
	})
	require.NoError(t, err)
	_, err = prRepo.SaveItem(appCtx, pr_db.SaveItemParams{
		ID:         uuid.NewString(),
		PrID:       prId,
		Barcode:    "BAR-PREVIEW",
		CallNumber: pgtype.Text{String: "CALL-PREVIEW", Valid: true},
		CreatedAt:  pgtype.Timestamp{Time: time.Now(), Valid: true},
	})
	require.NoError(t, err)
	_, err = prRepo.SaveNotification(appCtx, pr_db.SaveNotificationParams{
		ID: uuid.NewString(), PrID: prId, FromSymbol: symbol, ToSymbol: otherSymbol,
		Direction: pr_db.NotificationDirectionSent, Kind: pr_db.NotificationKindNote,
		Note:      pgtype.Text{String: "Preview note", Valid: true},
		CreatedAt: pgtype.Timestamp{Time: time.Now(), Valid: true},
	})
	require.NoError(t, err)

	previewPath := func(symbol string) string {
		return "/templates/preview?symbol=" + url.QueryEscape(symbol)
	}
	secondPrId := uuid.NewString()
	_, err = prRepo.CreatePatronRequest(appCtx, pr_db.CreatePatronRequestParams{
		ID:              secondPrId,
		CreatedAt:       pgtype.Timestamp{Time: time.Now(), Valid: true},
		Side:            prservice.SideLending,
		RequesterSymbol: pgtype.Text{String: otherSymbol, Valid: true},
		SupplierSymbol:  pgtype.Text{String: symbol, Valid: true},
		State:           prservice.LenderStateWillSupply,
		Language:        "english",
		RequesterReqID:  pgtype.Text{String: "REQ-PREVIEW-2", Valid: true},
		IllRequest: iso18626.Request{
			BibliographicInfo: iso18626.BibliographicInfo{Title: "Second Title"},
		},
		Items: []pr_db.PrItem{},
	})
	require.NoError(t, err)
	// A reason notification's explanation is a staff note too; its code is not.
	_, err = prRepo.SaveNotification(appCtx, pr_db.SaveNotificationParams{
		ID: uuid.NewString(), PrID: secondPrId, FromSymbol: symbol, ToSymbol: otherSymbol,
		Direction: pr_db.NotificationDirectionSent, Kind: pr_db.NotificationKindUnfilledReason,
		Note:      pgtype.Text{String: "Searched the shelf", Valid: true},
		Code:      pgtype.Text{String: "NotOnShelf", Valid: true},
		CreatedAt: pgtype.Timestamp{Time: time.Now(), Valid: true},
	})
	require.NoError(t, err)

	pdfText := func(pdf []byte) string {
		parsed, err := reader.Parse(pdf)
		require.NoError(t, err)
		var text strings.Builder
		for i := range parsed.PageCount() {
			page, err := parsed.Page(i)
			require.NoError(t, err)
			pageText, err := page.ExtractText()
			require.NoError(t, err)
			text.WriteString(pageText)
			text.WriteString("\n")
		}
		return text.String()
	}
	previewBody := func(body string, requestIds ...string) []byte {
		request := proapi.TemplatePreviewRequest{Body: body}
		if len(requestIds) > 0 {
			request.RequestIds = &requestIds
		}
		bytes, err := json.Marshal(request)
		require.NoError(t, err)
		return bytes
	}
	slip := "<p>{{.Title}}|{{.CallNumber}}|{{.StaffNotes}}</p>"

	// The supplier owns the lending requests and sees their data, one slip each in the order asked for.
	hres, respBytes := httpRequest2(t, http.MethodPost, previewPath(symbol), previewBody(slip, secondPrId, prId), http.StatusOK)
	assert.Equal(t, "application/pdf", hres.Header.Get("Content-Type"))
	text := pdfText(respBytes)
	first := strings.Index(text, "Second Title|")
	second := strings.Index(text, "Preview Title|CALL-PREVIEW|Preview note")
	require.GreaterOrEqual(t, first, 0, text)
	require.Greater(t, second, first, text)
	reasonNote := strings.Index(text, "Searched the shelf")
	assert.True(t, reasonNote > first && reasonNote < second, text)
	assert.NotContains(t, text, "NotOnShelf")

	// The requester symbol on the request does not own the lending side.
	httpRequest(t, http.MethodPost, previewPath(otherSymbol), previewBody(slip, prId), http.StatusNotFound)
	httpRequest(t, http.MethodPost, previewPath(symbol), previewBody(slip, prId, uuid.NewString()), http.StatusNotFound)
	tooMany := make([]string, 21)
	for i := range tooMany {
		tooMany[i] = prId
	}
	httpRequest(t, http.MethodPost, previewPath(symbol), previewBody(slip, tooMany...), http.StatusBadRequest)

	preset, err := prservice.GetStateModelTemplateDefault(proapi.Pullslip, proapi.TemplateAudienceStaff, "pullslip-pdf")
	require.NoError(t, err)
	respBytes = httpRequest(t, http.MethodPost, previewPath(symbol), previewBody(preset.Body), http.StatusOK)
	assert.True(t, bytes.HasPrefix(respBytes, []byte("%PDF")))

	respBytes = httpRequest(t, http.MethodPost, previewPath(symbol), previewBody("<p>\n{{.Missing}}</p>", prId), http.StatusBadRequest)
	var errResp proapi.Error
	require.NoError(t, json.Unmarshal(respBytes, &errResp))
	assert.Contains(t, *errResp.Error, "template:2:")
	require.NotNil(t, errResp.Template)
	assert.Equal(t, proapi.Body, errResp.Template.Part)
	assert.Nil(t, errResp.Template.Sample)
	assert.Nil(t, errResp.Template.RequestId)
	assert.Equal(t, 2, *errResp.Template.Line)
	assert.Equal(t, 3, *errResp.Template.Column)
	assert.Equal(t, "unknown field Missing", errResp.Template.Message)
}
