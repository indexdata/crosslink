package prapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/carlos7ags/folio/reader"
	"github.com/google/uuid"
	"github.com/indexdata/cql-go/pgcql"
	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/events"
	"github.com/indexdata/crosslink/broker/handler"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	"github.com/indexdata/crosslink/broker/patron_request/proapi"
	prservice "github.com/indexdata/crosslink/broker/patron_request/service"
	"github.com/indexdata/crosslink/broker/tenant"
	"github.com/indexdata/crosslink/broker/test/mocks"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/oapi-codegen/nullable"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

var mockEventBus = new(MockEventBus)
var mockEventRepo = new(mocks.MockEventRepositorySuccess)
var symbol = "ISIL:REQ"
var proapiBorrowingSide = proapi.Side(prservice.SideBorrowing)
var proapiLendingSide = proapi.Side(prservice.SideLending)

func validIllRequest() iso18626.Request {
	return iso18626.Request{
		BibliographicInfo: iso18626.BibliographicInfo{
			Title: "Test title",
		},
		ServiceInfo: &iso18626.ServiceInfo{
			ServiceType: iso18626.TypeServiceTypeCopy,
		},
	}
}

func TestGetId(t *testing.T) {
	assert.True(t, getId("") != "")
	assert.Equal(t, "id1", getId("id1"))
}

func TestGetDbText(t *testing.T) {
	text := "v1"
	result := getDbText(&text)
	assert.True(t, result.Valid)
	assert.Equal(t, "v1", result.String)

	result = getDbText(nil)
	assert.False(t, result.Valid)
}

func TestToApiPatronRequestOmitsOwnerLinksWithoutDetectedSymbol(t *testing.T) {
	now := time.Now()
	req := httptest.NewRequest("GET", "http://localhost/patron_requests/pr-1", nil)
	pr := pr_db.PatronRequest{
		ID:        "pr-1",
		CreatedAt: pgtype.Timestamp{Valid: true, Time: now},
		State:     pr_db.PatronRequestState("NEW"),
		Side:      prservice.SideBorrowing,
		RequesterReqID: pgtype.Text{
			String: "REQ-1",
			Valid:  true,
		},
		// Borrowing side owner symbol is requester; keep it invalid to assert no fallback to supplier.
		RequesterSymbol: pgtype.Text{Valid: false},
		SupplierSymbol: pgtype.Text{
			String: "ISIL:SUP",
			Valid:  true,
		},
	}

	prView := patronRequestSearchViewFromPatronRequest(pr, true)
	prView.UnreadNotificationsCount = 3
	apiPr := toApiPatronRequest(req, prView)
	assert.True(t, apiPr.HasCost)
	assert.Equal(t, int64(3), apiPr.UnreadNotificationsCount)
	assert.Nil(t, apiPr.NotificationsLink)
	assert.Nil(t, apiPr.ItemsLink)
	assert.Nil(t, apiPr.AvailableActionsLink)
	assert.Nil(t, apiPr.EventsLink)
	assert.NotNil(t, apiPr.IllTransactionLink)
	assert.Contains(t, *apiPr.IllTransactionLink, "requester_req_id=REQ-1")
}

func TestToApiPatronRequestOmitsIllTransactionLinkWithoutRequesterReqID(t *testing.T) {
	now := time.Now()
	req := httptest.NewRequest("GET", "http://localhost/patron_requests/pr-2", nil)
	pr := pr_db.PatronRequest{
		ID:        "pr-2",
		CreatedAt: pgtype.Timestamp{Valid: true, Time: now},
		State:     pr_db.PatronRequestState("NEW"),
		Side:      prservice.SideBorrowing,
		RequesterSymbol: pgtype.Text{
			String: "ISIL:REQ",
			Valid:  true,
		},
		RequesterReqID: pgtype.Text{Valid: false},
	}

	apiPr := toApiPatronRequest(req, patronRequestSearchViewFromPatronRequest(pr, false))
	assert.NotNil(t, apiPr.NotificationsLink)
	assert.NotNil(t, apiPr.ItemsLink)
	assert.NotNil(t, apiPr.AvailableActionsLink)
	assert.NotNil(t, apiPr.EventsLink)
	assert.Nil(t, apiPr.IllTransactionLink)
}

func TestToApiPatronRequestSurfacesInternalNote(t *testing.T) {
	req := httptest.NewRequest("GET", "http://localhost/patron_requests/pr-1", nil)
	pr := pr_db.PatronRequest{
		ID:           "pr-1",
		InternalNote: pgtype.Text{String: "staff note", Valid: true},
		StateModel:   "default",
	}
	apiPr := toApiPatronRequest(req, patronRequestSearchViewFromPatronRequest(pr, false))
	assert.Equal(t, "default", apiPr.StateModel)
	if assert.NotNil(t, apiPr.InternalNote) {
		assert.Equal(t, "staff note", *apiPr.InternalNote)
	}
}

func TestToApiPatronRequestCancellationReason(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason pgtype.Text
	}{
		{name: "populated", reason: pgtype.Text{String: "InvalidUser", Valid: true}},
		{name: "null", reason: pgtype.Text{}},
		{name: "empty", reason: pgtype.Text{String: "", Valid: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/patron_requests/pr-1", nil)
			pr := pr_db.PatronRequest{ID: "pr-1", CancellationReason: tc.reason}
			apiPr := toApiPatronRequest(req, patronRequestSearchViewFromPatronRequest(pr, false))
			body, err := json.Marshal(apiPr)
			require.NoError(t, err)
			var payload map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(body, &payload))
			if !tc.reason.Valid {
				assert.Nil(t, apiPr.CancellationReason)
				assert.NotContains(t, payload, "cancellationReason")
				return
			}
			require.NotNil(t, apiPr.CancellationReason)
			assert.Equal(t, tc.reason.String, *apiPr.CancellationReason)
			require.Contains(t, payload, "cancellationReason")
			var reason string
			require.NoError(t, json.Unmarshal(payload["cancellationReason"], &reason))
			assert.Equal(t, tc.reason.String, reason)
		})
	}
}

func patronRequestSearchViewFromPatronRequest(pr pr_db.PatronRequest, hasCost bool) pr_db.PatronRequestSearchView {
	return pr_db.PatronRequestSearchView{
		ID:                        pr.ID,
		CreatedAt:                 pr.CreatedAt,
		IllRequest:                pr.IllRequest,
		State:                     pr.State,
		Side:                      pr.Side,
		Patron:                    pr.Patron,
		RequesterSymbol:           pr.RequesterSymbol,
		SupplierSymbol:            pr.SupplierSymbol,
		Tenant:                    pr.Tenant,
		RequesterReqID:            pr.RequesterReqID,
		NeedsAttention:            pr.NeedsAttention,
		LastAction:                pr.LastAction,
		LastActionOutcome:         pr.LastActionOutcome,
		LastActionResult:          pr.LastActionResult,
		Items:                     pr.Items,
		Language:                  pr.Language,
		TerminalState:             pr.TerminalState,
		UpdatedAt:                 pr.UpdatedAt,
		IllResponse:               pr.IllResponse,
		CancellationReason:        pr.CancellationReason,
		InternalNote:              pr.InternalNote,
		StateModel:                pr.StateModel,
		RequesterPickupLocationID: pr.RequesterPickupLocationID,
		HasCost:                   hasCost,
	}
}

func TestGetPatronRequests(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	params := proapi.GetPatronRequestsParams{
		Side:   &proapiLendingSide,
		Symbol: &symbol,
	}
	handler.GetPatronRequests(rr, req, params)
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "DB error")
}

func TestGetPatronRequestsFacetsDBError(t *testing.T) {
	facets := proapi.Facets{"requester_symbol"}
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	params := proapi.GetPatronRequestsParams{
		Facets: &facets,
	}
	handler.GetPatronRequests(rr, req, params)
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "DB error")
}

func TestGetPatronRequestsFacetsUnsupported(t *testing.T) {
	facets := proapi.Facets{"nosuch"}
	handler := NewPrApiHandler(new(PrRepoFacetsUnsupported), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	params := proapi.GetPatronRequestsParams{
		Facets: &facets,
	}
	handler.GetPatronRequests(rr, req, params)
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "nosuch")
}

func TestGetPatronRequestsNoSymbol(t *testing.T) {
	repo := new(PrRepoCapture)
	handler := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	params := proapi.GetPatronRequestsParams{
		Side: &proapiLendingSide,
	}
	handler.GetPatronRequests(rr, req, params)
	assert.Equal(t, http.StatusOK, rr.Code)
	if assert.NotNil(t, repo.pgcql) {
		assert.Contains(t, repo.pgcql.GetWhereClause(), "side =")
		assert.NotContains(t, repo.pgcql.GetWhereClause(), "supplier_symbol =")
		assert.NotContains(t, repo.pgcql.GetWhereClause(), "requester_symbol =")
	}
}

func TestGetPatronRequestsWithLimits(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	offset := proapi.Offset(10)
	limit := proapi.Limit(10)
	cql := "state = NEW"
	params := proapi.GetPatronRequestsParams{
		Side:   &proapiLendingSide,
		Symbol: &symbol,
		Offset: &offset,
		Limit:  &limit,
		Cql:    &cql,
	}
	handler.GetPatronRequests(rr, req, params)
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "DB error")
}

func TestGetPatronRequestsWithRequesterReqId(t *testing.T) {
	repo := new(PrRepoCapture)
	handler := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	requesterReqID := "req-123"
	params := proapi.GetPatronRequestsParams{
		Side:           &proapiLendingSide,
		Symbol:         &symbol,
		RequesterReqId: &requesterReqID,
	}
	handler.GetPatronRequests(rr, req, params)
	assert.Equal(t, http.StatusOK, rr.Code)
	if assert.NotNil(t, repo.pgcql) {
		assert.Contains(t, repo.pgcql.GetWhereClause(), "requester_req_id =")
		assert.Contains(t, repo.pgcql.GetWhereClause(), "side =")
		assert.Contains(t, repo.pgcql.GetWhereClause(), "supplier_symbol =")
	}
}

func TestGetPatronRequestsWithSymbolNoSideGroupsOwnerRestriction(t *testing.T) {
	repo := new(PrRepoCapture)
	handler := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	cql := "id = pr-1"
	params := proapi.GetPatronRequestsParams{
		Symbol: &symbol,
		Cql:    &cql,
	}

	handler.GetPatronRequests(rr, req, params)

	assert.Equal(t, http.StatusOK, rr.Code)
	if assert.NotNil(t, repo.pgcql) {
		assert.Equal(t, "id = $3 AND ((side = $4 AND supplier_symbol = $5) OR (side = $6 AND requester_symbol = $7))", repo.pgcql.GetWhereClause())
	}
}

func TestPostPatronRequests(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	id := "1"
	toCreate := proapi.CreatePatronRequest{
		Id:              &id,
		RequesterSymbol: &symbol,
		IllRequest:      validIllRequest(),
	}
	jsonBytes, err := json.Marshal(toCreate)
	assert.NoError(t, err, "failed to marshal patron request")
	req, err := http.NewRequest("POST", "/", bytes.NewBuffer(jsonBytes))
	assert.NoError(t, err, "failed to create request")
	rr := httptest.NewRecorder()
	tenant := proapi.Tenant("test-lib")
	handler.PostPatronRequests(rr, req, proapi.PostPatronRequestsParams{XOkapiTenant: &tenant})
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "DB error")
}

type createdPatronRequestRepo struct {
	createCalls int
	PrRepoError
	created pr_db.PatronRequest
	view    pr_db.PatronRequestSearchView
}

func (r *createdPatronRequestRepo) CreatePatronRequest(ctx common.ExtendedContext, params pr_db.CreatePatronRequestParams) (pr_db.PatronRequest, error) {
	r.createCalls++
	return r.created, nil
}

func (r *createdPatronRequestRepo) GetPatronRequestSearchView(ctx common.ExtendedContext, id string) (pr_db.PatronRequestSearchView, error) {
	return r.view, nil
}

type failingInitialAutoActionRunner struct{}

func (failingInitialAutoActionRunner) RunAutoActionsOnStateEntry(ctx common.ExtendedContext, pr pr_db.PatronRequest, parentEventID *string, user string) error {
	return errors.New("auto-action failed")
}

