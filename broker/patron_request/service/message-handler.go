package prservice

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/events"
	"github.com/indexdata/crosslink/broker/ill_db"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	"github.com/indexdata/crosslink/broker/shim"
	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/indexdata/go-utils/utils"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

var SUPPLIER_PATRON_PATTERN = common.GetDeprecatedEnv("SUPPLIER_PATRON_PATTERN", "%v_user", "use illConfig.supplierPatronPattern in the supplier directory entry instead")

const COMP_MESSAGE = "pr_massage_handler"
const iso18626UserFallback = "iso18626@unknown"

type PatronRequestMessageHandler struct {
	prRepo               pr_db.PrRepo
	eventRepo            events.EventRepo
	illRepo              ill_db.IllRepo
	eventBus             events.EventBus
	actionMappingService ActionMappingService
	autoActionRunner     AutoActionRunner
	pickLocationResolver PickLocationResolver
}

type AutoActionRunner interface {
	RunAutoActionsOnStateEntry(ctx common.ExtendedContext, pr pr_db.PatronRequest, parentEventID *string, user string) error
}

func CreatePatronRequestMessageHandler(prRepo pr_db.PrRepo, eventRepo events.EventRepo, illRepo ill_db.IllRepo, eventBus events.EventBus) PatronRequestMessageHandler {
	return PatronRequestMessageHandler{
		prRepo:               prRepo,
		eventRepo:            eventRepo,
		illRepo:              illRepo,
		eventBus:             eventBus,
		actionMappingService: ActionMappingService{SMService: &StateModelService{}},
	}
}

func (m *PatronRequestMessageHandler) SetAutoActionRunner(autoActionRunner AutoActionRunner) {
	m.autoActionRunner = autoActionRunner
}

// SetPickLocationResolver enables pick location lookup for incoming requests.
func (m *PatronRequestMessageHandler) SetPickLocationResolver(pickLocationResolver PickLocationResolver) {
	m.pickLocationResolver = pickLocationResolver
}

// A failed pick location lookup must not block an incoming request.
func (m *PatronRequestMessageHandler) receivedPickLocation(ctx common.ExtendedContext, request iso18626.Request, supplierSymbol string) pgtype.UUID {
	location, _ := requestHoldingsLocation(request)
	if location == "" || m.pickLocationResolver == nil {
		return pgtype.UUID{}
	}
	entry, err := m.pickLocationResolver.LookupPickLocation(ctx, supplierSymbol, location)
	if err != nil {
		ctx.Logger().Warn("creating request without a pick location after lookup failure", "location", location, "error", err)
		return pgtype.UUID{}
	}
	if entry == nil {
		ctx.Logger().Debug("location has no pick location in the Directory", "location", location, "supplierSymbol", supplierSymbol)
	}
	return pickLocationID(entry)
}

func (m *PatronRequestMessageHandler) runAutoActionsOnStateEntry(ctx common.ExtendedContext, pr pr_db.PatronRequest, parentEventID *string, user string) error {
	if m.autoActionRunner == nil {
		return nil
	}
	// Auto actions run inline so incoming-message confirmations can include their outcomes.
	return m.autoActionRunner.RunAutoActionsOnStateEntry(ctx, pr, parentEventID, user)
}

func (m *PatronRequestMessageHandler) applyEventTransition(pr pr_db.PatronRequest, eventName MessageEvent) (pr_db.PatronRequest, bool, bool, error) {
	actionMapping, err := m.actionMappingService.GetActionMapping(pr.IllRequest)
	if err != nil {
		return pr, false, false, err
	}
	transitionState, hasTransition, eventDefined := actionMapping.GetEventTransition(pr, string(eventName))
	if !eventDefined {
		return pr, false, false, nil
	}
	if hasTransition && transitionState != pr.State {
		pr.State = transitionState
		if config, configOk := actionMapping.getStateConfig(pr); configOk {
			if config.terminal {
				pr.TerminalState = true
			}
			pr.NeedsAttention = config.needsAttention
		}
		return pr, true, true, nil
	}
	return pr, false, true, nil
}

func (m *PatronRequestMessageHandler) HandleMessage(ctx common.ExtendedContext, msg *iso18626.ISO18626Message, recipientPeer *ill_db.Peer) (*iso18626.ISO18626Message, error) {
	ctx = ctx.WithArgs(ctx.LoggerArgs().WithComponent(COMP_MESSAGE))
	if msg == nil {
		return nil, errors.New("cannot process nil message")
	}

	_, response, _, handleErr := m.handlePatronRequestMessageWithPeer(ctx, msg, recipientPeer)
	return response, handleErr
}

func (m *PatronRequestMessageHandler) getPatronRequestForRequestingAgencyMessage(ctx common.ExtendedContext, ram *iso18626.RequestingAgencyMessage) (pr_db.PatronRequest, error) {
	if ram.Header.SupplyingAgencyRequestId != "" {
		return m.prRepo.GetPatronRequestByIdAndSide(ctx, ram.Header.SupplyingAgencyRequestId, SideLending)
	}
	symbol := ram.Header.SupplyingAgencyId.AgencyIdType.Text + ":" + ram.Header.SupplyingAgencyId.AgencyIdValue
	return m.prRepo.GetLendingRequestBySupplierSymbolAndRequesterReqId(ctx, symbol, ram.Header.RequestingAgencyRequestId)
}

