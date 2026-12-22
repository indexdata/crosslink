package prapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/go-playground/validator/v10"
	"github.com/google/uuid"
	"github.com/indexdata/cql-go/cqlbuilder"
	"github.com/indexdata/crosslink/broker/api"
	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/email"
	"github.com/indexdata/crosslink/broker/events"
	"github.com/indexdata/crosslink/broker/handler"
	"github.com/indexdata/crosslink/broker/oapi"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	"github.com/indexdata/crosslink/broker/patron_request/proapi"
	prservice "github.com/indexdata/crosslink/broker/patron_request/service"
	psservice "github.com/indexdata/crosslink/broker/pullslip/service"
	"github.com/indexdata/crosslink/broker/tenant"
	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/indexdata/go-utils/utils"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/oapi-codegen/nullable"
)

type PickupLocationValidator interface {
	ValidateRequesterPickupLocation(ctx common.ExtendedContext, pr pr_db.PatronRequest) error
}

// RequestIdPrefixResolver chooses the prefix for request IDs generated for a requester.
type RequestIdPrefixResolver interface {
	RequestIdPrefix(ctx common.ExtendedContext, requesterSymbol string) (string, error)
}

type ActionTaskProcessor interface {
	ProcessInvokeActionTask(ctx common.ExtendedContext, event events.Event) (events.Event, error)
}

var brokerSymbol = utils.GetEnv("BROKER_SYMBOL", "ISIL:BROKER")
var errInvalidPatronRequest = errors.New("invalid patron request")
var errDuplicateTemplateLabel = errors.New("one or more template labels already exist for this owner, purpose, and audience")

const templateLabelUniqueConstraint = "template_owner_purpose_audience_labels_unique"

type PatronRequestApiHandler struct {
	prefillProvider         PrefillProvider
	pickupLocationValidator PickupLocationValidator
	requestIdPrefixResolver RequestIdPrefixResolver
	limitDefault            int32
	prRepo                  pr_db.PrRepo
	eventBus                events.EventBus
	eventRepo               events.EventRepo
	actionMappingService    prservice.ActionMappingService
	autoActionRunner        prservice.AutoActionRunner
	actionTaskProcessor     ActionTaskProcessor
	tenantResolver          *tenant.TenantResolver
	notificationSender      prservice.PatronRequestNotificationService
}

func NewPrApiHandler(prRepo pr_db.PrRepo, eventBus events.EventBus,
	eventRepo events.EventRepo, tenantResolver *tenant.TenantResolver, iso18626Handler handler.Iso18626HandlerInterface, limitDefault int32) PatronRequestApiHandler {
	return PatronRequestApiHandler{
		limitDefault:         limitDefault,
		prRepo:               prRepo,
		eventBus:             eventBus,
		eventRepo:            eventRepo,
		actionMappingService: prservice.ActionMappingService{SMService: &prservice.StateModelService{}},
		tenantResolver:       tenantResolver,
		notificationSender:   *prservice.CreatePatronRequestNotificationService(prRepo, eventBus, iso18626Handler),
	}
}

func (a *PatronRequestApiHandler) SetPickupLocationValidator(validator PickupLocationValidator) {
	a.pickupLocationValidator = validator
}

func (a *PatronRequestApiHandler) SetRequestIdPrefixResolver(resolver RequestIdPrefixResolver) {
	a.requestIdPrefixResolver = resolver
}

func (a *PatronRequestApiHandler) SetAutoActionRunner(autoActionRunner prservice.AutoActionRunner) {
	a.autoActionRunner = autoActionRunner
}

func (a *PatronRequestApiHandler) SetActionTaskProcessor(actionTaskProcessor ActionTaskProcessor) {
	a.actionTaskProcessor = actionTaskProcessor
}

func decodeRequiredBody[T any](r *http.Request, dst *T) error {
	if r.Body == nil || r.Body == http.NoBody {
		return errors.New("body is required")
	}
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("body is required")
		}
		return err
	}
	return nil
}

func (a *PatronRequestApiHandler) getRequestSymbol(ctx common.ExtendedContext, r *http.Request, requestedSymbol *string) (string, error) {
	tenant, err := a.tenantResolver.Resolve(ctx, r, requestedSymbol)
	if err != nil {
		return "", err
	}
	return tenant.GetRequestSymbol()
}

func (a *PatronRequestApiHandler) GetStateModelModelsModel(w http.ResponseWriter, r *http.Request, model string, params proapi.GetStateModelModelsModelParams) {
	stateModel, err := a.actionMappingService.GetStateModel(model)
	if err != nil {
		ctx := common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{
			Other: map[string]string{"method": "GetStateModelModelsModel", "model": model},
		})
		api.AddInternalError(ctx, w, err)
		return
	}
	if stateModel == nil {
		api.AddNotFoundError(w)
		return
	}
	api.WriteJsonResponse(w, *stateModel)
}

func (a *PatronRequestApiHandler) GetStateModelCapabilities(w http.ResponseWriter, r *http.Request, params proapi.GetStateModelCapabilitiesParams) {
	api.WriteJsonResponse(w, prservice.BuiltInStateModelCapabilities())
}

func (a *PatronRequestApiHandler) GetStateModelBatchActions(w http.ResponseWriter, r *http.Request, params proapi.GetStateModelBatchActionsParams) {
	api.WriteJsonResponse(w, prservice.GetStateModelBatchActionDefaults())
}

func (a *PatronRequestApiHandler) GetStateModelTemplates(w http.ResponseWriter, r *http.Request, params proapi.GetStateModelTemplatesParams) {
	api.WriteJsonResponse(w, prservice.GetStateModelTemplateDefaults())
}

func (a *PatronRequestApiHandler) GetPatronRequests(w http.ResponseWriter, r *http.Request, params proapi.GetPatronRequestsParams) {
	logParams := map[string]string{"method": "GetPatronRequests"}
	if params.Side != nil {
		logParams["side"] = string(*params.Side)
	}
	ctx := common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	symbol, err := a.getRequestSymbol(ctx, r, params.Symbol)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	logParams["symbol"] = symbol
	ctx = common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})

	limit := a.limitDefault
	if params.Limit != nil {
		limit = *params.Limit
	}
	var offset int32 = 0
	if params.Offset != nil {
		offset = *params.Offset
	}
	var qb *cqlbuilder.QueryBuilder
	if params.Cql == nil {
		qb = cqlbuilder.NewQuery()
		qb.Search("cql.allRecords").Term("1")
	} else {
		qb, err = cqlbuilder.NewQueryFromString(*params.Cql)
		if err != nil {
			api.AddBadRequestError(ctx, w, err)
			return
		}
	}
	var side pr_db.PatronRequestSide
	if isSideParamValid(params.Side) {
		side = pr_db.PatronRequestSide(*params.Side)
		_, err = qb.And().Search("side").Term(string(*params.Side)).Build()
		if err != nil {
			api.AddBadRequestError(ctx, w, err)
			return
		}
	}
	if params.RequesterReqId != nil {
		_, err = qb.And().Search("requester_req_id_exact").Term(*params.RequesterReqId).Build()
		if err != nil {
			api.AddBadRequestError(ctx, w, err)
			return
		}
	}
	if symbol != "" {
		qb, err = AddOwnerRestriction(qb, symbol, side)
		if err != nil {
			api.AddBadRequestError(ctx, w, err)
			return
		}
	}
	cql, err := qb.Build()
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	cqlStr := cql.String()
	pgcql, err := pr_db.ParsePatronRequestsCql(cqlStr)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}

	prs, count, err := a.prRepo.ListPatronRequestsSearchView(ctx, pr_db.ListPatronRequestsParams{Limit: limit, Offset: offset}, pgcql)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) { //DB error
		api.AddInternalError(ctx, w, err)
		return
	}
	var responseItems []proapi.PatronRequest
	for _, pr := range prs {
		responseItems = append(responseItems, toApiPatronRequest(r, pr))
	}

	resp := proapi.PatronRequests{Items: responseItems}
	resp.About = toProAboutWithFacets(api.CollectAboutData(count, offset, limit, r))
	var facets []pr_db.Facet
	if params.Facets != nil {
		facets, err = a.prRepo.GetPatronRequestsFacets(ctx, *params.Facets, pgcql)
	}
	if err != nil {
		if errors.Is(err, pr_db.ErrUnsupportedFacet) {
			api.AddBadRequestError(ctx, w, err)
		} else {
			api.AddInternalError(ctx, w, err)
		}
		return
	}
	if len(facets) > 0 {
		facetResults := make(proapi.FacetsResult, len(facets))
		for i, field := range facets {
			facetResults[i].Name = field.Field
			facetResults[i].Values = make([]proapi.FacetResultValue, len(field.Values))
			for j, value := range field.Values {
				facetResults[i].Values[j] = proapi.FacetResultValue{
					Value: value.Value,
					Label: value.Label,
					Count: value.Count,
				}
			}
		}
		resp.About.Facets = &facetResults
	}
	api.WriteJsonResponse(w, resp)
}