func TestPostPatronRequestsReturnsCreatedWhenInitialAutoActionFails(t *testing.T) {
	now := time.Now()
	id := "pr-123"
	repo := &createdPatronRequestRepo{
		created: pr_db.PatronRequest{ID: id},
		view: pr_db.PatronRequestSearchView{
			ID:                id,
			CreatedAt:         pgtype.Timestamp{Valid: true, Time: now},
			State:             pr_db.PatronRequestState("VALIDATED"),
			StateModel:        "default",
			Side:              prservice.SideBorrowing,
			IllRequest:        validIllRequest(),
			NeedsAttention:    true,
			LastAction:        pgtype.Text{String: "update-metadata", Valid: true},
			LastActionOutcome: pgtype.Text{String: "failure", Valid: true},
			LastActionResult:  pgtype.Text{String: "error", Valid: true},
		},
	}
	handler := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	handler.SetAutoActionRunner(failingInitialAutoActionRunner{})
	body := proapi.CreatePatronRequest{Id: &id, RequesterSymbol: &symbol, IllRequest: validIllRequest()}
	jsonBytes, err := json.Marshal(body)
	assert.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/patron_requests", bytes.NewReader(jsonBytes))
	rr := httptest.NewRecorder()
	okapiTenant := proapi.Tenant("test-lib")

	handler.PostPatronRequests(rr, req, proapi.PostPatronRequestsParams{XOkapiTenant: &okapiTenant})

	assert.Equal(t, http.StatusCreated, rr.Code)
	assert.Equal(t, "https://example.com/patron_requests/"+id, rr.Header().Get("Location"))
	var response map[string]any
	assert.NoError(t, json.Unmarshal(rr.Body.Bytes(), &response))
	assert.Equal(t, id, response["id"])
	assert.Equal(t, "VALIDATED", response["state"])
	assert.Equal(t, "update-metadata", response["lastAction"])
	assert.Equal(t, "failure", response["lastActionOutcome"])
	assert.Equal(t, "error", response["lastActionResult"])
	assert.Equal(t, true, response["needsAttention"])
}

func TestPostPatronRequestsMissingSymbol(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	toCreate := proapi.PatronRequest{Id: "1"}
	jsonBytes, err := json.Marshal(toCreate)
	assert.NoError(t, err, "failed to marshal patron request")
	req, err := http.NewRequest("POST", "/", bytes.NewBuffer(jsonBytes))
	assert.NoError(t, err, "failed to create request")
	rr := httptest.NewRecorder()
	tenant := proapi.Tenant("test-lib")
	handler.PostPatronRequests(rr, req, proapi.PostPatronRequestsParams{XOkapiTenant: &tenant})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "symbol must be specified")
}

func TestPostPatronRequestsInvalidJson(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("POST", "/", bytes.NewBuffer([]byte("a\": v\"")))
	rr := httptest.NewRecorder()
	tenant := proapi.Tenant("test-lib")
	handler.PostPatronRequests(rr, req, proapi.PostPatronRequestsParams{XOkapiTenant: &tenant})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "invalid character")
}

func TestPostPatronRequestsInvalidIllRequestShape(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	jsonBytes := []byte(`{
		"id":"1",
		"requesterSymbol":"` + symbol + `",
		"illRequest":{"header":"invalid"}
	}`)
	req, err := http.NewRequest("POST", "/", bytes.NewBuffer(jsonBytes))
	assert.NoError(t, err, "failed to create request")
	rr := httptest.NewRecorder()
	tenant := proapi.Tenant("test-lib")
	handler.PostPatronRequests(rr, req, proapi.PostPatronRequestsParams{XOkapiTenant: &tenant})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "illRequest")
}

func TestDeletePatronRequestsIdNotFound(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("POST", "/", nil)
	rr := httptest.NewRecorder()
	handler.DeletePatronRequestsId(rr, req, "2", proapi.DeletePatronRequestsIdParams{Symbol: &symbol})
	assert.Equal(t, http.StatusNotFound, rr.Code)
}

func internalNoteBody(t *testing.T, note *string) *bytes.Buffer {
	jsonBytes, err := json.Marshal(proapi.UpdateInternalNote{InternalNote: note})
	assert.NoError(t, err)
	return bytes.NewBuffer(jsonBytes)
}

func TestPutPatronRequestsIdInternalNoteSetsNote(t *testing.T) {
	repo := new(PrRepoError)
	handler := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	note := "hello staff"
	req, _ := http.NewRequest("PUT", "/", internalNoteBody(t, &note))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsIdInternalNote(rr, req, "4", proapi.PutPatronRequestsIdInternalNoteParams{Symbol: &symbol})
	assert.Equal(t, http.StatusNoContent, rr.Code)
	assert.Equal(t, pgtype.Text{Valid: true, String: "hello staff"}, repo.lastInternalNote)
}

func TestPutPatronRequestsIdInternalNoteClearsOnEmpty(t *testing.T) {
	repo := new(PrRepoError)
	handler := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	empty := ""
	req, _ := http.NewRequest("PUT", "/", internalNoteBody(t, &empty))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsIdInternalNote(rr, req, "4", proapi.PutPatronRequestsIdInternalNoteParams{Symbol: &symbol})
	assert.Equal(t, http.StatusNoContent, rr.Code)
	assert.False(t, repo.lastInternalNote.Valid, "empty string should clear to NULL")
}

func TestPutPatronRequestsIdInternalNoteClearsOnAbsent(t *testing.T) {
	repo := new(PrRepoError)
	handler := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("PUT", "/", bytes.NewBufferString("{}"))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsIdInternalNote(rr, req, "4", proapi.PutPatronRequestsIdInternalNoteParams{Symbol: &symbol})
	assert.Equal(t, http.StatusNoContent, rr.Code)
	assert.False(t, repo.lastInternalNote.Valid, "absent field should clear to NULL")
}

func TestPutPatronRequestsIdInternalNoteNotFound(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	note := "x"
	req, _ := http.NewRequest("PUT", "/", internalNoteBody(t, &note))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsIdInternalNote(rr, req, "2", proapi.PutPatronRequestsIdInternalNoteParams{Symbol: &symbol})
	assert.Equal(t, http.StatusNotFound, rr.Code)
}

func TestDeletePatronRequestsIdMissingSymbol(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("POST", "/", nil)
	rr := httptest.NewRecorder()
	handler.DeletePatronRequestsId(rr, req, "2", proapi.DeletePatronRequestsIdParams{})
	assert.Equal(t, http.StatusNotFound, rr.Code)
	assert.Contains(t, rr.Body.String(), "not found")
}

func TestDeletePatronRequestsIdError(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("POST", "/", nil)
	rr := httptest.NewRecorder()
	handler.DeletePatronRequestsId(rr, req, "1", proapi.DeletePatronRequestsIdParams{Symbol: &symbol})
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "DB error")
}

func TestDeletePatronRequestsId(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("POST", "/", nil)
	rr := httptest.NewRecorder()
	handler.DeletePatronRequestsId(rr, req, "3", proapi.DeletePatronRequestsIdParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "DB error")
}

func TestDeletePatronRequestsIdDeleted(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("POST", "/", nil)
	rr := httptest.NewRecorder()
	handler.DeletePatronRequestsId(rr, req, "4", proapi.DeletePatronRequestsIdParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusNoContent, rr.Code)
}

func TestGetPatronRequestsIdMissingSymbol(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("POST", "/", nil)
	rr := httptest.NewRecorder()
	handler.GetPatronRequestsId(rr, req, "2", proapi.GetPatronRequestsIdParams{})
	assert.Equal(t, http.StatusNotFound, rr.Code)
	assert.Contains(t, rr.Body.String(), "not found")
}

func TestGetPatronRequestsIdNotFound(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("POST", "/", nil)
	rr := httptest.NewRecorder()
	handler.GetPatronRequestsId(rr, req, "2", proapi.GetPatronRequestsIdParams{Symbol: &symbol})
	assert.Equal(t, http.StatusNotFound, rr.Code)
}

func TestGetPatronRequestsId(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("POST", "/", nil)
	rr := httptest.NewRecorder()
	handler.GetPatronRequestsId(rr, req, "1", proapi.GetPatronRequestsIdParams{Symbol: &symbol})
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "DB error")
}

func TestGetPatronRequestsIdActions(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	handler.GetPatronRequestsIdActions(rr, req, "3", proapi.GetPatronRequestsIdActionsParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "{\"actions\":[{\"available\":true,\"name\":\"skip-patron-validation\",\"parameters\":[]},{\"available\":true,\"name\":\"close-request\",\"parameters\":[]}]}\n", rr.Body.String())
}

func TestGetPatronRequestsIdActionsUsesCopyApplicability(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoCopyWillSupply), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	handler.GetPatronRequestsIdActions(rr, req, "copy-will-supply", proapi.GetPatronRequestsIdActionsParams{Symbol: &symbol, Side: &proapiLendingSide})

	assert.Equal(t, http.StatusOK, rr.Code)
	var allowed proapi.AllowedActions
	assert.NoError(t, json.Unmarshal(rr.Body.Bytes(), &allowed))
	assert.True(t, slices.ContainsFunc(allowed.Actions, func(action proapi.AllowedAction) bool {
		return action.Name == string(prservice.LenderActionSupplyDocument) && action.Primary != nil && *action.Primary &&
			slices.Equal(action.Parameters, []string{"note", "deliveryUrl"})
	}))
	assert.False(t, slices.ContainsFunc(allowed.Actions, func(action proapi.AllowedAction) bool {
		return action.Name == string(prservice.LenderActionShip)
	}))
}

func TestGetPatronRequestsIdActionsNoSymbol(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	handler.GetPatronRequestsIdActions(rr, req, "3", proapi.GetPatronRequestsIdActionsParams{Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "{\"actions\":[{\"available\":true,\"name\":\"skip-patron-validation\",\"parameters\":[]},{\"available\":true,\"name\":\"close-request\",\"parameters\":[]}]}\n", rr.Body.String())
}

func TestGetPatronRequestsIdActionsDbError(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	handler.GetPatronRequestsIdActions(rr, req, "1", proapi.GetPatronRequestsIdActionsParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "DB error")
}

func TestGetPatronRequestsIdActionsNotFoundBecauseOfSide(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	handler.GetPatronRequestsIdActions(rr, req, "3", proapi.GetPatronRequestsIdActionsParams{Symbol: &symbol, Side: &proapiLendingSide})
	assert.Equal(t, http.StatusNotFound, rr.Code)
	assert.Contains(t, rr.Body.String(), "not found")
}

func TestPostPatronRequestsIdActionNoSymbol(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	handler.PostPatronRequestsIdAction(rr, req, "3", proapi.PostPatronRequestsIdActionParams{Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "body is required")
}

func TestPostPatronRequestsIdActionDbError(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	handler.PostPatronRequestsIdAction(rr, req, "1", proapi.PostPatronRequestsIdActionParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "DB error")
}

func TestPostPatronRequestsIdActionNotFoundBecauseOfSide(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	handler.PostPatronRequestsIdAction(rr, req, "3", proapi.PostPatronRequestsIdActionParams{Symbol: &symbol, Side: &proapiLendingSide})
	assert.Equal(t, http.StatusNotFound, rr.Code)
	assert.Contains(t, rr.Body.String(), "not found")
}

func TestPostPatronRequestsIdActionErrorParsing(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", strings.NewReader("{"))
	rr := httptest.NewRecorder()
	handler.PostPatronRequestsIdAction(rr, req, "3", proapi.PostPatronRequestsIdActionParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "unexpected EOF")
}

func TestPostPatronRequestsIdActionStoresTenantUserInInvokeTask(t *testing.T) {
	tenantResolver := tenant.NewResolver().WithTenantToSymbol("ISIL:DK-{tenant}")
	eventBus := new(MockEventBusCapture)
	handler := NewPrApiHandler(new(PrRepoOkapiOwner), eventBus, mockEventRepo, tenantResolver, nil, 10)
	handler.SetActionTaskProcessor(&MockActionTaskProcessor{})

	reqBody := `{"action":"` + string(prservice.BorrowerActionCheckDuplicate) + `"}`
	req, _ := http.NewRequest("POST", "/broker/patron_requests/3/action", strings.NewReader(reqBody))
	req.Header.Set("X-Okapi-Tenant", "tenant1")
	req.Header.Set("X-Okapi-User-Id", "okapi-user-1")
	req.Header.Set("X-Okapi-Token", "header.eyJzdWIiOiJva2FwaS1zdWJqZWN0IiwidXNlcl9pZCI6Im9rYXBpLXVzZXItMSJ9.signature")
	rr := httptest.NewRecorder()

	handler.PostPatronRequestsIdAction(rr, req, "3", proapi.PostPatronRequestsIdActionParams{Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "okapi-subject", eventBus.lastData.User)
}

func TestPostPatronRequestsIdActionRejectsStaticActionParamsOverride(t *testing.T) {
	eventBus := new(MockEventBusCapture)
	tenantResolver := tenant.NewResolver().WithTenantToSymbol("ISIL:DK-{tenant}")
	handler := NewPrApiHandler(new(PrRepoOkapiOwner), eventBus, mockEventRepo, tenantResolver, nil, 10)
	handler.SetActionTaskProcessor(&MockActionTaskProcessor{})

	req := httptest.NewRequest(http.MethodPost, "/broker/patron_requests/3/action", strings.NewReader(
		`{"action":"`+string(prservice.BorrowerActionCheckLimit)+`","actionParams":{"staticactionparams":{"countedStates":["NOT_A_STATE"]}}}`,
	))
	req.Header.Set("X-Okapi-Tenant", "tenant1")
	rr := httptest.NewRecorder()
	handler.PostPatronRequestsIdAction(rr, req, "3", proapi.PostPatronRequestsIdActionParams{Side: &proapiBorrowingSide})

	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "actionParams.staticActionParams is reserved")
	assert.Empty(t, eventBus.lastEventName)
}

func TestPostPatronRequestsIdActionReturnsExclusiveTaskError(t *testing.T) {
	eventBus := new(MockEventBusCapture)
	handler := NewPrApiHandler(new(PrRepoOkapiOwner), eventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	handler.SetActionTaskProcessor(&MockActionTaskProcessorExclusiveError{})

	reqBody := `{"action":"` + string(prservice.BorrowerActionCheckDuplicate) + `"}`
	req, _ := http.NewRequest("POST", "/", strings.NewReader(reqBody))
	rr := httptest.NewRecorder()

	handler.PostPatronRequestsIdAction(rr, req, "3", proapi.PostPatronRequestsIdActionParams{Side: &proapiBorrowingSide})

	assert.Equal(t, http.StatusOK, rr.Code)
	var result proapi.ActionResult
	err := json.Unmarshal(rr.Body.Bytes(), &result)
	assert.NoError(t, err)
	assert.Equal(t, string(events.EventStatusError), result.Result)
	assert.Equal(t, prservice.ActionOutcomeFailure, result.Outcome)
	if assert.NotNil(t, result.Message) {
		assert.Equal(t, "another invoke-action task in progress", *result.Message)
	}
}

func TestPostPatronRequestsIdActionRejectsTerminate(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoOkapiOwner), new(MockEventBusCapture), mockEventRepo, tenant.NewResolver(), nil, 10)
	handler.SetActionTaskProcessor(&MockActionTaskProcessor{})

	reqBody := `{"action":"` + string(prservice.TerminateAction) + `"}`
	req, _ := http.NewRequest("POST", "/", strings.NewReader(reqBody))
	rr := httptest.NewRecorder()

	handler.PostPatronRequestsIdAction(rr, req, "3", proapi.PostPatronRequestsIdActionParams{Side: &proapiBorrowingSide})

	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "Action terminate is not allowed")
}

func TestInvokeActionReturnsProblemDetails(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoOkapiOwner), new(MockEventBusCapture), mockEventRepo, tenant.NewResolver(), nil, 10)
	handler.SetActionTaskProcessor(&MockActionTaskProcessorProblem{})
	rr := httptest.NewRecorder()
	ctx := common.CreateExtCtxWithArgs(context.Background(), nil)

	handler.invokeActionAndWriteResponse(rr, ctx, "pr-1", "RECEIVED", invokeActionData(prservice.BorrowerActionSendNotification, "test-user"))

	require.Equal(t, http.StatusOK, rr.Code)
	var result proapi.ActionResult
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
	assert.Equal(t, string(events.EventStatusProblem), result.Result)
	assert.Equal(t, prservice.ActionOutcomeFailure, result.Outcome)
	require.NotNil(t, result.Message)
	assert.Equal(t, "email template body: unknown field UnknownPlaceholder", *result.Message)
}