func (m *PatronRequestMessageHandler) processPatronRequestMessageTask(
	ctx common.ExtendedContext,
	prID string,
	incoming *iso18626.ISO18626Message,
	handler func(execCtx common.ExtendedContext, parentEventID *string, result *events.EventResult) (events.EventStatus, *iso18626.ISO18626Message, error),
) (events.EventStatus, *iso18626.ISO18626Message, error) {
	data := events.EventData{CommonEventData: events.CommonEventData{IncomingMessage: incoming}}
	eventID, err := m.eventBus.CreateTask(prID, events.EventNamePatronRequestMessage, data, events.EventDomainPatronRequest, nil, events.SignalConsumers)
	if err != nil {
		return events.EventStatusError, nil, err
	}

	var (
		handlerStatus events.EventStatus
		response      *iso18626.ISO18626Message
		handleErr     error
	)

	_, err = m.eventBus.ProcessTask(ctx, events.Event{
		ID:              eventID,
		EventName:       events.EventNamePatronRequestMessage,
		PatronRequestID: pgtype.Text{String: prID, Valid: true},
		EventData:       data,
	}, events.SignalConsumers, func(taskCtx common.ExtendedContext, task events.Event) (events.EventStatus, *events.EventResult) {
		result := &events.EventResult{
			CommonEventData: events.CommonEventData{
				IncomingMessage: incoming,
			},
		}
		handlerStatus, response, handleErr = handler(taskCtx, taskParentID(&task), result)
		result.OutgoingMessage = response
		if handleErr != nil {
			result.EventError = &events.EventError{Message: handleErr.Error()}
		}
		return handlerStatus, result
	})
	if err != nil {
		return events.EventStatusError, nil, err
	}
	return handlerStatus, response, handleErr
}

func taskParentID(task *events.Event) *string {
	if task == nil {
		return nil
	}
	return &task.ID
}

func (m *PatronRequestMessageHandler) handlePatronRequestMessage(ctx common.ExtendedContext, msg *iso18626.ISO18626Message) (events.EventStatus, *iso18626.ISO18626Message, pr_db.PatronRequest, error) {
	return m.handlePatronRequestMessageWithPeer(ctx, msg, nil)
}

func (m *PatronRequestMessageHandler) handlePatronRequestMessageWithPeer(ctx common.ExtendedContext, msg *iso18626.ISO18626Message, recipientPeer *ill_db.Peer) (events.EventStatus, *iso18626.ISO18626Message, pr_db.PatronRequest, error) {
	if msg.SupplyingAgencyMessage != nil {
		pr, err := m.prRepo.GetPatronRequestByIdAndSide(ctx, msg.SupplyingAgencyMessage.Header.RequestingAgencyRequestId, SideBorrowing)
		if err != nil {
			return events.EventStatusError, nil, pr_db.PatronRequest{}, err
		}
		status, response, err := m.processPatronRequestMessageTask(ctx, pr.ID, msg, func(execCtx common.ExtendedContext, parentEventID *string, result *events.EventResult) (events.EventStatus, *iso18626.ISO18626Message, error) {
			return m.handleSupplyingAgencyMessageWithParent(execCtx, *msg.SupplyingAgencyMessage, pr, parentEventID, result)
		})
		return status, response, pr, err
	} else if msg.RequestingAgencyMessage != nil {
		pr, err := m.getPatronRequestForRequestingAgencyMessage(ctx, msg.RequestingAgencyMessage)
		if err != nil {
			return events.EventStatusError, nil, pr_db.PatronRequest{}, err
		}
		status, response, err := m.processPatronRequestMessageTask(ctx, pr.ID, msg, func(execCtx common.ExtendedContext, parentEventID *string, result *events.EventResult) (events.EventStatus, *iso18626.ISO18626Message, error) {
			return m.handleRequestingAgencyMessageWithParent(execCtx, *msg.RequestingAgencyMessage, pr, parentEventID, result)
		})
		return status, response, pr, err
	} else if msg.Request != nil {
		status, response, pr, err := m.handleRequestMessageWithPeer(ctx, *msg.Request, recipientPeer)
		return status, response, pr, err
	} else {
		return events.EventStatusError, nil, pr_db.PatronRequest{}, errors.New("cannot process message without content")
	}
}

func (m *PatronRequestMessageHandler) handleSupplyingAgencyMessage(ctx common.ExtendedContext, sam iso18626.SupplyingAgencyMessage, pr pr_db.PatronRequest) (events.EventStatus, *iso18626.ISO18626Message, error) {
	return m.handleSupplyingAgencyMessageWithParent(ctx, sam, pr, nil, &events.EventResult{})
}

func isLocalSupply(pr pr_db.PatronRequest, supplierSymbol string) bool {
	return pr.RequesterSymbol.Valid && pr.RequesterSymbol.String == supplierSymbol
}

