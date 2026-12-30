package handler

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/indexdata/cql-go/cqlbuilder"
	"github.com/indexdata/crosslink/broker/catalog"
	"github.com/indexdata/crosslink/broker/shim"
	dirapi "github.com/indexdata/crosslink/directory/api"

	"github.com/indexdata/crosslink/broker/adapter"

	"github.com/google/uuid"
	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/events"
	"github.com/indexdata/crosslink/broker/ill_db"
	"github.com/indexdata/crosslink/httpclient"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/indexdata/go-utils/utils"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

var brokerSymbol = utils.GetEnv("BROKER_SYMBOL", "ISIL:BROKER")

func getPeerShim(peer ill_db.Peer) shim.Iso18626Shim {
	noteFieldSeparator := common.IllConfigString(peer.CustomData, shim.NOTE_FIELD_SEP, func(c dirapi.IllConfig) *string { return c.NoteFieldSeparator })
	useOfferedCosts := common.IllConfigBool(peer.CustomData, shim.OFFERED_COSTS, func(c dirapi.IllConfig) *bool { return c.UseOfferedCosts })
	return shim.GetShimWithConfig(peer.Vendor, noteFieldSeparator, useOfferedCosts)
}

const HANDLER_COMP = "iso18626_handler"
const ORIGINAL_INCOMING_MESSAGE = "originalIncomingMessage"

var lookupQueryBuilder = utils.Must(catalog.NewQueryBuilderGen(&dirapi.QueryConfig{
	Identifier: new("supplier_unique_record_id = {term}"),
	Type:       new(dirapi.QueryConfigTypeCql),
}))

const queryTimeFormat = "2006-01-02 15:04:05"
const duplicateCheckKey = "duplicateCheck"

type ErrorValue string

const (
	ReqIdAlreadyExists        ErrorValue = "requestingAgencyRequestId: request with a given ID already exists"
	ReqIdIsEmpty              ErrorValue = "requestingAgencyRequestId: cannot be empty"
	ReqIdNotFound             ErrorValue = "requestingAgencyRequestId: request with a given ID not found"
	RetryNotPossible          ErrorValue = "requestType: Retry not possible"
	SupplierNotFoundOrInvalid ErrorValue = "supplyingAgencyId: supplying agency not found or invalid"
	UnsupportedRequestType    ErrorValue = "requestType: unsupported value"
	ReqAgencyNotFound         ErrorValue = "requestingAgencyId: requesting agency not found"
	CouldNotSendReqToPeer     ErrorValue = "Could not send request to peer"
	InvalidAction             ErrorValue = "invalid action"
	InvalidStatus             ErrorValue = "invalid status"
	InvalidReason             ErrorValue = "invalid reason"
	ReqIsDuplicate            ErrorValue = "duplicate request: an ILL request with the same patron, item, and service type was already submitted within the configured time window"
)

const PublicFailedToProcessReqMsg = "failed to process request"
const InternalFailedToLookupTx = "failed to lookup ILL transaction"
const InternalFailedToSaveTx = "failed to save ILL transaction"
const InternalFailedToLookupSupplier = "failed to lookup supplier"
const InternalFailedToCreateNotice = "failed to create notice event"
const InternalFailedToConfirmRequesterMessage = "failed to confirm requester message"
const InternalFailedToConfirmSupplierMessage = "failed to confirm supplier message"

var ErrRetryNotPossible = errors.New(string(RetryNotPossible))
var ErrReqIdNotFound = errors.New(string(ReqIdNotFound))
var ErrSupplierNotFoundOrInvalid = errors.New(string(SupplierNotFoundOrInvalid))
var ErrReqAgencyNotFound = errors.New(string(ReqAgencyNotFound))
var ErrInvalidAction = errors.New(string(InvalidAction))
var ErrInvalidStatus = errors.New(string(InvalidStatus))
var ErrInvalidReason = errors.New(string(InvalidReason))
var ErrDuplicateRequest = errors.New(string(ReqIsDuplicate))

var waitingReqs = requestWaitRegistry{requests: make(map[string]RequestWait)}

// RequestOptions controls local request processing and is never read from ISO messages.
type RequestOptions struct {
	// SkipDuplicateCheck permits an intentional rerequest of an existing transaction.
	SkipDuplicateCheck bool
}

type Iso18626HandlerInterface interface {
	HandleRequest(ctx common.ExtendedContext, illMessage *iso18626.ISO18626Message, w http.ResponseWriter, options ...RequestOptions) map[string]any
	HandleRequestingAgencyMessage(ctx common.ExtendedContext, illMessage *iso18626.ISO18626Message, w http.ResponseWriter)
	HandleSupplyingAgencyMessage(ctx common.ExtendedContext, illMessage *iso18626.ISO18626Message, w http.ResponseWriter)
}

type Iso18626Handler struct {
	eventBus   events.EventBus
	eventRepo  events.EventRepo
	illRepo    ill_db.IllRepo
	dirAdapter adapter.DirectoryLookupAdapter
}

func CreateIso18626Handler(eventBus events.EventBus, eventRepo events.EventRepo, illRepo ill_db.IllRepo, dirAdapter adapter.DirectoryLookupAdapter) Iso18626Handler {
	return Iso18626Handler{
		eventBus:   eventBus,
		eventRepo:  eventRepo,
		illRepo:    illRepo,
		dirAdapter: dirAdapter,
	}
}

func Iso18626PostHandler(repo ill_db.IllRepo, eventBus events.EventBus, dirAdapter adapter.DirectoryLookupAdapter, maxMsgSize int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		requestCtx, cancel := context.WithTimeout(r.Context(), messageConfirmationTimeout)
		defer cancel()
		ctx := common.CreateExtCtxWithArgs(requestCtx, &common.LoggerArgs{RequestId: uuid.NewString(), Component: HANDLER_COMP})
		if r.Method != http.MethodPost {
			ctx.Logger().Error("method not allowed", "method", r.Method, "url", r.URL)
			http.Error(w, "only POST allowed", http.StatusMethodNotAllowed)
			return
		}
		contentType := r.Header.Get("Content-Type")
		mediaType, parameters, err := mime.ParseMediaType(contentType)
		if err != nil || (mediaType != "application/xml" && mediaType != "text/xml") {
			ctx.Logger().Error("content-type unsupported", "contentType", contentType, "url", r.URL)
			http.Error(w, "only application/xml or text/xml accepted", http.StatusUnsupportedMediaType)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, int64(maxMsgSize))
		byteReq, err := io.ReadAll(r.Body)
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				ctx.Logger().Error("request body too large", "error", err)
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			ctx.Logger().Error("failure reading request", "error", err, "body", string(byteReq))
			http.Error(w, "failure reading request", http.StatusBadRequest)
			return
		}
		illMessage := iso18626.NewISO18626Message()
		charset, err := common.UnmarshalXML(byteReq, parameters["charset"], illMessage)
		if err != nil {
			ctx.Logger().Error("failure parsing request", "error", err, "body", string(byteReq))
			http.Error(w, "failure parsing request", http.StatusBadRequest)
			return
		}

		if illMessage.Request != nil {
			handleRequest(ctx, illMessage, w, repo, eventBus, dirAdapter, charset)
		} else if illMessage.RequestingAgencyMessage != nil {
			handleRequestingAgencyMessage(ctx, illMessage, w, repo, eventBus, charset)
		} else if illMessage.SupplyingAgencyMessage != nil {
			handleSupplyingAgencyMessage(ctx, illMessage, w, repo, eventBus, charset)
		} else {
			ctx.Logger().Error("invalid ISO18626 message", "error", err, "body", string(byteReq))
			http.Error(w, "invalid ISO18626 message", http.StatusBadRequest)
			return
		}
	}
}