func TestPostPatronRequestsIdTerminateStoresTenantUserAndActionInInvokeTask(t *testing.T) {
	tenantResolver := tenant.NewResolver().WithTenantToSymbol("ISIL:DK-{tenant}")
	eventBus := new(MockEventBusCapture)
	handler := NewPrApiHandler(new(PrRepoOkapiOwner), eventBus, mockEventRepo, tenantResolver, nil, 10)
	handler.SetActionTaskProcessor(&MockActionTaskProcessor{})

	req, _ := http.NewRequest("POST", "/broker/patron_requests/3/terminate", nil)
	req.Header.Set("X-Okapi-Tenant", "tenant1")
	req.Header.Set("X-Okapi-User-Id", "okapi-user-1")
	req.Header.Set("X-Okapi-Token", "header.eyJzdWIiOiJva2FwaS1zdWJqZWN0IiwidXNlcl9pZCI6Im9rYXBpLXVzZXItMSJ9.signature")
	rr := httptest.NewRecorder()

	handler.PostPatronRequestsIdTerminate(rr, req, "3", proapi.PostPatronRequestsIdTerminateParams{Side: &proapiBorrowingSide})

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, events.EventNameInvokeAction, eventBus.lastEventName)
	assert.NotNil(t, eventBus.lastData.Action)
	assert.Equal(t, prservice.TerminateAction, *eventBus.lastData.Action)
	assert.Equal(t, "okapi-subject", eventBus.lastData.User)
}

func TestPostPatronRequestsIdTerminateRejectsTerminal(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoTerminal), new(MockEventBusCapture), mockEventRepo, tenant.NewResolver(), nil, 10)
	handler.SetActionTaskProcessor(&MockActionTaskProcessor{})

	req, _ := http.NewRequest("POST", "/", nil)
	rr := httptest.NewRecorder()

	handler.PostPatronRequestsIdTerminate(rr, req, "3", proapi.PostPatronRequestsIdTerminateParams{Symbol: &symbol, Side: &proapiBorrowingSide})

	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "already terminal")
}

func TestGetPatronRequestsIdEventsNoSymbol(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	handler.GetPatronRequestsIdEvents(rr, req, "3", proapi.GetPatronRequestsIdEventsParams{Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusOK, rr.Code)
}

func TestGetPatronRequestsIdEventsDbError(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	handler.GetPatronRequestsIdEvents(rr, req, "1", proapi.GetPatronRequestsIdEventsParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "DB error")
}

func TestGetPatronRequestsIdEventsNotFoundBecauseOfSide(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	handler.GetPatronRequestsIdEvents(rr, req, "3", proapi.GetPatronRequestsIdEventsParams{Symbol: &symbol, Side: &proapiLendingSide})
	assert.Equal(t, http.StatusNotFound, rr.Code)
	assert.Contains(t, rr.Body.String(), "not found")
}

func TestGetPatronRequestsIdEventsErrorGettingEvents(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, new(mocks.MockEventRepositoryError), tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	handler.GetPatronRequestsIdEvents(rr, req, "3", proapi.GetPatronRequestsIdEventsParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "DB error")
}

func TestGetPatronRequestsIdNotificationsNoSymbol(t *testing.T) {
	repo := &PrRepoNotificationsCapture{}
	handler := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	handler.GetPatronRequestsIdNotifications(rr, req, "3", proapi.GetPatronRequestsIdNotificationsParams{Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusOK, rr.Code)
	if assert.NotNil(t, repo.lastParams) {
		assert.Equal(t, "3", repo.lastParams.PrID)
	}
}

func TestGetPatronRequestsIdNotificationsDbError(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	handler.GetPatronRequestsIdNotifications(rr, req, "1", proapi.GetPatronRequestsIdNotificationsParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "DB error")
}

func TestGetPatronRequestsIdNotificationsNotFoundBecauseOfSide(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	handler.GetPatronRequestsIdNotifications(rr, req, "3", proapi.GetPatronRequestsIdNotificationsParams{Symbol: &symbol, Side: &proapiLendingSide})
	assert.Equal(t, http.StatusNotFound, rr.Code)
	assert.Contains(t, rr.Body.String(), "not found")
}

func TestGetPatronRequestsIdNotificationsErrorGettingEvents(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, new(mocks.MockEventRepositoryError), tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	handler.GetPatronRequestsIdNotifications(rr, req, "3", proapi.GetPatronRequestsIdNotificationsParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "DB error")
}

func TestGetPatronRequestsIdNotificationsCancellationReason(t *testing.T) {
	repo := &PrRepoNotificationsCapture{
		notifications: []pr_db.Notification{{
			ID:              "n-cancel-1",
			PrID:            "3",
			FromSymbol:      "ISIL:SUP",
			ToSymbol:        "ISIL:REQ",
			Direction:       pr_db.NotificationDirectionReceived,
			Kind:            pr_db.NotificationKindCancellationReason,
			Code:            pgtype.Text{String: "LocalCode", Valid: true},
			CodeDescription: pgtype.Text{String: "Library-defined reason", Valid: true},
			CreatedAt:       pgtype.Timestamp{Time: time.Now(), Valid: true},
		}},
		fullCount: 1,
	}
	handler := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()

	kind := proapi.NotificationKind("cancellation_reason")
	handler.GetPatronRequestsIdNotifications(rr, req, "3", proapi.GetPatronRequestsIdNotificationsParams{
		Symbol: &symbol,
		Side:   &proapiBorrowingSide,
		Kind:   &kind,
	})

	assert.Equal(t, http.StatusOK, rr.Code)
	if assert.NotNil(t, repo.lastParams) {
		assert.Equal(t, "cancellation_reason", repo.lastParams.Kind)
	}
	assert.NotContains(t, rr.Body.String(), `"condition"`)
	var response proapi.PrNotifications
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &response))
	if assert.Len(t, response.Items, 1) {
		item := response.Items[0]
		assert.Equal(t, proapi.NotificationKind("cancellation_reason"), item.Kind)
		assert.Equal(t, "LocalCode", *item.Code)
		assert.Equal(t, "Library-defined reason", *item.CodeDescription)
		assert.Nil(t, item.Note)
	}
}

func TestGetPatronRequestsIdNotificationsWithKindFilter(t *testing.T) {
	repo := &PrRepoNotificationsCapture{
		notifications: []pr_db.Notification{
			{
				ID:         "n-condition-1",
				PrID:       "3",
				FromSymbol: "ISIL:BROKER",
				ToSymbol:   "ISIL:REQ",
				Direction:  pr_db.NotificationDirectionReceived,
				Kind:       pr_db.NotificationKindCondition,
				Code: pgtype.Text{
					String: "NoReproduction",
					Valid:  true,
				},
				Note: pgtype.Text{
					String: "please do not copy",
					Valid:  true,
				},
				CreatedAt: pgtype.Timestamp{
					Time:  time.Now(),
					Valid: true,
				},
			},
		},
		fullCount: 1,
	}
	handler := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()

	kind := proapi.NotificationKind("condition")
	limit := proapi.Limit(5)
	offset := proapi.Offset(2)
	handler.GetPatronRequestsIdNotifications(rr, req, "3", proapi.GetPatronRequestsIdNotificationsParams{
		Symbol: &symbol,
		Side:   &proapiBorrowingSide,
		Kind:   &kind,
		Limit:  &limit,
		Offset: &offset,
	})

	assert.Equal(t, http.StatusOK, rr.Code)
	if assert.NotNil(t, repo.lastParams) {
		assert.Equal(t, "3", repo.lastParams.PrID)
		assert.Equal(t, int32(5), repo.lastParams.Limit)
		assert.Equal(t, int32(2), repo.lastParams.Offset)
		assert.Equal(t, "condition", repo.lastParams.Kind)
	}

	var response proapi.PrNotifications
	err := json.Unmarshal(rr.Body.Bytes(), &response)
	assert.NoError(t, err)
	if assert.Len(t, response.Items, 1) {
		assert.Equal(t, proapi.NotificationKind("condition"), response.Items[0].Kind)
		assert.Equal(t, "NoReproduction", *response.Items[0].Code)
		assert.Equal(t, "please do not copy", *response.Items[0].Note)
	}
	assert.Equal(t, int64(1), response.About.Count)
}

func TestParseAndValidateIllRequestAndBuildDbPatronRequest(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	ctx := common.CreateExtCtxWithArgs(context.Background(), &common.LoggerArgs{})
	creationTime := time.Now()
	id := uuid.NewString()
	patron := "user-1"
	reqWithID := &proapi.CreatePatronRequest{
		Id:              &id,
		RequesterSymbol: &symbol,
		IllRequest:      validIllRequest(),
		Patron:          &patron,
	}

	illRequest, requesterReqID, err := handler.parseAndValidateIllRequest(ctx, reqWithID, creationTime)
	assert.NoError(t, err)
	assert.Equal(t, id, requesterReqID)
	pr := buildDbPatronRequest(reqWithID, nil, pgtype.Timestamp{Valid: true, Time: creationTime}, requesterReqID, illRequest, prservice.BorrowerStateNew, "default")
	assert.Equal(t, id, pr.ID)
	assert.True(t, pr.CreatedAt.Valid)
	assert.True(t, pr.RequesterReqID.Valid)
	assert.Equal(t, id, pr.RequesterReqID.String)
	assert.False(t, pr.SupplierSymbol.Valid)
	assert.Equal(t, patron, pr.Patron.String)
	assert.Equal(t, patron, pr.IllRequest.PatronInfo.PatronId)
	assert.Equal(t, "default", pr.StateModel)

	reqWithoutID := &proapi.CreatePatronRequest{RequesterSymbol: &symbol}
	_, _, err = handler.parseAndValidateIllRequest(ctx, reqWithoutID, creationTime)
	assert.Error(t, err)
	assert.True(t, errors.Is(err, errInvalidPatronRequest))
}