func (m *PatronRequestMessageHandler) handleSupplyingAgencyMessageWithParent(ctx common.ExtendedContext, sam iso18626.SupplyingAgencyMessage, pr pr_db.PatronRequest, parentEventID *string, result *events.EventResult) (events.EventStatus, *iso18626.ISO18626Message, error) {
	unsupportedReason := func() (events.EventStatus, *iso18626.ISO18626Message, error) {
		err := fmt.Errorf("unsupported reason for message: %s", sam.MessageInfo.ReasonForMessage)
		return createSAMResponse(sam, iso18626.TypeMessageStatusERROR, &iso18626.ErrorData{
			ErrorType:  iso18626.TypeErrorTypeUnsupportedReasonForMessageType,
			ErrorValue: err.Error(),
		}, err)
	}
	statusChangeNotAllowed := func() (events.EventStatus, *iso18626.ISO18626Message, error) {
		err := fmt.Errorf("status change not allowed: %s", sam.StatusInfo.Status)
		return createSAMResponse(sam, iso18626.TypeMessageStatusERROR, &iso18626.ErrorData{
			ErrorType:  iso18626.TypeErrorTypeUnrecognisedDataValue,
			ErrorValue: err.Error(),
		}, err)
	}
	contradictoryCancelResponse := func() (events.EventStatus, *iso18626.ISO18626Message, error) {
		err := fmt.Errorf("contradictory cancel response: status=%s answerYesNo=%v", sam.StatusInfo.Status, sam.MessageInfo.AnswerYesNo)
		return createSAMResponse(sam, iso18626.TypeMessageStatusERROR, &iso18626.ErrorData{
			ErrorType:  iso18626.TypeErrorTypeUnrecognisedDataValue,
			ErrorValue: err.Error(),
		}, err)
	}

	switch sam.MessageInfo.ReasonForMessage {
	case iso18626.TypeReasonForMessageNotification:
		// Notifications are acknowledged but must not drive state transitions.
		notErr := m.extractSamNotifications(ctx, pr, sam, "")
		if notErr != nil {
			ctx.Logger().Error("failed to save sam notifications", "error", notErr)
		}
		return createSAMResponse(sam, iso18626.TypeMessageStatusOK, nil, nil)
	case iso18626.TypeReasonForMessageStatusChange,
		iso18626.TypeReasonForMessageRequestResponse,
		iso18626.TypeReasonForMessageRenewResponse,
		iso18626.TypeReasonForMessageCancelResponse:
		// continue to status mapping
	default:
		return unsupportedReason()
	}

	var cancellationReason string
	if sam.MessageInfo.ReasonForMessage == iso18626.TypeReasonForMessageCancelResponse {
		cancellationReason, sam.MessageInfo.Note = common.ExtractCancellationReason(sam.MessageInfo.Note)
		if cancellationReason != "" {
			pr.CancellationReason = getDbText(cancellationReason)
		}
	}

	// Treat placeholder due dates as absent without rejecting the workflow message.
	if sam.StatusInfo.DueDate != nil && sam.StatusInfo.DueDate.IsZero() {
		sam.StatusInfo.DueDate = nil
	}
	supSymbol := sam.Header.SupplyingAgencyId.AgencyIdType.Text + ":" + sam.Header.SupplyingAgencyId.AgencyIdValue
	isNewSupplier := supSymbol != ":" && pr.SupplierSymbol.Valid && pr.SupplierSymbol.String != supSymbol
	if supSymbol != ":" {
		pr.SupplierSymbol = pgtype.Text{
			String: supSymbol,
			Valid:  true,
		}
	}
	originalPr := pr
	eventName := MessageEvent("")
	var retryBibInfo *iso18626.BibliographicInfo
	if sam.MessageInfo.ReasonForMessage == iso18626.TypeReasonForMessageRenewResponse {
		if sam.MessageInfo.AnswerYesNo == nil {
			return statusChangeNotAllowed()
		}
		switch *sam.MessageInfo.AnswerYesNo {
		case iso18626.TypeYesNoY:
			eventName = SupplierRenewalAccepted
			// An undated acceptance replaces the previous deadline with an open-ended loan.
			pr.DueAt = pgtype.Timestamptz{}
			if sam.StatusInfo.DueDate != nil {
				pr.DueAt = pgtype.Timestamptz{Time: sam.StatusInfo.DueDate.Time, Valid: true}
			}
		case iso18626.TypeYesNoN:
			eventName = SupplierRenewalRejected
		default:
			return statusChangeNotAllowed()
		}
		setLoanMessage(sam, &pr)
	} else {
		switch sam.StatusInfo.Status {
		case iso18626.TypeStatusExpectToSupply:
			switch {
			case isNewSupplier && isLocalSupply(pr, supSymbol):
				eventName = SupplierNewExpectToSupplyLocal
			case isNewSupplier:
				eventName = SupplierNewExpectToSupply
			case isLocalSupply(pr, supSymbol):
				eventName = SupplierExpectToSupplyLocal
			default:
				eventName = SupplierExpectToSupply
			}
		case iso18626.TypeStatusWillSupply:
			if sam.MessageInfo.ReasonForMessage == iso18626.TypeReasonForMessageCancelResponse {
				if sam.MessageInfo.AnswerYesNo != nil && *sam.MessageInfo.AnswerYesNo == iso18626.TypeYesNoY {
					return contradictoryCancelResponse()
				}
				eventName = SupplierCancelRejected
			} else if strings.Contains(sam.MessageInfo.Note, shim.RESHARE_ADD_LOAN_CONDITION) {
				eventName = SupplierWillSupplyCond
				setSupplierMessage(sam, &pr)
			} else {
				eventName = SupplierWillSupply
				setSupplierMessage(sam, &pr)
			}
		case iso18626.TypeStatusLoaned:
			setSupplierMessage(sam, &pr)
			if sam.StatusInfo.DueDate != nil {
				pr.DueAt = pgtype.Timestamptz{Time: sam.StatusInfo.DueDate.Time, Valid: true}
			}
			eventName = SupplierLoaned
		case iso18626.TypeStatusRecalled, iso18626.TypeStatusOverdue:
			if sam.StatusInfo.DueDate != nil {
				pr.DueAt = pgtype.Timestamptz{Time: sam.StatusInfo.DueDate.Time, Valid: true}
			}
			eventName = SupplierOverdue
			if sam.StatusInfo.Status == iso18626.TypeStatusRecalled {
				eventName = SupplierRecalled
			}
			setLoanMessage(sam, &pr)
		case iso18626.TypeStatusLoanCompleted, iso18626.TypeStatusCopyCompleted:
			if sam.StatusInfo.Status == iso18626.TypeStatusCopyCompleted {
				setSupplierMessage(sam, &pr)
			}
			eventName = SupplierCompleted
		case iso18626.TypeStatusUnfilled:
			eventName = SupplierUnfilled
		case iso18626.TypeStatusCancelled:
			if sam.MessageInfo.ReasonForMessage == iso18626.TypeReasonForMessageCancelResponse {
				if sam.MessageInfo.AnswerYesNo != nil && *sam.MessageInfo.AnswerYesNo == iso18626.TypeYesNoN {
					return contradictoryCancelResponse()
				}
				eventName = SupplierCancelAccepted
			}
		case iso18626.TypeStatusRetryPossible:
			eventName = SupplierRetryConditional
			setSupplierMessage(sam, &pr)
			// later, we can use MessageInfo.Note to pass bibliographic hints for the retry request
			if sam.MessageInfo.ReasonRetry != nil && (*sam.MessageInfo.ReasonRetry).Text == string(iso18626.ReasonRetryNotFoundAsCited) &&
				sam.DeliveryInfo != nil && sam.DeliveryInfo.ItemId != "" {
				retryBibInfo = &iso18626.BibliographicInfo{
					SupplierUniqueRecordId: sam.DeliveryInfo.ItemId,
				}
			}
		}
	}
	if eventName == "" {
		return statusChangeNotAllowed()
	}

	result.StateModelEvent = string(eventName)
	updatedPr, stateChanged, eventDefined, err := m.applyEventTransition(pr, eventName)
	if err != nil {
		return createSAMResponse(sam, iso18626.TypeMessageStatusERROR, &iso18626.ErrorData{
			ErrorType:  iso18626.TypeErrorTypeUnrecognisedDataValue,
			ErrorValue: err.Error(),
		}, err)
	}
	if !eventDefined {
		return statusChangeNotAllowed()
	}
	// Transitionless recall events acknowledge duplicates and late messages without
	// replacing the recall deadline/status or reopening a returned loan.
	if !stateChanged && (eventName == SupplierRecalled ||
		(originalPr.State == BorrowerStateRecalled && (eventName == SupplierOverdue ||
			eventName == SupplierRenewalAccepted || eventName == SupplierRenewalRejected))) {
		updatedPr = originalPr
	}
	if eventName == SupplierLoaned {
		err = m.saveItems(ctx, pr, sam)
		if err != nil {
			return createSAMResponse(sam, iso18626.TypeMessageStatusERROR, &iso18626.ErrorData{
				ErrorType:  iso18626.TypeErrorTypeUnrecognisedDataValue,
				ErrorValue: err.Error(),
			}, err)
		}
	}
	if retryBibInfo != nil {
		updatedPr.RetryBibInfo = retryBibInfo
	}
	return m.updatePatronRequestAndCreateSamResponse(ctx, updatedPr, sam, cancellationReason, stateChanged, parentEventID)
}