func handleNewRequest(ctx common.ExtendedContext, request *iso18626.Request, repo ill_db.IllRepo, requesterSymbol pgtype.Text, peers []ill_db.Peer, skipDuplicateCheck bool) (string, map[string]any, error) {
	resultMap := map[string]any{}
	if !skipDuplicateCheck && !strings.EqualFold(peers[0].Vendor, string(dirapi.CrossLink)) {
		var err error
		resultMap, err = checkDuplicateRequest(ctx, request, repo, requesterSymbol.String, peers[0])
		if err != nil {
			return "", resultMap, err
		}
	}

	supplierSymbol := createPgText(request.Header.SupplyingAgencyId.AgencyIdType.Text + ":" + request.Header.SupplyingAgencyId.AgencyIdValue)
	requesterRequestId := createPgText(request.Header.RequestingAgencyRequestId)
	supplierRequestId := createPgText(request.Header.SupplyingAgencyRequestId)

	illTransactionData := ill_db.IllTransactionData{
		BibliographicInfo:     request.BibliographicInfo,
		PublicationInfo:       request.PublicationInfo,
		ServiceInfo:           request.ServiceInfo,
		SupplierInfo:          request.SupplierInfo,
		RequestedDeliveryInfo: request.RequestedDeliveryInfo,
		RequestingAgencyInfo:  request.RequestingAgencyInfo,
		PatronInfo:            request.PatronInfo,
		BillingInfo:           request.BillingInfo,
	}

	id := uuid.New().String()
	timestamp := pgtype.Timestamp{
		Time:  request.Header.Timestamp.Time,
		Valid: true,
	}
	_, err := repo.SaveIllTransaction(ctx, ill_db.SaveIllTransactionParams{
		ID:                  id,
		Timestamp:           timestamp,
		RequesterSymbol:     requesterSymbol,
		RequesterID:         createPgText(peers[0].ID),
		LastRequesterAction: createPgText("Request"),
		SupplierSymbol:      supplierSymbol,
		RequesterRequestID:  requesterRequestId,
		SupplierRequestID:   supplierRequestId,
		IllTransactionData:  illTransactionData,
	})
	return id, resultMap, err
}

func checkDuplicateRequest(ctx common.ExtendedContext, request *iso18626.Request, repo ill_db.IllRepo, requesterSymbol string, peer ill_db.Peer) (map[string]any, error) {
	resultMap := map[string]any{}
	duplicateCheck := events.DuplicateCheck{}
	resultMap[duplicateCheckKey] = &duplicateCheck
	var windowHours *int32
	if peer.CustomData.IllConfig != nil {
		windowHours = peer.CustomData.IllConfig.DuplicateCheckWindowHours
	}
	duplicateCheck.WindowHours = windowHours
	if windowHours == nil || *windowHours <= 0 {
		duplicateCheck.Enabled = false
		return resultMap, nil
	}
	duplicateCheck.Enabled = true

	patronId := ""
	if request.PatronInfo != nil {
		patronId = request.PatronInfo.PatronId
	}

	if patronId == "" {
		return resultMap, nil
	}

	lookupParams := catalog.LookupParamsFromBibliographicInfo(request.BibliographicInfo, request.ServiceInfo, request.PublicationInfo)
	duplicateCheck.LookupParams = &lookupParams
	if lookupParams.ServiceType == "" {
		return resultMap, nil
	}

	cqlList, _, err := lookupQueryBuilder.Build(lookupParams)
	if err != nil {
		ctx.Logger().Warn("failed build lookup query", "error", err)
		return resultMap, nil
	}

	lookupCql := strings.Join(cqlList, " or ")
	qb, err := cqlbuilder.NewQueryFromString("(" + lookupCql + ")")
	if err != nil {
		ctx.Logger().Warn("failed to build duplicate check query", "error", err)
		return resultMap, err
	}
	formattedTime := time.Now().Add(-time.Duration(*windowHours) * time.Hour).Format(queryTimeFormat)
	duplicateCheck.CutoffTime = &formattedTime
	query, err := qb.And().Search("requester_symbol").Term(requesterSymbol).
		And().Search("patron_id").Term(patronId).
		And().Search("timestamp").Rel(">=").Term(formattedTime).
		And().Search("service_type").Term(lookupParams.ServiceType).
		Build()
	if err != nil {
		ctx.Logger().Warn("failed to build duplicate check query", "error", err)
		return resultMap, err
	}
	cql := query.String()
	trans, _, err := repo.ListIllTransactions(ctx, ill_db.ListIllTransactionsParams{Limit: 1, Offset: 0}, &cql, []string{requesterSymbol})
	if err != nil {
		ctx.Logger().Warn("failed to check for duplicate requests, proceeding", "error", err)
		return resultMap, nil // fail open
	}
	if len(trans) == 0 {
		return resultMap, nil
	}
	duplicateCheck.Duplicate = true
	duplicateCheck.MatchedTransactionId = &trans[0].ID
	matchedValues := catalog.LookupParamsFromBibliographicInfo(
		trans[0].IllTransactionData.BibliographicInfo,
		trans[0].IllTransactionData.ServiceInfo,
		trans[0].IllTransactionData.PublicationInfo,
	)
	duplicateCheck.MatchedValues = &matchedValues
	return resultMap, ErrDuplicateRequest
}

func handleRetryRequest(ctx common.ExtendedContext, request *iso18626.Request, repo ill_db.IllRepo) (string, bool, error) {
	// ServiceInfo already nil checked in handleIso18626Request
	prevReqId := createPgText(request.ServiceInfo.RequestingAgencyPreviousRequestId)

	var id string
	var retryLookupChanged bool
	err := repo.WithTxFunc(ctx, func(repo ill_db.IllRepo) error {
		illTrans, err := repo.GetIllTransactionByRequesterRequestIdForUpdate(ctx, prevReqId)
		if err != nil {
			return ErrRetryNotPossible
		}
		selSup, err := repo.GetSelectedSupplierForIllTransaction(ctx, illTrans.ID)
		if err != nil {
			return ErrRetryNotPossible
		}
		if selSup.LastStatus.String != string(iso18626.TypeStatusRetryPossible) {
			return ErrRetryNotPossible
		}
		requesterRequestId := createPgText(request.Header.RequestingAgencyRequestId)
		illTrans.RequesterRequestID = requesterRequestId
		illTrans.PrevRequesterRequestID = prevReqId
		id = illTrans.ID

		illTrans.LastRequesterAction = createPgText("Request")

		oldParams := catalog.LookupParamsFromBibliographicInfo(illTrans.IllTransactionData.BibliographicInfo, illTrans.IllTransactionData.ServiceInfo, illTrans.IllTransactionData.PublicationInfo)

		illTransactionData := ill_db.IllTransactionData{
			BibliographicInfo:     request.BibliographicInfo,
			PublicationInfo:       request.PublicationInfo,
			ServiceInfo:           request.ServiceInfo,
			SupplierInfo:          request.SupplierInfo,
			RequestedDeliveryInfo: request.RequestedDeliveryInfo,
			RequestingAgencyInfo:  request.RequestingAgencyInfo,
			PatronInfo:            request.PatronInfo,
			BillingInfo:           request.BillingInfo,
		}
		illTrans.IllTransactionData = illTransactionData

		newParams := catalog.LookupParamsFromBibliographicInfo(illTrans.IllTransactionData.BibliographicInfo, illTrans.IllTransactionData.ServiceInfo, illTrans.IllTransactionData.PublicationInfo)
		retryLookupChanged = oldParams != newParams
		if !retryLookupChanged {
			// RetryPossible terminates the previous supplier request. When the
			// lookup is unchanged, the same selected supplier is reused for a new
			// request, so clear the fields that belong to the completed attempt.
			selSup.PrevStatus = pgtype.Text{}
			selSup.LastStatus = pgtype.Text{}
			selSup.PrevReason = pgtype.Text{}
			selSup.LastReason = pgtype.Text{}
			selSup.ReasonUnfilled = pgtype.Text{}
			selSup.Note = pgtype.Text{}
			selSup.SupplierRequestID = pgtype.Text{}
			if _, err = repo.SaveLocatedSupplier(ctx, ill_db.SaveLocatedSupplierParams(selSup)); err != nil {
				return err
			}
		}

		timestamp := pgtype.Timestamp{
			Time:  request.Header.Timestamp.Time,
			Valid: true,
		}
		illTrans.Timestamp = timestamp

		_, err = repo.SaveIllTransaction(ctx, ill_db.SaveIllTransactionParams(illTrans))
		return err
	})
	return id, retryLookupChanged, err
}

func (h *Iso18626Handler) HandleRequest(ctx common.ExtendedContext, illMessage *iso18626.ISO18626Message, w http.ResponseWriter, options ...RequestOptions) map[string]any {
	return handleRequest(ctx, illMessage, w, h.illRepo, h.eventBus, h.dirAdapter, "", options...)
}