func TestParseAndValidateIllRequestInvalidRequesterSymbol(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	ctx := common.CreateExtCtxWithArgs(context.Background(), &common.LoggerArgs{})
	invalidSymbol := "REQ"

	_, _, err := handler.parseAndValidateIllRequest(ctx, &proapi.CreatePatronRequest{RequesterSymbol: &invalidSymbol}, time.Now())
	assert.Error(t, err)
	assert.True(t, errors.Is(err, errInvalidPatronRequest))
}

func TestParseAndValidateIllRequestInvalidBrokerSymbol(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	ctx := common.CreateExtCtxWithArgs(context.Background(), &common.LoggerArgs{})
	previousBrokerSymbol := brokerSymbol
	brokerSymbol = "BROKER"
	defer func() {
		brokerSymbol = previousBrokerSymbol
	}()

	_, _, err := handler.parseAndValidateIllRequest(ctx, &proapi.CreatePatronRequest{
		RequesterSymbol: &symbol,
		IllRequest:      validIllRequest(),
	}, time.Now())
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid BROKER_SYMBOL")
}

func TestPostPatronRequestsIdNotificationsNoSymbol(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("POST", "/", nil)
	rr := httptest.NewRecorder()
	handler.PostPatronRequestsIdNotifications(rr, req, "3", proapi.PostPatronRequestsIdNotificationsParams{Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "body is required")
}

func TestPostPatronRequestsIdNotificationsDbError(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	body := "{\"note\": \"Say hello\"}"
	req, _ := http.NewRequest("POST", "/", bytes.NewBufferString(body))
	rr := httptest.NewRecorder()
	handler.PostPatronRequestsIdNotifications(rr, req, "1", proapi.PostPatronRequestsIdNotificationsParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "DB error")
}

func TestPostPatronRequestsIdNotificationsNotFoundBecauseOfSide(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	body := "{\"note\": \"Say hello\"}"
	req, _ := http.NewRequest("POST", "/", bytes.NewBufferString(body))
	rr := httptest.NewRecorder()
	handler.PostPatronRequestsIdNotifications(rr, req, "3", proapi.PostPatronRequestsIdNotificationsParams{Symbol: &symbol, Side: &proapiLendingSide})
	assert.Equal(t, http.StatusNotFound, rr.Code)
	assert.Contains(t, rr.Body.String(), "not found")
}

func TestPostPatronRequestsIdNotificationsErrorSavingNotification(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, new(mocks.MockEventRepositoryError), tenant.NewResolver(), nil, 10)
	body := "{\"note\": \"Say hello\"}"
	req, _ := http.NewRequest("POST", "/", bytes.NewBufferString(body))
	rr := httptest.NewRecorder()
	handler.PostPatronRequestsIdNotifications(rr, req, "3", proapi.PostPatronRequestsIdNotificationsParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "DB error")
}

func TestPostPatronRequestsIdNotificationsErrorBecauseOfBodyMissing(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, new(mocks.MockEventRepositoryError), tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("POST", "/", nil)
	rr := httptest.NewRecorder()
	handler.PostPatronRequestsIdNotifications(rr, req, "3", proapi.PostPatronRequestsIdNotificationsParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "body is required")
}

func TestPostPatronRequestsIdNotificationsErrorBecauseOfBody(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, new(mocks.MockEventRepositoryError), tenant.NewResolver(), nil, 10)
	body := "{\"note"
	req, _ := http.NewRequest("POST", "/", bytes.NewBufferString(body))
	rr := httptest.NewRecorder()
	handler.PostPatronRequestsIdNotifications(rr, req, "3", proapi.PostPatronRequestsIdNotificationsParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "unexpected EOF")
}

func TestPostPatronRequestsIdNotificationsErrorBecauseOfMissingNote(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, new(mocks.MockEventRepositoryError), tenant.NewResolver(), nil, 10)
	body := "{}"
	req, _ := http.NewRequest("POST", "/", bytes.NewBufferString(body))
	rr := httptest.NewRecorder()
	handler.PostPatronRequestsIdNotifications(rr, req, "3", proapi.PostPatronRequestsIdNotificationsParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "note is required")
}

func TestPostPatronRequestsIdNotificationsErrorFailedSendOnlyLogged(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, new(mocks.MockEventRepositorySuccess), tenant.NewResolver(), new(MockIso18626Handler), 10)
	body := "{\"note\": \"Say hello\"}"
	req, _ := http.NewRequest("POST", "/", bytes.NewBufferString(body))
	rr := httptest.NewRecorder()
	handler.PostPatronRequestsIdNotifications(rr, req, "4", proapi.PostPatronRequestsIdNotificationsParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusCreated, rr.Code)
	assert.Contains(t, rr.Body.String(), "Say hello")
}

func TestPutPatronRequestsIdNotificationsNotificationIdReceiptNoSymbol(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("PUT", "/", nil)
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsIdNotificationsNotificationIdReceipt(rr, req, "3", "n1", proapi.PutPatronRequestsIdNotificationsNotificationIdReceiptParams{Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "body is required")
}

func TestPutPatronRequestsIdNotificationsNotificationIdReceiptDbError(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	body := "{\"receipt\": \"SEEN\"}"
	req, _ := http.NewRequest("PUT", "/", bytes.NewBufferString(body))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsIdNotificationsNotificationIdReceipt(rr, req, "1", "n1", proapi.PutPatronRequestsIdNotificationsNotificationIdReceiptParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "DB error")
}

func TestPutPatronRequestsIdNotificationsNotificationIdReceiptNotFoundBecauseOfSide(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	body := "{\"receipt\": \"SEEN\"}"
	req, _ := http.NewRequest("PUT", "/", bytes.NewBufferString(body))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsIdNotificationsNotificationIdReceipt(rr, req, "3", "n1", proapi.PutPatronRequestsIdNotificationsNotificationIdReceiptParams{Symbol: &symbol, Side: &proapiLendingSide})
	assert.Equal(t, http.StatusNotFound, rr.Code)
	assert.Contains(t, rr.Body.String(), "not found")
}

func TestPutPatronRequestsIdNotificationsNotificationIdReceiptErrorReadingNotification(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, new(mocks.MockEventRepositoryError), tenant.NewResolver(), nil, 10)
	body := "{\"receipt\": \"SEEN\"}"
	req, _ := http.NewRequest("PUT", "/", bytes.NewBufferString(body))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsIdNotificationsNotificationIdReceipt(rr, req, "3", "n3", proapi.PutPatronRequestsIdNotificationsNotificationIdReceiptParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "DB error")
}

func TestPutPatronRequestsIdNotificationsNotificationIdReceiptNotFound(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, new(mocks.MockEventRepositoryError), tenant.NewResolver(), nil, 10)
	body := "{\"receipt\": \"SEEN\"}"
	req, _ := http.NewRequest("PUT", "/", bytes.NewBufferString(body))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsIdNotificationsNotificationIdReceipt(rr, req, "3", "n2", proapi.PutPatronRequestsIdNotificationsNotificationIdReceiptParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusNotFound, rr.Code)
	assert.Contains(t, rr.Body.String(), "not found")
}

func TestPutPatronRequestsIdNotificationsNotificationIdReceiptErrorBecauseOfBodyMissing(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, new(mocks.MockEventRepositoryError), tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("PUT", "/", nil)
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsIdNotificationsNotificationIdReceipt(rr, req, "3", "n1", proapi.PutPatronRequestsIdNotificationsNotificationIdReceiptParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "body is required")
}

func TestPutPatronRequestsIdNotificationsNotificationIdReceiptErrorBecauseOfBody(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, new(mocks.MockEventRepositoryError), tenant.NewResolver(), nil, 10)
	body := "{\"receipt"
	req, _ := http.NewRequest("PUT", "/", bytes.NewBufferString(body))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsIdNotificationsNotificationIdReceipt(rr, req, "3", "n1", proapi.PutPatronRequestsIdNotificationsNotificationIdReceiptParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "unexpected EOF")
}

func TestPutPatronRequestsIdNotificationsNotificationIdReceiptPrDoesNotOwn(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, new(mocks.MockEventRepositoryError), tenant.NewResolver(), nil, 10)
	body := "{\"receipt\": \"SEEN\"}"
	req, _ := http.NewRequest("PUT", "/", bytes.NewBufferString(body))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsIdNotificationsNotificationIdReceipt(rr, req, "3", "n4", proapi.PutPatronRequestsIdNotificationsNotificationIdReceiptParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusNotFound, rr.Code)
	assert.Contains(t, rr.Body.String(), "not found")
}

func TestPutPatronRequestsIdNotificationsNotificationIdReceiptFailedToSave(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, new(mocks.MockEventRepositoryError), tenant.NewResolver(), nil, 10)
	body := "{\"receipt\": \"SEEN\"}"
	req, _ := http.NewRequest("PUT", "/", bytes.NewBufferString(body))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsIdNotificationsNotificationIdReceipt(rr, req, "4", "4", proapi.PutPatronRequestsIdNotificationsNotificationIdReceiptParams{Symbol: &symbol, Side: &proapiBorrowingSide})
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "DB error")
}

func TestGetStateModelBatchActions(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, new(mocks.MockEventRepositoryError), tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	handler.GetStateModelBatchActions(rr, req, proapi.GetStateModelBatchActionsParams{})
	assert.Equal(t, http.StatusOK, rr.Code)
	var actions []proapi.BatchActionDefault
	err := json.Unmarshal(rr.Body.Bytes(), &actions)
	assert.NoError(t, err)
	assert.Len(t, actions, 8)
	// Clients key translated titles off titleKey, so each default needs a distinct one.
	seen := map[string]bool{}
	foundArchives := map[string]bool{}
	for _, action := range actions {
		assert.NotEmpty(t, action.TitleKey)
		assert.False(t, seen[action.TitleKey], "duplicate titleKey %s", action.TitleKey)
		seen[action.TitleKey] = true
		if action.ActionName == "archive-borrowing-requests" || action.ActionName == "archive-lending-requests" || action.ActionName == "archive-ill-transactions" {
			foundArchives[string(action.ActionName)] = true
			assert.Equal(t, string(action.ActionName), action.TitleKey)
			expectedTitle := "Archive closed borrowing requests"
			expectedQuery := "terminal_state = true"
			switch action.ActionName {
			case "archive-lending-requests":
				expectedTitle = "Archive closed lending requests"
			case "archive-ill-transactions":
				expectedTitle = "Archive completed external borrowing transactions"
				expectedQuery = "last_supplier_status==LoanCompleted or last_supplier_status==CopyCompleted or last_supplier_status==Unfilled"
			}
			assert.Equal(t, expectedTitle, action.Title)
			assert.Equal(t, "FREQ=DAILY;BYHOUR=3", action.Schedule)
			assert.Equal(t, expectedQuery, action.BatchQuery)
			if assert.NotNil(t, action.ActionParams) {
				assert.Equal(t, map[string]any{"interval": "720h", "anonymize": false}, *action.ActionParams)
			}
		}
	}
	assert.True(t, foundArchives["archive-borrowing-requests"], "borrowing archive default is missing")
	assert.True(t, foundArchives["archive-lending-requests"], "lending archive default is missing")
	assert.True(t, foundArchives["archive-ill-transactions"], "ILL transaction archive default is missing")
}

func TestGetStateModelTemplates(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, new(mocks.MockEventRepositoryError), tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	handler.GetStateModelTemplates(rr, req, proapi.GetStateModelTemplatesParams{})
	assert.Equal(t, http.StatusOK, rr.Code)
	var templates []proapi.CreateTemplate
	err := json.Unmarshal(rr.Body.Bytes(), &templates)
	assert.NoError(t, err)
	assert.Len(t, templates, 9)
	labels := make([]string, 0, len(templates))
	for _, template := range templates {
		assert.NotEmpty(t, template.Title)
		assert.NotEmpty(t, template.Labels)
		labels = append(labels, template.Labels...)
	}
	assert.ElementsMatch(t, []string{
		"new-request-notification",
		"received-notification",
		"copy-completed-notification",
		"unfilled-notification",
		"cancelled-notification",
		"over-limit-notification",
		"new-supply-request-notification",
		"pullslip-email",
		"pullslip-pdf",
	}, labels)
}