func toProAboutWithFacets(a oapi.About) proapi.AboutWithFacets {
	return proapi.AboutWithFacets{
		Count:     a.Count,
		FirstLink: a.FirstLink,
		LastLink:  a.LastLink,
		NextLink:  a.NextLink,
		PrevLink:  a.PrevLink,
	}
}

func AddOwnerRestriction(queryBuilder *cqlbuilder.QueryBuilder, symbol string, side pr_db.PatronRequestSide) (*cqlbuilder.QueryBuilder, error) {
	var err error
	switch side {
	case prservice.SideLending:
		_, err = queryBuilder.And().
			Search("side").Term(string(prservice.SideLending)).
			And().Search("supplier_symbol_exact").Term(symbol).
			Build()
	case prservice.SideBorrowing:
		_, err = queryBuilder.And().
			Search("side").Term(string(prservice.SideBorrowing)).
			And().Search("requester_symbol_exact").Term(symbol).
			Build()
	default:
		_, err = queryBuilder.And().
			BeginClause().
			Search("side").Term(string(prservice.SideLending)).
			And().Search("supplier_symbol_exact").Term(symbol).
			Or().
			BeginClause().Search("side").Term(string(prservice.SideBorrowing)).
			And().Search("requester_symbol_exact").Term(symbol).
			EndClause().
			EndClause().
			Build()
	}
	return queryBuilder, err
}

func (a *PatronRequestApiHandler) PostPatronRequests(w http.ResponseWriter, r *http.Request, params proapi.PostPatronRequestsParams) {
	logParams := map[string]string{"method": "PostPatronRequests"}
	ctx := common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	var newPr proapi.CreatePatronRequest
	err := decodeRequiredBody(r, &newPr)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	tenant, err := a.tenantResolver.Resolve(ctx, r, newPr.RequesterSymbol)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	symbol, err := tenant.GetRequestSymbol()
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	if symbol == "" {
		api.AddBadRequestError(ctx, w, errors.New("symbol must be specified"))
		return
	}
	logParams["symbol"] = symbol
	ctx = common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	newPr.RequesterSymbol = &symbol
	creationTime := pgtype.Timestamp{Valid: true, Time: time.Now()}
	illRequest, requesterReqId, err := a.parseAndValidateIllRequest(ctx, &newPr, creationTime.Time)
	if err != nil {
		if errors.Is(err, errInvalidPatronRequest) {
			api.AddBadRequestError(ctx, w, err)
			return
		}
		api.AddInternalError(ctx, w, err)
		return
	}
	stateModelName, actionMapping, err := a.actionMappingService.ResolveActionMapping(illRequest)
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return
	}
	borrowerInitialState, ok := actionMapping.GetInitialState(prservice.SideBorrowing)
	if !ok {
		api.AddInternalError(ctx, w, fmt.Errorf("no initial state defined for borrower side"))
		return
	}

	dbreq := buildDbPatronRequest(&newPr, params.XOkapiTenant, creationTime, requesterReqId, illRequest, borrowerInitialState, stateModelName)
	if !a.validatePickupLocation(w, ctx, dbreq) {
		return
	}
	dbreq.PrevReqID = getDbText(newPr.PrevReqId)
	pr, err := prservice.CreateBorrowingRequest(ctx, a.prRepo, dbreq)
	if err != nil {
		if errors.Is(err, prservice.ErrInvalidPredecessor) {
			api.AddBadRequestError(ctx, w, err)
			return
		}
		if errors.Is(err, pgx.ErrNoRows) {
			api.AddNotFoundError(w)
			return
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgerrcode.IsIntegrityConstraintViolation(pgErr.Code) {
			api.AddBadRequestError(ctx, w, errors.New("a patron request with this ID already exists"))
			return
		}
		api.AddInternalError(ctx, w, err)
		return
	}
	if a.autoActionRunner != nil {
		// The patron request is already persisted, so return its current state
		// even when an initial auto-action fails.
		_ = a.autoActionRunner.RunAutoActionsOnStateEntry(ctx, pr, nil, tenant.GetUser())
	}
	prView, err := a.prRepo.GetPatronRequestSearchView(ctx, pr.ID)
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return
	}
	w.Header().Set("Location", api.LinkAbs(r, api.Path("patron_requests", pr.ID), nil))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(toApiPatronRequest(r, prView))
}

func (a *PatronRequestApiHandler) DeletePatronRequestsId(w http.ResponseWriter, r *http.Request, id string, params proapi.DeletePatronRequestsIdParams) {
	logParams := map[string]string{"method": "DeletePatronRequestsId", "id": id}
	if params.Side != nil {
		logParams["side"] = string(*params.Side)
	}
	ctx := common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	tenant, err := a.tenantResolver.Resolve(ctx, r, params.Symbol)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	symbol, err := tenant.GetRequestSymbol()
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	logParams["symbol"] = symbol
	ctx = common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	pr := a.getOwnedPatronRequest(w, ctx, id, params.Side, tenant)
	if pr == nil {
		return
	}
	err = a.prRepo.DeletePatronRequest(ctx, pr.ID)
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func getOwnerSymbol(side pr_db.PatronRequestSide, requesterSymbol pgtype.Text, supplierSymbol pgtype.Text) string {
	if side == prservice.SideBorrowing && requesterSymbol.Valid {
		return requesterSymbol.String
	}
	if side == prservice.SideLending && supplierSymbol.Valid {
		return supplierSymbol.String
	}
	return ""
}

func (a *PatronRequestApiHandler) getOwnedPatronRequest(w http.ResponseWriter, ctx common.ExtendedContext, id string, side *proapi.Side, tenant tenant.Tenant) *pr_db.PatronRequest {
	pr, err := a.prRepo.GetPatronRequestById(ctx, id)
	if err != nil {
		handleDbError(w, ctx, err)
		return nil
	}
	if !a.checkOwnership(w, ctx, pr.Side, pr.RequesterSymbol, pr.SupplierSymbol, side, tenant) {
		return nil
	}
	return &pr
}

func (a *PatronRequestApiHandler) getOwnedPatronRequestSearchView(w http.ResponseWriter, ctx common.ExtendedContext, id string, side *proapi.Side, tenant tenant.Tenant) *pr_db.PatronRequestSearchView {
	pr, err := a.prRepo.GetPatronRequestSearchView(ctx, id)
	if err != nil {
		handleDbError(w, ctx, err)
		return nil
	}
	if !a.checkOwnership(w, ctx, pr.Side, pr.RequesterSymbol, pr.SupplierSymbol, side, tenant) {
		return nil
	}
	return &pr
}

func (a *PatronRequestApiHandler) checkOwnership(w http.ResponseWriter, ctx common.ExtendedContext, prSide pr_db.PatronRequestSide, requesterSymbol pgtype.Text, supplierSymbol pgtype.Text, side *proapi.Side, tenant tenant.Tenant) bool {
	isOwner, err := tenant.IsOwnerOf(getOwnerSymbol(prSide, requesterSymbol, supplierSymbol))
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return false
	}
	if isOwner && (!isSideParamValid(side) || string(prSide) == string(*side)) {
		return true
	}
	api.AddNotFoundError(w)
	return false
}