func handleRequest(ctx common.ExtendedContext, illMessage *iso18626.ISO18626Message, w http.ResponseWriter, repo ill_db.IllRepo, eventBus events.EventBus, dirAdapter adapter.DirectoryLookupAdapter, charset string, options ...RequestOptions) map[string]any {
	request := illMessage.Request
	resultMap := map[string]any{}
	if request.Header.RequestingAgencyRequestId == "" {
		handleRequestError(ctx, w, request, iso18626.TypeErrorTypeUnrecognisedDataValue, ReqIdIsEmpty)
		return resultMap
	}

	requesterSymbol := createPgText(request.Header.RequestingAgencyId.AgencyIdType.Text + ":" + request.Header.RequestingAgencyId.AgencyIdValue)
	peers, _, _ := repo.GetCachedPeersBySymbols(ctx, []string{requesterSymbol.String}, dirAdapter)
	if len(peers) != 1 {
		handleRequestError(ctx, w, request, iso18626.TypeErrorTypeUnrecognisedDataValue, ReqAgencyNotFound)
		return resultMap
	}

	var err error
	var id string

	requestType := iso18626.TypeRequestTypeNew
	if request.ServiceInfo != nil && request.ServiceInfo.RequestType != nil {
		requestType = *request.ServiceInfo.RequestType
	}
	mustLocate := true
	switch requestType {
	case iso18626.TypeRequestTypeRetry:
		id, mustLocate, err = handleRetryRequest(ctx, request, repo)
	case iso18626.TypeRequestTypeNew:
		skipDuplicateCheck := false
		for _, option := range options {
			skipDuplicateCheck = skipDuplicateCheck || option.SkipDuplicateCheck
		}
		id, resultMap, err = handleNewRequest(ctx, request, repo, requesterSymbol, peers, skipDuplicateCheck)
	default:
		handleRequestError(ctx, w, request, iso18626.TypeErrorTypeUnrecognisedDataValue, UnsupportedRequestType)
		return resultMap
	}
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgerrcode.IsIntegrityConstraintViolation(pgErr.Code) {
			handleRequestError(ctx, w, request, iso18626.TypeErrorTypeUnrecognisedDataValue, ReqIdAlreadyExists)
		} else if errors.Is(err, ErrRetryNotPossible) {
			handleRequestError(ctx, w, request, iso18626.TypeErrorTypeUnrecognisedDataValue, RetryNotPossible)
		} else if errors.Is(err, ErrDuplicateRequest) {
			handleRequestError(ctx, w, request, iso18626.TypeErrorTypeUnrecognisedDataValue, ReqIsDuplicate)
		} else {
			ctx.Logger().Error(InternalFailedToSaveTx, "error", err)
			http.Error(w, PublicFailedToProcessReqMsg, http.StatusInternalServerError)
		}
		return resultMap
	}
	afterShim := getPeerShim(peers[0]).ApplyToIncomingRequest(illMessage, &peers[0], nil)
	var resmsg = createRequestResponse(request, iso18626.TypeMessageStatusOK, nil, "")
	eventData := events.EventData{
		CommonEventData: events.CommonEventData{
			Charset:         charset,
			IncomingMessage: afterShim,
			OutgoingMessage: resmsg,
		},
		CustomData: map[string]any{
			ORIGINAL_INCOMING_MESSAGE: illMessage,
			events.MUST_LOCATE:        mustLocate,
		},
	}
	// The transaction has committed. Give its workflow notice time to publish
	// even if the requester disconnects.
	publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	args := ctx.LoggerArgs()
	noticeCtx := common.CreateExtCtxWithArgs(publishCtx, &args)
	if _, err = createNotice(noticeCtx, eventBus, id, events.EventNameRequestReceived, eventData, events.EventStatusSuccess); err != nil {
		http.Error(w, PublicFailedToProcessReqMsg, http.StatusInternalServerError)
		return resultMap
	}
	_ = writeResponse(ctx, resmsg, w)
	return resultMap
}

func writeResponse(ctx common.ExtendedContext, resmsg *iso18626.ISO18626Message, w http.ResponseWriter) error {
	output, err := xml.MarshalIndent(resmsg, "  ", "  ")
	if err != nil {
		ctx.Logger().Error("failed to produce response", "error", err, "body", string(output))
		http.Error(w, PublicFailedToProcessReqMsg, http.StatusInternalServerError)
		return err
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	// #nosec G705 -- response is serialized with encoding/xml, which escapes unsafe content.
	if _, err = w.Write(output); err != nil {
		ctx.Logger().Warn("failed to write response", "error", err)
	}
	return err
}

func handleRequestError(ctx common.ExtendedContext, w http.ResponseWriter, request *iso18626.Request, errorType iso18626.TypeErrorType, errorValue ErrorValue) {
	ctx.Logger().Warn("request confirmation error", "errorType", errorType, "errorValue", errorValue,
		"requesterSymbol", request.Header.RequestingAgencyId.AgencyIdValue,
		"supplierSymbol", request.Header.SupplyingAgencyId.AgencyIdValue,
		"requesterRequestId", request.Header.RequestingAgencyRequestId)
	var resmsg = createRequestResponse(request, iso18626.TypeMessageStatusERROR, &errorType, errorValue)
	_ = writeResponse(ctx, resmsg, w)
}

func createPgText(value string) pgtype.Text {
	textValue := pgtype.Text{
		String: value,
		Valid:  true,
	}
	return textValue
}

func createRequestResponse(request *iso18626.Request, messageStatus iso18626.TypeMessageStatus, errorType *iso18626.TypeErrorType, errorValue ErrorValue) *iso18626.ISO18626Message {
	var resmsg = iso18626.NewISO18626Message()
	header := createConfirmationHeader(&request.Header, messageStatus)
	errorData := createErrorData(errorType, errorValue)
	resmsg.RequestConfirmation = &iso18626.RequestConfirmation{
		ConfirmationHeader: *header,
		ErrorData:          errorData,
	}
	return resmsg
}

func createErrorData(errorType *iso18626.TypeErrorType, errorValue ErrorValue) *iso18626.ErrorData {
	if errorType != nil {
		var errorData = iso18626.ErrorData{
			ErrorType:  *errorType,
			ErrorValue: string(errorValue),
		}
		return &errorData
	}
	return nil
}

func createConfirmationHeader(inHeader *iso18626.Header, messageStatus iso18626.TypeMessageStatus) *iso18626.ConfirmationHeader {
	var header = &iso18626.ConfirmationHeader{}
	header.RequestingAgencyId = &iso18626.TypeAgencyId{}
	header.RequestingAgencyId.AgencyIdType = inHeader.RequestingAgencyId.AgencyIdType
	header.RequestingAgencyId.AgencyIdValue = inHeader.RequestingAgencyId.AgencyIdValue
	header.TimestampReceived = inHeader.Timestamp
	header.RequestingAgencyRequestId = inHeader.RequestingAgencyRequestId

	if len(inHeader.SupplyingAgencyId.AgencyIdValue) != 0 {
		header.SupplyingAgencyId = &iso18626.TypeAgencyId{}
		header.SupplyingAgencyId.AgencyIdType = inHeader.SupplyingAgencyId.AgencyIdType
		header.SupplyingAgencyId.AgencyIdValue = inHeader.SupplyingAgencyId.AgencyIdValue
	}

	header.Timestamp = utils.XSDDateTime{Time: time.Now()}
	header.MessageStatus = messageStatus
	return header
}

func (h *Iso18626Handler) HandleRequestingAgencyMessage(ctx common.ExtendedContext, illMessage *iso18626.ISO18626Message, w http.ResponseWriter) {
	handleRequestingAgencyMessage(ctx, illMessage, w, h.illRepo, h.eventBus, "")
}

type requesterActionIDKey struct{}

// WithRequesterActionID identifies the local patron-request action sending a cancel.
func WithRequesterActionID(ctx common.ExtendedContext, id string) common.ExtendedContext {
	args := ctx.LoggerArgs()
	return common.CreateExtCtxWithArgs(context.WithValue(ctx, requesterActionIDKey{}, id), &args)
}

func handleRequestingAgencyMessage(ctx common.ExtendedContext, illMessage *iso18626.ISO18626Message, w http.ResponseWriter, repo ill_db.IllRepo, eventBus events.EventBus, charset string) {
	var requestingRequestId = illMessage.RequestingAgencyMessage.Header.RequestingAgencyRequestId
	if requestingRequestId == "" {
		handleRequestingAgencyError(ctx, w, illMessage, iso18626.TypeErrorTypeUnrecognisedDataValue, ReqIdIsEmpty)
		return
	}
	eventData := events.EventData{
		CommonEventData: events.CommonEventData{
			Charset:         charset,
			IncomingMessage: illMessage,
		},
	}
	eventData.RequesterActionID, _ = ctx.Value(requesterActionIDKey{}).(string)
	var err error
	var illTrans ill_db.IllTransaction
	err = repo.WithTxFunc(ctx, func(repo ill_db.IllRepo) error {
		illTrans, err = repo.GetIllTransactionByRequesterRequestIdForUpdate(ctx, createPgText(requestingRequestId))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrReqIdNotFound
			}
			return err
		}
		symbol := getSupplierSymbol(&illMessage.RequestingAgencyMessage.Header)
		if len(symbol) == 0 {
			return ErrSupplierNotFoundOrInvalid
		}
		supplier, err := getRequesterMessageSupplier(ctx, repo, illTrans.ID, symbol)
		if err != nil {
			return err
		}
		if illTrans.RequesterID.Valid {
			errShim := applyRequesterShim(ctx, repo, illTrans.RequesterID.String, illMessage, &eventData, supplier)
			if errShim != nil {
				if errors.Is(errShim, pgx.ErrNoRows) {
					return ErrReqAgencyNotFound
				}
				return errShim
			}
		}
		action, err := validateAction(eventData)
		if err != nil {
			return err
		}
		illTrans.PrevRequesterAction = illTrans.LastRequesterAction
		illTrans.LastRequesterAction = createPgText(string(action))
		_, err = repo.SaveIllTransaction(ctx, ill_db.SaveIllTransactionParams(illTrans))
		return err
	})
	if err != nil {
		if errors.Is(err, ErrReqIdNotFound) {
			handleRequestingAgencyError(ctx, w, eventData.IncomingMessage,
				iso18626.TypeErrorTypeUnrecognisedDataValue, ErrorValue(err.Error()))
			return
		}
		if errors.Is(err, ErrSupplierNotFoundOrInvalid) || errors.Is(err, ErrReqAgencyNotFound) {
			handleRequestingAgencyErrorWithNotice(ctx, w, eventData.IncomingMessage,
				iso18626.TypeErrorTypeUnrecognisedDataValue, ErrorValue(err.Error()),
				eventBus, illTrans.ID, charset)
			return
		}
		if errors.Is(err, ErrInvalidAction) {
			handleRequestingAgencyErrorWithNotice(ctx, w, eventData.IncomingMessage,
				iso18626.TypeErrorTypeUnsupportedActionType, ErrorValue(err.Error()),
				eventBus, illTrans.ID, charset)
			return
		}
		ctx.Logger().Error(InternalFailedToSaveTx, "error", err)
		http.Error(w, PublicFailedToProcessReqMsg, http.StatusInternalServerError)
		return
	}

	if err := waitForMessageConfirmation(ctx, eventBus, illTrans.ID, events.EventNameRequesterMsgReceived, eventData, w); err != nil {
		http.Error(w, PublicFailedToProcessReqMsg, http.StatusInternalServerError)
	}
}