func TestGetTemplatesPlaceholders(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, new(mocks.MockEventRepositoryError), tenant.NewResolver(), nil, 10)
	req := httptest.NewRequest(http.MethodGet, "/templates/placeholders", nil)
	rr := httptest.NewRecorder()

	handler.GetTemplatesPlaceholders(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))
	var responseFields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &responseFields))
	assert.Contains(t, responseFields, "singleRecord")
	assert.Contains(t, responseFields, "batchRecord")
	assert.NotContains(t, responseFields, "pullSlip")
	assert.NotContains(t, responseFields, "batchEmail")
	var placeholders proapi.TemplatePlaceholders
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &placeholders))
	require.Len(t, placeholders.SingleRecord, 36)
	assert.Equal(t, proapi.TemplatePlaceholder{
		Placeholder: "{{.ReqId}}",
		Description: "Requester request identifier",
	}, placeholders.SingleRecord[0])
	assert.Equal(t, proapi.TemplatePlaceholder{
		Placeholder: "{{range .Items}}{{.Title}}{{end}}",
		Description: "Title of the item",
	}, placeholders.SingleRecord[31])
	require.Len(t, placeholders.BatchRecord, 3)
	assert.Equal(t, []proapi.TemplatePlaceholder{
		{Placeholder: "{{.FullCount}}", Description: "Total number of requests matched by the batch query"},
		{Placeholder: "{{.ActualCount}}", Description: "Number of requests included in the batch email"},
		{Placeholder: "{{.BatchQuery}}", Description: "Query used to select requests for the batch"},
	}, placeholders.BatchRecord)
}

func TestValidateTemplateRendering(t *testing.T) {
	patronSubject := "Request {{.ReqId}}"
	batchSubject := "{{.ActualCount}} requests"
	unsupportedSubject := "Request {{.Unsupported}}"
	conditionalUnsupportedSubject := "{{if .Title}}{{.Unsupported}}{{end}}"

	for _, tc := range []struct {
		name        string
		purpose     proapi.TemplatePurpose
		contentType proapi.TemplateContentType
		body        string
		subject     *string
		labels      []string
		wantErr     string
	}{
		{
			name:        "patron request email",
			purpose:     proapi.Email,
			contentType: proapi.Html,
			body:        "<p>{{.PatronName}}</p>",
			subject:     &patronSubject,
		},
		{
			name:        "batch email",
			purpose:     proapi.Email,
			contentType: proapi.Text,
			body:        "{{.FullCount}} requests for {{.BatchQuery}}",
			subject:     &batchSubject,
			labels:      []string{"pullslip-email"},
		},
		{
			name:        "batch email with arbitrary label",
			purpose:     proapi.Email,
			contentType: proapi.Text,
			body:        "{{.ActualCount}} requests",
			subject:     &batchSubject,
			labels:      []string{"pullslips"},
		},
		{
			name:        "pullslip",
			purpose:     proapi.Pullslip,
			contentType: proapi.Html,
			body:        "<p>{{.BarcodeBase64}}</p>",
			subject:     &unsupportedSubject,
		},
		{
			name:        "pullslip requires html content type",
			purpose:     proapi.Pullslip,
			contentType: proapi.Text,
			body:        "Pull slip {{.ReqId}}",
			wantErr:     "HTML",
		},
		{
			name:        "pullslip html context validation",
			purpose:     proapi.Pullslip,
			contentType: proapi.Html,
			body:        `{{if .Title}}<a href="{{end}}{{.Author}}`,
			wantErr:     "body",
		},
		{
			name:        "invalid body syntax",
			purpose:     proapi.Email,
			contentType: proapi.Text,
			body:        "{{.Unclosed",
			wantErr:     "body",
		},
		{
			name:        "unsupported body placeholder",
			purpose:     proapi.Pullslip,
			contentType: proapi.Html,
			body:        "{{.Unsupported}}",
			wantErr:     "Unsupported",
		},
		{
			name:        "unsupported subject placeholder",
			purpose:     proapi.Email,
			contentType: proapi.Text,
			body:        "Request ready",
			subject:     &unsupportedSubject,
			wantErr:     "subject",
		},
		{
			name:        "unsupported subject placeholder in unexecuted branch",
			purpose:     proapi.Email,
			contentType: proapi.Text,
			body:        "Request ready",
			subject:     &conditionalUnsupportedSubject,
			wantErr:     "Unsupported",
		},
		{
			name:        "mixed email contexts",
			purpose:     proapi.Email,
			contentType: proapi.Text,
			body:        "{{.ReqId}}",
			subject:     &batchSubject,
			wantErr:     "does not render",
		},
		{
			name:        "mixed batch and notification labels",
			purpose:     proapi.Email,
			contentType: proapi.Text,
			body:        "{{.BatchQuery}}",
			labels:      []string{"pullslip-email", "received-notification"},
			wantErr:     "cannot combine",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			labels := tc.labels
			if len(labels) == 0 {
				labels = []string{"received-notification"}
			}
			err := prservice.ValidateTemplateRendering(tc.purpose, tc.contentType, tc.body, tc.subject, labels)
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestTemplateSaveEndpointsRejectRenderingErrorsBeforeSave(t *testing.T) {
	for _, tc := range []struct {
		name     string
		call     func(PatronRequestApiHandler, *httptest.ResponseRecorder, *http.Request)
		body     string
		want     string
		template templateErrorDetails
	}{
		{
			name: "create",
			body: `{"title":"Invalid","purpose":"email","body":"{{.Unsupported}}","contentType":"text","labels":["received-notification"]}`,
			call: func(handler PatronRequestApiHandler, rr *httptest.ResponseRecorder, req *http.Request) {
				handler.PostTemplates(rr, req, proapi.PostTemplatesParams{Symbol: &symbol})
			},
			want:     "Unsupported",
			template: templateErrorDetails{part: "body", line: 1, column: 3, message: "unknown field Unsupported"},
		},
		{
			name: "update",
			body: `{"title":"Invalid","subject":"{{.Unsupported}}","body":"Request ready","contentType":"text","labels":["received-notification"]}`,
			call: func(handler PatronRequestApiHandler, rr *httptest.ResponseRecorder, req *http.Request) {
				handler.PutTemplatesId(rr, req, "template-1", proapi.PutTemplatesIdParams{Symbol: &symbol})
			},
			want:     "Unsupported",
			template: templateErrorDetails{part: "subject", line: 1, column: 3, message: "unknown field Unsupported"},
		},
		{
			name: "batch template with patron request placeholder",
			body: `{"title":"Invalid","purpose":"email","subject":"Pull slips","body":"Request {{.ReqId}}","contentType":"text","labels":["pullslip-email"]}`,
			call: func(handler PatronRequestApiHandler, rr *httptest.ResponseRecorder, req *http.Request) {
				handler.PostTemplates(rr, req, proapi.PostTemplatesParams{Symbol: &symbol})
			},
			want:     "ReqId",
			template: templateErrorDetails{part: "body", line: 1, column: 11, message: "unknown field ReqId"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &PrRepoTemplateCapture{template: pr_db.Template{
				ID:      "template-1",
				Owner:   symbol,
				Purpose: string(proapi.Email),
			}}
			handler := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
			req := httptest.NewRequest(http.MethodPost, "/templates", strings.NewReader(tc.body))
			rr := httptest.NewRecorder()

			tc.call(handler, rr, req)

			assert.Equal(t, http.StatusBadRequest, rr.Code)
			assert.Contains(t, rr.Body.String(), tc.want)
			assertTemplateErrorDetails(t, rr.Body.Bytes(), &tc.template)
			assert.Zero(t, repo.saveCalls)
		})
	}
}

func postTemplatesPreview(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req := httptest.NewRequest(http.MethodPost, "/templates/preview", strings.NewReader(body))
	rr := httptest.NewRecorder()
	handler.PostTemplatesPreview(rr, req, proapi.PostTemplatesPreviewParams{Symbol: &symbol})
	return rr
}

func pdfPages(t *testing.T, pdf []byte) []string {
	t.Helper()
	parsed, err := reader.Parse(pdf)
	require.NoError(t, err)
	var pages []string
	for i := range parsed.PageCount() {
		page, err := parsed.Page(i)
		require.NoError(t, err)
		text, err := page.ExtractText()
		require.NoError(t, err)
		pages = append(pages, strings.TrimSpace(text))
	}
	return pages
}

func TestPostTemplatesPreviewPullslipRendersEverySampleInOrder(t *testing.T) {
	rr := postTemplatesPreview(t, `{"body":"<p>SLIP {{.ReqId}}</p>"}`)

	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, "application/pdf", rr.Header().Get("Content-Type"))
	assert.Equal(t, []string{
		"SLIP REQ-2026-00417",
		"SLIP US-REQ-CONSORTIUM-2026-0000419",
		"SLIP REQ-7",
		"SLIP REQ-2026-00418",
	}, pdfPages(t, rr.Body.Bytes()))
}

func TestPostTemplatesPreviewUsesFirstLabelAsTemplateName(t *testing.T) {
	body := `{"labels":["pullslip-pdf"],"body":"{{define \"pullslip-pdf\"}}<p>SLIP {{.ReqId}}</p>{{end}}"}`
	rr := postTemplatesPreview(t, body)

	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, "SLIP REQ-2026-00417", pdfPages(t, rr.Body.Bytes())[0])
}

func TestPostTemplatesPreviewRequiresTenantWithoutRequestIds(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver().WithTenantToSymbol("ISIL:DK-{tenant}"), nil, 10)
	body := `{"body":"<p>{{.ReqId}}</p>"}`
	req := httptest.NewRequest(http.MethodPost, "/broker/templates/preview", strings.NewReader(body))
	rr := httptest.NewRecorder()
	handler.PostTemplatesPreview(rr, req, proapi.PostTemplatesPreviewParams{})

	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), tenant.OkapiTenantHeader+" must be specified")
}

type templateErrorDetails struct {
	part, sample, message string
	line, column          int
}

func assertTemplateErrorDetails(t *testing.T, body []byte, want *templateErrorDetails) {
	t.Helper()
	var resp proapi.Error
	require.NoError(t, json.Unmarshal(body, &resp))
	if want == nil {
		assert.Nil(t, resp.Template)
		return
	}
	require.NotNil(t, resp.Template)
	got := templateErrorDetails{part: string(resp.Template.Part), message: resp.Template.Message}
	if resp.Template.Sample != nil {
		got.sample = *resp.Template.Sample
	}
	if resp.Template.Line != nil {
		got.line = *resp.Template.Line
	}
	if resp.Template.Column != nil {
		got.column = *resp.Template.Column
	}
	assert.Equal(t, *want, got)
}

func TestPostTemplatesPreviewRejectsBadRequests(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		want     string
		template *templateErrorDetails
	}{
		{"no body", ``, "body is required", nil},
		{"parse error with line", `{"body":"<p>\n{{.Title}\n</p>"}`, "template:2:",
			&templateErrorDetails{part: "body", line: 2, message: "bad character U+007D '}'"}},
		{"unknown field with line", `{"body":"<p>\n\n{{.Nope}}</p>"}`, "template:3:",
			&templateErrorDetails{part: "body", line: 3, column: 3, message: "unknown field Nope"}},
		{"batch placeholder", `{"body":"{{.FullCount}}"}`, "FullCount",
			&templateErrorDetails{part: "body", line: 1, column: 3, message: "unknown field FullCount"}},
		{"fails on one sample", `{"body":"<p>{{if .Title}}{{index .Title 40}}{{end}}</p>"}`, "sample typical: template body:",
			&templateErrorDetails{part: "body", sample: "typical", line: 1, column: 19, message: `executing "template" at <index .Title 40>: error calling index: index out of range: 40`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := postTemplatesPreview(t, tc.body)

			assert.Equal(t, http.StatusBadRequest, rr.Code)
			assert.Contains(t, rr.Body.String(), tc.want)
			assertTemplateErrorDetails(t, rr.Body.Bytes(), tc.template)
		})
	}
}

type PrRepoError struct {
	mock.Mock
	pr_db.PgPrRepo
	counter          int64
	lastInternalNote pgtype.Text
}

type PrRepoOkapiOwner struct {
	PrRepoError
}

type PrRepoTerminal struct {
	PrRepoError
}

type PrRepoCopyWillSupply struct {
	PrRepoError
}

type PrRepoTemplateCapture struct {
	PrRepoError
	template  pr_db.Template
	saveCalls int
}

func (r *PrRepoTemplateCapture) GetTemplateByIdAndOwner(_ common.ExtendedContext, id string, owner string) (pr_db.Template, error) {
	if r.template.ID != id || r.template.Owner != owner {
		return pr_db.Template{}, pgx.ErrNoRows
	}
	return r.template, nil
}

func (r *PrRepoTemplateCapture) SaveTemplate(_ common.ExtendedContext, params pr_db.SaveTemplateParams) (pr_db.Template, error) {
	r.saveCalls++
	return pr_db.Template(params), nil
}

func (r *PrRepoCopyWillSupply) GetPatronRequestById(ctx common.ExtendedContext, id string) (pr_db.PatronRequest, error) {
	if id != "copy-will-supply" {
		return r.PrRepoError.GetPatronRequestById(ctx, id)
	}
	return pr_db.PatronRequest{
		ID:             id,
		State:          prservice.LenderStateWillSupply,
		Side:           prservice.SideLending,
		SupplierSymbol: pgtype.Text{String: symbol, Valid: true},
		IllRequest:     validIllRequest(),
	}, nil
}