func (m *PatronRequestMessageHandler) updatePatronRequestAndCreateSamResponse(ctx common.ExtendedContext, pr pr_db.PatronRequest, sam iso18626.SupplyingAgencyMessage, cancellationReason string, stateChanged bool, parentEventID *string) (events.EventStatus, *iso18626.ISO18626Message, error) {
	_, err := m.prRepo.UpdatePatronRequest(ctx, pr_db.UpdatePatronRequestParams(pr))
	if err != nil {
		return createSAMResponse(sam, iso18626.TypeMessageStatusERROR, &iso18626.ErrorData{
			ErrorType:  iso18626.TypeErrorTypeUnrecognisedDataValue,
			ErrorValue: err.Error(),
		}, err)
	}
	err = m.extractSamNotifications(ctx, pr, sam, cancellationReason)
	if err != nil {
		ctx.Logger().Error("failed to save sam notifications", "error", err)
	}
	if stateChanged {
		err = m.runAutoActionsOnStateEntry(ctx, pr, parentEventID, userFromSupplyingAgencyMessage(sam))
		if err != nil {
			return createSAMResponse(sam, iso18626.TypeMessageStatusERROR, &iso18626.ErrorData{
				ErrorType:  iso18626.TypeErrorTypeUnrecognisedDataValue,
				ErrorValue: err.Error(),
			}, err)
		}
	}
	return createSAMResponse(sam, iso18626.TypeMessageStatusOK, nil, nil)
}

func createSAMResponse(sam iso18626.SupplyingAgencyMessage, messageStatus iso18626.TypeMessageStatus, errorData *iso18626.ErrorData, err error) (events.EventStatus, *iso18626.ISO18626Message, error) {
	eventStatus := events.EventStatusSuccess
	if messageStatus != iso18626.TypeMessageStatusOK {
		eventStatus = events.EventStatusProblem
	}
	var message = iso18626.NewISO18626Message()
	message.SupplyingAgencyMessageConfirmation = &iso18626.SupplyingAgencyMessageConfirmation{
		ConfirmationHeader: iso18626.ConfirmationHeader{
			SupplyingAgencyId:         &sam.Header.SupplyingAgencyId,
			RequestingAgencyId:        &sam.Header.RequestingAgencyId,
			RequestingAgencyRequestId: sam.Header.RequestingAgencyRequestId,
			TimestampReceived:         sam.Header.Timestamp,
			Timestamp:                 utils.XSDDateTime{Time: time.Now()},
			MessageStatus:             messageStatus,
		},
		ReasonForMessage: &sam.MessageInfo.ReasonForMessage,
		ErrorData:        errorData,
	}
	return eventStatus, message, err
}

func createRequestResponse(request iso18626.Request, messageStatus iso18626.TypeMessageStatus, errorData *iso18626.ErrorData, err error) (events.EventStatus, *iso18626.ISO18626Message, error) {
	eventStatus := events.EventStatusSuccess
	if messageStatus != iso18626.TypeMessageStatusOK {
		eventStatus = events.EventStatusProblem
	}
	var message = iso18626.NewISO18626Message()
	message.RequestConfirmation = &iso18626.RequestConfirmation{
		ConfirmationHeader: iso18626.ConfirmationHeader{
			SupplyingAgencyId:         &request.Header.SupplyingAgencyId,
			RequestingAgencyId:        &request.Header.RequestingAgencyId,
			RequestingAgencyRequestId: request.Header.RequestingAgencyRequestId,
			TimestampReceived:         request.Header.Timestamp,
			Timestamp:                 utils.XSDDateTime{Time: time.Now()},
			MessageStatus:             messageStatus,
		},
		ErrorData: errorData,
	}
	return eventStatus, message, err
}

func (m *PatronRequestMessageHandler) handleRequestMessage(ctx common.ExtendedContext, request iso18626.Request) (events.EventStatus, *iso18626.ISO18626Message, pr_db.PatronRequest, error) {
	return m.handleRequestMessageWithPeer(ctx, request, nil)
}