func getRequesterMessageSupplier(ctx common.ExtendedContext, repo ill_db.IllRepo, illTransID string, symbol string) (*ill_db.LocatedSupplier, error) {
	supp, supErr := repo.GetSelectedSupplierForIllTransaction(ctx, illTransID)
	if symbol == brokerSymbol {
		if supErr == nil {
			return &supp, nil
		}
		if errors.Is(supErr, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, supErr
	}

	if supErr != nil {
		if errors.Is(supErr, pgx.ErrNoRows) {
			return nil, ErrSupplierNotFoundOrInvalid
		}
		return nil, supErr
	}
	if supp.SupplierSymbol != symbol {
		return nil, ErrSupplierNotFoundOrInvalid
	}
	return &supp, nil
}

func applyRequesterShim(ctx common.ExtendedContext, repo ill_db.IllRepo, reqId string, illMessage *iso18626.ISO18626Message, eventData *events.EventData, supplier *ill_db.LocatedSupplier) error {
	requester, err := repo.GetPeerById(ctx, reqId)
	if err != nil {
		return err
	}
	afterShim := getPeerShim(requester).ApplyToIncomingRequest(illMessage, &requester, supplier)
	eventData.IncomingMessage = afterShim
	eventData.CustomData = map[string]any{
		ORIGINAL_INCOMING_MESSAGE: illMessage,
	}
	return nil
}

func getSupplierSymbol(header *iso18626.Header) string {
	if len(header.SupplyingAgencyId.AgencyIdType.Text) == 0 || len(header.SupplyingAgencyId.AgencyIdValue) == 0 {
		return ""
	}
	return header.SupplyingAgencyId.AgencyIdType.Text + ":" +
		header.SupplyingAgencyId.AgencyIdValue
}

func validateAction(eventData events.EventData) (iso18626.TypeAction, error) {
	action := string(eventData.IncomingMessage.RequestingAgencyMessage.Action)
	valid, ok := iso18626.ActionMap[action]
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrInvalidAction, action)
	}
	return valid, nil
}

func createRequestingAgencyResponse(illMessage *iso18626.ISO18626Message, messageStatus iso18626.TypeMessageStatus, errorType *iso18626.TypeErrorType, errorValue ErrorValue) *iso18626.ISO18626Message {
	var resmsg = iso18626.NewISO18626Message()
	header := createConfirmationHeader(&illMessage.RequestingAgencyMessage.Header, messageStatus)
	errorData := createErrorData(errorType, errorValue)
	resmsg.RequestingAgencyMessageConfirmation = &iso18626.RequestingAgencyMessageConfirmation{
		ConfirmationHeader: *header,
		ErrorData:          errorData,
		Action:             &illMessage.RequestingAgencyMessage.Action,
	}
	return resmsg
}

func handleRequestingAgencyError(ctx common.ExtendedContext, w http.ResponseWriter, illMessage *iso18626.ISO18626Message, errorType iso18626.TypeErrorType, errorValue ErrorValue) {
	ctx.Logger().Warn("requester message confirmation error", "errorType", errorType, "errorValue", errorValue,
		"requesterSymbol", illMessage.RequestingAgencyMessage.Header.RequestingAgencyId.AgencyIdValue,
		"supplierSymbol", illMessage.RequestingAgencyMessage.Header.SupplyingAgencyId.AgencyIdValue,
		"requesterRequestId", illMessage.RequestingAgencyMessage.Header.RequestingAgencyRequestId)
	var resmsg = createRequestingAgencyResponse(illMessage, iso18626.TypeMessageStatusERROR, &errorType, errorValue)
	_ = writeResponse(ctx, resmsg, w)
}

func handleRequestingAgencyErrorWithNotice(ctx common.ExtendedContext, w http.ResponseWriter, illMessage *iso18626.ISO18626Message,
	errorType iso18626.TypeErrorType, errorValue ErrorValue,
	eventBus events.EventBus, illTransId string, charset string) {
	ctx.Logger().Warn("requester message confirmation error", "errorType", errorType, "errorValue", errorValue, "transactionId", illTransId,
		"requesterSymbol", illMessage.RequestingAgencyMessage.Header.RequestingAgencyId.AgencyIdValue,
		"supplierSymbol", illMessage.RequestingAgencyMessage.Header.SupplyingAgencyId.AgencyIdValue,
		"requesterRequestId", illMessage.RequestingAgencyMessage.Header.RequestingAgencyRequestId)
	var resmsg = createRequestingAgencyResponse(illMessage, iso18626.TypeMessageStatusERROR, &errorType, errorValue)
	_ = writeResponse(ctx, resmsg, w)
	eventData := events.EventData{
		CommonEventData: events.CommonEventData{
			Charset:         charset,
			IncomingMessage: illMessage,
			OutgoingMessage: resmsg,
			Problem: &events.Problem{
				Kind:    "requester-message-problem",
				Details: string(errorValue),
			},
		},
	}
	_, _ = createNotice(ctx, eventBus, illTransId, events.EventNameRequesterMsgReceived, eventData, events.EventStatusProblem)
}