func (r *PrRepoOkapiOwner) GetPatronRequestById(ctx common.ExtendedContext, id string) (pr_db.PatronRequest, error) {
	if id == "3" {
		return pr_db.PatronRequest{ID: id, State: prservice.BorrowerStateNeedsReview, Side: prservice.SideBorrowing, RequesterSymbol: pgtype.Text{String: "ISIL:DK-TENANT1", Valid: true}}, nil
	}
	return r.PrRepoError.GetPatronRequestById(ctx, id)
}

func (r *PrRepoTerminal) GetPatronRequestById(ctx common.ExtendedContext, id string) (pr_db.PatronRequest, error) {
	if id == "3" {
		return pr_db.PatronRequest{ID: id, State: prservice.BorrowerStateCompleted, Side: prservice.SideBorrowing, RequesterSymbol: pgtype.Text{String: symbol, Valid: true}, TerminalState: true}, nil
	}
	return r.PrRepoError.GetPatronRequestById(ctx, id)
}

func (r *PrRepoOkapiOwner) GetPatronRequestSearchView(ctx common.ExtendedContext, id string) (pr_db.PatronRequestSearchView, error) {
	pr, err := r.GetPatronRequestById(ctx, id)
	return patronRequestSearchViewFromPatronRequest(pr, false), err
}

type PrRepoCapture struct {
	PrRepoError
	pgcql pgcql.Query
}

type PrRepoNotificationsCapture struct {
	PrRepoError
	lastParams    *pr_db.GetNotificationsByPrIdParams
	notifications []pr_db.Notification
	fullCount     int64
}

func (r *PrRepoCapture) ListPatronRequests(ctx common.ExtendedContext, args pr_db.ListPatronRequestsParams, pgcql pgcql.Query) ([]pr_db.PatronRequest, int64, error) {
	r.pgcql = pgcql
	return []pr_db.PatronRequest{}, 0, nil
}

func (r *PrRepoCapture) ListPatronRequestsSearchView(ctx common.ExtendedContext, args pr_db.ListPatronRequestsParams, pgcql pgcql.Query) ([]pr_db.PatronRequestSearchView, int64, error) {
	r.pgcql = pgcql
	return []pr_db.PatronRequestSearchView{}, 0, nil
}

func (r *PrRepoNotificationsCapture) GetNotificationsByPrId(ctx common.ExtendedContext, params pr_db.GetNotificationsByPrIdParams) ([]pr_db.Notification, int64, error) {
	paramsCopy := params
	r.lastParams = &paramsCopy
	return r.notifications, r.fullCount, nil
}

func (r *PrRepoError) WithTxFunc(ctx common.ExtendedContext, fn func(repo pr_db.PrRepo) error) error {
	return fn(r)
}

func (r *PrRepoError) GetPatronRequestById(ctx common.ExtendedContext, id string) (pr_db.PatronRequest, error) {
	switch id {
	case "2":
		return pr_db.PatronRequest{}, pgx.ErrNoRows
	case "3", "4":
		return pr_db.PatronRequest{ID: id, State: prservice.BorrowerStateNew, Side: prservice.SideBorrowing, RequesterSymbol: pgtype.Text{String: symbol, Valid: true}}, nil
	case "5":
		return pr_db.PatronRequest{ID: id, State: prservice.BorrowerStateNeedsReview, Side: prservice.SideBorrowing, RequesterSymbol: pgtype.Text{String: symbol, Valid: true}}, nil
	default:
		return pr_db.PatronRequest{}, errors.New("DB error")
	}
}

func (r *PrRepoError) GetPatronRequestSearchView(ctx common.ExtendedContext, id string) (pr_db.PatronRequestSearchView, error) {
	pr, err := r.GetPatronRequestById(ctx, id)
	return patronRequestSearchViewFromPatronRequest(pr, false), err
}

func (r *PrRepoError) ListPatronRequests(ctx common.ExtendedContext, args pr_db.ListPatronRequestsParams, pgcql pgcql.Query) ([]pr_db.PatronRequest, int64, error) {
	return []pr_db.PatronRequest{}, 0, errors.New("DB error")
}

func (r *PrRepoError) ListPatronRequestsSearchView(ctx common.ExtendedContext, args pr_db.ListPatronRequestsParams, pgcql pgcql.Query) ([]pr_db.PatronRequestSearchView, int64, error) {
	return []pr_db.PatronRequestSearchView{}, 0, errors.New("DB error")
}

func (r *PrRepoError) UpdatePatronRequest(ctx common.ExtendedContext, params pr_db.UpdatePatronRequestParams) (pr_db.PatronRequest, error) {
	return pr_db.PatronRequest{}, errors.New("DB error")
}

func (r *PrRepoError) UpdatePatronRequestInternalNote(ctx common.ExtendedContext, id string, internalNote pgtype.Text) error {
	r.lastInternalNote = internalNote
	if id == "4" {
		return nil
	}
	return errors.New("DB error")
}

func (r *PrRepoError) CreatePatronRequest(ctx common.ExtendedContext, params pr_db.CreatePatronRequestParams) (pr_db.PatronRequest, error) {
	return pr_db.PatronRequest{}, errors.New("DB error")
}

func (r *PrRepoError) DeletePatronRequest(ctx common.ExtendedContext, id string) error {
	if id == "4" {
		return nil
	}
	return errors.New("DB error")
}

func (r *PrRepoError) GetNextHrid(ctx common.ExtendedContext, prefix string) (string, error) {
	r.counter++
	return strings.ToUpper(prefix) + "-" + strconv.FormatInt(r.counter, 10), nil
}

func (r *PrRepoError) GetNotificationsByPrId(ctx common.ExtendedContext, params pr_db.GetNotificationsByPrIdParams) ([]pr_db.Notification, int64, error) {
	return []pr_db.Notification{}, int64(0), errors.New("DB error")
}

func (r *PrRepoError) SaveNotification(ctx common.ExtendedContext, params pr_db.SaveNotificationParams) (pr_db.Notification, error) {
	if params.ID == "4" || params.PrID == "3" {
		return pr_db.Notification{}, errors.New("DB error")
	}
	return pr_db.Notification(params), nil
}

func (r *PrRepoError) GetNotificationById(ctx common.ExtendedContext, id string) (pr_db.Notification, error) {
	switch id {
	case "n2":
		return pr_db.Notification{}, pgx.ErrNoRows
	case "n3":
		return pr_db.Notification{}, errors.New("DB error")
	default:
		return pr_db.Notification{ID: id, PrID: id}, nil
	}
}

func (r *PrRepoError) GetPatronRequestsFacets(_ common.ExtendedContext, _ []string, _ pgcql.Query) ([]pr_db.Facet, error) {
	return nil, errors.New("DB error")
}

type PrRepoFacetsUnsupported struct {
	PrRepoCapture
}

func (r *PrRepoFacetsUnsupported) GetPatronRequestsFacets(_ common.ExtendedContext, _ []string, _ pgcql.Query) ([]pr_db.Facet, error) {
	return nil, fmt.Errorf("%w: nosuch", pr_db.ErrUnsupportedFacet)
}

type MockIso18626Handler struct {
	mock.Mock
	handler.Iso18626Handler
}

type MockEventBus struct {
	mock.Mock
	events.EventBus
}

func (h *MockEventBus) CreateTask(id string, eventName events.EventName, data events.EventData, eventDomain events.EventDomain, parentId *string, target events.SignalTarget) (string, error) {
	return "", errors.New("DB error")
}

type MockEventBusCapture struct {
	MockEventBus
	lastEventName events.EventName
	lastData      events.EventData
}

func (h *MockEventBusCapture) CreateTask(id string, eventName events.EventName, data events.EventData, eventDomain events.EventDomain, parentId *string, target events.SignalTarget) (string, error) {
	h.lastEventName = eventName
	h.lastData = data
	return uuid.NewString(), nil
}

type MockActionTaskProcessor struct{}

func (m *MockActionTaskProcessor) ProcessInvokeActionTask(ctx common.ExtendedContext, event events.Event) (events.Event, error) {
	return events.Event{
		ID:          event.ID,
		EventStatus: events.EventStatusSuccess,
		ResultData: events.EventResult{
			CommonEventData: events.CommonEventData{
				ActionResult: &events.ActionResult{Outcome: prservice.ActionOutcomeSuccess},
			},
		},
	}, nil
}

type MockActionTaskProcessorExclusiveError struct{}

type MockActionTaskProcessorProblem struct{}

func (m *MockActionTaskProcessorProblem) ProcessInvokeActionTask(ctx common.ExtendedContext, event events.Event) (events.Event, error) {
	status, result := events.NewProblemResult("notification failed", "email template body: unknown field UnknownPlaceholder")
	result.ActionResult = &events.ActionResult{Outcome: prservice.ActionOutcomeFailure}
	return events.Event{ID: event.ID, EventStatus: status, ResultData: *result}, nil
}

func (m *MockActionTaskProcessorExclusiveError) ProcessInvokeActionTask(ctx common.ExtendedContext, event events.Event) (events.Event, error) {
	return events.Event{
		ID:          event.ID,
		EventStatus: events.EventStatusError,
		ResultData: events.EventResult{
			CommonEventData: events.CommonEventData{
				EventError: &events.EventError{Message: "another invoke-action task in progress"},
			},
		},
	}, nil
}

// --- PutPatronRequestsId tests ---

// illRepoNoTx returns pgx.ErrNoRows for GetIllTransactionByRequesterRequestId,
// meaning no ILL transaction has been sent for the given patron request yet.
// PrRepoUpdateCapture captures the params passed to UpdatePatronRequest and returns success.
type PrRepoUpdateCapture struct {
	PrRepoError
	lastUpdateParams *pr_db.UpdatePatronRequestParams
	state            pr_db.PatronRequestState
	pickupLocationID pgtype.UUID
}

func (r *PrRepoUpdateCapture) GetPatronRequestById(ctx common.ExtendedContext, id string) (pr_db.PatronRequest, error) {
	if id == "3" {
		state := r.state
		if state == "" {
			state = prservice.BorrowerStateNeedsReview
		}
		return pr_db.PatronRequest{ID: id, RequesterPickupLocationID: r.pickupLocationID, State: state, Side: prservice.SideBorrowing, RequesterSymbol: pgtype.Text{String: symbol, Valid: true}, InternalNote: pgtype.Text{String: "original note", Valid: true}, Patron: pgtype.Text{String: "original patron", Valid: true}}, nil
	}
	return r.PrRepoError.GetPatronRequestById(ctx, id)
}

func (r *PrRepoUpdateCapture) UpdatePatronRequest(ctx common.ExtendedContext, params pr_db.UpdatePatronRequestParams) (pr_db.PatronRequest, error) {
	paramsCopy := params
	r.lastUpdateParams = &paramsCopy
	return pr_db.PatronRequest(paramsCopy), nil
}

// PrRepoUpdateCapturePreset embeds PrRepoUpdateCapture but returns a PR with a preset CreatedAt for id "3".
type PrRepoUpdateCapturePreset struct {
	PrRepoUpdateCapture
	presetCreatedAt pgtype.Timestamp
}

func (r *PrRepoUpdateCapturePreset) GetPatronRequestById(ctx common.ExtendedContext, id string) (pr_db.PatronRequest, error) {
	pr, err := r.PrRepoUpdateCapture.GetPatronRequestById(ctx, id)
	if err == nil {
		pr.CreatedAt = r.presetCreatedAt
	}
	return pr, err
}

// PrRepoWrongOwner returns a PR whose RequesterSymbol does not match the requesting symbol.
type PrRepoWrongOwner struct {
	PrRepoError
}

// PrRepoLendingSide returns a lending-side PR for id "3".
type PrRepoLendingSide struct {
	PrRepoError
}

// PrRepoBranchOwner returns a borrowing-side PR for id "3" whose RequesterSymbol
// is "ISIL:S1" — the branch symbol that MockIllRepositorySuccess returns for any
// peer, allowing a test to reach the requesterSymbol mismatch check.
type PrRepoBranchOwner struct {
	PrRepoError
}

func (r *PrRepoBranchOwner) GetPatronRequestById(ctx common.ExtendedContext, id string) (pr_db.PatronRequest, error) {
	if id == "3" {
		return pr_db.PatronRequest{
			ID:              id,
			State:           prservice.BorrowerStateNew,
			Side:            prservice.SideBorrowing,
			RequesterSymbol: pgtype.Text{String: "ISIL:S1", Valid: true},
		}, nil
	}
	return r.PrRepoError.GetPatronRequestById(ctx, id)
}

func (r *PrRepoWrongOwner) GetPatronRequestById(ctx common.ExtendedContext, id string) (pr_db.PatronRequest, error) {
	if id == "3" {
		return pr_db.PatronRequest{
			ID:              id,
			State:           prservice.BorrowerStateNew,
			Side:            prservice.SideBorrowing,
			RequesterSymbol: pgtype.Text{String: "ISIL:OTHER", Valid: true},
		}, nil
	}
	return r.PrRepoError.GetPatronRequestById(ctx, id)
}