func handleDbError(w http.ResponseWriter, ctx common.ExtendedContext, err error) {
	if errors.Is(err, pgx.ErrNoRows) {
		api.AddNotFoundError(w)
		return
	}
	api.AddInternalError(ctx, w, err)
}

func isSideParamValid(side *proapi.Side) bool {
	return side != nil && side.Valid()
}

func (a *PatronRequestApiHandler) checkEditable(w http.ResponseWriter, ctx common.ExtendedContext, pr pr_db.PatronRequest) bool {
	actionMapping, err := a.actionMappingService.GetActionMapping(pr.IllRequest)
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return true
	}
	if !actionMapping.IsEditableState(pr) {
		api.AddBadRequestError(ctx, w, fmt.Errorf("patron request is not editable in state %q", pr.State))
		return true
	}
	return false
}

func (a *PatronRequestApiHandler) PutPatronRequestsId(w http.ResponseWriter, r *http.Request, id string, params proapi.PutPatronRequestsIdParams) {
	logParams := map[string]string{"method": "PutPatronRequestsId", "id": id}
	ctx := common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})

	var newPr proapi.CreatePatronRequest
	err := decodeRequiredBody(r, &newPr)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	tenant, err := a.tenantResolver.Resolve(ctx, r, newPr.RequesterSymbol)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	symbol, err := tenant.GetRequestSymbol()
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	if symbol == "" {
		api.AddBadRequestError(ctx, w, errors.New("symbol must be specified"))
		return
	}
	logParams["symbol"] = symbol
	ctx = common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})

	if newPr.Id == nil {
		newPr.Id = &id
	} else if *newPr.Id != id {
		api.AddBadRequestError(ctx, w, fmt.Errorf("patron request id does not match"))
		return
	}
	existingPr, err := a.prRepo.GetPatronRequestById(ctx, id)
	if err != nil {
		handleDbError(w, ctx, err)
		return
	}
	if !a.checkOwnership(w, ctx, existingPr.Side, existingPr.RequesterSymbol, existingPr.SupplierSymbol, nil, tenant) {
		return
	}
	if existingPr.Side != prservice.SideBorrowing {
		api.AddBadRequestError(ctx, w, fmt.Errorf("only borrower-side patron requests can be updated"))
		return
	}
	if !existingPr.RequesterSymbol.Valid || existingPr.RequesterSymbol.String == "" {
		api.AddInternalError(ctx, w, fmt.Errorf("existing patron request missing requesterSymbol"))
		return
	}
	if newPr.RequesterSymbol != nil && *newPr.RequesterSymbol != "" && *newPr.RequesterSymbol != existingPr.RequesterSymbol.String {
		api.AddBadRequestError(ctx, w, fmt.Errorf("requesterSymbol does not match existing patron request"))
		return
	}
	if a.checkEditable(w, ctx, existingPr) {
		return
	}
	symbol = existingPr.RequesterSymbol.String
	logParams["symbol"] = symbol
	ctx = common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	newPr.RequesterSymbol = &symbol
	creationTime := time.Now()
	if existingPr.CreatedAt.Valid {
		creationTime = existingPr.CreatedAt.Time
	}
	if newPr.Patron == nil && existingPr.Patron.Valid {
		patron := existingPr.Patron.String
		newPr.Patron = &patron
	}
	illRequest, requesterReqId, err := a.parseAndValidateIllRequest(ctx, &newPr, creationTime)
	if err != nil {
		if errors.Is(err, errInvalidPatronRequest) {
			api.AddBadRequestError(ctx, w, err)
			return
		}
		api.AddInternalError(ctx, w, err)
		return
	}
	stateModelName, _, err := a.actionMappingService.ResolveActionMapping(illRequest)
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return
	}

	existingPr.RequesterReqID = getDbText(&requesterReqId)
	existingPr.IllRequest = illRequest
	if newPr.RequesterPickupLocationId.IsSpecified() {
		existingPr.RequesterPickupLocationID = getPickupLocationID(newPr.RequesterPickupLocationId)
		if !a.validatePickupLocation(w, ctx, existingPr) {
			return
		}
	}
	existingPr.StateModel = stateModelName
	existingPr.Patron = getDbText(newPr.Patron)
	if newPr.InternalNote != nil {
		var note pgtype.Text
		if trimmed := strings.TrimSpace(*newPr.InternalNote); trimmed != "" {
			note = pgtype.Text{Valid: true, String: trimmed}
		}
		existingPr.InternalNote = note
	}
	updatedPr, err := a.prRepo.UpdatePatronRequest(ctx, pr_db.UpdatePatronRequestParams(existingPr))
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return
	}
	prView, err := a.prRepo.GetPatronRequestSearchView(ctx, updatedPr.ID)
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(toApiPatronRequest(r, prView))
}

func (a *PatronRequestApiHandler) GetPatronRequestsId(w http.ResponseWriter, r *http.Request, id string, params proapi.GetPatronRequestsIdParams) {
	logParams := map[string]string{"method": "GetPatronRequestsId", "id": id}
	if params.Side != nil {
		logParams["side"] = string(*params.Side)
	}
	ctx := common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	tenant, err := a.tenantResolver.Resolve(ctx, r, params.Symbol)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	symbol, err := tenant.GetRequestSymbol()
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	logParams["symbol"] = symbol
	ctx = common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	pr := a.getOwnedPatronRequestSearchView(w, ctx, id, params.Side, tenant)
	if pr == nil {
		return
	}
	api.WriteJsonResponse(w, toApiPatronRequest(r, *pr))
}

func (a *PatronRequestApiHandler) PutPatronRequestsIdInternalNote(w http.ResponseWriter, r *http.Request, id string, params proapi.PutPatronRequestsIdInternalNoteParams) {
	logParams := map[string]string{"method": "PutPatronRequestsIdInternalNote", "id": id}
	if params.Side != nil {
		logParams["side"] = string(*params.Side)
	}
	ctx := common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	tenant, err := a.tenantResolver.Resolve(ctx, r, params.Symbol)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	symbol, err := tenant.GetRequestSymbol()
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	logParams["symbol"] = symbol
	ctx = common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})

	var body proapi.UpdateInternalNote
	if err = decodeRequiredBody(r, &body); err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}

	pr := a.getOwnedPatronRequest(w, ctx, id, params.Side, tenant)
	if pr == nil {
		return
	}

	var noteText string
	if body.InternalNote != nil {
		noteText = *body.InternalNote
	}
	var note pgtype.Text
	if trimmed := strings.TrimSpace(noteText); trimmed != "" {
		note = pgtype.Text{Valid: true, String: trimmed}
	}

	if err = a.prRepo.UpdatePatronRequestInternalNote(ctx, pr.ID, note); err != nil {
		api.AddInternalError(ctx, w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *PatronRequestApiHandler) GetPatronRequestsIdActions(w http.ResponseWriter, r *http.Request, id string, params proapi.GetPatronRequestsIdActionsParams) {
	logParams := map[string]string{"method": "GetPatronRequestsIdActions", "id": id}
	if params.Side != nil {
		logParams["side"] = string(*params.Side)
	}
	ctx := common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})

	tenant, err := a.tenantResolver.Resolve(ctx, r, params.Symbol)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	symbol, err := tenant.GetRequestSymbol()
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	logParams["symbol"] = symbol
	ctx = common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	pr := a.getOwnedPatronRequest(w, ctx, id, params.Side, tenant)
	if pr == nil {
		return
	}
	actionMapping, err := a.actionMappingService.GetActionMapping(pr.IllRequest)
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return
	}
	_, err = a.eventRepo.GetOlderIncompleteEvent(ctx, events.Event{
		ID: uuid.NewString(),
		Timestamp: pgtype.Timestamp{
			Time:  time.Now(),
			Valid: true,
		},
		EventType:       events.EventTypeTask,
		EventName:       events.EventNameInvokeAction,
		EventStatus:     events.EventStatusNew,
		PatronRequestID: pgtype.Text{String: pr.ID, Valid: true},
	})
	available := err != nil && errors.Is(err, pgx.ErrNoRows)
	actions := actionMapping.GetAllowedActionsForPatronRequest(*pr, available)
	api.WriteJsonResponse(w, actions)
}