func (m *PatronRequestMessageHandler) handleRequestMessageWithPeer(ctx common.ExtendedContext, request iso18626.Request, recipientPeer *ill_db.Peer) (events.EventStatus, *iso18626.ISO18626Message, pr_db.PatronRequest, error) {
	raRequestId := request.Header.RequestingAgencyRequestId
	if raRequestId == "" {
		status, response, err := createRequestResponse(request, iso18626.TypeMessageStatusERROR, &iso18626.ErrorData{
			ErrorType:  iso18626.TypeErrorTypeUnrecognisedDataValue,
			ErrorValue: "missing RequestingAgencyRequestId",
		}, nil)
		return status, response, pr_db.PatronRequest{}, err
	}
	supplierSymbol := request.Header.SupplyingAgencyId.AgencyIdType.Text + ":" + request.Header.SupplyingAgencyId.AgencyIdValue
	requesterSymbol := request.Header.RequestingAgencyId.AgencyIdType.Text + ":" + request.Header.RequestingAgencyId.AgencyIdValue
	existingPr, err := m.prRepo.GetLendingRequestBySupplierSymbolAndRequesterReqId(ctx, supplierSymbol, raRequestId)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			status, response, handleErr := createRequestResponse(request, iso18626.TypeMessageStatusERROR, &iso18626.ErrorData{
				ErrorType:  iso18626.TypeErrorTypeUnrecognisedDataValue,
				ErrorValue: err.Error(),
			}, err)
			return status, response, pr_db.PatronRequest{}, handleErr
		}
	} else {
		var message = iso18626.NewISO18626Message()
		message.Request = &request
		status, response, handleErr := m.processPatronRequestMessageTask(ctx, existingPr.ID, message,
			func(_ common.ExtendedContext, _ *string, _ *events.EventResult) (events.EventStatus, *iso18626.ISO18626Message, error) {
				return createRequestResponse(request, iso18626.TypeMessageStatusERROR, &iso18626.ErrorData{
					ErrorType:  iso18626.TypeErrorTypeBadlyFormedMessage,
					ErrorValue: "there is already request with this id " + raRequestId,
				}, errors.New("duplicate request: there is already a request with this id "+raRequestId))
			})
		return status, response, existingPr, handleErr
	}
	stateModelName, actionMapping, err := m.actionMappingService.ResolveActionMapping(request)
	if err != nil {
		status, response, handleErr := createRequestResponse(request, iso18626.TypeMessageStatusERROR, &iso18626.ErrorData{
			ErrorType:  iso18626.TypeErrorTypeUnrecognisedDataValue,
			ErrorValue: err.Error(),
		}, err)
		return status, response, pr_db.PatronRequest{}, handleErr
	}
	lenderInitialState, ok := actionMapping.GetInitialState(SideLending)
	if !ok {
		internalErr := fmt.Errorf("no initial state defined for lender side")
		status, response, handleErr := createRequestResponse(request, iso18626.TypeMessageStatusERROR, &iso18626.ErrorData{
			ErrorType:  iso18626.TypeErrorTypeUnrecognisedDataValue,
			ErrorValue: internalErr.Error(),
		}, internalErr)
		return status, response, pr_db.PatronRequest{}, handleErr
	}
	supplierPatronPattern := SUPPLIER_PATRON_PATTERN
	if recipientPeer != nil {
		supplierPatronPattern = common.IllConfigString(recipientPeer.CustomData, supplierPatronPattern, func(c dirapi.IllConfig) *string { return c.SupplierPatronPattern })
	}
	pickLocation := m.receivedPickLocation(ctx, request, supplierSymbol)
	pr, err := CreateLendingRequest(ctx, m.prRepo, pr_db.PatronRequest{
		ID:                     uuid.NewString(),
		CreatedAt:              pgtype.Timestamp{Valid: true, Time: time.Now()},
		State:                  lenderInitialState,
		Side:                   SideLending,
		Patron:                 getDbText(fmt.Sprintf(supplierPatronPattern, request.Header.SupplyingAgencyId.AgencyIdValue)),
		RequesterSymbol:        getDbText(requesterSymbol),
		IllRequest:             request,
		SupplierSymbol:         getDbText(supplierSymbol),
		RequesterReqID:         getDbText(raRequestId),
		Language:               pr_db.LANGUAGE,
		Items:                  []pr_db.PrItem{},
		TerminalState:          false,
		NeedsAttention:         true,
		StateModel:             stateModelName,
		SupplierPickLocationID: pickLocation,
	})
	if err != nil {
		status, response, handleErr := createRequestResponse(request, iso18626.TypeMessageStatusERROR, &iso18626.ErrorData{
			ErrorType:  iso18626.TypeErrorTypeUnrecognisedDataValue,
			ErrorValue: err.Error(),
		}, err)
		return status, response, pr_db.PatronRequest{}, handleErr
	}
	err = m.extractRequestNotifications(ctx, pr, request)
	if err != nil {
		ctx.Logger().Error("failed to save request notifications", "error", err)
	}
	var message = iso18626.NewISO18626Message()
	message.Request = &request
	status, response, handleErr := m.processPatronRequestMessageTask(ctx, pr.ID, message,
		func(execCtx common.ExtendedContext, parentEventID *string, _ *events.EventResult) (events.EventStatus, *iso18626.ISO18626Message, error) {
			err = m.runAutoActionsOnStateEntry(execCtx, pr, parentEventID, userFromRequest(request))
			if err != nil {
				return createRequestResponse(request, iso18626.TypeMessageStatusERROR, &iso18626.ErrorData{
					ErrorType:  iso18626.TypeErrorTypeUnrecognisedDataValue,
					ErrorValue: err.Error(),
				}, err)
			}
			return createRequestResponse(request, iso18626.TypeMessageStatusOK, nil, nil)
		})
	if handleErr != nil {
		return status, response, pr_db.PatronRequest{}, handleErr
	}
	return status, response, pr, handleErr
}