func (h *Iso18626Handler) HandleSupplyingAgencyMessage(ctx common.ExtendedContext, illMessage *iso18626.ISO18626Message, w http.ResponseWriter) {
	handleSupplyingAgencyMessage(ctx, illMessage, w, h.illRepo, h.eventBus, "")
}
func handleSupplyingAgencyMessage(ctx common.ExtendedContext, illMessage *iso18626.ISO18626Message, w http.ResponseWriter, repo ill_db.IllRepo, eventBus events.EventBus, charset string) {
	var requestingRequestId = illMessage.SupplyingAgencyMessage.Header.RequestingAgencyRequestId
	if requestingRequestId == "" {
		handleSupplyingAgencyError(ctx, w, illMessage, iso18626.TypeErrorTypeUnrecognisedDataValue, ReqIdIsEmpty)
		return
	}
	var illTrans, err = repo.GetIllTransactionByRequesterRequestId(ctx, createPgText(requestingRequestId))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			handleSupplyingAgencyError(ctx, w, illMessage, iso18626.TypeErrorTypeUnrecognisedDataValue, ReqIdNotFound)
			return
		}
		ctx.Logger().Error(InternalFailedToLookupTx, "error", err)
		http.Error(w, PublicFailedToProcessReqMsg, http.StatusInternalServerError)
		return
	}
	symbol := getSupplierSymbol(&illMessage.SupplyingAgencyMessage.Header)
	if len(symbol) == 0 {
		handleSupplyingAgencyErrorWithNotice(ctx, w, illMessage, iso18626.TypeErrorTypeUnrecognisedDataValue, SupplierNotFoundOrInvalid,
			eventBus, illTrans.ID, charset)
		return
	}
	requester, err := repo.GetPeerById(ctx, illTrans.RequesterID.String)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			handleSupplyingAgencyErrorWithNotice(ctx, w, illMessage, iso18626.TypeErrorTypeUnrecognisedDataValue, ReqAgencyNotFound,
				eventBus, illTrans.ID, charset)
			return
		}
		ctx.Logger().Error(InternalFailedToLookupTx, "error", err)
		http.Error(w, PublicFailedToProcessReqMsg, http.StatusInternalServerError)
		return
	}
	supplier, err := repo.GetSelectedSupplierForIllTransaction(ctx, illTrans.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) && !errors.Is(err, pgx.ErrTooManyRows) {
		ctx.Logger().Error(InternalFailedToLookupSupplier, "error", err)
		http.Error(w, PublicFailedToProcessReqMsg, http.StatusInternalServerError)
		return
	}
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, pgx.ErrTooManyRows) || supplier.SupplierSymbol != symbol {
		// we allow notification from skipped suppliers
		if illMessage.SupplyingAgencyMessage.MessageInfo.ReasonForMessage == iso18626.TypeReasonForMessageNotification {
			supplier, err = repo.GetLocatedSupplierByIllTransactionAndSymbol(ctx, illTrans.ID, symbol)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) && !errors.Is(err, pgx.ErrTooManyRows) {
				ctx.Logger().Error(InternalFailedToLookupSupplier, "error", err)
				http.Error(w, PublicFailedToProcessReqMsg, http.StatusInternalServerError)
				return
			}
			if supplier.SupplierStatus != ill_db.SupplierStateSkippedPg {
				handleSupplyingAgencyErrorWithNotice(ctx, w, illMessage, iso18626.TypeErrorTypeUnrecognisedDataValue, SupplierNotFoundOrInvalid,
					eventBus, illTrans.ID, charset)
				return
			}
		} else {
			handleSupplyingAgencyErrorWithNotice(ctx, w, illMessage, iso18626.TypeErrorTypeUnrecognisedDataValue, SupplierNotFoundOrInvalid,
				eventBus, illTrans.ID, charset)
			return
		}
	}
	if supplier.SupplierSymbol != symbol { //ensure we found the correct supplier
		handleSupplyingAgencyErrorWithNotice(ctx, w, illMessage, iso18626.TypeErrorTypeUnrecognisedDataValue, SupplierNotFoundOrInvalid,
			eventBus, illTrans.ID, charset)
		return
	}
	supplierPeer, err := repo.GetPeerById(ctx, supplier.SupplierID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			handleSupplyingAgencyErrorWithNotice(ctx, w, illMessage, iso18626.TypeErrorTypeUnrecognisedDataValue, SupplierNotFoundOrInvalid,
				eventBus, illTrans.ID, charset)
			return
		}
		ctx.Logger().Error(InternalFailedToLookupSupplier, "error", err)
		http.Error(w, PublicFailedToProcessReqMsg, http.StatusInternalServerError)
		return
	}
	afterShim := getPeerShim(supplierPeer).ApplyToIncomingRequest(illMessage, &requester, &supplier)
	var resmsg = createSupplyingAgencyResponse(afterShim, iso18626.TypeMessageStatusOK, nil, "")
	eventData := events.EventData{
		CommonEventData: events.CommonEventData{
			Charset:         charset,
			IncomingMessage: afterShim,
			OutgoingMessage: resmsg,
		},
		CustomData: map[string]any{
			ORIGINAL_INCOMING_MESSAGE: illMessage,
		},
	}

	supReqId := afterShim.SupplyingAgencyMessage.Header.SupplyingAgencyRequestId
	status, reason, err := validateStatusAndReasonForMessage(ctx, afterShim, w, eventData, eventBus, illTrans)
	if err != nil {
		if errors.Is(err, ErrInvalidStatus) {
			handleSupplyingAgencyErrorWithNotice(ctx, w, illMessage, iso18626.TypeErrorTypeUnrecognisedDataValue, ErrorValue(err.Error()),
				eventBus, illTrans.ID, charset)
			return
		}
		if errors.Is(err, ErrInvalidReason) {
			handleSupplyingAgencyErrorWithNotice(ctx, w, illMessage, iso18626.TypeErrorTypeUnsupportedReasonForMessageType, ErrorValue(err.Error()),
				eventBus, illTrans.ID, charset)
			return
		}
	}
	err = updateLocatedSupplier(ctx, repo, illTrans, status, reason, afterShim.SupplyingAgencyMessage.MessageInfo, supReqId, supplierPeer.ID, supplier.ID)
	if err != nil {
		ctx.Logger().Error("failed to update located supplier status to: "+string(status), "error", err, "transactionId", illTrans.ID)
		http.Error(w, PublicFailedToProcessReqMsg, http.StatusInternalServerError)
		return
	}

	if err := waitForMessageConfirmation(ctx, eventBus, illTrans.ID, events.EventNameSupplierMsgReceived, eventData, w); err != nil {
		http.Error(w, PublicFailedToProcessReqMsg, http.StatusInternalServerError)
	}
}

func validateStatusAndReasonForMessage(ctx common.ExtendedContext, illMessage *iso18626.ISO18626Message, w http.ResponseWriter, eventData events.EventData, eventBus events.EventBus, illTrans ill_db.IllTransaction) (iso18626.TypeStatus, iso18626.TypeReasonForMessage, error) {
	status := illMessage.SupplyingAgencyMessage.StatusInfo.Status
	// suppliers like Alma/Rapido, may send an empty status to indicate no status change
	if len(status) > 0 {
		var ok bool
		status, ok = iso18626.StatusMap[string(status)]
		if !ok {
			err := fmt.Errorf("%w: %s", ErrInvalidStatus, illMessage.SupplyingAgencyMessage.StatusInfo.Status)
			return "", "", err
		}
	}
	reason, ok := iso18626.ReasonForMassageMap[string(illMessage.SupplyingAgencyMessage.MessageInfo.ReasonForMessage)]
	if !ok {
		err := fmt.Errorf("%w: %s", ErrInvalidReason, illMessage.SupplyingAgencyMessage.MessageInfo.ReasonForMessage)
		return "", "", err
	}
	return status, reason, nil
}