func (a *PatronRequestApiHandler) PostPatronRequestsIdAction(w http.ResponseWriter, r *http.Request, id string, params proapi.PostPatronRequestsIdActionParams) {
	logParams := map[string]string{"method": "PostPatronRequestsIdAction", "id": id}
	if params.Side != nil {
		logParams["side"] = string(*params.Side)
	}
	ctx := common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})

	tenant, err := a.tenantResolver.Resolve(ctx, r, params.Symbol)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	symbol, err := tenant.GetRequestSymbol()
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	logParams["symbol"] = symbol
	ctx = common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	pr := a.getOwnedPatronRequest(w, ctx, id, params.Side, tenant)
	if pr == nil {
		return
	}
	var action proapi.ExecuteAction
	err = decodeRequiredBody(r, &action)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	if action.ActionParams != nil {
		for key := range *action.ActionParams {
			if strings.EqualFold(key, "staticActionParams") {
				api.AddBadRequestError(ctx, w, errors.New("actionParams.staticActionParams is reserved"))
				return
			}
		}
	}

	actionMapping, err := a.actionMappingService.GetActionMapping(pr.IllRequest)
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return
	}
	fromState := string(pr.State)
	if !actionMapping.IsActionAvailable(*pr, pr_db.PatronRequestAction(action.Action)) {
		api.AddBadRequestError(ctx, w, errors.New("Action "+action.Action+" is not allowed for patron request "+id+" in state "+string(pr.State)))
		return
	}
	eventAction := pr_db.PatronRequestAction(action.Action)
	data := invokeActionData(eventAction, tenant.GetUser())
	if action.ActionParams != nil {
		data.CustomData = *action.ActionParams
	}
	a.invokeActionAndWriteResponse(w, ctx, pr.ID, fromState, data)
}

func (a *PatronRequestApiHandler) PostPatronRequestsIdTerminate(w http.ResponseWriter, r *http.Request, id string, params proapi.PostPatronRequestsIdTerminateParams) {
	logParams := map[string]string{"method": "PostPatronRequestsIdTerminate", "id": id}
	if params.Side != nil {
		logParams["side"] = string(*params.Side)
	}
	ctx := common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})

	tenant, err := a.tenantResolver.Resolve(ctx, r, params.Symbol)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	symbol, err := tenant.GetRequestSymbol()
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	logParams["symbol"] = symbol
	ctx = common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	pr := a.getOwnedPatronRequest(w, ctx, id, params.Side, tenant)
	if pr == nil {
		return
	}

	actionMapping, err := a.actionMappingService.GetActionMapping(pr.IllRequest)
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return
	}
	if actionMapping.IsTerminalState(*pr) || pr.TerminalState {
		api.AddBadRequestError(ctx, w, errors.New("patron request "+id+" is already terminal"))
		return
	}
	if _, ok := actionMapping.GetManualCloseState(*pr); !ok {
		api.AddInternalError(ctx, w, errors.New("state model does not define a manual close target for side "+string(pr.Side)))
		return
	}

	data := invokeActionData(prservice.TerminateAction, tenant.GetUser())
	a.invokeActionAndWriteResponse(w, ctx, pr.ID, string(pr.State), data)
}

func invokeActionData(action pr_db.PatronRequestAction, user string) events.EventData {
	return events.EventData{CommonEventData: events.CommonEventData{
		Action: &action,
		User:   user,
	}}
}

func (a *PatronRequestApiHandler) invokeActionAndWriteResponse(w http.ResponseWriter, ctx common.ExtendedContext, prID string, fromState string, data events.EventData) {
	if a.actionTaskProcessor == nil {
		api.AddInternalError(ctx, w, errors.New("action task processor not configured"))
		return
	}
	eventId, err := a.eventBus.CreateTask(prID, events.EventNameInvokeAction, data, events.EventDomainPatronRequest, nil, events.SignalInline)
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return
	}
	completedEvent, err := a.actionTaskProcessor.ProcessInvokeActionTask(ctx, events.Event{
		ID:              eventId,
		PatronRequestID: pgtype.Text{String: prID, Valid: true},
		EventData:       data,
	})
	// Manual invoke-action requests are handled inline and return the completed task result.
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return
	}
	var message *string
	if completedEvent.ResultData.EventError != nil {
		message = &completedEvent.ResultData.EventError.Message
	} else if completedEvent.ResultData.Problem != nil {
		message = &completedEvent.ResultData.Problem.Details
	}
	outcome := prservice.ActionOutcomeFailure
	var toState *string
	if completedEvent.ResultData.ActionResult != nil {
		outcome = completedEvent.ResultData.ActionResult.Outcome
		toState = completedEvent.ResultData.ActionResult.ToState
	}
	result := proapi.ActionResult{
		Result:    string(completedEvent.EventStatus),
		Message:   message,
		Outcome:   outcome,
		FromState: fromState,
		ToState:   toState,
	}
	if completedEvent.ResultData.Note != "" {
		result.Message = &completedEvent.ResultData.Note
	}
	if actionResult := completedEvent.ResultData.ActionResult; actionResult != nil && actionResult.PickLocationChange != nil {
		result.PickLocationChange = toApiPickLocationChange(*actionResult.PickLocationChange)
	}
	api.WriteJsonResponse(w, result)
}

func toApiPickLocationChange(change events.PickLocationChange) *proapi.PickLocationChange {
	ref := func(r events.PickLocationRef) proapi.PickLocationRef {
		var name *string
		if r.Name != "" {
			name = &r.Name
		}
		return proapi.PickLocationRef{Id: r.ID, Name: name}
	}
	return &proapi.PickLocationChange{Previous: ref(change.Previous), New: ref(change.New)}
}

func (a *PatronRequestApiHandler) GetPatronRequestsIdEvents(w http.ResponseWriter, r *http.Request, id string, params proapi.GetPatronRequestsIdEventsParams) {
	logParams := map[string]string{"method": "GetPatronRequestsIdEvents", "id": id}
	if params.Side != nil {
		logParams["side"] = string(*params.Side)
	}
	ctx := common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	tenant, err := a.tenantResolver.Resolve(ctx, r, params.Symbol)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	symbol, err := tenant.GetRequestSymbol()
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	logParams["symbol"] = symbol
	ctx = common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	pr := a.getOwnedPatronRequest(w, ctx, id, params.Side, tenant)
	if pr == nil {
		return
	}
	eventsList, err := a.eventRepo.GetPatronRequestEvents(ctx, pr.ID)
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return
	}

	responseItems := make([]oapi.Event, 0, len(eventsList))
	for _, event := range eventsList {
		responseItems = append(responseItems, api.ToApiEvent(event, pgtype.Text{}, event.PatronRequestID))
	}
	resp := oapi.Events{Items: responseItems}
	resp.About.Count = int64(len(responseItems))
	api.WriteJsonResponse(w, resp)
}