func getDbText(value string) pgtype.Text {
	return pgtype.Text{
		Valid:  true,
		String: value,
	}
}

func getDbTextPtr(value *string) pgtype.Text {
	if value == nil || *value == "" {
		return pgtype.Text{
			Valid: false,
		}
	}
	return getDbText(*value)
}

func (m *PatronRequestMessageHandler) handleRequestingAgencyMessage(ctx common.ExtendedContext, ram iso18626.RequestingAgencyMessage, pr pr_db.PatronRequest) (events.EventStatus, *iso18626.ISO18626Message, error) {
	return m.handleRequestingAgencyMessageWithParent(ctx, ram, pr, nil, &events.EventResult{})
}

func (m *PatronRequestMessageHandler) handleRequestingAgencyMessageWithParent(ctx common.ExtendedContext, ram iso18626.RequestingAgencyMessage, pr pr_db.PatronRequest, parentEventID *string, result *events.EventResult) (events.EventStatus, *iso18626.ISO18626Message, error) {
	unsupported := func() (events.EventStatus, *iso18626.ISO18626Message, error) {
		err := errors.New("unsupported action: " + string(ram.Action))
		return createRAMResponse(ram, iso18626.TypeMessageStatusERROR, &ram.Action, &iso18626.ErrorData{
			ErrorType:  iso18626.TypeErrorTypeUnsupportedActionType,
			ErrorValue: err.Error(),
		}, err)
	}

	eventName := MessageEvent("")
	var cancellationReason string
	switch ram.Action {
	case iso18626.TypeActionNotification:
		if strings.Contains(ram.Note, shim.RESHARE_LOAN_CONDITION_AGREE) {
			eventName = RequesterCondAccepted
		} else {
			// Notifications are acknowledged but must not drive state transitions.
			notErr := m.extractRamNotifications(ctx, pr, ram, "")
			if notErr != nil {
				ctx.Logger().Error("failed to save ram notifications", "error", notErr)
			}
			return createRAMResponse(ram, iso18626.TypeMessageStatusOK, &ram.Action, nil, nil)
		}
	case iso18626.TypeActionCancel:
		cancellationReason, ram.Note = common.ExtractCancellationReason(ram.Note)
		if cancellationReason != "" {
			pr.CancellationReason = getDbText(cancellationReason)
		}
		if strings.Contains(ram.Note, shim.RESHARE_LOAN_CONDITION_REJECT) {
			eventName = RequesterCondRejected
		} else {
			// TODO: ReShare currently does not send an explicit reject-condition marker on
			// cancel messages. Detect regular cancel vs condition rejection from the
			// incoming message shape once that distinction is known.
			eventName = RequesterCancelRequest
		}
	case iso18626.TypeActionReceived:
		eventName = RequesterReceived
	case iso18626.TypeActionRenew:
		eventName = RequesterRenew
	case iso18626.TypeActionShippedReturn:
		eventName = RequesterShippedReturn
	default:
		return unsupported()
	}

	result.StateModelEvent = string(eventName)
	updatedPr, stateChanged, eventDefined, err := m.applyEventTransition(pr, eventName)
	if err != nil {
		return createRAMResponse(ram, iso18626.TypeMessageStatusERROR, &ram.Action, &iso18626.ErrorData{
			ErrorType:  iso18626.TypeErrorTypeUnrecognisedDataValue,
			ErrorValue: err.Error(),
		}, err)
	}
	if !eventDefined {
		return unsupported()
	}
	return m.updatePatronRequestAndCreateRamResponse(ctx, updatedPr, ram, cancellationReason, &ram.Action, stateChanged, parentEventID, eventName)
}

func createRAMResponse(ram iso18626.RequestingAgencyMessage, messageStatus iso18626.TypeMessageStatus, action *iso18626.TypeAction, errorData *iso18626.ErrorData, err error) (events.EventStatus, *iso18626.ISO18626Message, error) {
	eventStatus := events.EventStatusSuccess
	if messageStatus != iso18626.TypeMessageStatusOK {
		eventStatus = events.EventStatusProblem
	}
	var message = iso18626.NewISO18626Message()
	message.RequestingAgencyMessageConfirmation = &iso18626.RequestingAgencyMessageConfirmation{
		ConfirmationHeader: iso18626.ConfirmationHeader{
			SupplyingAgencyId:         &ram.Header.SupplyingAgencyId,
			RequestingAgencyId:        &ram.Header.RequestingAgencyId,
			RequestingAgencyRequestId: ram.Header.RequestingAgencyRequestId,
			TimestampReceived:         ram.Header.Timestamp,
			Timestamp:                 utils.XSDDateTime{Time: time.Now()},
			MessageStatus:             messageStatus,
		},
		Action:    action,
		ErrorData: errorData,
	}
	return eventStatus, message, err
}