func updateLocatedSupplier(ctx common.ExtendedContext, repo ill_db.IllRepo, illTrans ill_db.IllTransaction,
	status iso18626.TypeStatus, reason iso18626.TypeReasonForMessage, messageInfo iso18626.MessageInfo, supReqId string, supPeerId string, supId string) error {
	return repo.WithTxFunc(ctx, func(repo ill_db.IllRepo) error {
		locSup, err := repo.GetLocatedSupplierByIdForUpdate(ctx, supId)
		if err != nil {
			ctx.Logger().Error("failed to read located supplier with id: "+supId, "error", err, "transactionId", illTrans.ID)
			return err
		}
		if iso18626.IsTransitionValid(iso18626.TypeStatus(locSup.LastStatus.String), status) {
			// transition is valid but only update if it's not the same status to keep the history clean
			if locSup.LastStatus.String != string(status) {
				locSup.PrevStatus = locSup.LastStatus
				locSup.LastStatus = createPgText(string(status))
			}
			if status == iso18626.TypeStatusUnfilled {
				reasonUnfilled := ""
				if messageInfo.ReasonUnfilled != nil {
					reasonUnfilled = messageInfo.ReasonUnfilled.Text
				}
				note := shim.StripReShareConditionMarkers(common.StripItemsNotePayload(messageInfo.Note))
				locSup.ReasonUnfilled = pgtype.Text{String: reasonUnfilled, Valid: reasonUnfilled != ""}
				locSup.Note = pgtype.Text{String: note, Valid: note != ""}
			}
		} else {
			level := slog.LevelWarn
			if reason == iso18626.TypeReasonForMessageNotification {
				// notifications usually have wrong status transition so keep the log noise low
				level = slog.LevelInfo
			}
			ctx.Logger().Log(ctx, level, "ignoring invalid status transition", "from", locSup.LastStatus.String, "to", status, "reason", reason, "transactionId", illTrans.ID)
		}
		locSup.PrevReason = locSup.LastReason
		locSup.LastReason = createPgText(string(reason))
		if supReqId != "" {
			locSup.SupplierRequestID = createPgText(supReqId)
		}
		_, err = repo.SaveLocatedSupplier(ctx, ill_db.SaveLocatedSupplierParams(locSup))
		if err != nil {
			ctx.Logger().Error("failed to update located supplier with id: "+locSup.ID, "error", err, "transactionId", illTrans.ID)
			return err
		}
		if status == iso18626.TypeStatusLoaned && reason != iso18626.TypeReasonForMessageRenewResponse {
			updatePeerLoanCount(ctx, repo, supPeerId, illTrans.ID)
			updatePeerBorrowCount(ctx, repo, illTrans)
		}
		return nil
	})
}

func updatePeerLoanCount(ctx common.ExtendedContext, repo ill_db.IllRepo, supPeerId string, illTransId string) {
	peer, err := repo.GetPeerById(ctx, supPeerId)
	if err != nil {
		ctx.Logger().Error("failed to locate supplier peer for id: "+supPeerId, "error", err, "transactionId", illTransId)
	}
	peer.LoansCount = peer.LoansCount + 1
	_, err = repo.SavePeer(ctx, ill_db.SavePeerParams(peer))
	if err != nil {
		ctx.Logger().Error("failed to update located supplier loans counter", "error", err, "transactionId", illTransId)
	}
}
func updatePeerBorrowCount(ctx common.ExtendedContext, repo ill_db.IllRepo, illTrans ill_db.IllTransaction) {
	if illTrans.RequesterID.Valid {
		borrower, err := repo.GetPeerById(ctx, illTrans.RequesterID.String)
		if err != nil {
			ctx.Logger().Error("failed to read requester peer", "error", err, "transactionId", illTrans.ID)
			return
		}
		borrower.BorrowsCount = borrower.BorrowsCount + 1
		_, err = repo.SavePeer(ctx, ill_db.SavePeerParams(borrower))
		if err != nil {
			ctx.Logger().Error("failed to update requester borrows counter", "error", err, "transactionId", illTrans.ID)
		}
	}
}

func createSupplyingAgencyResponse(illMessage *iso18626.ISO18626Message, messageStatus iso18626.TypeMessageStatus, errorType *iso18626.TypeErrorType, errorValue ErrorValue) *iso18626.ISO18626Message {
	var resmsg = iso18626.NewISO18626Message()
	header := createConfirmationHeader(&illMessage.SupplyingAgencyMessage.Header, messageStatus)
	errorData := createErrorData(errorType, errorValue)
	resmsg.SupplyingAgencyMessageConfirmation = &iso18626.SupplyingAgencyMessageConfirmation{
		ConfirmationHeader: *header,
		ErrorData:          errorData,
	}
	return resmsg
}

func handleSupplyingAgencyError(ctx common.ExtendedContext, w http.ResponseWriter, illMessage *iso18626.ISO18626Message, errorType iso18626.TypeErrorType, errorValue ErrorValue) {
	ctx.Logger().Warn("supplier message confirmation error", "errorType", errorType, "errorValue", errorValue,
		"requesterSymbol", illMessage.SupplyingAgencyMessage.Header.RequestingAgencyId.AgencyIdValue,
		"supplierSymbol", illMessage.SupplyingAgencyMessage.Header.SupplyingAgencyId.AgencyIdValue,
		"requesterRequestId", illMessage.SupplyingAgencyMessage.Header.RequestingAgencyRequestId)
	var resmsg = createSupplyingAgencyResponse(illMessage, iso18626.TypeMessageStatusERROR, &errorType, errorValue)
	_ = writeResponse(ctx, resmsg, w)
}

func handleSupplyingAgencyErrorWithNotice(ctx common.ExtendedContext, w http.ResponseWriter, illMessage *iso18626.ISO18626Message,
	errorType iso18626.TypeErrorType, errorValue ErrorValue,
	eventBus events.EventBus, illTransId string, charset string) {
	ctx.Logger().Warn("supplier message confirmation error", "errorType", errorType, "errorValue", errorValue, "transactionId", illTransId,
		"requesterSymbol", illMessage.SupplyingAgencyMessage.Header.RequestingAgencyId.AgencyIdValue,
		"supplierSymbol", illMessage.SupplyingAgencyMessage.Header.SupplyingAgencyId.AgencyIdValue,
		"requesterRequestId", illMessage.SupplyingAgencyMessage.Header.RequestingAgencyRequestId)
	var resmsg = createSupplyingAgencyResponse(illMessage, iso18626.TypeMessageStatusERROR, &errorType, errorValue)
	_ = writeResponse(ctx, resmsg, w)
	eventData := events.EventData{
		CommonEventData: events.CommonEventData{
			Charset:         charset,
			IncomingMessage: illMessage,
			OutgoingMessage: resmsg,
			Problem: &events.Problem{
				Kind:    "supplier-message-problem",
				Details: string(errorValue),
			},
		},
	}
	_, _ = createNotice(ctx, eventBus, illTransId, events.EventNameSupplierMsgReceived, eventData, events.EventStatusProblem)
}

func createNotice(ctx common.ExtendedContext, eventBus events.EventBus, illTransId string, eventName events.EventName, eventData events.EventData, eventStatus events.EventStatus) (string, error) {
	bus := events.WithContext(eventBus, ctx)
	id, err := bus.CreateNotice(illTransId, eventName, eventData, eventStatus, events.EventDomainIllTransaction, events.SignalConsumers)
	if err != nil {
		ctx.Logger().Error(InternalFailedToCreateNotice, "error", err, "transactionId", illTransId)
		return "", err
	}
	return id, nil
}

func (h *Iso18626Handler) ConfirmRequesterMsg(ctx common.ExtendedContext, event events.Event) {
	ctx = ctx.WithArgs(ctx.LoggerArgs().WithComponent(HANDLER_COMP))
	// called for all event bus instances.
	suppResponseEvent := h.eventBus.FindAncestor(&event, events.EventNameMessageSupplier)
	if suppResponseEvent == nil {
		// all instances will try to process the event on lookup failure
		_, _ = h.eventBus.ProcessTask(ctx, event, events.SignalConsumers, func(ec common.ExtendedContext, e events.Event) (events.EventStatus, *events.EventResult) {
			return handleConfirmReqMsgMissingAncestor(ec, e, fmt.Errorf("ancestor event %s missing", events.EventNameMessageSupplier))
		})
		return
	}
	reqRequestEvent := h.eventBus.FindAncestor(suppResponseEvent, events.EventNameRequesterMsgReceived)
	if reqRequestEvent == nil {
		// all instances will try to process the event on lookup failure
		_, _ = h.eventBus.ProcessTask(ctx, event, events.SignalConsumers, func(ec common.ExtendedContext, e events.Event) (events.EventStatus, *events.EventResult) {
			return handleConfirmReqMsgMissingAncestor(ec, e, fmt.Errorf("ancestor event %s missing", events.EventNameRequesterMsgReceived))
		})
		return
	}
	if !waitingReqs.contains(reqRequestEvent.ID) {
		return // instance doesn't have the paused request
	}
	// instance has the event, process it
	_, _ = h.eventBus.ProcessTask(ctx, event, events.SignalConsumers, func(ec common.ExtendedContext, e events.Event) (events.EventStatus, *events.EventResult) {
		return h.handleConfirmRequesterMsgTask(ec, e, reqRequestEvent.ID, reqRequestEvent.EventData.IncomingMessage, suppResponseEvent.ResultData)
	})
}