func (a *PatronRequestApiHandler) GetPatronRequestsIdItems(w http.ResponseWriter, r *http.Request, id string, params proapi.GetPatronRequestsIdItemsParams) {
	logParams := map[string]string{"method": "GetPatronRequestsIdItems", "id": id}
	if params.Side != nil {
		logParams["side"] = string(*params.Side)
	}
	ctx := common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})

	tenant, err := a.tenantResolver.Resolve(ctx, r, params.Symbol)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	symbol, err := tenant.GetRequestSymbol()
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	logParams["symbol"] = symbol
	ctx = common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	pr := a.getOwnedPatronRequest(w, ctx, id, params.Side, tenant)
	if pr == nil {
		return
	}
	itemsList, err := a.prRepo.GetItemsByPrId(ctx, pr.ID)
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return
	}

	responseItems := make([]proapi.PrItem, 0, len(itemsList))
	for _, item := range itemsList {
		responseItems = append(responseItems, toApiItem(item))
	}
	resp := proapi.PrItems{Items: responseItems}
	resp.About.Count = int64(len(responseItems))
	api.WriteJsonResponse(w, resp)
}

func (a *PatronRequestApiHandler) GetPatronRequestsIdNotifications(w http.ResponseWriter, r *http.Request, id string, params proapi.GetPatronRequestsIdNotificationsParams) {
	logParams := map[string]string{"method": "GetPatronRequestsIdNotifications", "id": id}
	if params.Side != nil {
		logParams["side"] = string(*params.Side)
	}
	ctx := common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})

	tenant, err := a.tenantResolver.Resolve(ctx, r, params.Symbol)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	symbol, err := tenant.GetRequestSymbol()
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	logParams["symbol"] = symbol
	ctx = common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	limit := a.limitDefault
	if params.Limit != nil {
		limit = *params.Limit
	}
	var offset int32 = 0
	if params.Offset != nil {
		offset = *params.Offset
	}

	pr := a.getOwnedPatronRequest(w, ctx, id, params.Side, tenant)
	if pr == nil {
		return
	}
	kind := ""
	if params.Kind != nil {
		kind = string(*params.Kind)
	}
	list, fullCount, err := a.prRepo.GetNotificationsByPrId(ctx, pr_db.GetNotificationsByPrIdParams{PrID: pr.ID, Limit: limit, Offset: offset, Kind: kind})
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return
	}

	responseList := make([]proapi.PrNotification, 0, len(list))
	for _, n := range list {
		apiN, inErr := toApiNotification(n)
		if inErr != nil {
			api.AddInternalError(ctx, w, inErr)
			return
		}
		responseList = append(responseList, apiN)
	}
	resp := proapi.PrNotifications{Items: responseList}
	resp.About = proapi.About(api.CollectAboutData(fullCount, offset, limit, r))
	api.WriteJsonResponse(w, resp)
}

func (a *PatronRequestApiHandler) PostPatronRequestsIdNotifications(w http.ResponseWriter, r *http.Request, id string, params proapi.PostPatronRequestsIdNotificationsParams) {
	logParams := map[string]string{"method": "PostPatronRequestsIdNotifications", "id": id}
	if params.Side != nil {
		logParams["side"] = string(*params.Side)
	}
	ctx := common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	tenant, err := a.tenantResolver.Resolve(ctx, r, params.Symbol)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	symbol, err := tenant.GetRequestSymbol()
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	logParams["symbol"] = symbol
	ctx = common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	var newNotification proapi.CreatePrNotification
	err = decodeRequiredBody(r, &newNotification)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	if strings.TrimSpace(newNotification.Note) == "" {
		api.AddBadRequestError(ctx, w, errors.New("note is required"))
		return
	}

	pr := a.getOwnedPatronRequest(w, ctx, id, params.Side, tenant)
	if pr == nil {
		return
	}

	dbNotification := toDbNotification(newNotification, *pr)
	dbNotification, err = a.prRepo.SaveNotification(ctx, pr_db.SaveNotificationParams(dbNotification))
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return
	}
	apiN, inErr := toApiNotification(dbNotification)
	if inErr != nil {
		api.AddInternalError(ctx, w, inErr)
		return
	}

	err = a.notificationSender.SendPatronRequestNotification(ctx, *pr, dbNotification)
	if err != nil {
		ctx.Logger().Error("failed to send notification for patron request", "notificationId", dbNotification.ID, "error", err.Error())
	}

	//w.Header().Set("Location", api.LinkAbs(r, api.Path("patron_requests", id, "notifications", dbNotification.ID), nil))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(apiN)
}

func (a *PatronRequestApiHandler) PutPatronRequestsIdNotificationsNotificationIdReceipt(w http.ResponseWriter, r *http.Request, id string, notificationId string, params proapi.PutPatronRequestsIdNotificationsNotificationIdReceiptParams) {
	logParams := map[string]string{"method": "PutPatronRequestsIdNotificationsNotificationIdReceipt", "id": id}
	if params.Side != nil {
		logParams["side"] = string(*params.Side)
	}
	ctx := common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	tenant, err := a.tenantResolver.Resolve(ctx, r, params.Symbol)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	symbol, err := tenant.GetRequestSymbol()
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	logParams["symbol"] = symbol
	ctx = common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	var receipt proapi.UpdateNotificationReceipt
	err = decodeRequiredBody(r, &receipt)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}

	if err = validator.New().Struct(receipt); err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}

	pr := a.getOwnedPatronRequest(w, ctx, id, params.Side, tenant)
	if pr == nil {
		return
	}

	notification, err := a.prRepo.GetNotificationById(ctx, notificationId)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			api.AddNotFoundError(w)
			return
		}
		api.AddInternalError(ctx, w, err)
		return
	}

	if notification.PrID != pr.ID {
		api.AddNotFoundError(w)
		return
	}

	notification.Receipt = pr_db.NotificationReceipt(receipt.Receipt)
	if !notification.AcknowledgedAt.Valid {
		notification.AcknowledgedAt = pgtype.Timestamp{
			Time:  time.Now(),
			Valid: true,
		}
	}
	notification, err = a.prRepo.SaveNotification(ctx, pr_db.SaveNotificationParams(notification))
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNoContent)
}