func (m *PatronRequestMessageHandler) updatePatronRequestAndCreateRamResponse(ctx common.ExtendedContext, pr pr_db.PatronRequest, ram iso18626.RequestingAgencyMessage, cancellationReason string, action *iso18626.TypeAction, stateChanged bool, parentEventID *string, eventName MessageEvent) (events.EventStatus, *iso18626.ISO18626Message, error) {
	_, err := m.prRepo.UpdatePatronRequest(ctx, pr_db.UpdatePatronRequestParams(pr))
	if err != nil {
		return createRAMResponse(ram, iso18626.TypeMessageStatusERROR, action, &iso18626.ErrorData{
			ErrorType:  iso18626.TypeErrorTypeUnrecognisedDataValue,
			ErrorValue: err.Error(),
		}, err)
	}
	switch eventName {
	case RequesterCondAccepted:
		if err = m.prRepo.MarkConditionNotificationsReceipt(ctx, pr_db.MarkConditionNotificationsReceiptParams{
			Receipt:   string(pr_db.NotificationAccepted),
			PrID:      pr.ID,
			Direction: string(pr_db.NotificationDirectionSent),
		}); err != nil {
			ctx.Logger().Error("failed to mark condition notifications accepted", "pr_id", pr.ID, "error", err)
		}
	case RequesterCondRejected:
		if err = m.prRepo.MarkConditionNotificationsReceipt(ctx, pr_db.MarkConditionNotificationsReceiptParams{
			Receipt:   string(pr_db.NotificationRejected),
			PrID:      pr.ID,
			Direction: string(pr_db.NotificationDirectionSent),
		}); err != nil {
			ctx.Logger().Error("failed to mark condition notifications rejected", "pr_id", pr.ID, "error", err)
		}
	}
	err = m.extractRamNotifications(ctx, pr, ram, cancellationReason)
	if err != nil {
		ctx.Logger().Error("failed to save ram notifications", "error", err)
	}
	if stateChanged {
		err = m.runAutoActionsOnStateEntry(ctx, pr, parentEventID, userFromRequestingAgencyMessage(ram))
		if err != nil {
			return createRAMResponse(ram, iso18626.TypeMessageStatusERROR, action, &iso18626.ErrorData{
				ErrorType:  iso18626.TypeErrorTypeUnrecognisedDataValue,
				ErrorValue: err.Error(),
			}, err)
		}
	}
	return createRAMResponse(ram, iso18626.TypeMessageStatusOK, action, nil, nil)
}

func (m *PatronRequestMessageHandler) saveItems(ctx common.ExtendedContext, pr pr_db.PatronRequest, sam iso18626.SupplyingAgencyMessage) error {
	result, startIdx, endIdx := common.UnpackItemsNote(sam.MessageInfo.Note)
	if len(result) == 0 {
		if startIdx >= 0 || endIdx >= 0 {
			return errors.New("malformed multiple items note: start and end markers must both be present in order")
		}
		_, err := ensureFallbackRequesterItem(ctx, m.prRepo, pr)
		return err
	}
	for index, item := range result {
		var loopErr error
		if len(item) == 1 && item[0] != "" {
			loopErr = m.saveItem(ctx, pr.ID, requesterItemBarcode(pr.ID, index, len(result)), &item[0], nil, nil)
		} else if len(item) == 3 {
			loopErr = m.saveItem(ctx, pr.ID, requesterItemBarcode(pr.ID, index, len(result)), &item[0], &item[1], &item[2])
		} else {
			loopErr = errors.New("incorrect item param count: " + strconv.Itoa(len(item)))
		}
		if loopErr != nil {
			return loopErr
		}
	}
	return nil
}

func (m *PatronRequestMessageHandler) saveItem(ctx common.ExtendedContext, prId string, requesterBarcode string, supplierBarcode *string, callNumber *string, name *string) error {
	_, err := m.prRepo.SaveItem(ctx, pr_db.SaveItemParams{
		ID:         uuid.NewString(),
		CreatedAt:  pgtype.Timestamp{Valid: true, Time: time.Now()},
		PrID:       prId,
		ItemID:     getDbTextPtr(supplierBarcode),
		Title:      getDbTextPtr(name),
		CallNumber: getDbTextPtr(callNumber),
		Barcode:    requesterBarcode,
	})
	return err
}

// extractSamNotifications stores the note, coded value and cost a supplier
// message carries as one received notification. cancellationReason is the
// reason already extracted from the note, if any.
func (m *PatronRequestMessageHandler) extractSamNotifications(ctx common.ExtendedContext, pr pr_db.PatronRequest, sam iso18626.SupplyingAgencyMessage, cancellationReason string) error {
	supSymbol, reqSymbol := getSymbolsFromHeader(sam.Header)
	var note pgtype.Text
	noteText := shim.StripReShareConditionMarkers(common.StripItemsNotePayload(sam.MessageInfo.Note))
	if noteText != "" {
		note = getDbText(noteText)
	}
	var condition, unfilledReason pgtype.Text
	if sam.DeliveryInfo != nil && sam.DeliveryInfo.LoanCondition != nil {
		if value := strings.TrimSpace(sam.DeliveryInfo.LoanCondition.Text); value != "" {
			condition = getDbText(value)
		}
	}
	if sam.MessageInfo.ReasonUnfilled != nil {
		if value := strings.TrimSpace(sam.MessageInfo.ReasonUnfilled.Text); value != "" {
			unfilledReason = getDbText(value)
		}
	}

	var currency pgtype.Text
	var cost pgtype.Numeric
	if hasNonZeroCost(sam.MessageInfo.OfferedCosts) {
		var err error
		cost, currency, err = toNotificationCost(sam.MessageInfo.OfferedCosts)
		if err != nil {
			return err
		}
	} else if sam.DeliveryInfo != nil && hasNonZeroCost(sam.DeliveryInfo.DeliveryCosts) {
		var err error
		cost, currency, err = toNotificationCost(sam.DeliveryInfo.DeliveryCosts)
		if err != nil {
			return err
		}
	}

	kind, code := inferNotificationKindAndCode(condition, cost.Valid, unfilledReason, getDbTextPtr(&cancellationReason))
	if !note.Valid && !code.Valid && !cost.Valid {
		return nil
	}

	_, err := m.prRepo.SaveNotification(ctx, pr_db.SaveNotificationParams{
		ID:              uuid.NewString(),
		PrID:            pr.ID,
		Note:            note,
		FromSymbol:      supSymbol,
		ToSymbol:        reqSymbol,
		Direction:       pr_db.NotificationDirectionReceived,
		Kind:            kind,
		Code:            code,
		CodeDescription: notificationCodeDescription(ctx, m.illRepo, supSymbol, kind, code),
		Currency:        currency,
		Cost:            cost,
		CreatedAt: pgtype.Timestamp{
			Valid: true,
			Time:  time.Now(),
		},
	})
	return err
}