func (r *PrRepoLendingSide) GetPatronRequestById(ctx common.ExtendedContext, id string) (pr_db.PatronRequest, error) {
	if id == "3" {
		return pr_db.PatronRequest{
			ID:             id,
			State:          prservice.BorrowerStateNew,
			Side:           prservice.SideLending,
			SupplierSymbol: pgtype.Text{String: symbol, Valid: true},
		}, nil
	}
	return r.PrRepoError.GetPatronRequestById(ctx, id)
}

func putBody(t *testing.T, id string, illReq iso18626.Request) *bytes.Buffer {
	t.Helper()
	toUpdate := proapi.CreatePatronRequest{
		Id:              &id,
		RequesterSymbol: &symbol,
		IllRequest:      illReq,
	}
	jsonBytes, err := json.Marshal(toUpdate)
	assert.NoError(t, err)
	return bytes.NewBuffer(jsonBytes)
}

func TestPutPatronRequestsIdMissingBody(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("PUT", "/", nil)
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsId(rr, req, "3", proapi.PutPatronRequestsIdParams{})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "body is required")
}

func TestPutPatronRequestsIdInvalidJson(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("PUT", "/", bytes.NewBufferString("{bad json"))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsId(rr, req, "3", proapi.PutPatronRequestsIdParams{})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
}

func TestPutPatronRequestsIdEmptySymbol(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	body := proapi.CreatePatronRequest{IllRequest: validIllRequest()}
	jsonBytes, _ := json.Marshal(body)
	req, _ := http.NewRequest("PUT", "/", bytes.NewBuffer(jsonBytes))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsId(rr, req, "3", proapi.PutPatronRequestsIdParams{})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "symbol must be specified")
}

func TestPutPatronRequestsIdMissingId(t *testing.T) {
	repo := new(PrRepoUpdateCapture)
	handler := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	body := proapi.CreatePatronRequest{RequesterSymbol: &symbol, IllRequest: validIllRequest()}
	jsonBytes, _ := json.Marshal(body)
	req, _ := http.NewRequest("PUT", "/", bytes.NewBuffer(jsonBytes))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsId(rr, req, "3", proapi.PutPatronRequestsIdParams{})
	assert.Equal(t, http.StatusOK, rr.Code)
	if assert.NotNil(t, repo.lastUpdateParams) {
		assert.Equal(t, "3", repo.lastUpdateParams.ID)
	}
}

func TestPutPatronRequestsIdIdMismatch(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	otherId := "other-id"
	body := proapi.CreatePatronRequest{Id: &otherId, RequesterSymbol: &symbol, IllRequest: validIllRequest()}
	jsonBytes, _ := json.Marshal(body)
	req, _ := http.NewRequest("PUT", "/", bytes.NewBuffer(jsonBytes))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsId(rr, req, "3", proapi.PutPatronRequestsIdParams{})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "patron request id does not match")
}

func TestPutPatronRequestsIdNewStateIsEditable(t *testing.T) {
	repo := new(PrRepoUpdateCapture)
	handler := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("PUT", "/", putBody(t, "3", validIllRequest()))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsId(rr, req, "3", proapi.PutPatronRequestsIdParams{})
	assert.Equal(t, http.StatusOK, rr.Code)
	if assert.NotNil(t, repo.lastUpdateParams) {
		assert.Equal(t, "3", repo.lastUpdateParams.ID)
	}
}

func TestPutPatronRequestsIdDuplicateStateIsEditable(t *testing.T) {
	repo := &PrRepoUpdateCapture{state: prservice.BorrowerStateDuplicate}
	handler := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("PUT", "/", putBody(t, "3", validIllRequest()))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsId(rr, req, "3", proapi.PutPatronRequestsIdParams{})
	assert.Equal(t, http.StatusOK, rr.Code)
	if assert.NotNil(t, repo.lastUpdateParams) {
		assert.Equal(t, prservice.BorrowerStateDuplicate, repo.lastUpdateParams.State)
	}
}

func TestPutPatronRequestsIdPreservesStateApplicability(t *testing.T) {
	const source = `{"name":"example","states":[
		{"name":"NEW","side":"REQUESTER","initial":true,"actions":[
			{"name":"validate-patron","appliesTo":{"serviceTypes":["Loan"],"requestTypes":["New"]},"transitions":{"review":"INVALID_PATRON"}},
			{"name":"close-request","transitions":{"success":"MANUALLY_CLOSED"}}
		]},
		{"name":"INVALID_PATRON","side":"REQUESTER","editable":true,"appliesTo":{"serviceTypes":["Loan"],"requestTypes":["New"]},"actions":[
			{"name":"close-request","transitions":{"success":"MANUALLY_CLOSED"}}
		]},
		{"name":"MANUALLY_CLOSED","side":"REQUESTER","terminal":true}
	]}`
	models := &prservice.StateModelService{}
	model, err := models.GetStateModel("default")
	require.NoError(t, err)
	*model = proapi.StateModel{}
	require.NoError(t, json.Unmarshal([]byte(source), model))
	require.NoError(t, prservice.ValidateStateModel(model))

	for _, tc := range []struct {
		name        string
		serviceType iso18626.TypeServiceType
		requestType iso18626.TypeRequestType
		wantStatus  int
	}{
		{"applicable types", iso18626.TypeServiceTypeLoan, iso18626.TypeRequestTypeNew, http.StatusOK},
		{"inapplicable request type", iso18626.TypeServiceTypeLoan, iso18626.TypeRequestTypeRetry, http.StatusBadRequest},
		{"inapplicable service type", iso18626.TypeServiceTypeCopy, iso18626.TypeRequestTypeNew, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &PrRepoUpdateCapture{state: prservice.BorrowerStateInvalidPatron}
			api := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
			api.SetActionMappingService(prservice.ActionMappingService{SMService: models})
			ill := validIllRequest()
			ill.ServiceInfo.ServiceType = tc.serviceType
			ill.ServiceInfo.RequestType = &tc.requestType
			request := httptest.NewRequest(http.MethodPut, "/", putBody(t, "3", ill))
			response := httptest.NewRecorder()
			api.PutPatronRequestsId(response, request, "3", proapi.PutPatronRequestsIdParams{})
			require.Equal(t, tc.wantStatus, response.Code, response.Body.String())
			if tc.wantStatus == http.StatusBadRequest {
				assert.Nil(t, repo.lastUpdateParams)
				assert.Contains(t, response.Body.String(), "updated service or request type")
			} else {
				require.NotNil(t, repo.lastUpdateParams)
				assert.Equal(t, prservice.BorrowerStateInvalidPatron, repo.lastUpdateParams.State)
			}
		})
	}
}

func TestPutPatronRequestsIdNotFound(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("PUT", "/", putBody(t, "2", validIllRequest()))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsId(rr, req, "2", proapi.PutPatronRequestsIdParams{})
	assert.Equal(t, http.StatusNotFound, rr.Code)
}

func TestPutPatronRequestsIdPrRepoError(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("PUT", "/", putBody(t, "1", validIllRequest()))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsId(rr, req, "1", proapi.PutPatronRequestsIdParams{})
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "DB error")
}

func TestPutPatronRequestsIdWrongOwner(t *testing.T) {
	// WithIllRepo on the resolver is required so that IsOwnerOf can look up branch symbols
	// without erroring; the mock returns no branch symbols for "ISIL:OTHER", producing 404.
	tenantResolver := tenant.NewResolver().WithIllRepo(new(mocks.MockIllRepositorySuccess))
	handler := NewPrApiHandler(new(PrRepoWrongOwner), mockEventBus, mockEventRepo, tenantResolver, nil, 10)
	req, _ := http.NewRequest("PUT", "/", putBody(t, "3", validIllRequest()))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsId(rr, req, "3", proapi.PutPatronRequestsIdParams{})
	assert.Equal(t, http.StatusNotFound, rr.Code)
}

func TestPutPatronRequestsIdUpdateError(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("PUT", "/", putBody(t, "5", validIllRequest()))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsId(rr, req, "5", proapi.PutPatronRequestsIdParams{})
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "DB error")
}

func TestPutPatronRequestsIdNotBorrowingSide(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoLendingSide), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("PUT", "/", putBody(t, "3", validIllRequest()))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsId(rr, req, "3", proapi.PutPatronRequestsIdParams{})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "only borrower-side patron requests can be updated")
}

func TestPutPatronRequestsIdRequesterSymbolMismatch(t *testing.T) {
	// "ISIL:DIFFERENT" is the body/request symbol; MockIllRepositorySuccess returns
	// "ISIL:S1" as a branch of that symbol, so ownership passes. The existing PR
	// stores "ISIL:S1" directly, which differs from the body symbol → mismatch error.
	tenantResolver := tenant.NewResolver().WithIllRepo(new(mocks.MockIllRepositorySuccess))
	handler := NewPrApiHandler(new(PrRepoBranchOwner), mockEventBus, mockEventRepo, tenantResolver, nil, 10)
	differentSymbol := "ISIL:DIFFERENT"
	id := "3"
	body := proapi.CreatePatronRequest{Id: &id, RequesterSymbol: &differentSymbol, IllRequest: validIllRequest()}
	jsonBytes, _ := json.Marshal(body)
	req, _ := http.NewRequest("PUT", "/", bytes.NewBuffer(jsonBytes))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsId(rr, req, "3", proapi.PutPatronRequestsIdParams{})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "requesterSymbol does not match existing patron request")
}

func TestPutPatronRequestsIdPreservesCreatedAt(t *testing.T) {
	originalCreatedAt := time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC)
	repo := &PrRepoUpdateCapturePreset{
		presetCreatedAt: pgtype.Timestamp{Valid: true, Time: originalCreatedAt},
	}
	handler := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	req, _ := http.NewRequest("PUT", "/", putBody(t, "3", validIllRequest()))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsId(rr, req, "3", proapi.PutPatronRequestsIdParams{})
	assert.Equal(t, http.StatusOK, rr.Code)
	if assert.NotNil(t, repo.lastUpdateParams) {
		assert.Equal(t, originalCreatedAt, repo.lastUpdateParams.IllRequest.Header.Timestamp.Time)
	}
}

func TestPutPatronRequestsIdOK(t *testing.T) {
	repo := new(PrRepoUpdateCapture)
	handler := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	id := "3"
	patron := "user-1"
	note := "staff note"
	toUpdate := proapi.CreatePatronRequest{
		Id:              &id,
		RequesterSymbol: &symbol,
		IllRequest:      validIllRequest(),
		Patron:          &patron,
		InternalNote:    &note,
	}
	jsonBytes, _ := json.Marshal(toUpdate)
	req, _ := http.NewRequest("PUT", "/", bytes.NewBuffer(jsonBytes))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsId(rr, req, "3", proapi.PutPatronRequestsIdParams{})
	assert.Equal(t, http.StatusOK, rr.Code)
	if assert.NotNil(t, repo.lastUpdateParams) {
		assert.Equal(t, validIllRequest().BibliographicInfo.Title, repo.lastUpdateParams.IllRequest.BibliographicInfo.Title)
		assert.True(t, repo.lastUpdateParams.Patron.Valid)
		assert.Equal(t, patron, repo.lastUpdateParams.Patron.String)
		assert.True(t, repo.lastUpdateParams.InternalNote.Valid)
		assert.Equal(t, note, repo.lastUpdateParams.InternalNote.String)
		assert.Equal(t, "default", repo.lastUpdateParams.StateModel)
	}
	var response proapi.PatronRequest
	err := json.Unmarshal(rr.Body.Bytes(), &response)
	assert.NoError(t, err)
	assert.Equal(t, id, response.Id)
}

func TestPutPatronRequestsIdNotePatronAbsent(t *testing.T) {
	repo := new(PrRepoUpdateCapture)
	handler := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	id := "3"
	toUpdate := proapi.CreatePatronRequest{
		Id:              &id,
		RequesterSymbol: &symbol,
		IllRequest:      validIllRequest(),
	}
	jsonBytes, _ := json.Marshal(toUpdate)
	req, _ := http.NewRequest("PUT", "/", bytes.NewBuffer(jsonBytes))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsId(rr, req, "3", proapi.PutPatronRequestsIdParams{})
	assert.Equal(t, http.StatusOK, rr.Code)
	if assert.NotNil(t, repo.lastUpdateParams) {
		assert.Equal(t, validIllRequest().BibliographicInfo.Title, repo.lastUpdateParams.IllRequest.BibliographicInfo.Title)
		assert.True(t, repo.lastUpdateParams.Patron.Valid)
		assert.Equal(t, "original patron", repo.lastUpdateParams.Patron.String)
		assert.Equal(t, "original note", repo.lastUpdateParams.InternalNote.String)
	}
	var response proapi.PatronRequest
	err := json.Unmarshal(rr.Body.Bytes(), &response)
	assert.NoError(t, err)
	assert.Equal(t, id, response.Id)
}