func (a *PatronRequestApiHandler) GetTemplates(w http.ResponseWriter, r *http.Request, params proapi.GetTemplatesParams) {
	logParams := map[string]string{"method": "GetTemplates"}
	ctx := common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	limit := a.limitDefault
	if params.Limit != nil {
		limit = *params.Limit
	}
	var offset int32 = 0
	if params.Offset != nil {
		offset = *params.Offset
	}
	tenant, err := a.tenantResolver.Resolve(ctx, r, params.Symbol)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	symbol, err := tenant.GetRequestSymbol()
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	templates, count, err := a.prRepo.GetTemplatesByOwner(ctx, pr_db.GetTemplatesByOwnerParams{
		Owner:  symbol,
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return
	}

	responseItems := make([]proapi.Template, 0, len(templates))
	for _, t := range templates {
		responseItems = append(responseItems, toApiTemplate(t))
	}

	resp := proapi.Templates{Items: responseItems}
	resp.About = proapi.About(api.CollectAboutData(count, offset, limit, r))
	api.WriteJsonResponse(w, resp)
}

func (a *PatronRequestApiHandler) GetTemplatesPlaceholders(w http.ResponseWriter, _ *http.Request) {
	toAPIPlaceholders := func(source []email.TemplatePlaceholder) []proapi.TemplatePlaceholder {
		result := make([]proapi.TemplatePlaceholder, 0, len(source))
		for _, placeholder := range source {
			result = append(result, proapi.TemplatePlaceholder{
				Placeholder: placeholder.Placeholder,
				Description: placeholder.Description,
			})
		}
		return result
	}

	api.WriteJsonResponse(w, proapi.TemplatePlaceholders{
		SingleRecord: toAPIPlaceholders(email.GetPullSlipTemplatePlaceholders()),
		BatchRecord:  toAPIPlaceholders(email.GetBatchEmailTemplatePlaceholders()),
	})
}

func (a *PatronRequestApiHandler) PostTemplatesPreview(w http.ResponseWriter, r *http.Request, params proapi.PostTemplatesPreviewParams) {
	logParams := map[string]string{"method": "PostTemplatesPreview"}
	ctx := common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	tenant, err := a.tenantResolver.Resolve(ctx, r, params.Symbol)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	var preview proapi.TemplatePreviewRequest
	if err := decodeRequiredBody(r, &preview); err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	var labels []string
	if preview.Labels != nil {
		labels = *preview.Labels
	}
	if err := prservice.ValidateTemplateRenderingForContext(proapi.Pullslip, proapi.Html, preview.Body, nil, labels, prservice.PatronRequestTemplateContext); err != nil {
		writeTemplateError(ctx, w, err, prservice.TemplateSample{})
		return
	}

	var samples []prservice.TemplateSample
	if preview.RequestIds == nil || len(*preview.RequestIds) == 0 {
		var err error
		samples, err = prservice.GetTemplateSamples()
		if err != nil {
			api.AddInternalError(ctx, w, err)
			return
		}
	} else {
		if len(*preview.RequestIds) > maxPreviewRequests {
			api.AddBadRequestError(ctx, w, fmt.Errorf("at most %d requestIds can be previewed at once", maxPreviewRequests))
			return
		}
		for _, id := range *preview.RequestIds {
			view := a.getOwnedPatronRequestSearchView(w, ctx, id, nil, tenant)
			if view == nil {
				return
			}
			notes, conditions, err := pr_db.GetTemplateNotifications(ctx, a.prRepo, view.ID)
			if err != nil {
				api.AddInternalError(ctx, w, err)
				return
			}
			samples = append(samples, prservice.TemplateSample{RequestID: view.ID, Request: pr_db.PatronRequestForSlip(*view), Notes: notes, Conditions: conditions})
		}
	}
	pdfs := make([][]byte, 0, len(samples))
	for _, sample := range samples {
		pdf, err := psservice.RenderPdfPullSlip(sample.Request, sample.Notes, sample.Conditions, labels, preview.Body)
		if err != nil {
			var templateErr *email.TemplateError
			if errors.As(err, &templateErr) {
				err = &prservice.TemplateContentError{Part: "body", Err: err}
			}
			writeTemplateError(ctx, w, err, sample)
			return
		}
		pdfs = append(pdfs, pdf)
	}
	pdf, err := psservice.MergePdfs(pdfs)
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pdf) // #nosec G705 -- content is a generated PDF binary; Content-Type is set to application/pdf
}

func (a *PatronRequestApiHandler) PostTemplates(w http.ResponseWriter, r *http.Request, params proapi.PostTemplatesParams) {
	logParams := map[string]string{"method": "PostTemplates"}
	ctx := common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	tenant, err := a.tenantResolver.Resolve(ctx, r, params.Symbol)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	symbol, err := tenant.GetRequestSymbol()
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	var template proapi.CreateTemplate
	err = decodeRequiredBody(r, &template)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	if err := prservice.ValidateTemplateRendering(template.Purpose, template.ContentType, template.Body, template.Subject, template.Labels); err != nil {
		writeTemplateError(ctx, w, err, prservice.TemplateSample{})
		return
	}
	tem, err := a.prRepo.SaveTemplate(ctx, pr_db.SaveTemplateParams{
		ID:          uuid.NewString(),
		Owner:       symbol,
		Title:       template.Title,
		Purpose:     string(template.Purpose),
		Body:        template.Body,
		ContentType: string(template.ContentType),
		Labels:      template.Labels,
		Subject:     getDbText(template.Subject),
		Audience:    getDbText((*string)(template.Audience)),
		CreatedAt:   pgtype.Timestamp{Time: time.Now(), Valid: true},
	})
	if err != nil {
		writeTemplateSaveError(ctx, w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(toApiTemplate(tem))
}

func (a *PatronRequestApiHandler) DeleteTemplatesId(w http.ResponseWriter, r *http.Request, id string, params proapi.DeleteTemplatesIdParams) {
	ctx, tem := a.getTemplateById(w, r, id, params.Symbol, "DeleteTemplatesId")
	if tem == nil {
		return
	}
	err := a.prRepo.DeleteTemplateByIdAndOwner(ctx, tem.ID, tem.Owner)
	if err != nil {
		api.AddInternalError(ctx, w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNoContent)
}

func (a *PatronRequestApiHandler) GetTemplatesId(w http.ResponseWriter, r *http.Request, id string, params proapi.GetTemplatesIdParams) {
	_, tem := a.getTemplateById(w, r, id, params.Symbol, "GetTemplatesId")
	if tem == nil {
		return
	}
	api.WriteJsonResponse(w, toApiTemplate(*tem))
}

func (a *PatronRequestApiHandler) PutTemplatesId(w http.ResponseWriter, r *http.Request, id string, params proapi.PutTemplatesIdParams) {
	ctx, tem := a.getTemplateById(w, r, id, params.Symbol, "PutTemplatesId")
	if tem == nil {
		return
	}
	var updated proapi.UpdateTemplate
	err := decodeRequiredBody(r, &updated)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return
	}
	tem.Body = updated.Body
	tem.ContentType = string(updated.ContentType)
	tem.Labels = updated.Labels
	tem.Title = updated.Title
	// PUT replaces optional fields; omitted values are cleared.
	tem.Audience = getDbText((*string)(updated.Audience))
	tem.Subject = getDbText(updated.Subject)
	if err := prservice.ValidateTemplateRendering(proapi.TemplatePurpose(tem.Purpose), updated.ContentType, updated.Body, updated.Subject, updated.Labels); err != nil {
		writeTemplateError(ctx, w, err, prservice.TemplateSample{})
		return
	}
	template, err := a.prRepo.SaveTemplate(ctx, pr_db.SaveTemplateParams(*tem))
	if err != nil {
		writeTemplateSaveError(ctx, w, err)
		return
	}
	api.WriteJsonResponse(w, toApiTemplate(template))
}

// Patron requests a preview renders at once, so a request body cannot ask for
// a PDF of a whole queue.
const maxPreviewRequests = 20

// When the error lies in the template source, the 400 response locates it so
// an editor can mark the line. sample is the preview sample the template
// failed on, or the zero value. A rejected template is the caller's mistake,
// so it is logged for troubleshooting only.
func writeTemplateError(ctx common.ExtendedContext, w http.ResponseWriter, err error, sample prservice.TemplateSample) {
	switch {
	case sample.Name != "":
		err = fmt.Errorf("sample %s: %w", sample.Name, err)
	case sample.RequestID != "":
		err = fmt.Errorf("request %s: %w", sample.RequestID, err)
	}
	ctx.Logger().Debug("template rejected", "error", err.Error())
	message := err.Error()
	resp := proapi.Error{Error: &message}
	var templateErr *email.TemplateError
	var contentErr *prservice.TemplateContentError
	if errors.As(err, &templateErr) && errors.As(err, &contentErr) {
		details := proapi.TemplateError{Part: proapi.TemplateErrorPart(contentErr.Part), Message: templateErr.Message}
		if sample.Name != "" {
			details.Sample = &sample.Name
		}
		if sample.RequestID != "" {
			details.RequestId = &sample.RequestID
		}
		if templateErr.Line > 0 {
			details.Line = &templateErr.Line
		}
		if templateErr.Column > 0 {
			details.Column = &templateErr.Column
		}
		resp.Template = &details
	}
	api.WriteJsonResponseWithStatus(w, resp, http.StatusBadRequest)
}

func writeTemplateSaveError(ctx common.ExtendedContext, w http.ResponseWriter, err error) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == pgerrcode.UniqueViolation && pgErr.ConstraintName == templateLabelUniqueConstraint {
		api.WriteJsonErrorResponse(w, errDuplicateTemplateLabel, http.StatusConflict)
		return
	}
	api.AddInternalError(ctx, w, err)
}

func (a *PatronRequestApiHandler) getTemplateById(w http.ResponseWriter, r *http.Request, id string, symbolString *string, methodName string) (common.ExtendedContext, *pr_db.Template) {
	logParams := map[string]string{"method": methodName, "id": id}
	ctx := common.CreateExtCtxWithArgs(r.Context(), &common.LoggerArgs{Other: logParams})
	tenant, err := a.tenantResolver.Resolve(ctx, r, symbolString)
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return ctx, nil
	}
	symbol, err := tenant.GetRequestSymbol()
	if err != nil {
		api.AddBadRequestError(ctx, w, err)
		return ctx, nil
	}
	tem, err := a.prRepo.GetTemplateByIdAndOwner(ctx, id, symbol)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			api.AddNotFoundError(w)
			return ctx, nil
		}
		api.AddInternalError(ctx, w, err)
		return ctx, nil
	}
	return ctx, &tem
}