// extractRamNotifications stores a requester message's note as a received
// notification. A non-empty cancellationReason, already extracted from the
// note, makes it a cancellation_reason notification even when no other note
// text remains.
func (m *PatronRequestMessageHandler) extractRamNotifications(ctx common.ExtendedContext, pr pr_db.PatronRequest, ram iso18626.RequestingAgencyMessage, cancellationReason string) error {
	noteText := shim.StripReShareConditionMarkers(ram.Note)
	if noteText == "" && cancellationReason == "" {
		return nil
	}
	kind, code := pr_db.NotificationKindNote, pgtype.Text{}
	if cancellationReason != "" {
		kind, code = pr_db.NotificationKindCancellationReason, getDbText(cancellationReason)
	}
	supSymbol, reqSymbol := getSymbolsFromHeader(ram.Header)
	_, err := m.prRepo.SaveNotification(ctx, pr_db.SaveNotificationParams{
		ID:              uuid.NewString(),
		PrID:            pr.ID,
		Note:            getDbTextPtr(&noteText),
		FromSymbol:      reqSymbol,
		ToSymbol:        supSymbol,
		Direction:       pr_db.NotificationDirectionReceived,
		Kind:            kind,
		Code:            code,
		CodeDescription: notificationCodeDescription(ctx, m.illRepo, reqSymbol, kind, code),
		CreatedAt: pgtype.Timestamp{
			Valid: true,
			Time:  time.Now(),
		},
	})
	return err
}

func hasNonZeroCost(value *iso18626.TypeCosts) bool {
	return value != nil && value.MonetaryValue.Base != 0
}

// toNotificationCost converts an ISO 18626 cost to a numeric. XSDDecimal's Exp
// counts the digits after the decimal point ("12.50" is Base 1250, Exp 2),
// whereas a numeric's Exp is a power of ten, so its sign is flipped.
func toNotificationCost(value *iso18626.TypeCosts) (pgtype.Numeric, pgtype.Text, error) {
	costExp, err := safeConvertInt32(value.MonetaryValue.Exp)
	if err != nil {
		return pgtype.Numeric{}, pgtype.Text{}, err
	}
	return pgtype.Numeric{
			Valid: true,
			Int:   big.NewInt(int64(value.MonetaryValue.Base)),
			Exp:   -costExp,
		},
		getDbText(value.CurrencyCode.Text),
		nil
}

func (m *PatronRequestMessageHandler) extractRequestNotifications(ctx common.ExtendedContext, pr pr_db.PatronRequest, request iso18626.Request) error {
	supSymbol, reqSymbol := getSymbolsFromHeader(request.Header)
	var currency pgtype.Text
	var cost pgtype.Numeric
	if request.BillingInfo != nil && request.BillingInfo.MaximumCosts != nil {
		var err error
		cost, currency, err = toNotificationCost(request.BillingInfo.MaximumCosts)
		if err != nil {
			return err
		}
	}

	if !cost.Valid {
		return nil
	}

	_, err := m.prRepo.SaveNotification(ctx, pr_db.SaveNotificationParams{
		ID:         uuid.NewString(),
		PrID:       pr.ID,
		FromSymbol: reqSymbol,
		ToSymbol:   supSymbol,
		Direction:  pr_db.NotificationDirectionReceived,
		Kind:       pr_db.NotificationKindCondition,
		Currency:   currency,
		Cost:       cost,
		CreatedAt: pgtype.Timestamp{
			Valid: true,
			Time:  time.Now(),
		},
	})
	return err
}

// inferNotificationKindAndCode picks the kind for a message that may carry
// several coded values. A message is stored as one notification, so the most
// actionable value wins: a condition (code or cost), then an unfilled reason,
// then a cancellation reason; otherwise it is a plain note.
func inferNotificationKindAndCode(condition pgtype.Text, hasCost bool, unfilledReason pgtype.Text, cancellationReason pgtype.Text) (pr_db.NotificationKind, pgtype.Text) {
	switch {
	case condition.Valid || hasCost:
		return pr_db.NotificationKindCondition, condition
	case unfilledReason.Valid:
		return pr_db.NotificationKindUnfilledReason, unfilledReason
	case cancellationReason.Valid:
		return pr_db.NotificationKindCancellationReason, cancellationReason
	default:
		return pr_db.NotificationKindNote, pgtype.Text{}
	}
}

func getSymbolsFromHeader(header iso18626.Header) (string, string) {
	return header.SupplyingAgencyId.AgencyIdType.Text + ":" + header.SupplyingAgencyId.AgencyIdValue,
		header.RequestingAgencyId.AgencyIdType.Text + ":" + header.RequestingAgencyId.AgencyIdValue
}

func userFromSupplyingAgencyMessage(message iso18626.SupplyingAgencyMessage) string {
	return userFromAgencyId(message.Header.SupplyingAgencyId)
}

func userFromRequestingAgencyMessage(message iso18626.RequestingAgencyMessage) string {
	return userFromAgencyId(message.Header.RequestingAgencyId)
}

func userFromRequest(request iso18626.Request) string {
	return userFromAgencyId(request.Header.RequestingAgencyId)
}

func userFromAgencyId(agencyId iso18626.TypeAgencyId) string {
	agencyType := strings.TrimSpace(agencyId.AgencyIdType.Text)
	agencyValue := strings.TrimSpace(agencyId.AgencyIdValue)
	if agencyType == "" || agencyValue == "" {
		return iso18626UserFallback
	}
	return "iso18626@" + agencyType + ":" + agencyValue
}

func safeConvertInt32(n int) (int32, error) {
	if n < math.MinInt32 || n > math.MaxInt32 {
		return 0, fmt.Errorf("integer out of range for int32: %d", n)
	}
	return int32(n), nil
}

func setSupplierMessage(sam iso18626.SupplyingAgencyMessage, pr *pr_db.PatronRequest) {
	copySam := sam
	copySam.Header = iso18626.Header{} // clear header
	pr.IllResponse = copySam
}