func handleConfirmReqMsgMissingAncestor(ctx common.ExtendedContext, event events.Event, cause error) (events.EventStatus, *events.EventResult) {
	ctx.Logger().Warn(InternalFailedToConfirmRequesterMessage, "error", cause, "eventId", event.ID, "transactionId", event.IllTransactionID.String)
	status := events.EventStatusError
	resData := events.EventResult{}
	resData.EventError = &events.EventError{
		Message: InternalFailedToConfirmRequesterMessage,
		Cause:   cause.Error(),
	}
	return status, &resData
}

func (h *Iso18626Handler) ConfirmSupplierMsg(ctx common.ExtendedContext, event events.Event) {
	ctx = ctx.WithArgs(ctx.LoggerArgs().WithComponent(HANDLER_COMP))
	supRequestEvent, result, err := h.supplierConfirmationSource(ctx, event)
	if err != nil {
		// all instances will try to process the event on lookup failure
		_, _ = h.eventBus.ProcessTask(ctx, event, events.SignalConsumers, func(ec common.ExtendedContext, e events.Event) (events.EventStatus, *events.EventResult) {
			return handleConfirmSuppMsgMissingAncestor(ec, e, err)
		})
		return
	}
	if !waitingReqs.contains(supRequestEvent.ID) {
		return // instance doesn't have the paused request
	}
	// instance has the event, process it
	_, _ = h.eventBus.ProcessTask(ctx, event, events.SignalConsumers, func(ec common.ExtendedContext, e events.Event) (events.EventStatus, *events.EventResult) {
		return h.handleConfirmSupplierMsgTask(ec, e, supRequestEvent.ID, supRequestEvent.EventData.IncomingMessage, result)
	})
}

func (h *Iso18626Handler) supplierConfirmationSource(ctx common.ExtendedContext, event events.Event) (events.Event, events.EventResult, error) {
	if !event.ParentID.Valid {
		return events.Event{}, events.EventResult{}, errors.New("supplier confirmation has no parent event")
	}
	parent, err := h.eventRepo.GetEvent(ctx, event.ParentID.String)
	if err != nil {
		return events.Event{}, events.EventResult{}, fmt.Errorf("load supplier confirmation parent: %w", err)
	}
	if parent.EventName == events.EventNameSupplierMsgReceived {
		return parent, events.EventResult{CommonEventData: events.CommonEventData{IncomingMessage: suppMsgOkConfirmation()}}, nil
	}
	if parent.EventName != events.EventNameMessageRequester || !parent.ParentID.Valid {
		return events.Event{}, events.EventResult{}, fmt.Errorf("supplier confirmation has unexpected parent %s", parent.EventName)
	}
	notice, err := h.eventRepo.GetEvent(ctx, parent.ParentID.String)
	if err != nil {
		return events.Event{}, events.EventResult{}, fmt.Errorf("load forwarded supplier message notice: %w", err)
	}
	if notice.EventName != events.EventNameSupplierMsgReceived {
		return events.Event{}, events.EventResult{}, fmt.Errorf("expected supplier message notice, got %s", notice.EventName)
	}
	return notice, parent.ResultData, nil
}

func suppMsgOkConfirmation() *iso18626.ISO18626Message {
	var message = iso18626.NewISO18626Message()
	message.SupplyingAgencyMessageConfirmation = &iso18626.SupplyingAgencyMessageConfirmation{
		ConfirmationHeader: iso18626.ConfirmationHeader{
			MessageStatus: iso18626.TypeMessageStatusOK,
		},
	}
	return message
}

func handleConfirmSuppMsgMissingAncestor(ctx common.ExtendedContext, event events.Event, cause error) (events.EventStatus, *events.EventResult) {
	ctx.Logger().Warn(InternalFailedToConfirmSupplierMessage, "error", cause, "eventId", event.ID, "transactionId", event.IllTransactionID.String)

	status := events.EventStatusError
	resData := events.EventResult{}
	resData.EventError = &events.EventError{
		Message: InternalFailedToConfirmSupplierMessage,
		Cause:   cause.Error(),
	}
	return status, &resData
}

func (h *Iso18626Handler) handleConfirmSupplierMsgTask(ctx common.ExtendedContext, event events.Event,
	waitRequestId string, supplierIllMsg *iso18626.ISO18626Message, supplierResult events.EventResult) (events.EventStatus, *events.EventResult) {
	status := events.EventStatusSuccess
	resData := events.EventResult{}
	cResp, err := h.confirmRequesterResponse(ctx, event.IllTransactionID.String, waitRequestId, supplierIllMsg, supplierResult)
	resData.IncomingMessage = cResp
	if err != nil {
		ctx.Logger().Error(InternalFailedToConfirmSupplierMessage, "error", err, "eventId", event.ID, "transactionId", event.IllTransactionID.String)
		status = events.EventStatusError
		resData.EventError = &events.EventError{
			Message: InternalFailedToConfirmSupplierMessage,
			Cause:   err.Error(),
		}
	}
	return status, &resData
}

func (h *Iso18626Handler) handleConfirmRequesterMsgTask(ctx common.ExtendedContext, event events.Event,
	waitRequestId string, requesterIllMsg *iso18626.ISO18626Message, supplierResult events.EventResult) (events.EventStatus, *events.EventResult) {
	status := events.EventStatusSuccess
	resData := events.EventResult{}
	cResp, err := h.confirmSupplierResponse(ctx, event.IllTransactionID.String, waitRequestId, requesterIllMsg, supplierResult)
	resData.IncomingMessage = cResp
	if err != nil {
		ctx.Logger().Error(InternalFailedToConfirmRequesterMessage, "error", err, "eventId", event.ID, "transactionId", event.IllTransactionID.String)
		status = events.EventStatusError
		resData.EventError = &events.EventError{
			Message: InternalFailedToConfirmRequesterMessage,
			Cause:   err.Error(),
		}
	}
	return status, &resData
}

func (c *Iso18626Handler) confirmSupplierResponse(ctx common.ExtendedContext, illTransId string, waitRequestId string, requesterIllMsg *iso18626.ISO18626Message,
	supplierResult events.EventResult) (*iso18626.ISO18626Message, error) {
	wait, ok := waitingReqs.take(waitRequestId)
	if !ok {
		return nil, fmt.Errorf("waiting request '%s' not found", waitRequestId)
	}
	var errorMessage = ""
	var errorType *iso18626.TypeErrorType
	var messageStatus = iso18626.TypeMessageStatusOK
	if supplierResult.IncomingMessage != nil {
		if supplierResult.IncomingMessage.RequestingAgencyMessageConfirmation != nil {
			confirmMsg := supplierResult.IncomingMessage.RequestingAgencyMessageConfirmation
			messageStatus = confirmMsg.ConfirmationHeader.MessageStatus
			if messageStatus != iso18626.TypeMessageStatusOK {
				if confirmMsg.ErrorData != nil {
					errorMessage = confirmMsg.ErrorData.ErrorValue
					errorType = &confirmMsg.ErrorData.ErrorType
				}
				var eType string
				if errorType != nil {
					eType = string(*errorType)
				}
				var requesterSymbol string
				if confirmMsg.ConfirmationHeader.RequestingAgencyId != nil {
					requesterSymbol = string(confirmMsg.ConfirmationHeader.RequestingAgencyId.AgencyIdValue)
				}
				var supplierSymbol string
				if confirmMsg.ConfirmationHeader.SupplyingAgencyId != nil {
					supplierSymbol = string(confirmMsg.ConfirmationHeader.SupplyingAgencyId.AgencyIdValue)
				}
				ctx.Logger().Warn("forwarding requester message confirmation error", "errorType", eType, "errorValue", errorMessage, "transactionId", illTransId,
					"requesterSymbol", requesterSymbol,
					"supplierSymbol", supplierSymbol,
					"requesterRequestId", confirmMsg.ConfirmationHeader.RequestingAgencyRequestId)
			}
		}
	} else if doNotSend, foundOk := supplierResult.CustomData[common.DO_NOT_SEND].(bool); foundOk && doNotSend {
		// message was not forwarded so reply with ok
		messageStatus = iso18626.TypeMessageStatusOK
	} else {
		// We don't have response, so it was http error or connection error
		if supplierResult.HttpFailure != nil {
			wait.response <- messageConfirmation{failure: supplierResult.HttpFailure}
			ctx.Logger().Warn("forwarding HTTP error response from supplier to requester", "transactionId", illTransId, "error", supplierResult.HttpFailure)
			return nil, supplierResult.HttpFailure
		}
		eType := iso18626.TypeErrorTypeBadlyFormedMessage
		errorMessage = string(CouldNotSendReqToPeer)
		errorType = &eType
		messageStatus = iso18626.TypeMessageStatusERROR
		ctx.Logger().Warn("requester message confirmation error, error while sending message to supplier", "transactionId", illTransId,
			"errorType", eType, "errorValue", errorMessage)
	}
	var resmsg = createRequestingAgencyResponse(requesterIllMsg, messageStatus, errorType, ErrorValue(errorMessage))
	confirmation := messageConfirmation{message: resmsg}
	if wait.ctx != nil && !wait.localRequester && messageStatus == iso18626.TypeMessageStatusOK &&
		requesterIllMsg.RequestingAgencyMessage.Action == iso18626.TypeActionCancel {
		confirmation.written = make(chan error, 1)
	}
	wait.response <- confirmation
	if confirmation.written != nil {
		var err error
		select {
		case err = <-confirmation.written:
		case <-wait.ctx.Done():
			select {
			case err = <-confirmation.written:
			default:
				err = wait.ctx.Err()
			}
		}
		if err != nil {
			return nil, fmt.Errorf("write cancellation acknowledgement: %w", err)
		}
	}
	return resmsg, nil
}