func toApiTemplate(template pr_db.Template) proapi.Template {
	t := proapi.Template{
		Id:          template.ID,
		Title:       template.Title,
		Purpose:     proapi.TemplatePurpose(template.Purpose),
		Body:        template.Body,
		ContentType: proapi.TemplateContentType(template.ContentType),
		Labels:      template.Labels,
		CreatedAt:   template.CreatedAt.Time,
	}
	if template.Subject.Valid {
		t.Subject = &template.Subject.String
	}
	if template.Audience.Valid {
		audience := proapi.TemplateAudience(template.Audience.String)
		t.Audience = &audience
	}
	if template.UpdatedAt.Valid {
		t.UpdatedAt = &template.UpdatedAt.Time
	}
	return t
}

func toApiPatronRequest(r *http.Request, request pr_db.PatronRequestSearchView) proapi.PatronRequest {
	items := []proapi.PrItem{}
	for _, item := range request.Items {
		items = append(items, toApiPrItem(item))
	}
	ownerSymbol := getOwnerSymbol(request.Side, request.RequesterSymbol, request.SupplierSymbol)
	var notificationsLink *string
	var itemsLink *string
	var availableActionsLink *string
	var eventsLink *string
	if ownerSymbol != "" {
		linkQuery := api.Query("symbol", ownerSymbol)
		notificationsLinkValue := api.Link(r, api.Path("patron_requests", request.ID, "notifications"), linkQuery)
		notificationsLink = &notificationsLinkValue
		itemsLinkValue := api.Link(r, api.Path("patron_requests", request.ID, "items"), linkQuery)
		itemsLink = &itemsLinkValue
		availableActionsLinkValue := api.Link(r, api.Path("patron_requests", request.ID, "actions"), linkQuery)
		availableActionsLink = &availableActionsLinkValue
		eventsLinkValue := api.Link(r, api.Path("patron_requests", request.ID, "events"), linkQuery)
		eventsLink = &eventsLinkValue
	}
	var illTransactionLink *string
	if request.RequesterReqID.Valid && request.RequesterReqID.String != "" {
		value := api.Link(r, api.Path("ill_transactions"), api.Query("requester_req_id", request.RequesterReqID.String))
		illTransactionLink = &value
	}
	var bibRecordID *string
	if id := prservice.BibRecordID(request.Side, request.IllRequest); id != "" {
		bibRecordID = &id
	}

	pr := proapi.PatronRequest{
		Id:                        request.ID,
		CreatedAt:                 request.CreatedAt.Time,
		State:                     string(request.State),
		StateModel:                request.StateModel,
		Side:                      proapi.PatronRequestSide(request.Side),
		Patron:                    toString(request.Patron),
		RequesterSymbol:           toString(request.RequesterSymbol),
		RequesterPickupLocationId: toPickupLocationID(request.RequesterPickupLocationID),
		SupplierPickLocationId:    toPickupLocationID(request.SupplierPickLocationID),
		DueDate:                   toLoanDate(request.DueAt),
		SupplierSymbol:            toString(request.SupplierSymbol),
		IllRequest:                request.IllRequest,
		BibRecordId:               bibRecordID,
		RequesterRequestId:        toString(request.RequesterReqID),
		NeedsAttention:            request.NeedsAttention,
		HasCost:                   request.HasCost,
		UnreadNotificationsCount:  request.UnreadNotificationsCount,
		LastAction:                toString(request.LastAction),
		LastActionOutcome:         toString(request.LastActionOutcome),
		LastActionResult:          toString(request.LastActionResult),
		Items:                     &items,
		NotificationsLink:         notificationsLink,
		ItemsLink:                 itemsLink,
		AvailableActionsLink:      availableActionsLink,
		IllTransactionLink:        illTransactionLink,
		EventsLink:                eventsLink,
		TerminalState:             request.TerminalState,
		CancellationReason:        toString(request.CancellationReason),
		InternalNote:              toString(request.InternalNote),
		RequesterName:             toString(request.RequesterName),
		SupplierName:              toString(request.SupplierName),
		PickLocationName:          toString(request.SupplierPickLocationName),
		NextReqId:                 toString(request.NextReqID),
		PrevReqId:                 toString(request.PrevReqID),
		RetryBibInfo:              request.RetryBibInfo,
	}
	if request.UpdatedAt.Valid {
		pr.UpdatedAt = &request.UpdatedAt.Time
	}
	if address := common.DirectoryPickAddressText(dirapi.Entry{Addresses: &request.SupplierPickLocationAddresses}); address != "" {
		pr.PickLocationAddress = &address
	}
	if request.IllResponse.StatusInfo.Status != "" { // If there is status that mean that message is not empty
		pr.IllResponse = &request.IllResponse
	}
	return pr
}

func toString(text pgtype.Text) *string {
	var value *string
	if text.Valid {
		value = &text.String
	}
	return value
}

func (a *PatronRequestApiHandler) parseAndValidateIllRequest(
	ctx common.ExtendedContext,
	request *proapi.CreatePatronRequest,
	creationTime time.Time,
) (iso18626.Request, string, error) {
	if request.RequesterSymbol == nil || *request.RequesterSymbol == "" {
		return iso18626.Request{}, "", fmt.Errorf("%w: requesterSymbol must be specified", errInvalidPatronRequest)
	}
	reqSymbolType, reqSymbolValue, err := common.SplitSymbol(*request.RequesterSymbol)
	if err != nil {
		return iso18626.Request{}, "", fmt.Errorf("%w: requesterSymbol: %w", errInvalidPatronRequest, err)
	}
	var requesterReqId string
	if request.Id != nil {
		requesterReqId = *request.Id
	} else {
		prefix := reqSymbolValue
		if a.requestIdPrefixResolver != nil {
			prefix, err = a.requestIdPrefixResolver.RequestIdPrefix(ctx, *request.RequesterSymbol)
			if err != nil {
				return iso18626.Request{}, "", fmt.Errorf("%w: requesterSymbol: %w", errInvalidPatronRequest, err)
			}
		}
		hrid, err := a.prRepo.GetNextHrid(ctx, prefix)
		if err != nil {
			return iso18626.Request{}, "", err
		}
		requesterReqId = hrid
	}
	illRequest, err := prepareAndValidateIllRequest(
		request.IllRequest,
		reqSymbolType,
		reqSymbolValue,
		requesterReqId,
		creationTime,
		request.Patron,
	)
	if err != nil {
		return iso18626.Request{}, "", err
	}

	return illRequest, requesterReqId, nil
}

func getId(id string) string {
	if id == "" {
		return uuid.NewString()
	}
	return id
}

func getDbText(value *string) pgtype.Text {
	if value == nil {
		return pgtype.Text{Valid: false}
	}
	return pgtype.Text{
		Valid:  true,
		String: *value,
	}
}