func TestPutPatronRequestsIdEmptyIllRequest(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	id := "5"
	body := proapi.CreatePatronRequest{Id: &id, RequesterSymbol: &symbol}
	// IllRequest is zero-valued, which parseAndValidateIllRequest rejects as errInvalidPatronRequest
	jsonBytes, _ := json.Marshal(body)
	req, _ := http.NewRequest("PUT", "/", bytes.NewBuffer(jsonBytes))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsId(rr, req, "5", proapi.PutPatronRequestsIdParams{})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "illRequest must not be empty")
}

func TestPutPatronRequestsIdInvalidBrokerSymbol(t *testing.T) {
	handler := NewPrApiHandler(new(PrRepoError), mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
	previousBrokerSymbol := brokerSymbol
	brokerSymbol = "BROKER"
	defer func() {
		brokerSymbol = previousBrokerSymbol
	}()
	req, _ := http.NewRequest("PUT", "/", putBody(t, "5", validIllRequest()))
	rr := httptest.NewRecorder()
	handler.PutPatronRequestsId(rr, req, "5", proapi.PutPatronRequestsIdParams{})
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), "invalid BROKER_SYMBOL")
}

func TestPatronRequestPickupLocationRoundTrip(t *testing.T) {
	var request proapi.CreatePatronRequest
	require.NoError(t, json.Unmarshal([]byte(`{"requesterSymbol":"ISIL:MAIN","requesterPickupLocationId":"11111111-1111-4111-8111-111111111111","illRequest":{}}`), &request))
	pr := buildDbPatronRequest(&request, nil, pgtype.Timestamp{}, "request-1", request.IllRequest, "", "default")
	assert.Equal(t, pgtype.UUID{Bytes: uuid.MustParse("11111111-1111-4111-8111-111111111111"), Valid: true}, pr.RequesterPickupLocationID)
	result := toApiPatronRequest(httptest.NewRequest(http.MethodGet, "/patron_requests/request-1", nil), patronRequestSearchViewFromPatronRequest(pr, false))
	require.NotNil(t, result.RequesterPickupLocationId)
	assert.Equal(t, uuid.MustParse("11111111-1111-4111-8111-111111111111"), *result.RequesterPickupLocationId)
}

func TestPatronRequestPickupLocationIDValidation(t *testing.T) {
	for _, value := range []string{"branch-1", ""} {
		var request proapi.CreatePatronRequest
		require.Error(t, json.Unmarshal([]byte(`{"requesterPickupLocationId":"`+value+`","illRequest":{}}`), &request))
	}
	for _, body := range []string{`{"illRequest":{}}`, `{"illRequest":{},"requesterPickupLocationId":null}`} {
		var request proapi.CreatePatronRequest
		require.NoError(t, json.Unmarshal([]byte(body), &request))
		pr := buildDbPatronRequest(&request, nil, pgtype.Timestamp{}, "request-1", request.IllRequest, "", "default")
		require.False(t, pr.RequesterPickupLocationID.Valid)
		require.Nil(t, toPickupLocationID(pr.RequesterPickupLocationID))
	}
}

func TestPutPatronRequestsIdPickupLocationOptional(t *testing.T) {
	original, replacement := uuid.New(), uuid.New()
	for _, tc := range []struct {
		name            string
		supplied        nullable.Nullable[uuid.UUID]
		expected        pgtype.UUID
		validationError error
	}{
		{name: "omitted preserves selection", expected: pgtype.UUID{Bytes: original, Valid: true}},
		{name: "supplied replaces selection", supplied: nullable.NewNullableWithValue(replacement), expected: pgtype.UUID{Bytes: replacement, Valid: true}},
		{name: "null clears selection", supplied: nullable.NewNullNullable[uuid.UUID]()},
		{name: "backend failure rejected", supplied: nullable.NewNullableWithValue(replacement), validationError: errors.New("directory unavailable")},
		{name: "replica conflict rejected", supplied: nullable.NewNullableWithValue(replacement), validationError: errors.New("conflicting responses from directory replicas")},
		{name: "invalid selection rejected", supplied: nullable.NewNullableWithValue(replacement), validationError: fmt.Errorf("%w: pickup location is not requester institution", prservice.ErrInvalidPickupLocation)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &PrRepoUpdateCapture{pickupLocationID: pgtype.UUID{Bytes: original, Valid: true}}
			handler := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
			validation := &pickupLocationValidatorStub{err: tc.validationError}
			handler.SetPickupLocationValidator(validation)
			id := "3"
			body, err := json.Marshal(proapi.CreatePatronRequest{Id: &id, RequesterSymbol: &symbol, IllRequest: validIllRequest(), RequesterPickupLocationId: tc.supplied})
			require.NoError(t, err)
			rr := httptest.NewRecorder()
			handler.PutPatronRequestsId(rr, httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body)), id, proapi.PutPatronRequestsIdParams{})
			if tc.validationError != nil {
				status := http.StatusInternalServerError
				if errors.Is(tc.validationError, prservice.ErrInvalidPickupLocation) {
					status = http.StatusBadRequest
				}
				require.Equal(t, status, rr.Code, rr.Body.String())
				require.Nil(t, repo.lastUpdateParams)
				require.Contains(t, rr.Body.String(), tc.validationError.Error())
			} else {
				require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
				require.NotNil(t, repo.lastUpdateParams)
				require.Equal(t, tc.expected, repo.lastUpdateParams.RequesterPickupLocationID)
			}
			if tc.supplied.IsSpecified() && !tc.supplied.IsNull() {
				require.Len(t, validation.requests, 1)
				require.Equal(t, replacement, uuid.UUID(validation.requests[0].RequesterPickupLocationID.Bytes))
				require.Equal(t, symbol, validation.requests[0].RequesterSymbol.String)
			} else {
				require.Empty(t, validation.requests)
			}
		})
	}
}

type pickupLocationValidatorStub struct {
	err      error
	requests []pr_db.PatronRequest
}

func (v *pickupLocationValidatorStub) ValidateRequesterPickupLocation(ctx common.ExtendedContext, pr pr_db.PatronRequest) error {
	v.requests = append(v.requests, pr)
	return v.err
}

func TestCreateValidatesPickupBeforePersistence(t *testing.T) {
	for _, tc := range []struct {
		name            string
		selected        bool
		validationError error
		status          int
	}{
		{name: "valid selection", selected: true, status: http.StatusCreated},
		{name: "missing entry", selected: true, validationError: fmt.Errorf("%w: pickup location not found", prservice.ErrInvalidPickupLocation), status: http.StatusBadRequest},
		{name: "unrelated institution", selected: true, validationError: fmt.Errorf("%w: pickup location is not requester institution", prservice.ErrInvalidPickupLocation), status: http.StatusBadRequest},
		{name: "directory unavailable", selected: true, validationError: errors.New("directory unavailable"), status: http.StatusInternalServerError},
		{name: "database failure", selected: true, validationError: errors.New("database unavailable"), status: http.StatusInternalServerError},
		{name: "replica conflict", selected: true, validationError: errors.New("conflicting responses from directory replicas"), status: http.StatusInternalServerError},
		{name: "no selection", status: http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "new-request"
			repo := &createdPatronRequestRepo{created: pr_db.PatronRequest{ID: id}, view: pr_db.PatronRequestSearchView{ID: id, IllRequest: validIllRequest()}}
			validation := &pickupLocationValidatorStub{err: tc.validationError}
			handler := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
			handler.SetPickupLocationValidator(validation)
			body := proapi.CreatePatronRequest{Id: &id, RequesterSymbol: &symbol, IllRequest: validIllRequest()}
			pickupID := uuid.New()
			if tc.selected {
				body.RequesterPickupLocationId.Set(pickupID)
			}
			encoded, err := json.Marshal(body)
			require.NoError(t, err)
			rr := httptest.NewRecorder()
			handler.PostPatronRequests(rr, httptest.NewRequest(http.MethodPost, "/patron_requests", bytes.NewReader(encoded)), proapi.PostPatronRequestsParams{})
			require.Equal(t, tc.status, rr.Code, rr.Body.String())
			if tc.selected {
				require.Len(t, validation.requests, 1)
				require.Equal(t, symbol, validation.requests[0].RequesterSymbol.String)
				require.Equal(t, pickupID, uuid.UUID(validation.requests[0].RequesterPickupLocationID.Bytes))
			} else {
				require.Empty(t, validation.requests)
			}
			if tc.validationError != nil {
				require.Zero(t, repo.createCalls)
				require.Contains(t, rr.Body.String(), tc.validationError.Error())
			} else {
				require.Equal(t, 1, repo.createCalls)
			}
		})
	}
}

func TestPatronRequestBibRecordID(t *testing.T) {
	reShare := []iso18626.BibliographicRecordId{{
		BibliographicRecordIdentifierCode: iso18626.TypeSchemeValuePair{Text: "ReShare"},
		BibliographicRecordIdentifier:     "shared-record",
	}}
	for _, tc := range []struct {
		name     string
		side     pr_db.PatronRequestSide
		info     iso18626.BibliographicInfo
		expected *string
	}{
		{name: "borrowing uses system ID", side: prservice.SideBorrowing, info: iso18626.BibliographicInfo{SupplierUniqueRecordId: "shared-record", BibliographicRecordId: []iso18626.BibliographicRecordId{{BibliographicRecordIdentifierCode: iso18626.TypeSchemeValuePair{Text: "ReShare"}, BibliographicRecordIdentifier: "other"}}}, expected: new("shared-record")},
		{name: "borrowing without system ID", side: prservice.SideBorrowing},
		{name: "lending uses ReShare record ID", side: prservice.SideLending, info: iso18626.BibliographicInfo{SupplierUniqueRecordId: "local-bib", BibliographicRecordId: reShare}, expected: new("shared-record")},
		{name: "lending without ReShare record ID", side: prservice.SideLending, info: iso18626.BibliographicInfo{SupplierUniqueRecordId: "local-bib"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr := pr_db.PatronRequest{ID: "request-1", Side: tc.side, IllRequest: iso18626.Request{BibliographicInfo: tc.info}}
			result := toApiPatronRequest(httptest.NewRequest(http.MethodGet, "/patron_requests/request-1", nil), patronRequestSearchViewFromPatronRequest(pr, false))
			assert.Equal(t, tc.expected, result.BibRecordId)
		})
	}
}

type bibRecordIDRepo struct {
	PrRepoUpdateCapture
	createdPr *pr_db.PatronRequest
}

func (r *bibRecordIDRepo) CreatePatronRequest(ctx common.ExtendedContext, params pr_db.CreatePatronRequestParams) (pr_db.PatronRequest, error) {
	pr := pr_db.PatronRequest(params)
	r.createdPr = &pr
	return pr, nil
}

func (r *bibRecordIDRepo) GetPatronRequestSearchView(ctx common.ExtendedContext, id string) (pr_db.PatronRequestSearchView, error) {
	if r.createdPr != nil {
		return patronRequestSearchViewFromPatronRequest(*r.createdPr, false), nil
	}
	return patronRequestSearchViewFromPatronRequest(pr_db.PatronRequest(*r.lastUpdateParams), false), nil
}

func TestPatronRequestBibRecordIDReadOnly(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		for _, source := range []string{"source-record", ""} {
			for _, supplied := range []string{"omitted", `"override"`, `""`, "null"} {
				t.Run(method+"/source="+source+"/supplied="+supplied, func(t *testing.T) {
					repo := &bibRecordIDRepo{}
					handler := NewPrApiHandler(repo, mockEventBus, mockEventRepo, tenant.NewResolver(), nil, 10)
					request := validIllRequest()
					request.BibliographicInfo.SupplierUniqueRecordId = source
					id := "3"
					body, err := json.Marshal(proapi.CreatePatronRequest{Id: &id, RequesterSymbol: &symbol, IllRequest: request})
					require.NoError(t, err)
					var payload map[string]json.RawMessage
					require.NoError(t, json.Unmarshal(body, &payload))
					if supplied != "omitted" {
						payload["bibRecordId"] = json.RawMessage(supplied)
					}
					body, err = json.Marshal(payload)
					require.NoError(t, err)
					rr := httptest.NewRecorder()
					req := httptest.NewRequest(method, "/patron_requests/"+id, bytes.NewReader(body))
					if method == http.MethodPost {
						handler.PostPatronRequests(rr, req, proapi.PostPatronRequestsParams{})
						require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
						require.NotNil(t, repo.createdPr)
					} else {
						handler.PutPatronRequestsId(rr, req, id, proapi.PutPatronRequestsIdParams{})
						require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
						require.NotNil(t, repo.lastUpdateParams)
					}
					var response proapi.PatronRequest
					require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &response))
					if source == "" {
						assert.Nil(t, response.BibRecordId)
						assert.NotContains(t, rr.Body.String(), `"bibRecordId"`)
					} else {
						require.NotNil(t, response.BibRecordId)
						assert.Equal(t, source, *response.BibRecordId)
					}
				})
			}
		}
	}
}