func (c *Iso18626Handler) confirmRequesterResponse(ctx common.ExtendedContext, illTransId string, waitRequestId string, supplierIllMsg *iso18626.ISO18626Message,
	requesterResult events.EventResult) (*iso18626.ISO18626Message, error) {
	wait, ok := waitingReqs.take(waitRequestId)
	if !ok {
		return nil, fmt.Errorf("waiting request '%s' not found", waitRequestId)
	}
	var errorMessage = ""
	var errorType *iso18626.TypeErrorType
	var messageStatus iso18626.TypeMessageStatus
	if requesterResult.IncomingMessage != nil && requesterResult.IncomingMessage.SupplyingAgencyMessageConfirmation != nil {
		confirmMsg := requesterResult.IncomingMessage.SupplyingAgencyMessageConfirmation
		messageStatus = confirmMsg.ConfirmationHeader.MessageStatus
		if messageStatus != iso18626.TypeMessageStatusOK {
			if confirmMsg.ErrorData != nil {
				errorMessage = confirmMsg.ErrorData.ErrorValue
				errorType = &confirmMsg.ErrorData.ErrorType
			}
			var eType string
			if errorType != nil {
				eType = string(*errorType)
			}
			var requesterSymbol string
			if confirmMsg.ConfirmationHeader.RequestingAgencyId != nil {
				requesterSymbol = string(confirmMsg.ConfirmationHeader.RequestingAgencyId.AgencyIdValue)
			}
			var supplierSymbol string
			if confirmMsg.ConfirmationHeader.SupplyingAgencyId != nil {
				supplierSymbol = string(confirmMsg.ConfirmationHeader.SupplyingAgencyId.AgencyIdValue)
			}
			ctx.Logger().Warn("forwarding supplying message confirmation error", "errorType", eType, "errorValue", errorMessage, "transactionId", illTransId,
				"requesterSymbol", requesterSymbol,
				"supplierSymbol", supplierSymbol,
				"requesterRequestId", confirmMsg.ConfirmationHeader.RequestingAgencyRequestId)
		}
	} else if requesterResult.HttpFailure != nil {
		// We don't have response, so it was http error or connection error
		wait.response <- messageConfirmation{failure: requesterResult.HttpFailure}
		ctx.Logger().Warn("forwarding HTTP error response from requester to supplier", "transactionId", illTransId, "error", requesterResult.HttpFailure)
		return nil, requesterResult.HttpFailure
	} else if doNotSend, foundOk := requesterResult.CustomData[common.DO_NOT_SEND].(bool); foundOk && doNotSend {
		// message was not forwarded so reply with ok
		messageStatus = iso18626.TypeMessageStatusOK
	} else {
		eType := iso18626.TypeErrorTypeBadlyFormedMessage
		errorMessage = string(CouldNotSendReqToPeer)
		errorType = &eType
		messageStatus = iso18626.TypeMessageStatusERROR
		ctx.Logger().Warn("supplier message confirmation error, error while sending message to requester", "transactionId", illTransId,
			"errorType", eType, "errorValue", errorMessage)
	}
	var resmsg = createSupplyingAgencyResponse(supplierIllMsg, messageStatus, errorType, ErrorValue(errorMessage))
	wait.response <- messageConfirmation{message: resmsg}
	return resmsg, nil
}

type messageConfirmation struct {
	message *iso18626.ISO18626Message
	failure *httpclient.HttpError
	written chan error
}

type RequestWait struct {
	response       chan messageConfirmation
	ctx            context.Context
	localRequester bool
}

// requestWaitRegistry coordinates HTTP handlers and asynchronous confirmations.
// Taking a waiter removes it atomically so only one confirmation can write to it.
type requestWaitRegistry struct {
	mu       sync.Mutex
	requests map[string]RequestWait
}

func (r *requestWaitRegistry) register(id string, wait RequestWait) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests[id] = wait
}

func (r *requestWaitRegistry) contains(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.requests[id]
	return ok
}

func (r *requestWaitRegistry) take(id string) (RequestWait, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	wait, ok := r.requests[id]
	delete(r.requests, id)
	return wait, ok
}

// Budget HTTP processing from handler entry, leaving time for the response
// before the server's 60-second write timeout.
const messageConfirmationTimeout = 55 * time.Second

func waitForMessageConfirmation(ctx common.ExtendedContext, eventBus events.EventBus, illTransID string, eventName events.EventName, data events.EventData, w http.ResponseWriter) (err error) {
	// In-process callers also use this waiter. For HTTP, the earlier deadline
	// from the start of the request wins.
	waitCtx, cancel := context.WithTimeout(ctx, messageConfirmationTimeout)
	defer cancel()
	id := uuid.NewString()
	defer func() {
		if err != nil && errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			ctx.Logger().Warn("timed out waiting for ISO 18626 confirmation", "transactionId", illTransID, "eventId", id, "eventName", eventName)
		}
	}()
	if err := waitCtx.Err(); err != nil {
		return fmt.Errorf("waiting for ISO 18626 confirmation: %w", err)
	}
	response := make(chan messageConfirmation, 1)
	// Register before publishing: a consumer may confirm before creation returns.
	waitingReqs.register(id, RequestWait{response: response, ctx: waitCtx, localRequester: data.RequesterActionID != ""})
	defer waitingReqs.take(id)

	args := ctx.LoggerArgs()
	publishCtx := common.CreateExtCtxWithArgs(waitCtx, &args)
	if _, err := events.WithContext(eventBus, publishCtx).CreateNoticeWithID(id, illTransID, eventName, data, events.EventStatusSuccess, events.EventDomainIllTransaction, events.SignalConsumers); err != nil {
		if waitCtx.Err() == nil {
			ctx.Logger().Error(InternalFailedToCreateNotice, "error", err, "transactionId", illTransID)
		}
		return err
	}
	select {
	case confirmation := <-response:
		if confirmation.failure != nil {
			w.WriteHeader(confirmation.failure.StatusCode)
			if len(confirmation.failure.Body) > 0 {
				_, _ = w.Write(confirmation.failure.Body)
			}
		} else {
			writeErr := writeResponse(ctx, confirmation.message, w)
			if confirmation.written != nil {
				if writeErr == nil {
					// When forwarding to a remote requester, flush the HTTP
					// confirmation before allowing a supplier response.
					if err := http.NewResponseController(w).Flush(); !errors.Is(err, http.ErrNotSupported) {
						writeErr = err
					}
				}
				confirmation.written <- writeErr
			}
		}
		return nil
	case <-waitCtx.Done():
		return fmt.Errorf("waiting for ISO 18626 confirmation: %w", waitCtx.Err())
	}
}