func prepareAndValidateIllRequest(
	rawIllRequest iso18626.Request,
	reqSymbolType string,
	reqSymbolValue string,
	requesterReqId string,
	creationTime time.Time,
	patron *string,
) (iso18626.Request, error) {
	if reflect.ValueOf(rawIllRequest).IsZero() {
		return iso18626.Request{}, fmt.Errorf("%w: illRequest must not be empty", errInvalidPatronRequest)
	}
	illRequest := rawIllRequest
	suppSymbolType, suppSymbolValue, err := common.SplitSymbol(brokerSymbol)
	if err != nil {
		return iso18626.Request{}, fmt.Errorf("invalid BROKER_SYMBOL %q: %w", brokerSymbol, err)
	}
	illRequest.Header.RequestingAgencyId = iso18626.TypeAgencyId{
		AgencyIdType:  iso18626.TypeSchemeValuePair{Text: reqSymbolType},
		AgencyIdValue: reqSymbolValue,
	}
	illRequest.Header.SupplyingAgencyId = iso18626.TypeAgencyId{
		AgencyIdType:  iso18626.TypeSchemeValuePair{Text: suppSymbolType},
		AgencyIdValue: suppSymbolValue,
	}
	illRequest.Header.Timestamp = utils.XSDDateTime{Time: creationTime}
	illRequest.Header.RequestingAgencyRequestId = requesterReqId
	if err = prservice.ValidateIllRequest(illRequest); err != nil {
		return iso18626.Request{}, fmt.Errorf("%w: invalid illRequest: %w", errInvalidPatronRequest, err)
	}
	if patron != nil {
		if illRequest.PatronInfo == nil {
			illRequest.PatronInfo = &iso18626.PatronInfo{}
		}
		illRequest.PatronInfo.PatronId = *patron
	}
	return illRequest, nil
}

func buildDbPatronRequest(
	request *proapi.CreatePatronRequest,
	tenant *string,
	creationTime pgtype.Timestamp,
	requesterReqId string,
	illRequest iso18626.Request,
	initialState pr_db.PatronRequestState,
	stateModel string,
) pr_db.PatronRequest {
	return pr_db.PatronRequest{
		ID:                        requesterReqId,
		CreatedAt:                 creationTime,
		State:                     initialState,
		Side:                      prservice.SideBorrowing,
		Patron:                    getDbText(request.Patron),
		RequesterSymbol:           getDbText(request.RequesterSymbol),
		RequesterPickupLocationID: getPickupLocationID(request.RequesterPickupLocationId),
		SupplierSymbol:            getDbText(nil),
		IllRequest:                illRequest,
		Tenant:                    getDbText(tenant),
		RequesterReqID:            getDbText(&requesterReqId),
		InternalNote:              getDbText(request.InternalNote),
		Language:                  pr_db.LANGUAGE,
		Items:                     []pr_db.PrItem{},
		TerminalState:             false,
		NeedsAttention:            true,
		StateModel:                stateModel,
		// LastAction, LastActionOutcome and LastActionResult are not set on creation
		// they will be updated when the first action is executed.
	}
}

func toApiItem(item pr_db.Item) proapi.PrItem {
	return proapi.PrItem{
		LmsStatus:        apiLmsStatus(item.LmsStatus),
		LmsDueDate:       toLoanDate(item.LmsDueDate),
		Id:               item.ID,
		Barcode:          item.Barcode,
		CallNumber:       toString(item.CallNumber),
		Location:         toString(item.Location),
		ShelvingLocation: toString(item.ShelvingLocation),
		ItemId:           toString(item.ItemID),
		Title:            toString(item.Title),
		CreatedAt:        item.CreatedAt.Time,
	}
}

func toApiPrItem(item pr_db.PrItem) proapi.PrItem {
	return proapi.PrItem{
		LmsStatus:        apiLmsStatus(item.LmsStatus),
		LmsDueDate:       item.LmsDueDate,
		Id:               item.ID,
		Barcode:          item.Barcode,
		CallNumber:       item.CallNumber,
		Location:         item.Location,
		ShelvingLocation: item.ShelvingLocation,
		ItemId:           item.ItemID,
		Title:            item.Title,
		CreatedAt:        time.Time(item.CreatedAt),
	}
}

func apiLmsStatus(status pr_db.LmsStatus) proapi.PrItemLmsStatus {
	if status == "" {
		status = pr_db.LmsStatusUnknown
	}
	return proapi.PrItemLmsStatus(status)
}

func toLoanDate(date pgtype.Timestamptz) *time.Time {
	if !date.Valid {
		return nil
	}
	return &date.Time
}

func toApiNotification(notification pr_db.Notification) (proapi.PrNotification, error) {
	var ackAt *time.Time
	if notification.AcknowledgedAt.Valid {
		t := notification.AcknowledgedAt.Time
		ackAt = &t
	}
	var cost *float64
	if notification.Cost.Valid {
		f, err := notification.Cost.Float64Value()
		if err != nil {
			return proapi.PrNotification{}, err
		}
		val := f.Float64
		cost = &val
	}
	var receipt *proapi.NotificationReceipt
	if notification.Receipt != "" {
		r := proapi.NotificationReceipt(notification.Receipt)
		receipt = &r
	}
	return proapi.PrNotification{
		Id:              notification.ID,
		FromSymbol:      notification.FromSymbol,
		ToSymbol:        notification.ToSymbol,
		Direction:       proapi.NotificationDirection(notification.Direction),
		Kind:            proapi.NotificationKind(notification.Kind),
		Note:            toString(notification.Note),
		Cost:            cost,
		Currency:        toString(notification.Currency),
		Code:            toString(notification.Code),
		CodeDescription: toString(notification.CodeDescription),
		Receipt:         receipt,
		CreatedAt:       notification.CreatedAt.Time,
		AcknowledgedAt:  ackAt,
	}, nil
}

func toDbNotification(create proapi.CreatePrNotification, pr pr_db.PatronRequest) pr_db.Notification {
	fromSymbol := pr.RequesterSymbol.String
	toSymbol := pr.SupplierSymbol.String
	if pr.Side == prservice.SideLending {
		fromSymbol = pr.SupplierSymbol.String
		toSymbol = pr.RequesterSymbol.String
	}
	return pr_db.Notification{
		ID:         uuid.NewString(),
		PrID:       pr.ID,
		FromSymbol: fromSymbol,
		ToSymbol:   toSymbol,
		Direction:  pr_db.NotificationDirectionSent,
		Kind:       pr_db.NotificationKindNote,
		Note:       getDbText(&create.Note),
		CreatedAt: pgtype.Timestamp{
			Time:  time.Now(),
			Valid: true,
		},
		AcknowledgedAt: pgtype.Timestamp{
			Time:  time.Now(),
			Valid: true,
		},
	}
}

// validatePickupLocation is shared by creation and explicit pickup updates.
func (a *PatronRequestApiHandler) validatePickupLocation(w http.ResponseWriter, ctx common.ExtendedContext, pr pr_db.PatronRequest) bool {
	if !pr.RequesterPickupLocationID.Valid {
		return true
	}
	if a.pickupLocationValidator == nil {
		api.AddInternalError(ctx, w, errors.New("pickup location validator is not configured"))
		return false
	}
	if err := a.pickupLocationValidator.ValidateRequesterPickupLocation(ctx, pr); err != nil {
		if errors.Is(err, prservice.ErrInvalidPickupLocation) {
			api.AddBadRequestError(ctx, w, err)
		} else {
			api.AddInternalError(ctx, w, err)
		}
		return false
	}
	return true
}

func getPickupLocationID(id nullable.Nullable[uuid.UUID]) pgtype.UUID {
	if !id.IsSpecified() || id.IsNull() {
		return pgtype.UUID{}
	}
	return pgtype.UUID{Bytes: id.MustGet(), Valid: true}
}

func toPickupLocationID(id pgtype.UUID) *uuid.UUID {
	if !id.Valid {
		return nil
	}
	value := uuid.UUID(id.Bytes)
	return &value
}
