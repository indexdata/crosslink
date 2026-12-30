package prservice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/indexdata/cql-go/cql"
	"github.com/indexdata/cql-go/cqlbuilder"
	"github.com/indexdata/crosslink/broker/adapter"
	"github.com/indexdata/crosslink/broker/catalog"
	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/email"
	"github.com/indexdata/crosslink/broker/events"
	"github.com/indexdata/crosslink/broker/handler"
	"github.com/indexdata/crosslink/broker/ill_db"
	"github.com/indexdata/crosslink/broker/lms"
	"github.com/indexdata/crosslink/broker/ncipclient"
	"github.com/indexdata/crosslink/broker/ncipclientv1"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	"github.com/indexdata/crosslink/broker/patron_request/proapi"
	"github.com/indexdata/crosslink/broker/repo"
	"github.com/indexdata/crosslink/broker/service"
	"github.com/indexdata/crosslink/broker/shim"
	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/indexdata/go-utils/utils"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const COMP = "pr_action_service"
const workflowSystemUser = "system"

const duplicateCheckKey = "duplicateCheck"

var duplicateLookupQueryBuilder = utils.Must(catalog.NewQueryBuilderGen(&dirapi.QueryConfig{
	Identifier: new("supplier_unique_record_id = {term}"),
	Title:      new("title_exact = {term}"),
	Type:       new(dirapi.QueryConfigTypeCql),
}))

type PatronRequestActionService struct {
	messageSender          PatronRequestMessageSender
	prRepo                 pr_db.PrRepo
	illRepo                ill_db.IllRepo
	eventBus               events.EventBus
	lmsCreator             lms.LmsCreator
	actionMappingService   ActionMappingService
	emailService           email.EmailService
	directoryLookupAdapter adapter.DirectoryLookupAdapter
	lookupAdapterFactory   *service.LookupAdapterFactory
}

type actionExecutionResult struct {
	status      events.EventStatus
	result      *events.EventResult
	pr          pr_db.PatronRequest
	successorPr pr_db.PatronRequest
}

const compensationResultKey = "compensation"

type actionCompensationResult struct {
	Operation string `json:"operation"`
	Outcome   string `json:"outcome"`
	Error     string `json:"error,omitempty"`
}

func lmsNoticeStatus(err error) events.EventStatus {
	if err == nil {
		return events.EventStatusSuccess
	}
	var ncipErr *ncipclient.NcipError
	var ncip1Err *ncipclientv1.Error
	if errors.As(err, &ncipErr) || errors.As(err, &ncip1Err) {
		return events.EventStatusProblem
	}
	return events.EventStatusError
}

func withCompensationFailure(result actionExecutionResult, operation string, err error) actionExecutionResult {
	if err == nil {
		return result
	}
	if result.result == nil {
		result.result = &events.EventResult{}
	}
	if result.result.CustomData == nil {
		result.result.CustomData = make(map[string]any)
	}
	result.result.CustomData[compensationResultKey] = actionCompensationResult{
		Operation: operation,
		Outcome:   ActionOutcomeFailure,
		Error:     err.Error(),
	}
	return result
}

type actionDecisionDetailMetadataUpdate struct {
	Type          string                               `json:"type"`
	Outcome       string                               `json:"outcome"`
	Reason        string                               `json:"reason,omitempty"`
	Mode          string                               `json:"mode"`
	EffectiveMode string                               `json:"effectiveMode"`
	LookupParams  catalog.LookupParams                 `json:"lookupParams"`
	Source        actionDecisionDetailMetadataSource   `json:"source"`
	Changes       []actionDecisionDetailMetadataChange `json:"changes"`
}

type actionDecisionDetailMetadataSource struct {
	AdapterType         string `json:"adapterType"`
	ConfigurationPeerID string `json:"configurationPeerId"`
	// ConfigurationSource is the holdings source ("global" or "directory") whose record was used.
	ConfigurationSource string `json:"configurationSource,omitempty"`
}

type actionDecisionDetailMetadataChange struct {
	Field         string `json:"field"`
	PreviousValue string `json:"previousValue"`
	NewValue      string `json:"newValue"`
}

type autoActionFailure struct {
	action pr_db.PatronRequestAction
	msg    string
}

func (e *autoActionFailure) Error() string {
	return e.msg
}

type actionParams struct {
	Noop               bool                       `json:"noop,omitempty"`
	DueDate            *string                    `json:"dueDate,omitempty"`
	Note               string                     `json:"note,omitempty"`
	Barcode            string                     `json:"barcode,omitempty"`
	CallNumber         string                     `json:"callNumber,omitempty"`
	Title              string                     `json:"title,omitempty"`
	LoanCondition      string                     `json:"loanCondition,omitempty"`
	Cost               *float64                   `json:"cost,omitempty"`
	Currency           string                     `json:"currency,omitempty"`
	ReasonUnfilled     string                     `json:"reasonUnfilled,omitempty"`
	ReasonRetry        string                     `json:"reasonRetry,omitempty"`
	ItemID             string                     `json:"itemId,omitempty"`
	DeliveryURL        string                     `json:"deliveryUrl,omitempty"`
	StaticActionParams *proapi.ModelAction_Params `json:"staticActionParams,omitempty"`
}

func CreatePatronRequestActionService(prRepo pr_db.PrRepo, illRepo ill_db.IllRepo, eventBus events.EventBus,
	iso18626Handler handler.Iso18626HandlerInterface, lmsCreator lms.LmsCreator, emailService email.EmailService,
	lookupAdapterFactory *service.LookupAdapterFactory, directoryLookupAdapter adapter.DirectoryLookupAdapter) *PatronRequestActionService {
	return &PatronRequestActionService{
		messageSender:          PatronRequestMessageSender{iso18626Handler: iso18626Handler, eventBus: eventBus},
		prRepo:                 prRepo,
		illRepo:                illRepo,
		eventBus:               eventBus,
		lmsCreator:             lmsCreator,
		actionMappingService:   NewActionMappingService(illRepo, directoryLookupAdapter),
		emailService:           emailService,
		lookupAdapterFactory:   lookupAdapterFactory,
		directoryLookupAdapter: directoryLookupAdapter,
	}
}

func (a *PatronRequestActionService) InvokeAction(ctx common.ExtendedContext, event events.Event) {
	ctx = ctx.WithArgs(ctx.LoggerArgs().WithComponent(COMP))
	_, _ = a.processInvokeActionTask(ctx, event)
}

func (a *PatronRequestActionService) ProcessInvokeActionTask(ctx common.ExtendedContext, event events.Event) (events.Event, error) {
	// Invoke-action tasks are currently processed inline by their callers.
	return a.processInvokeActionTask(ctx, event)
}

func (a *PatronRequestActionService) processInvokeActionTask(ctx common.ExtendedContext, event events.Event) (events.Event, error) {
	return a.eventBus.ProcessExclusiveTask(ctx, event, events.SignalConsumers, a.handleInvokeAction)
}

func logActionErrorAndReturnResult(ctx common.ExtendedContext, message string, err error) (events.EventStatus, *events.EventResult) {
	status, result := events.LogErrorAndReturnResult(ctx, message, err)
	result.ActionResult = &events.ActionResult{Outcome: ActionOutcomeFailure}
	return status, result
}

// Audit labels recorded as resultData.stateModelEvent on successful
// local-supply invoke-action events. The broker does not echo local-supply
// messages back to the requester, so the action itself records the outcome;
// the labels are not state-model events and never drive transitions.
const (
	LocalSupplyCompleted = "completed-local"
	LocalSupplyUnfilled  = "unfilled-local"
	LocalSupplyCancelled = "cancelled-local"
)

func withLocalSupplyAuditEvent(execResult actionExecutionResult, label string) actionExecutionResult {
	if execResult.status != events.EventStatusSuccess {
		return execResult
	}
	if execResult.result == nil {
		execResult.result = &events.EventResult{}
	}
	execResult.result.StateModelEvent = label
	return execResult
}

func actionResultFromIllSend(ctx common.ExtendedContext, status events.EventStatus, sendResult *events.EventResult, sendErr error, pr pr_db.PatronRequest) actionExecutionResult {
	if sendErr != nil {
		status, result := logActionErrorAndReturnResult(ctx, sendErr.Error(), sendErr)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	result := &events.EventResult{}
	if sendResult != nil {
		result.CustomData = sendResult.CustomData
	}
	if status != events.EventStatusSuccess {
		result.ActionResult = &events.ActionResult{Outcome: ActionOutcomeFailure}
	}
	return actionExecutionResult{status: status, result: result, pr: pr}
}

func setSupplierMessageFromIllSend(sendResult *events.EventResult, pr *pr_db.PatronRequest) {
	if sendResult != nil && sendResult.OutgoingMessage != nil && sendResult.OutgoingMessage.SupplyingAgencyMessage != nil {
		setSupplierMessage(*sendResult.OutgoingMessage.SupplyingAgencyMessage, pr)
	}
}

func (a *PatronRequestActionService) handleInvokeAction(ctx common.ExtendedContext, event events.Event) (events.EventStatus, *events.EventResult) {
	if event.EventData.Action == nil {
		return logActionErrorAndReturnResult(ctx, "action not specified", errors.New("action not specified"))
	}
	action := *event.EventData.Action
	pr, err := a.prRepo.GetPatronRequestById(ctx, event.PatronRequestID.String)
	if err != nil {
		return logActionErrorAndReturnResult(ctx, "failed to read patron request", err)
	}
	actionMapping, err := a.actionMappingService.ForRequest(ctx, pr)
	if err != nil {
		return logActionErrorAndReturnResult(ctx, "failed to load state model", err)
	}
	if action == TerminateAction {
		return a.handleTerminateAction(ctx, event, actionMapping, pr)
	}
	return a.executeAction(ctx, event, actionMapping, pr, action)
}

func (a *PatronRequestActionService) executeAction(ctx common.ExtendedContext, event events.Event, actionMapping *ActionMapping, pr pr_db.PatronRequest, action pr_db.PatronRequestAction) (events.EventStatus, *events.EventResult) {
	if !actionMapping.IsActionSupported(pr, action) {
		return logActionErrorAndReturnResult(ctx, "state "+string(pr.State)+" does not support action "+string(action), errors.New("invalid action"))
	}
	config, _ := actionMapping.getStateConfig(pr)
	event.EventData.CustomData = withStaticActionParams(event.EventData.CustomData, config.actions[action].Params)
	if actionMapping.IsTransitionAction(pr, action) {
		execResult := actionExecutionResult{status: events.EventStatusSuccess, pr: pr}
		return a.finalizeActionExecution(ctx, event, actionMapping, action, pr, execResult)
	}
	if pr.Side == SideBorrowing && action == BorrowerActionCheckDuplicate {
		execResult := a.checkDuplicateBorrowingRequest(ctx, pr)
		return a.finalizeActionExecution(ctx, event, actionMapping, action, pr, execResult)
	}
	if pr.Side == SideBorrowing && action == BorrowerActionCheckLimit {
		var params actionParams
		if err := common.MapToStruct(event.EventData.CustomData, &params); err != nil {
			status, result := logActionErrorAndReturnResult(ctx, "failed to unmarshal action parameters", err)
			execResult := actionExecutionResult{status: status, result: result, pr: pr}
			return a.finalizeActionExecution(ctx, event, actionMapping, action, pr, execResult)
		}
		execResult := a.checkLimitBorrowingRequest(ctx, pr, params.StaticActionParams)
		return a.finalizeActionExecution(ctx, event, actionMapping, action, pr, execResult)
	}
	if a.lmsCreator == nil {
		return logActionErrorAndReturnResult(ctx, "LMS creator not configured", nil)
	}
	illRequest := pr.IllRequest
	switch pr.Side {
	case SideBorrowing:
		execResult := a.handleBorrowingAction(ctx, action, pr, illRequest, event.EventData.CustomData, event.ID)
		return a.finalizeActionExecution(ctx, event, actionMapping, action, pr, execResult)
	case SideLending:
		execResult := a.handleLenderAction(ctx, action, pr, illRequest, event.EventData.CustomData, event.ID)
		return a.finalizeActionExecution(ctx, event, actionMapping, action, pr, execResult)
	default:
		return logActionErrorAndReturnResult(ctx, "side "+string(pr.Side)+" is not supported", errors.New("invalid side"))
	}
}

// withStaticActionParams supplies declaration parameters for manual and
// automatic execution without mutating the caller's data. Parameters already
// carried by a task retain precedence.
func withStaticActionParams(customData map[string]any, params *proapi.ModelAction_Params) map[string]any {
	if params == nil || customData["staticActionParams"] != nil {
		return customData
	}
	data := maps.Clone(customData)
	if data == nil {
		data = make(map[string]any)
	}
	data["staticActionParams"] = params
	return data
}

func (a *PatronRequestActionService) checkLimitBorrowingRequest(ctx common.ExtendedContext, pr pr_db.PatronRequest, params *proapi.ModelAction_Params) actionExecutionResult {
	success := func() actionExecutionResult {
		return actionExecutionResult{status: events.EventStatusSuccess, result: &events.EventResult{}, pr: pr}
	}
	failure := func(message string, err error) actionExecutionResult {
		status, result := logActionErrorAndReturnResult(ctx, message, err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}

	if !pr.RequesterSymbol.Valid || pr.RequesterSymbol.String == "" {
		return failure("missing requester symbol for patron limit check", nil)
	}
	peers, _, err := a.illRepo.GetCachedPeersBySymbols(ctx, []string{pr.RequesterSymbol.String}, a.directoryLookupAdapter)
	if err != nil {
		return failure("failed to get requester peer for patron limit check", err)
	}
	if len(peers) == 0 {
		return failure("failed to get requester peer for patron limit check", fmt.Errorf("no peer found for requester symbol %q", pr.RequesterSymbol.String))
	}
	if len(peers) > 1 {
		ctx.Logger().Warn("multiple requester peers found for patron limit check, using first", "requesterSymbol", pr.RequesterSymbol.String, "peerCount", len(peers))
	}

	var limit int32
	if peers[0].CustomData.IllConfig != nil {
		configured, getErr := peers[0].CustomData.IllConfig.MaxRequestsPerPatron.Get()
		if getErr == nil {
			limit = configured
		}
	}
	if limit <= 0 {
		return success()
	}
	if !pr.Patron.Valid || pr.Patron.String == "" {
		return failure("missing patron for patron limit check", nil)
	}
	if params == nil || params.CountedStates == nil || len(*params.CountedStates) == 0 {
		return failure("check-limit action has no countedStates configuration", nil)
	}

	query, err := cqlbuilder.NewQuery().
		Search("side").Term(string(SideBorrowing)).
		And().Search("requester_symbol_exact").Term(pr.RequesterSymbol.String).
		And().Search("patron_exact").Term(pr.Patron.String).
		And().Search("state").Rel(cql.ANY).Term(strings.Join(*params.CountedStates, " ")).
		And().Search("id").Rel(cql.NE).Term(pr.ID).
		Build()
	if err != nil {
		return failure("failed to build patron limit query", err)
	}
	pgQuery, err := pr_db.ParsePatronRequestsCql(query.String())
	if err != nil {
		return failure("failed to parse patron limit query", err)
	}
	_, activeCount, err := a.prRepo.ListPatronRequests(ctx, pr_db.ListPatronRequestsParams{Limit: 1, Offset: 0}, pgQuery)
	if err != nil {
		return failure("failed to count active patron requests", err)
	}

	result := success()
	if activeCount >= int64(limit) {
		result.result.ActionResult = &events.ActionResult{Outcome: ActionOutcomeReview}
	}
	return result
}

func (a *PatronRequestActionService) checkDuplicateBorrowingRequest(ctx common.ExtendedContext, pr pr_db.PatronRequest) actionExecutionResult {
	duplicateCheck := events.DuplicateCheck{}
	result := &events.EventResult{CustomData: map[string]any{duplicateCheckKey: &duplicateCheck}}
	success := func() actionExecutionResult {
		return actionExecutionResult{status: events.EventStatusSuccess, result: result, pr: pr}
	}
	failure := func(message string, err error) actionExecutionResult {
		status, failureResult := logActionErrorAndReturnResult(ctx, message, err)
		failureResult.CustomData = result.CustomData
		return actionExecutionResult{status: status, result: failureResult, pr: pr}
	}

	if pr.PrevReqID.Valid {
		return success()
	}
	if !pr.RequesterSymbol.Valid || pr.RequesterSymbol.String == "" {
		return failure("missing requester symbol for duplicate check", nil)
	}
	peers, _, err := a.illRepo.GetCachedPeersBySymbols(ctx, []string{pr.RequesterSymbol.String}, a.directoryLookupAdapter)
	if err != nil {
		return failure("failed to get requester peer for duplicate check", err)
	}
	if len(peers) == 0 {
		return failure("failed to get requester peer for duplicate check", fmt.Errorf("no peer found for requester symbol %q", pr.RequesterSymbol.String))
	}
	if len(peers) > 1 {
		ctx.Logger().Warn("multiple requester peers found for duplicate check, using first", "requesterSymbol", pr.RequesterSymbol.String, "peerCount", len(peers))
	}

	var windowHours *int32
	if peers[0].CustomData.IllConfig != nil {
		windowHours = peers[0].CustomData.IllConfig.DuplicateCheckWindowHours
	}
	duplicateCheck.WindowHours = windowHours
	if windowHours == nil || *windowHours <= 0 {
		return success()
	}
	duplicateCheck.Enabled = true
	if !pr.Patron.Valid || pr.Patron.String == "" || pr.IllRequest.ServiceInfo == nil {
		return success()
	}
	if !pr.CreatedAt.Valid {
		return failure("patron request creation time missing for duplicate check", errors.New("invalid patron request creation time"))
	}

	lookupParams := catalog.LookupParamsFromBibliographicInfo(pr.IllRequest.BibliographicInfo, pr.IllRequest.ServiceInfo, pr.IllRequest.PublicationInfo)
	duplicateCheck.LookupParams = &lookupParams
	if lookupParams.ServiceType == "" {
		return success()
	}
	cqlList, _, err := duplicateLookupQueryBuilder.Build(lookupParams)
	if err != nil || len(cqlList) == 0 {
		if err == nil {
			err = errors.New("duplicate lookup query is empty")
		}
		return failure("failed to build patron request duplicate lookup", err)
	}

	queryBuilder, err := cqlbuilder.NewQueryFromString("(" + strings.Join(cqlList, " or ") + ")")
	if err != nil {
		return failure("failed to build patron request duplicate query", err)
	}
	requestCreatedAt := pr.CreatedAt.Time.UTC()
	cutoffTime := requestCreatedAt.Add(-time.Duration(*windowHours) * time.Hour).Format(time.RFC3339Nano)
	requestCreatedBefore := requestCreatedAt.Format(time.RFC3339Nano)
	duplicateCheck.CutoffTime = &cutoffTime
	query, err := queryBuilder.
		And().Search("side").Term(string(SideBorrowing)).
		And().Search("requester_symbol_exact").Term(pr.RequesterSymbol.String).
		And().Search("patron_exact").Term(pr.Patron.String).
		And().Search("created_at").Rel(">=").Term(cutoffTime).
		And().Search("created_at").Rel("<").Term(requestCreatedBefore).
		And().Search("service_type").Term(lookupParams.ServiceType).
		And().Search("id").Rel("<>").Term(pr.ID).
		Build()
	if err != nil {
		return failure("failed to build patron request duplicate query", err)
	}
	pgQuery, err := pr_db.ParsePatronRequestsCql(query.String())
	if err != nil {
		return failure("failed to parse patron request duplicate query", err)
	}
	matches, _, err := a.prRepo.ListPatronRequests(ctx, pr_db.ListPatronRequestsParams{Limit: 1, Offset: 0}, pgQuery)
	if err != nil {
		return failure("failed to check for duplicate patron requests", err)
	}
	if len(matches) == 0 {
		return success()
	}

	duplicateCheck.Duplicate = true
	duplicateCheck.MatchedPatronRequestId = &matches[0].ID
	matchedValues := catalog.LookupParamsFromBibliographicInfo(matches[0].IllRequest.BibliographicInfo, matches[0].IllRequest.ServiceInfo, matches[0].IllRequest.PublicationInfo)
	duplicateCheck.MatchedValues = &matchedValues
	result.ActionResult = &events.ActionResult{Outcome: ActionOutcomeReview}
	return success()
}

func (a *PatronRequestActionService) handleTerminateAction(ctx common.ExtendedContext, event events.Event, actionMapping *ActionMapping, pr pr_db.PatronRequest) (events.EventStatus, *events.EventResult) {
	if actionMapping.IsTerminalState(pr) || pr.TerminalState {
		return logActionErrorAndReturnResult(ctx, "patron request "+pr.ID+" is already terminal", errors.New("invalid action"))
	}

	var closingActionError *string
	if pr.Side == SideBorrowing {
		if err := a.deleteRequesterItemsOnClose(ctx, event.ID, pr); err != nil {
			message := "requester item cleanup failed: " + err.Error()
			closingActionError = &message
		}
	}
	if closingAction := actionMapping.GetClosingAction(pr); closingAction != nil {
		status, result := a.executeAction(ctx, event, actionMapping, pr, *closingAction)
		if status == events.EventStatusSuccess && result != nil && result.ActionResult != nil &&
			result.ActionResult.Outcome == ActionOutcomeSuccess && result.ActionResult.ChildActionError == nil {
			result.ActionResult.ChildActionError = closingActionError
			return status, result
		}
		message := closingActionFailureMessage(*closingAction, status, result)
		if closingActionError != nil {
			message = *closingActionError + "; " + message
		}
		closingActionError = &message
		refreshedPr, err := a.prRepo.GetPatronRequestById(ctx, pr.ID)
		if err != nil {
			return logActionErrorAndReturnResult(ctx, "failed to reload patron request before local close", err)
		}
		pr = refreshedPr
	}
	return a.closeLocally(ctx, actionMapping, pr, closingActionError)
}

func (a *PatronRequestActionService) deleteRequesterItemsOnClose(ctx common.ExtendedContext, eventID string, pr pr_db.PatronRequest) error {
	items, err := a.prRepo.GetItemsByPrId(ctx, pr.ID)
	if err != nil {
		return fmt.Errorf("failed to get items by PR ID: %w", err)
	}
	items = slices.DeleteFunc(items, func(item pr_db.Item) bool {
		return !item.LmsRequestID.Valid || strings.TrimSpace(item.LmsRequestID.String) == ""
	})
	if len(items) == 0 {
		return nil
	}
	if a.lmsCreator == nil {
		return errors.New("LMS creator not configured")
	}
	if !pr.RequesterSymbol.Valid {
		return errors.New("missing requester symbol")
	}
	lmsAdapter, err := a.createRequesterLmsAdapter(ctx, eventID, pr)
	if err != nil {
		return fmt.Errorf("failed to create LMS adapter: %w", err)
	}
	var cleanupErrors []error
	for _, item := range items {
		performed, err := a.deleteRequesterLmsItem(pr.ID, eventID, lmsItemID(item), lmsAdapter)
		if err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("LMS DeleteItem failed for item %s: %w", item.Barcode, err))
			continue
		}
		if err := a.recordItemLmsStatus(ctx, item, pr_db.LmsStatusDeleted, performed, nil); err != nil {
			cleanupErrors = append(cleanupErrors, err)
			continue
		}
		if !performed {
			continue
		}
		if err := a.prRepo.SetItemLmsRequestID(ctx, pr_db.SetItemLmsRequestIDParams{
			ID:           item.ID,
			LmsRequestID: pgtype.Text{},
		}); err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("failed to record requester LMS item deletion for item %s: %w", item.Barcode, err))
		}
	}
	return errors.Join(cleanupErrors...)
}

func closingActionFailureMessage(action pr_db.PatronRequestAction, status events.EventStatus, result *events.EventResult) string {
	message := fmt.Sprintf("closing action %s failed with status %s", action, status)
	if result == nil {
		return message
	}
	if result.ActionResult != nil {
		if result.ActionResult.ChildActionError != nil {
			return message + ": " + *result.ActionResult.ChildActionError
		}
		if result.ActionResult.Outcome != "" {
			message += " and outcome " + result.ActionResult.Outcome
		}
	}
	if result.EventError != nil && result.EventError.Message != "" {
		return message + ": " + result.EventError.Message
	}
	if result.Problem != nil && result.Problem.Details != "" {
		return message + ": " + result.Problem.Details
	}
	return message
}

func (a *PatronRequestActionService) closeLocally(ctx common.ExtendedContext, actionMapping *ActionMapping, pr pr_db.PatronRequest, closingActionError *string) (events.EventStatus, *events.EventResult) {
	manualCloseState, ok := actionMapping.GetManualCloseState(pr)
	if !ok {
		return logActionErrorAndReturnResult(ctx, "state model does not define a manual close target for side "+string(pr.Side), errors.New("invalid state model"))
	}

	updatedPr := pr
	updatedPr.State = manualCloseState
	updatedPr.TerminalState = true
	updatedPr.LastAction = getDbText(string(TerminateAction))
	updatedPr.LastActionOutcome = getDbText(ActionOutcomeSuccess)
	updatedPr.LastActionResult = getDbText(string(events.EventStatusSuccess))
	updatedPr.NeedsAttention = false
	if config, configOk := actionMapping.getStateConfig(updatedPr); configOk {
		updatedPr.NeedsAttention = config.needsAttention
	}

	updatedPr, err := a.prRepo.UpdatePatronRequest(ctx, pr_db.UpdatePatronRequestParams(updatedPr))
	if err != nil {
		return logActionErrorAndReturnResult(ctx, "failed to update patron request", err)
	}

	toState := string(updatedPr.State)
	return events.EventStatusSuccess, &events.EventResult{
		CommonEventData: events.CommonEventData{
			ActionResult: &events.ActionResult{
				Outcome:          ActionOutcomeSuccess,
				ToState:          &toState,
				ChildActionError: closingActionError,
			},
		},
	}
}

func (a *PatronRequestActionService) finalizeActionExecution(ctx common.ExtendedContext, event events.Event, actionMapping *ActionMapping, action pr_db.PatronRequestAction, currentPr pr_db.PatronRequest, execResult actionExecutionResult) (events.EventStatus, *events.EventResult) {
	if execResult.result == nil {
		execResult.result = &events.EventResult{}
	}
	if execResult.result.ActionResult == nil {
		execResult.result.ActionResult = &events.ActionResult{}
		outcome := ActionOutcomeSuccess
		execResult.result.ActionResult.Outcome = outcome
	}
	outcome := execResult.result.ActionResult.Outcome
	updatedPr := execResult.pr
	updatedPr.LastAction = getDbText(string(action))
	updatedPr.LastActionOutcome = getDbText(outcome)
	updatedPr.LastActionResult = getDbText(string(execResult.status))
	updatedPr.NeedsAttention = false
	stateChanged := false
	if transitionState, ok := actionMapping.GetActionTransition(currentPr, action, outcome); ok {
		toState := string(transitionState)
		execResult.result.ActionResult.ToState = &toState
		if transitionState != updatedPr.State {
			updatedPr.State = transitionState
			stateChanged = true
		}
	}
	if config, configOk := actionMapping.getStateConfig(updatedPr); configOk {
		if config.terminal {
			updatedPr.TerminalState = true
		}
		updatedPr.NeedsAttention = config.needsAttention
	}
	// Status forces attention independently of the outcome's transition. A later
	// successful action resets attention to its resulting state's configuration.
	if execResult.status == events.EventStatusError || execResult.status == events.EventStatusProblem {
		updatedPr.NeedsAttention = true
	}

	var successorPr pr_db.PatronRequest
	err := a.prRepo.WithTxFunc(ctx, func(repo pr_db.PrRepo) error {
		if event.EventData.ConditionalAttentionState != nil {
			if err := repo.SetConditionalAttentionRecoveryState(ctx, event.ID, currentPr.ID, nil); err != nil {
				return fmt.Errorf("clear conditional action attention recovery: %w", err)
			}
		}
		var err error
		if execResult.successorPr.ID != "" {
			successorPr, err = repo.CreatePatronRequest(ctx, pr_db.CreatePatronRequestParams(execResult.successorPr))
			if err != nil {
				return fmt.Errorf("create successor patron request: %w", err)
			}
		}
		updatedPr, err = repo.UpdatePatronRequest(ctx, pr_db.UpdatePatronRequestParams(updatedPr))
		if err != nil {
			return fmt.Errorf("update patron request: %w", err)
		}
		return nil
	})
	if err != nil {
		return logActionErrorAndReturnResult(ctx, "failed to persist patron request", err)
	}
	// The request update has committed. Use the source declaration to decide
	// whether further actions may run, including after a manual state change.
	if !actionMapping.canContinueAction(currentPr, action, execResult.status) {
		return execResult.status, execResult.result
	}
	execResult.result.ActionResult.ContinuationAllowed = execResult.status != events.EventStatusSuccess
	if successorPr.ID != "" {
		err := a.RunAutoActionsOnStateEntry(ctx, successorPr, &event.ID, event.EventData.User)
		if err != nil {
			failedAction := action
			var autoErr *autoActionFailure
			if errors.As(err, &autoErr) {
				failedAction = autoErr.action
			}
			a.markActionChainFailure(ctx, updatedPr.ID, failedAction)
			autoActionErr := err.Error()
			execResult.result.ActionResult.ChildActionError = &autoActionErr
			return execResult.status, execResult.result
		}
	}
	if stateChanged {
		err := a.RunAutoActionsOnStateEntry(ctx, updatedPr, &event.ID, event.EventData.User)
		if err != nil {
			failedAction := action
			var autoErr *autoActionFailure
			if errors.As(err, &autoErr) {
				failedAction = autoErr.action
			}
			a.markActionChainFailure(ctx, updatedPr.ID, failedAction)
			autoActionErr := err.Error()
			execResult.result.ActionResult.ChildActionError = &autoActionErr
			return execResult.status, execResult.result
		}
	}

	return execResult.status, execResult.result
}

func (a *PatronRequestActionService) RunAutoActionsOnStateEntry(ctx common.ExtendedContext, pr pr_db.PatronRequest, parentEventID *string, user string) error {
	actionMapping, err := a.actionMappingService.ForRequest(ctx, pr)
	if err != nil {
		return err
	}
	return a.runStateEntryActions(ctx, pr, actionMapping, actionMapping.GetAutoActionsForState(pr), parentEventID, user)
}

type cancellationDeliveryKey struct{}

// WithCancellationDelivery identifies the forwarded Cancel whose acknowledgement
// must precede automatic supplier acceptance.
func WithCancellationDelivery(ctx common.ExtendedContext, delivery events.CancellationDelivery) common.ExtendedContext {
	args := ctx.LoggerArgs()
	return common.CreateExtCtxWithArgs(context.WithValue(ctx, cancellationDeliveryKey{}, delivery), &args)
}

func (a *PatronRequestActionService) runStateEntryActions(ctx common.ExtendedContext, pr pr_db.PatronRequest, mapping *ActionMapping, actions []proapi.ModelAction, parentEventID *string, user string) error {
	conditionalParentID := parentEventID
	// Each action reloads the request before execution. Keep the same entry
	// snapshot and settings for the entire chain.
	for i, action := range actions {
		actionName := pr_db.PatronRequestAction(action.Name)
		actionParentID := parentEventID
		if action.AutoWhen != nil {
			if conditionalParentID == nil {
				// Staff-created requests can enter their initial state before any task exists.
				data := events.EventData{CommonEventData: events.CommonEventData{User: user}, CustomData: map[string]any{"state": pr.State}}
				id, err := a.eventBus.CreateNotice(pr.ID, events.EventNamePatronRequestStateEntry, data, events.EventStatusSuccess, events.EventDomainPatronRequest, events.SignalObservers)
				if err != nil {
					err = errors.Join(fmt.Errorf("record patron request state entry: %w", err), a.restoreConditionalActionAttention(ctx, pr, actionName))
					return &autoActionFailure{action: actionName, msg: err.Error()}
				}
				conditionalParentID = &id
			}
			actionParentID = conditionalParentID
		}
		if delivery, ok := ctx.Value(cancellationDeliveryKey{}).(events.CancellationDelivery); ok &&
			pr.Side == SideLending && actionName == LenderActionAcceptCancel && action.AutoWhen != nil {
			err := a.eventBus.DeferConditionalCancellation(ctx, pr.ID, actionParentID, conditionalActionData(pr, action), delivery,
				a.conditionalActionHandler(pr, mapping, actionName),
				func(ctx common.ExtendedContext, completed events.Event, err error) {
					if proceed, _ := a.continueAfterStateEntryAction(ctx, pr, actionName, completed, err); proceed {
						_ = a.runStateEntryActions(ctx, pr, mapping, actions[i+1:], parentEventID, user)
					}
				})
			if err != nil {
				err = errors.Join(err, a.restoreConditionalActionAttention(ctx, pr, actionName))
				ctx.Logger().Error("failed to schedule automatic cancellation", "error", err)
			}
			return nil
		}
		completed, err := a.runStateEntryAction(ctx, pr, mapping, action, actionParentID, user)
		if proceed, err := a.continueAfterStateEntryAction(ctx, pr, actionName, completed, err); !proceed {
			return err
		}
	}
	return nil
}

func (a *PatronRequestActionService) continueAfterStateEntryAction(ctx common.ExtendedContext, pr pr_db.PatronRequest, action pr_db.PatronRequestAction, completed events.Event, err error) (bool, error) {
	if err != nil {
		return false, &autoActionFailure{action: action, msg: err.Error()}
	}
	actionResult := completed.ResultData.ActionResult
	if actionResult != nil && actionResult.ChildActionError != nil {
		return false, &autoActionFailure{action: action, msg: *actionResult.ChildActionError}
	}
	if completed.EventStatus != events.EventStatusSuccess {
		// The finalizer records tolerance only after persistence succeeds.
		// Outcome bindings, including self-transitions, do not affect it.
		if actionResult == nil || !actionResult.ContinuationAllowed ||
			(completed.EventStatus != events.EventStatusError && completed.EventStatus != events.EventStatusProblem) {
			return false, &autoActionFailure{
				action: action,
				msg:    fmt.Sprintf("auto action %s failed with status %s%s", action, completed.EventStatus, autoActionErrorSuffix(completed)),
			}
		}
	}

	updatedPr, err := a.prRepo.GetPatronRequestById(ctx, pr.ID)
	if err != nil {
		return false, &autoActionFailure{action: action, msg: err.Error()}
	}
	return updatedPr.State == pr.State, nil
}

func conditionalActionData(pr pr_db.PatronRequest, action proapi.ModelAction) events.EventData {
	actionName := pr_db.PatronRequestAction(action.Name)
	return events.EventData{
		CommonEventData:           events.CommonEventData{Action: &actionName, User: workflowSystemUser},
		CustomData:                withStaticActionParams(nil, action.Params),
		ConditionalAttentionState: &pr.State,
		ConditionalAttentionTypes: &events.ConditionalAttentionTypes{
			ServiceType: string(workflowServiceType(pr.IllRequest)),
			RequestType: string(workflowRequestType(pr.IllRequest)),
		},
	}
}

func (a *PatronRequestActionService) conditionalActionHandler(pr pr_db.PatronRequest, mapping *ActionMapping, action pr_db.PatronRequestAction) func(common.ExtendedContext, events.Event) (events.EventStatus, *events.EventResult) {
	return func(ctx common.ExtendedContext, event events.Event) (events.EventStatus, *events.EventResult) {
		current, err := a.updateConditionalActionAttention(ctx, pr, action, event.ID, false)
		if err != nil {
			return logActionErrorAndReturnResult(ctx, "failed to prepare conditional action", err)
		}
		if !ownsConditionalAttention(ctx, event.ID) {
			event.EventData.ConditionalAttentionState = nil
		}
		return a.executeAction(ctx, event, mapping, current, action)
	}
}

// runStateEntryAction uses the state-entry mapping for conditional execution.
// The action and the eligibility snapshot belong to this transition only.
func (a *PatronRequestActionService) runStateEntryAction(ctx common.ExtendedContext, pr pr_db.PatronRequest, mapping *ActionMapping, action proapi.ModelAction, parentEventID *string, user string) (completed events.Event, err error) {
	actionName := pr_db.PatronRequestAction(action.Name)
	conditional := action.AutoWhen != nil
	attentionManagedByTask := false
	if conditional {
		defer func() {
			if errors.Is(err, repo.ErrBatchLeaseLost) || errors.Is(err, repo.ErrConditionalActionLeaseLost) {
				return // An abandoned task no longer owns recovery.
			}
			if !attentionManagedByTask && (err != nil || completed.EventStatus != events.EventStatusSuccess) {
				err = errors.Join(err, a.restoreConditionalActionAttention(ctx, pr, actionName))
			}
		}()
	}
	data := events.EventData{
		CommonEventData: events.CommonEventData{Action: &actionName, User: user},
		CustomData:      withStaticActionParams(nil, action.Params),
	}
	if !conditional {
		eventID, err := a.eventBus.CreateTask(pr.ID, events.EventNameInvokeAction, data, events.EventDomainPatronRequest, parentEventID, events.SignalInline)
		if err != nil {
			return events.Event{}, err
		}
		autoEvent := events.Event{ID: eventID, PatronRequestID: getDbText(pr.ID), EventData: data}
		return a.processInvokeActionTask(ctx, autoEvent)
	}
	handler := a.conditionalActionHandler(pr, mapping, actionName)
	return a.eventBus.ProcessConditionalActionTask(ctx, pr.ID, parentEventID, conditionalActionData(pr, action), func(ctx common.ExtendedContext, event events.Event) (events.EventStatus, *events.EventResult) {
		attentionManagedByTask = ownsConditionalAttention(ctx, event.ID)
		return handler(ctx, event)
	})
}

func ownsConditionalAttention(ctx common.ExtendedContext, taskID string) bool {
	return repo.BatchWorker(ctx) != "" || (taskID != "" && repo.ConditionalActionTask(ctx) == taskID)
}

func (a *PatronRequestActionService) restoreConditionalActionAttention(ctx common.ExtendedContext, pr pr_db.PatronRequest, action pr_db.PatronRequestAction) error {
	// Restore the queue flag even when the caller disconnected during an ordinary task.
	if repo.BatchWorker(ctx) == "" {
		recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		args := ctx.LoggerArgs()
		ctx = common.CreateExtCtxWithArgs(recoveryCtx, &args)
	}
	_, err := a.updateConditionalActionAttention(ctx, pr, action, "", true)
	return err
}

func (a *PatronRequestActionService) updateConditionalActionAttention(ctx common.ExtendedContext, entered pr_db.PatronRequest, action pr_db.PatronRequestAction, taskID string, failed bool) (current pr_db.PatronRequest, err error) {
	err = a.prRepo.WithTxFunc(ctx, func(tx pr_db.PrRepo) error {
		if !failed && ownsConditionalAttention(ctx, taskID) {
			if err := tx.SetConditionalAttentionRecoveryState(ctx, taskID, entered.ID, &entered.State); err != nil {
				return err
			}
		}
		var err error
		current, err = tx.GetPatronRequestByIdForUpdate(ctx, entered.ID)
		if err != nil {
			return err
		}
		if current.State != entered.State {
			if failed {
				return nil
			}
			return errors.New("conditional action state has changed")
		}
		if workflowServiceType(current.IllRequest) != workflowServiceType(entered.IllRequest) ||
			workflowRequestType(current.IllRequest) != workflowRequestType(entered.IllRequest) {
			if failed {
				return nil
			}
			return errors.New("conditional action service or request type has changed")
		}
		if failed && current.LastAction.String == string(action) && current.NeedsAttention &&
			(current.LastActionResult.String == string(events.EventStatusError) || current.LastActionResult.String == string(events.EventStatusProblem)) {
			return nil // The action finalizer already recorded this failure.
		}
		if !failed && !current.NeedsAttention {
			return nil
		}
		current.NeedsAttention = failed
		if failed {
			current.LastAction = getDbText(string(action))
			current.LastActionOutcome = getDbText(ActionOutcomeFailure)
			current.LastActionResult = getDbText(string(events.EventStatusError))
		}
		current, err = tx.UpdatePatronRequest(ctx, pr_db.UpdatePatronRequestParams(current))
		return err
	})
	if err != nil {
		err = fmt.Errorf("update staff attention for conditional action %s: %w", action, err)
	}
	return current, err
}

func autoActionErrorSuffix(event events.Event) string {
	if event.ResultData.EventError != nil && event.ResultData.EventError.Message != "" {
		return ": " + event.ResultData.EventError.Message
	}
	if event.ResultData.Problem != nil && event.ResultData.Problem.Details != "" {
		return ": " + event.ResultData.Problem.Details
	}
	return ""
}

func (a *PatronRequestActionService) handleBorrowingAction(ctx common.ExtendedContext, action pr_db.PatronRequestAction, pr pr_db.PatronRequest, illRequest iso18626.Request, actionCustomData map[string]any, eventID string) actionExecutionResult {
	if !pr.RequesterSymbol.Valid {
		status, result := logActionErrorAndReturnResult(ctx, "missing requester symbol", nil)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	var params actionParams
	err := common.MapToStruct(actionCustomData, &params)
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "failed to unmarshal action parameters", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	if action == BorrowerActionRerequest && params.Noop {
		return actionExecutionResult{status: events.EventStatusSuccess, pr: pr}
	}
	lmsAdapter, err := a.createRequesterLmsAdapter(ctx, eventID, pr)
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "failed to create LMS adapter", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	switch action {
	case BorrowerActionRenew:
		status, result, err := a.messageSender.sendRequestingAgencyMessage(ctx, eventID, pr, iso18626.TypeActionRenew, params.Note)
		return actionResultFromIllSend(ctx, status, result, err, pr)
	case BorrowerActionValidatePatron:
		return a.validatePatronBorrowingRequest(ctx, pr, lmsAdapter, illRequest)
	case BorrowerActionUpdateMetadata:
		return a.updateMetadataBorrowingRequest(ctx, pr, illRequest)
	case BorrowerActionSendRequest:
		illRequest, err = a.applyPickupLocationAddress(ctx, pr, illRequest)
		if err != nil {
			status, result := logActionErrorAndReturnResult(ctx, "failed to resolve pickup location address", err)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		illRequest, err = a.applyDeliveryEmail(ctx, pr, illRequest)
		if err != nil {
			status, result := logActionErrorAndReturnResult(ctx, "failed to resolve delivery email", err)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		status, result, err := a.messageSender.sendBorrowingRequest(ctx, eventID, pr, illRequest)
		return actionResultFromIllSend(ctx, status, result, err, pr)
	case BorrowerActionReceive:
		return a.receiveBorrowingRequest(ctx, eventID, pr, lmsAdapter, illRequest)
	case BorrowerActionCheckOut:
		return a.checkoutBorrowingRequest(ctx, pr, lmsAdapter, illRequest)
	case BorrowerActionCheckIn:
		return a.checkinBorrowingRequest(ctx, pr, lmsAdapter, illRequest)
	case BorrowerActionShipReturn:
		return a.shipReturnBorrowingRequest(ctx, eventID, pr, lmsAdapter, illRequest)
	case BorrowerActionCancelRequest:
		return a.cancelBorrowingRequest(ctx, eventID, pr, params)
	case BorrowerActionAcceptCondition:
		return a.acceptConditionBorrowingRequest(ctx, eventID, pr)
	case BorrowerActionRejectCondition:
		return a.rejectConditionBorrowingRequest(ctx, eventID, pr)
	case BorrowerActionAcceptRetry:
		return a.createSuccessorBorrowingRequest(ctx, pr, true)
	case BorrowerActionRerequest:
		return a.createSuccessorBorrowingRequest(ctx, pr, false)
	case BorrowerActionSendNotification:
		return a.sendNotificationBorrowingRequest(ctx, pr, params)
	case BorrowerActionCancelLocalSupply:
		return withLocalSupplyAuditEvent(a.cancelLocalBorrowingRequest(ctx, eventID, pr), LocalSupplyCancelled)
	case BorrowerActionCannotSupplyLocally:
		return withLocalSupplyAuditEvent(a.cannotSupplyLocallyBorrowingRequest(ctx, eventID, pr, params), LocalSupplyUnfilled)
	case BorrowerActionFillLocally:
		return withLocalSupplyAuditEvent(a.fillLocallyBorrowingRequest(ctx, eventID, pr, lmsAdapter, params), LocalSupplyCompleted)
	case BorrowerActionSupplyDocument:
		return withLocalSupplyAuditEvent(a.supplyDocumentRequest(ctx, eventID, pr, params), LocalSupplyCompleted)
	default:
		status, result := logActionErrorAndReturnResult(ctx, "borrower action "+string(action)+" is not implemented yet", errors.New("invalid action"))
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
}

func (a *PatronRequestActionService) createRequesterLmsAdapter(ctx common.ExtendedContext, eventID string, pr pr_db.PatronRequest) (lms.LmsAdapter, error) {
	lmsAdapter, err := a.lmsCreator.GetAdapter(ctx, pr.RequesterSymbol.String)
	if err != nil {
		return nil, err
	}
	lmsAdapter.SetLogFunc(func(outgoing map[string]any, incoming map[string]any, err error) {
		status := lmsNoticeStatus(err)
		var customData = make(map[string]any)
		customData["lmsOutgoingMessage"] = outgoing
		customData["lmsIncomingMessage"] = incoming
		eventData := events.EventData{CustomData: customData}
		_, createErr := a.eventBus.CreateNoticeWithParent(pr.ID, events.EventNameLmsRequesterMessage, eventData, status, events.EventDomainPatronRequest, &eventID, events.SignalConsumers)
		if createErr != nil {
			ctx.Logger().Error("failed to create LMS log event", "error", createErr)
		}
	})
	return lmsAdapter, nil
}

func (a *PatronRequestActionService) handleLenderAction(ctx common.ExtendedContext, action pr_db.PatronRequestAction, pr pr_db.PatronRequest, illRequest iso18626.Request, actionCustomData map[string]any, eventID string) actionExecutionResult {
	if !pr.SupplierSymbol.Valid {
		status, result := logActionErrorAndReturnResult(ctx, "missing supplier symbol", nil)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	lmsAdapter, err := a.lmsCreator.GetAdapter(ctx, pr.SupplierSymbol.String)
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "failed to create LMS adapter", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	lmsAdapter.SetLogFunc(func(outgoing map[string]any, incoming map[string]any, err error) {
		status := lmsNoticeStatus(err)
		customData := map[string]any{
			"lmsOutgoingMessage": outgoing,
			"lmsIncomingMessage": incoming,
		}
		eventData := events.EventData{CustomData: customData}
		_, createErr := a.eventBus.CreateNoticeWithParent(pr.ID, events.EventNameLmsSupplierMessage, eventData, status, events.EventDomainPatronRequest, &eventID, events.SignalConsumers)
		if createErr != nil {
			ctx.Logger().Error("failed to create LMS log event", "error", createErr)
		}
	})

	var params actionParams
	err = common.MapToStruct(actionCustomData, &params)
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "failed to unmarshal action parameters", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}

	switch action {
	case LenderActionRecall:
		return a.recallLenderRequest(ctx, eventID, pr, params)
	case LenderActionOverdue:
		return a.overdueLenderRequest(ctx, eventID, pr)
	case LenderActionAcceptRenewal, LenderActionRejectRenewal:
		return a.renewalLenderRequest(ctx, eventID, pr, params, action == LenderActionAcceptRenewal)
	case LenderActionShip:
		return a.shipLenderRequest(ctx, eventID, pr, lmsAdapter, illRequest, params)
	case LenderActionValidatePatron:
		return a.validatePatronLenderRequest(ctx, pr, lmsAdapter)
	case LenderActionRequestItem:
		return a.requestItemLenderRequest(ctx, pr, lmsAdapter, illRequest)
	case LenderActionWillSupply:
		return a.willSupplyLenderRequest(ctx, eventID, pr, params)
	case LenderActionRejectCancel:
		return a.rejectCancelLenderRequest(ctx, eventID, pr)
	case LenderActionCannotSupply:
		return a.cannotSupplyLenderRequest(ctx, eventID, pr, lmsAdapter, illRequest, params)
	case LenderActionAddCondition:
		return a.addConditionsLenderRequest(ctx, eventID, pr, params)
	case LenderActionAddItem:
		return a.addItemLenderRequest(ctx, pr, params)
	case LenderActionRemoveItem:
		return a.removeItemLenderRequest(ctx, pr, params, lmsAdapter)
	case LenderActionSupplyDocument:
		return a.supplyDocumentRequest(ctx, eventID, pr, params)
	case LenderActionMarkReceived:
		return a.markReceivedLenderRequest(ctx, eventID, pr, lmsAdapter)
	case LenderActionAcceptCancel:
		return a.acceptCancelLenderRequest(ctx, eventID, pr, lmsAdapter, illRequest)
	case LenderActionAskRetry:
		return a.askRetryLenderRequest(ctx, eventID, pr, lmsAdapter, illRequest, params)
	case LenderActionSendNotification:
		return a.sendNotificationLenderRequest(ctx, pr, params)
	default:
		status, result := logActionErrorAndReturnResult(ctx, "lender action "+string(action)+" is not implemented yet", errors.New("invalid action"))
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
}

func (a *PatronRequestActionService) validatePatronBorrowingRequest(ctx common.ExtendedContext, pr pr_db.PatronRequest, lmsAdapter lms.LmsAdapter, illRequest iso18626.Request) actionExecutionResult {
	patron := ""
	if pr.Patron.Valid {
		patron = pr.Patron.String
	}
	lookupResult, err := lmsAdapter.LookupUser(patron, lms.LookupUserOptions{
		ValidatePatronProfile: true,
		IncludePatronInfo:     true,
	})
	if err != nil {
		var ncipErr *ncipclient.NcipError
		if errors.As(err, &ncipErr) {
			problemType := ncipErr.Problem.ProblemType.Text
			if problemType == "" {
				problemType = "LMS LookupUser failed"
			}
			problemDetails := ncipErr.Problem.ProblemDetail
			if problemDetails == "" {
				problemDetails = ncipErr.Error()
			}
			status, result := events.LogProblemAndReturnResult(ctx, problemType, problemDetails, nil)
			result.ActionResult = &events.ActionResult{Outcome: ActionOutcomeReview}
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		var ncip1Err *ncipclientv1.Error
		if errors.As(err, &ncip1Err) {
			status, result := events.LogProblemAndReturnResult(ctx, "LMS LookupUser rejected", ncip1Err.Error(), nil)
			result.ActionResult = &events.ActionResult{Outcome: ActionOutcomeReview}
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		var ineligibleErr *lms.PatronProfileIneligibleError
		if errors.As(err, &ineligibleErr) {
			status, result := events.LogProblemAndReturnResult(ctx, "Patron profile ineligible", ineligibleErr.Error(), nil)
			result.ActionResult = &events.ActionResult{Outcome: ActionOutcomeReview}
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		status, result := logActionErrorAndReturnResult(ctx, "LMS LookupUser failed", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	// change patron to canonical user id
	// perhaps it would be better to have both original and canonical id stored?
	pr.Patron = pgtype.Text{String: lookupResult.UserID, Valid: true}
	pr.IllRequest = enrichPatronInfo(illRequest, lookupResult)

	return actionExecutionResult{status: events.EventStatusSuccess, pr: pr}
}

func enrichPatronInfo(illRequest iso18626.Request, lookupResult lms.LookupUserResult) iso18626.Request {
	givenName := strings.TrimSpace(lookupResult.GivenName)
	surname := strings.TrimSpace(lookupResult.Surname)
	hasEmail := false
	for _, emailAddress := range lookupResult.EmailAddresses {
		if strings.TrimSpace(emailAddress) != "" {
			hasEmail = true
			break
		}
	}
	if givenName == "" && surname == "" && !hasEmail {
		return illRequest
	}
	if illRequest.PatronInfo == nil {
		illRequest.PatronInfo = &iso18626.PatronInfo{}
	}
	if strings.TrimSpace(illRequest.PatronInfo.GivenName) == "" {
		illRequest.PatronInfo.GivenName = givenName
	}
	if strings.TrimSpace(illRequest.PatronInfo.Surname) == "" {
		illRequest.PatronInfo.Surname = surname
	}

	for _, address := range illRequest.PatronInfo.Address {
		if address.ElectronicAddress != nil &&
			address.ElectronicAddress.ElectronicAddressType.Text == string(iso18626.ElectronicAddressTypeEmail) &&
			strings.TrimSpace(address.ElectronicAddress.ElectronicAddressData) != "" {
			return illRequest
		}
	}
	for _, emailAddress := range lookupResult.EmailAddresses {
		if emailAddress = strings.TrimSpace(emailAddress); emailAddress != "" {
			illRequest.PatronInfo.Address = append(illRequest.PatronInfo.Address, iso18626.Address{
				ElectronicAddress: &iso18626.ElectronicAddress{
					ElectronicAddressType: iso18626.TypeSchemeValuePair{Text: string(iso18626.ElectronicAddressTypeEmail)},
					ElectronicAddressData: emailAddress,
				},
			})
		}
	}
	return illRequest
}

// requesterPeer returns the cached peer for the request's requester symbol.
func (a *PatronRequestActionService) requesterPeer(ctx common.ExtendedContext, pr pr_db.PatronRequest) (ill_db.Peer, error) {
	peers, _, err := a.illRepo.GetCachedPeersBySymbols(ctx, []string{pr.RequesterSymbol.String}, a.directoryLookupAdapter)
	if err != nil {
		return ill_db.Peer{}, err
	}
	if len(peers) == 0 {
		return ill_db.Peer{}, fmt.Errorf("no peer found for requester symbol %q", pr.RequesterSymbol.String)
	}
	if len(peers) > 1 {
		ctx.Logger().Warn("multiple peers found for requester symbol, using first peer", "symbol", pr.RequesterSymbol.String, "peerCount", len(peers))
	}
	return peers[0], nil
}

func (a *PatronRequestActionService) updateMetadataBorrowingRequest(ctx common.ExtendedContext, pr pr_db.PatronRequest, illRequest iso18626.Request) actionExecutionResult {
	requesterPeer, peerErr := a.requesterPeer(ctx, pr)
	if peerErr != nil {
		status, result := logActionErrorAndReturnResult(ctx, "failed to get requester peer", peerErr)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	var decisionDetails []actionDecisionDetailMetadataUpdate
	if requesterPeer.Vendor == string(dirapi.CrossLink) {
		detail, err := a.metadataUpdateWithDetails(ctx, &illRequest, requesterPeer)
		if err != nil {
			status, result := logActionErrorAndReturnResult(ctx, "metadata update failed", err)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		if detail != nil {
			decisionDetails = append(decisionDetails, *detail)
		}
	}

	pr.IllRequest = illRequest

	res := actionExecutionResult{status: events.EventStatusSuccess, pr: pr}
	if len(decisionDetails) > 0 || illRequest.BibliographicInfo.SupplierUniqueRecordId == "" {
		res.result = &events.EventResult{}
		if len(decisionDetails) > 0 {
			res.result.CustomData = map[string]any{"decisionDetails": decisionDetails}
		}
	}
	if illRequest.BibliographicInfo.SupplierUniqueRecordId == "" {
		res.result.ActionResult = &events.ActionResult{Outcome: ActionOutcomeReview}
	}
	return res
}

func (a *PatronRequestActionService) metadataUpdate(ctx common.ExtendedContext, illRequest *iso18626.Request, requesterPeer ill_db.Peer) error {
	_, err := a.metadataUpdateWithDetails(ctx, illRequest, requesterPeer)
	return err
}

func (a *PatronRequestActionService) metadataUpdateWithDetails(ctx common.ExtendedContext, illRequest *iso18626.Request, requesterPeer ill_db.Peer) (*actionDecisionDetailMetadataUpdate, error) {
	if a.lookupAdapterFactory == nil {
		return nil, nil
	}
	lookupAdapter, configPeer, err := a.lookupAdapterFactory.GetAdapterRequester(ctx, requesterPeer)
	if err != nil {
		return nil, fmt.Errorf("failed to get lookup adapter: %w", err)
	}
	if lookupAdapter == nil {
		return nil, nil
	}

	mode := dirapi.None
	if configPeer.CatalogConfig != nil && configPeer.CatalogConfig.MetadataUpdateMode != nil {
		mode = *configPeer.CatalogConfig.MetadataUpdateMode
	}
	if mode == dirapi.None {
		return nil, nil
	}
	lookupParams := catalog.LookupParamsFromBibliographicInfo(illRequest.BibliographicInfo, illRequest.ServiceInfo, illRequest.PublicationInfo)
	detail := &actionDecisionDetailMetadataUpdate{
		Type:          "metadata-update",
		Mode:          string(mode),
		EffectiveMode: string(effectiveMetadataUpdateMode(mode, lookupParams)),
		LookupParams:  lookupParams,
		Source:        metadataUpdateSource(configPeer),
	}

	lookupResult, err := catalog.LookupContext(ctx, lookupAdapter, lookupParams)
	if sourced, ok := lookupResult.(catalog.SourcedLookupResult); ok {
		detail.Source.ConfigurationSource = sourced.ConfigurationSource()
	}
	if err != nil {
		if errors.Is(err, catalog.ErrMissingLookupParameters) {
			detail.Outcome = "skipped"
			detail.Reason = "missing-lookup-parameters"
			return detail, nil
		}
		return nil, fmt.Errorf("failed to perform lookup for patron request: %w", err)
	}
	metadata, err := lookupResult.GetMetadata()
	if err != nil {
		return nil, fmt.Errorf("failed to get metadata for patron request: %w", err)
	}
	before := cloneBibliographicInfo(illRequest.BibliographicInfo)
	err = catalog.MetadataRequestUpdate(&illRequest.BibliographicInfo, metadata, lookupParams, mode)
	if err != nil {
		return nil, err
	}
	changes := metadataUpdateChanges(before, illRequest.BibliographicInfo)
	detail.Outcome = metadataUpdateOutcome(changes)
	detail.Changes = changes
	return detail, nil
}

func cloneBibliographicInfo(info iso18626.BibliographicInfo) iso18626.BibliographicInfo {
	info.BibliographicItemId = append([]iso18626.BibliographicItemId(nil), info.BibliographicItemId...)
	return info
}

func effectiveMetadataUpdateMode(mode dirapi.MetadataUpdateMode, params catalog.LookupParams) dirapi.MetadataUpdateMode {
	if mode != dirapi.Auto {
		return mode
	}
	if params.Identifier != "" {
		return dirapi.Replace
	}
	return dirapi.Merge
}

func metadataUpdateOutcome(changes []actionDecisionDetailMetadataChange) string {
	if len(changes) == 0 {
		return "unchanged"
	}
	return "updated"
}

func metadataUpdateSource(configPeer dirapi.Entry) actionDecisionDetailMetadataSource {
	source := actionDecisionDetailMetadataSource{}
	if configPeer.Id != nil {
		source.ConfigurationPeerID = configPeer.Id.String()
	}
	if configPeer.CatalogConfig != nil {
		switch {
		case configPeer.CatalogConfig.Sru != nil:
			source.AdapterType = "sru"
		case configPeer.CatalogConfig.Zoom != nil:
			source.AdapterType = "zoom"
		}
	}
	return source
}

func metadataUpdateChanges(before iso18626.BibliographicInfo, after iso18626.BibliographicInfo) []actionDecisionDetailMetadataChange {
	changes := make([]actionDecisionDetailMetadataChange, 0)
	addMetadataStringChange := func(field string, previousValue string, newValue string) {
		if previousValue == newValue {
			return
		}
		changes = append(changes, actionDecisionDetailMetadataChange{
			Field:         field,
			PreviousValue: previousValue,
			NewValue:      newValue,
		})
	}
	addMetadataStringChange("title", before.Title, after.Title)
	addMetadataStringChange("subtitle", before.Subtitle, after.Subtitle)
	addMetadataStringChange("author", before.Author, after.Author)
	addMetadataStringChange("supplierUniqueRecordId", before.SupplierUniqueRecordId, after.SupplierUniqueRecordId)
	addMetadataStringChange("edition", before.Edition, after.Edition)
	addMetadataStringChange("isbn", bibliographicItemValue(before.BibliographicItemId, "ISBN"), bibliographicItemValue(after.BibliographicItemId, "ISBN"))
	addMetadataStringChange("issn", bibliographicItemValue(before.BibliographicItemId, "ISSN"), bibliographicItemValue(after.BibliographicItemId, "ISSN"))
	return changes
}

func bibliographicItemValue(items []iso18626.BibliographicItemId, code string) string {
	for _, id := range items {
		if strings.TrimSpace(id.BibliographicItemIdentifierCode.Text) == code {
			return id.BibliographicItemIdentifier
		}
	}
	return ""
}

func deepCopyISO18626Request(request iso18626.Request) (iso18626.Request, error) {
	requestJSON, err := json.Marshal(request)
	if err != nil {
		return iso18626.Request{}, err
	}
	var clone iso18626.Request
	if err = json.Unmarshal(requestJSON, &clone); err != nil {
		return iso18626.Request{}, err
	}
	return clone, nil
}

func lmsItemID(item pr_db.Item) string {
	if item.LmsItemID.Valid && strings.TrimSpace(item.LmsItemID.String) != "" {
		return item.LmsItemID.String
	}
	return item.Barcode
}

func (a *PatronRequestActionService) receiveBorrowingRequest(ctx common.ExtendedContext, parentEventID string, pr pr_db.PatronRequest, lmsAdapter lms.LmsAdapter, illRequest iso18626.Request) actionExecutionResult {
	patron := ""
	if pr.Patron.Valid {
		patron = pr.Patron.String
	}
	items, err := a.getItems(ctx, pr)
	if err != nil {
		if !errors.Is(err, errNoItemsFound) {
			status, result := logActionErrorAndReturnResult(ctx, "receiveBorrowingRequest failed to get items by PR ID", err)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		ctx.Logger().Warn("creating requester item omitted from Loaned message", "pr_id", pr.ID)
		item, saveErr := ensureFallbackRequesterItem(ctx, a.prRepo, pr)
		if saveErr != nil {
			status, result := logActionErrorAndReturnResult(ctx, "receiveBorrowingRequest failed to create fallback item", saveErr)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		items = []pr_db.Item{item}
	}
	var pickupLocation string
	pickupResolved := false
	for _, item := range items {
		if item.LmsRequestID.Valid && strings.TrimSpace(item.LmsRequestID.String) != "" {
			continue
		}
		if !pickupResolved {
			pickupLocation, err = a.requesterPickupCode(ctx, pr, lmsAdapter, lmsAdapter.AcceptItemUsesPickupLocation())
			if err != nil {
				status, result := logActionErrorAndReturnResult(ctx, "Pickup location lookup failed", err)
				return actionExecutionResult{status: status, result: result, pr: pr}
			}
			pickupResolved = true
		}
		callNumber := ""
		if item.CallNumber.Valid {
			callNumber = item.CallNumber.String
		}
		title := ""
		if item.Title.Valid {
			title = item.Title.String
		}
		itemId := item.Barcode // requester bar code
		author := pr.IllRequest.BibliographicInfo.Author
		isbn := ""
		requestedAction := "Hold For Pickup"
		// Persist the same identifier sent to the requester LMS after acceptance.
		requestID := pr.ID
		accepted, err := lmsAdapter.AcceptItem(itemId, requestID, patron, author, title, isbn, callNumber, pickupLocation, requestedAction)
		if err != nil {
			status, result := logActionErrorAndReturnResult(ctx, "LMS AcceptItem failed", err)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		if accepted == nil {
			continue
		}
		itemId = accepted.ItemID
		// Commit the acceptance and retry identifiers together, after the LMS call.
		err = a.prRepo.WithTxFunc(ctx, func(repo pr_db.PrRepo) error {
			if err := repo.SetItemLmsStatus(ctx, pr_db.SetItemLmsStatusParams{ID: item.ID, LmsStatus: pr_db.LmsStatusAccepted, LmsDueDate: item.LmsDueDate}); err != nil {
				return err
			}
			return repo.SetItemLmsRequestID(ctx, pr_db.SetItemLmsRequestIDParams{
				ID: item.ID, LmsRequestID: getDbText(requestID), LmsItemID: getDbText(itemId),
			})
		})
		if err != nil {
			if deleted, deleteErr := a.deleteRequesterLmsItem(pr.ID, parentEventID, itemId, lmsAdapter); deleteErr != nil {
				err = errors.Join(err, fmt.Errorf("LMS DeleteItem compensation failed: %w", deleteErr))
			} else if statusErr := a.recordItemLmsStatus(ctx, item, pr_db.LmsStatusDeleted, deleted, nil); statusErr != nil {
				err = errors.Join(err, fmt.Errorf("failed to record LMS DeleteItem compensation: %w", statusErr))
			}
			status, result := logActionErrorAndReturnResult(ctx, "failed to record LMS AcceptItem", err)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
	}
	status, result, err := a.messageSender.sendRequestingAgencyMessage(ctx, parentEventID, pr, iso18626.TypeActionReceived, "")
	return actionResultFromIllSend(ctx, status, result, err, pr)
}

func (a *PatronRequestActionService) checkoutBorrowingRequest(ctx common.ExtendedContext, pr pr_db.PatronRequest, lmsAdapter lms.LmsAdapter, illRequest iso18626.Request) actionExecutionResult {
	patron := ""
	if pr.Patron.Valid {
		patron = pr.Patron.String
	}
	items, err := a.getItems(ctx, pr)
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "checkoutBorrowingRequest failed to get items by PR ID", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	for _, item := range items {
		itemId := lmsItemID(item)
		borrowerBarcode := patron
		checkedOutItem, err := lmsAdapter.CheckOutItem(pr.ID, itemId, borrowerBarcode, "")
		if err != nil {
			status, result := logActionErrorAndReturnResult(ctx, "LMS CheckOutItem failed", err)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		if err = a.recordItemLmsStatus(ctx, item, pr_db.LmsStatusCheckedOut, checkedOutItem != nil, nil); err != nil {
			return loanActionError(ctx, pr, err)
		}
	}
	return actionExecutionResult{status: events.EventStatusSuccess, pr: pr}
}

func (a *PatronRequestActionService) checkinBorrowingRequest(ctx common.ExtendedContext, pr pr_db.PatronRequest, lmsAdapter lms.LmsAdapter, illRequest iso18626.Request) actionExecutionResult {
	items, err := a.getItems(ctx, pr)
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "checkinBorrowingRequest failed to get items by PR ID", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	for _, item := range items {
		itemId := lmsItemID(item)
		performed, err := lmsAdapter.CheckInItem(itemId)
		if err != nil {
			status, result := logActionErrorAndReturnResult(ctx, "LMS CheckInItem failed", err)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		if err = a.recordItemLmsStatus(ctx, item, pr_db.LmsStatusCheckedIn, performed, nil); err != nil {
			return loanActionError(ctx, pr, err)
		}
	}
	return actionExecutionResult{status: events.EventStatusSuccess, pr: pr}
}

// deleteRequesterLmsItem records unsupported cleanup without confirming deletion.
// Transport and protocol failures from supported services still block progress.
func (a *PatronRequestActionService) deleteRequesterLmsItem(prID, parentEventID, itemID string, adapter lms.LmsAdapter) (bool, error) {
	performed, err := adapter.DeleteItem(itemID)
	if !errors.Is(err, lms.ErrDeleteItemUnsupported) {
		return performed, err
	}
	data := events.EventData{CustomData: map[string]any{
		"operation": "DeleteItem", "outcome": "skipped", "reason": "unsupported", "itemId": itemID,
	}}
	_, err = a.eventBus.CreateNoticeWithParent(prID, events.EventNameLmsRequesterMessage, data, events.EventStatusProblem, events.EventDomainPatronRequest, &parentEventID, events.SignalConsumers)
	if err != nil {
		return false, fmt.Errorf("failed to record skipped LMS cleanup: %w", err)
	}
	return false, nil
}

func (a *PatronRequestActionService) shipReturnBorrowingRequest(ctx common.ExtendedContext, parentEventID string, pr pr_db.PatronRequest, lmsAdapter lms.LmsAdapter, illRequest iso18626.Request) actionExecutionResult {
	items, err := a.getItems(ctx, pr)
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "shipReturnBorrowingRequest failed to get items by PR ID", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	for _, item := range items {
		if !item.LmsRequestID.Valid || strings.TrimSpace(item.LmsRequestID.String) == "" {
			continue
		}
		itemId := lmsItemID(item)
		performed, err := a.deleteRequesterLmsItem(pr.ID, parentEventID, itemId, lmsAdapter)
		if err != nil {
			status, result := logActionErrorAndReturnResult(ctx, "LMS DeleteItem failed", err)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		if err = a.recordItemLmsStatus(ctx, item, pr_db.LmsStatusDeleted, performed, nil); err != nil {
			return loanActionError(ctx, pr, err)
		}
		if !performed {
			continue
		}
		err = a.prRepo.SetItemLmsRequestID(ctx, pr_db.SetItemLmsRequestIDParams{
			ID:           item.ID,
			LmsRequestID: pgtype.Text{},
		})
		if err != nil {
			status, result := logActionErrorAndReturnResult(ctx, "failed to record requester LMS item deletion", err)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
	}
	status, result, err := a.messageSender.sendRequestingAgencyMessage(ctx, parentEventID, pr, iso18626.TypeActionShippedReturn, "")
	return actionResultFromIllSend(ctx, status, result, err, pr)
}

func (a *PatronRequestActionService) cancelBorrowingRequest(ctx common.ExtendedContext, parentEventID string, pr pr_db.PatronRequest, params actionParams) actionExecutionResult {
	// The broker treats a cancel addressed directly to the selected supplier as a
	// rota continuation, so terminal cancellation must use the configured broker target.
	status, result, err := a.messageSender.sendRequestingAgencyMessageTo(ctx, parentEventID, pr, iso18626.TypeActionCancel, params.Note, configuredBrokerSymbol)
	execResult := actionResultFromIllSend(ctx, status, result, err, pr)
	if execResult.status == events.EventStatusSuccess {
		// Suppliers need not echo the reason in their response. Save it on the
		// originating request through the existing action finalization transaction.
		reason, remainder := common.ExtractCancellationReason(params.Note)
		if reason != "" {
			execResult.pr.CancellationReason = getDbText(reason)
		}
		a.saveSentReasonNotification(ctx, pr, pr.RequesterSymbol.String, pr.SupplierSymbol.String,
			pr_db.NotificationKindCancellationReason, reason, strings.TrimSpace(shim.StripReShareConditionMarkers(remainder)))
	}
	return execResult
}

func (a *PatronRequestActionService) acceptConditionBorrowingRequest(ctx common.ExtendedContext, parentEventID string, pr pr_db.PatronRequest) actionExecutionResult {
	status, result, err := a.messageSender.sendRequestingAgencyMessage(ctx, parentEventID, pr, iso18626.TypeActionNotification, shim.RESHARE_LOAN_CONDITION_AGREE)
	execResult := actionResultFromIllSend(ctx, status, result, err, pr)
	if execResult.status != events.EventStatusSuccess {
		return execResult
	}
	if err := a.prRepo.MarkConditionNotificationsReceipt(ctx, pr_db.MarkConditionNotificationsReceiptParams{
		Receipt:   string(pr_db.NotificationAccepted),
		PrID:      pr.ID,
		Direction: string(pr_db.NotificationDirectionReceived),
	}); err != nil {
		ctx.Logger().Error("failed to mark condition notifications accepted", "pr_id", pr.ID, "error", err)
	}
	return execResult
}

func (a *PatronRequestActionService) rejectConditionBorrowingRequest(ctx common.ExtendedContext, parentEventID string, pr pr_db.PatronRequest) actionExecutionResult {
	status, result, err := a.messageSender.sendRequestingAgencyMessage(ctx, parentEventID, pr, iso18626.TypeActionCancel, shim.RESHARE_LOAN_CONDITION_REJECT)
	execResult := actionResultFromIllSend(ctx, status, result, err, pr)
	if execResult.status != events.EventStatusSuccess {
		return execResult
	}
	if err := a.prRepo.MarkConditionNotificationsReceipt(ctx, pr_db.MarkConditionNotificationsReceiptParams{
		Receipt:   string(pr_db.NotificationRejected),
		PrID:      pr.ID,
		Direction: string(pr_db.NotificationDirectionReceived),
	}); err != nil {
		ctx.Logger().Error("failed to mark condition notifications rejected", "pr_id", pr.ID, "error", err)
	}
	return execResult
}

// RequestIdPrefix returns the prefix for request IDs generated for a requester:
// its Directory illConfig.requestIdPrefix when set, otherwise the value part of
// requesterSymbol. Directory lookup failures fall back to the symbol value, so
// generating an ID never depends on Directory being available. An error means
// requesterSymbol is malformed.
func (a *PatronRequestActionService) RequestIdPrefix(ctx common.ExtendedContext, requesterSymbol string) (string, error) {
	_, symbolValue, err := common.SplitSymbol(requesterSymbol)
	if err != nil {
		return "", err
	}
	prefix, err := a.LookupRequestIdPrefix(ctx, requesterSymbol)
	if err != nil {
		ctx.Logger().Warn("failed to get requester peer for request ID prefix, using symbol", "requesterSymbol", requesterSymbol, "error", err)
		return symbolValue, nil
	}
	return prefix, nil
}

// LookupRequestIdPrefix returns the prefix that RequestIdPrefix returns while
// Directory is available, but returns an error instead of falling back when the
// requester's Directory entry cannot be read. A requester that Directory does
// not know uses the value part of requesterSymbol, as RequestIdPrefix does.
// Callers that must not guess the prefix, such as an import reserving request
// IDs, use it.
func (a *PatronRequestActionService) LookupRequestIdPrefix(ctx common.ExtendedContext, requesterSymbol string) (string, error) {
	_, symbolValue, err := common.SplitSymbol(requesterSymbol)
	if err != nil {
		return "", err
	}
	peers, _, err := a.illRepo.GetCachedPeersBySymbols(ctx, []string{requesterSymbol}, a.directoryLookupAdapter)
	if err != nil && !errors.Is(err, ill_db.ErrDirectoryEntryNotFound) {
		return "", fmt.Errorf("look up requester %q: %w", requesterSymbol, err)
	}
	if len(peers) == 0 {
		ctx.Logger().Warn("no requester peer found for request ID prefix, using symbol", "requesterSymbol", requesterSymbol)
		return symbolValue, nil
	}
	return common.IllConfigString(peers[0].CustomData, symbolValue, func(c dirapi.IllConfig) *string {
		if c.RequestIdPrefix == nil || *c.RequestIdPrefix == "" {
			return nil
		}
		return c.RequestIdPrefix
	}), nil
}

func (a *PatronRequestActionService) createSuccessorBorrowingRequest(ctx common.ExtendedContext, pr pr_db.PatronRequest, retry bool) actionExecutionResult {
	if pr.NextReqID.Valid {
		status, result := logActionErrorAndReturnResult(ctx, "request already has a successor", nil)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	successorPr := pr_db.PatronRequest{}
	successorPr.Side = pr.Side
	successorPr.RequesterSymbol = pr.RequesterSymbol
	successorPr.RequesterPickupLocationID = pr.RequesterPickupLocationID
	if retry {
		successorPr.SupplierSymbol = pr.SupplierSymbol
	}
	successorPr.Patron = pr.Patron
	successorPr.Tenant = pr.Tenant
	var err error
	successorPr.IllRequest, err = deepCopyISO18626Request(pr.IllRequest)
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "failed to clone IllRequest for successor request", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	prefix, err := a.RequestIdPrefix(ctx, pr.RequesterSymbol.String)
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "invalid requester symbol for successor request", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	successorPr.ID, err = a.prRepo.GetNextHrid(ctx, prefix)
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "failed to generate requester HRID for successor request", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	successorPr.RequesterReqID = getDbTextPtr(&successorPr.ID)
	successorPr.CreatedAt = pgtype.Timestamp{Valid: true, Time: time.Now()}
	successorPr.IllRequest.Header.RequestingAgencyRequestId = successorPr.ID
	if successorPr.IllRequest.ServiceInfo == nil {
		// Legacy requests without service info use the loan workflow.
		successorPr.IllRequest.ServiceInfo = &iso18626.ServiceInfo{ServiceType: iso18626.TypeServiceTypeLoan}
	}
	requestType := iso18626.TypeRequestTypeNew
	successorPr.IllRequest.ServiceInfo.RequestingAgencyPreviousRequestId = pr.ID
	if retry {
		requestType = iso18626.TypeRequestTypeRetry
	} else {
		successorPr.IllRequest.Header.SupplyingAgencyRequestId = ""
	}
	successorPr.IllRequest.ServiceInfo.RequestType = &requestType
	actionMapping, err := a.actionMappingService.ForRequest(ctx, successorPr)
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "failed to load state model for successor request", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	borrowerInitialState, ok := actionMapping.GetInitialState(SideBorrowing)
	if !ok {
		status, result := logActionErrorAndReturnResult(ctx, "no initial state defined for borrower side", errors.New("invalid state model"))
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	successorPr.State = borrowerInitialState
	successorPr.TerminalState = actionMapping.IsTerminalState(successorPr)
	successorPr.IllRequest.Header.Timestamp = utils.XSDDateTime{Time: successorPr.CreatedAt.Time}
	successorPr.PrevReqID = getDbTextPtr(&pr.ID)
	successorPr.Language = pr.Language
	successorPr.Items = []pr_db.PrItem{}
	successorPr.RetryBibInfo = nil
	successorPr.StateModel = pr.StateModel
	if retry && pr.RetryBibInfo != nil {
		// only take selected fields from retry bib info to allow for corrections without affecting other fields
		if pr.RetryBibInfo.SupplierUniqueRecordId != "" {
			successorPr.IllRequest.BibliographicInfo.SupplierUniqueRecordId = pr.RetryBibInfo.SupplierUniqueRecordId
		}
		if pr.RetryBibInfo.Title != "" {
			successorPr.IllRequest.BibliographicInfo.Title = pr.RetryBibInfo.Title
		}
		if pr.RetryBibInfo.Author != "" {
			successorPr.IllRequest.BibliographicInfo.Author = pr.RetryBibInfo.Author
		}
	}
	pr.NextReqID = getDbTextPtr(&successorPr.ID)
	return actionExecutionResult{status: events.EventStatusSuccess, pr: pr, successorPr: successorPr}
}

func (a *PatronRequestActionService) sendNotificationBorrowingRequest(ctx common.ExtendedContext, pr pr_db.PatronRequest, params actionParams) actionExecutionResult {
	if !a.emailService.IsReadyToSend() {
		return logNotificationProblem(ctx, pr, "email service is not ready to send", nil)
	}
	return a.sendEmailNotification(ctx, pr, params, pr.RequesterSymbol.String)
}

func (a *PatronRequestActionService) cancelLocalBorrowingRequest(ctx common.ExtendedContext, parentEventID string, pr pr_db.PatronRequest) actionExecutionResult {
	sendStatus, sendResult, sendErr := a.messageSender.sendSupplyingAgencyMessage(ctx, parentEventID, pr,
		iso18626.MessageInfo{
			ReasonForMessage: iso18626.TypeReasonForMessageStatusChange,
		},
		iso18626.StatusInfo{Status: iso18626.TypeStatusCancelled},
		nil)
	return actionResultFromIllSend(ctx, sendStatus, sendResult, sendErr, pr)
}

func (a *PatronRequestActionService) cannotSupplyLocallyBorrowingRequest(ctx common.ExtendedContext, parentEventID string, pr pr_db.PatronRequest, params actionParams) actionExecutionResult {
	var reasonUnfilled *iso18626.TypeSchemeValuePair
	if params.ReasonUnfilled != "" {
		reasonUnfilled = &iso18626.TypeSchemeValuePair{Text: params.ReasonUnfilled}
	}
	sendStatus, sendResult, sendErr := a.messageSender.sendSupplyingAgencyMessage(ctx, parentEventID, pr,
		iso18626.MessageInfo{
			ReasonForMessage: iso18626.TypeReasonForMessageStatusChange,
			Note:             params.Note,
			ReasonUnfilled:   reasonUnfilled,
		},
		iso18626.StatusInfo{Status: iso18626.TypeStatusUnfilled},
		nil)
	return actionResultFromIllSend(ctx, sendStatus, sendResult, sendErr, pr)
}

// localFillSnapshot binds the local selection to its availability attempt.
// A zero attempt represents legacy selections that have not been reevaluated.
type localFillSnapshot struct {
	ill_db.LocatedSupplier
	attempt ill_db.AvailabilityAttempt
}

func (a *PatronRequestActionService) localFillSupplier(ctx common.ExtendedContext, pr pr_db.PatronRequest) (localFillSnapshot, error) {
	var snapshot localFillSnapshot
	err := a.illRepo.WithTxFunc(ctx, func(repo ill_db.IllRepo) error {
		service := *a
		service.illRepo = repo
		selected, err := service.localFillSupplierLocked(ctx, pr)
		if err != nil {
			return err
		}
		snapshot.LocatedSupplier = selected
		attempt, err := repo.GetAvailabilityAttempt(ctx, selected.IllTransactionID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("get local fill availability attempt: %w", err)
		}
		if attempt.LocatedSupplierID != selected.ID || attempt.Token == "" {
			return fmt.Errorf("local fill availability attempt does not match selection")
		}
		snapshot.attempt = attempt
		return nil
	})
	return snapshot, err
}

// localFillSupplierLocked resolves the selection through the borrowing request's own
// broker request ID, rather than a supplier ID supplied by the action caller.
func (a *PatronRequestActionService) localFillSupplierLocked(ctx common.ExtendedContext, pr pr_db.PatronRequest) (ill_db.LocatedSupplier, error) {
	trans, err := a.illRepo.GetIllTransactionByRequesterRequestIdForUpdate(ctx, pgtype.Text{String: pr.ID, Valid: true})
	if err != nil {
		return ill_db.LocatedSupplier{}, fmt.Errorf("get ILL transaction for local fill: %w", err)
	}
	if trans.ID == "" || !pr.RequesterSymbol.Valid || trans.RequesterSymbol != pr.RequesterSymbol {
		return ill_db.LocatedSupplier{}, fmt.Errorf("local fill transaction does not match requester")
	}
	selected, err := a.illRepo.GetSelectedSupplierForIllTransaction(ctx, trans.ID)
	if err != nil {
		return ill_db.LocatedSupplier{}, fmt.Errorf("get selected supplier for local fill: %w", err)
	}
	selected, err = a.illRepo.GetLocatedSupplierByIdForUpdate(ctx, selected.ID)
	if err != nil {
		return ill_db.LocatedSupplier{}, fmt.Errorf("lock local fill supplier: %w", err)
	}
	if selected.IllTransactionID != trans.ID || selected.SupplierStatus != ill_db.SupplierStateSelectedPg || !selected.LocalSupplier || selected.SupplierSymbol != pr.RequesterSymbol.String {
		return ill_db.LocatedSupplier{}, fmt.Errorf("selected supplier does not represent local supply for requester")
	}
	var entry dirapi.Entry
	if !selected.HoldingsPolicyResolved.Valid {
		peer, err := a.illRepo.GetPeerById(ctx, selected.SupplierID)
		if err != nil {
			return ill_db.LocatedSupplier{}, fmt.Errorf("get local supplier policy: %w", err)
		}
		entry = peer.CustomData
	}
	if err := selected.ValidateHoldingsPolicy(entry); err != nil {
		return ill_db.LocatedSupplier{}, err
	}
	return selected, nil
}

func (a *PatronRequestActionService) fillLocallyBorrowingRequest(ctx common.ExtendedContext, parentEventID string, pr pr_db.PatronRequest, lmsAdapter lms.LmsAdapter, params actionParams) actionExecutionResult {
	selected, err := a.localFillSupplier(ctx, pr)
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "Local supplier lookup failed", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	requestID := pr.ID
	userID := pr.Patron.String
	pickupLocation, err := a.requesterPickupCode(ctx, pr, lmsAdapter, lmsAdapter.RequestItemUsesPickupLocation())
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "Pickup location lookup failed", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	// Directory pickup resolution may have overlapped another availability
	// attempt. Release database locks before NCIP I/O, but validate at dispatch.
	current, err := a.localFillSupplier(ctx, pr)
	if err == nil && (current.attempt != selected.attempt ||
		current.ID != selected.ID || current.IllTransactionID != selected.IllTransactionID ||
		current.SupplierID != selected.SupplierID ||
		current.LocalID != selected.LocalID || current.ItemID != selected.ItemID) {
		err = fmt.Errorf("local fill selection was superseded")
	}
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "Local supplier selection changed", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	requestedItem, err := lmsAdapter.RequestItem(
		requestID,
		lms.RequestItemIdentifier{BibliographicID: selected.LocalID.String, ItemID: selected.ItemID.String},
		userID,
		pickupLocation,
		lmsAdapter.ItemLocation(),
	)
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "LMS RequestItem failed", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	if requestedItem != nil && strings.TrimSpace(requestedItem.Barcode) == "" {
		barcodeErr := errors.New("missing item barcode")
		lmsRequestID := strings.TrimSpace(requestedItem.RequestID)
		if lmsRequestID == "" {
			lmsRequestID = requestID
		}
		if cancelErr := lmsAdapter.CancelRequestItem(lmsRequestID, userID); cancelErr != nil {
			barcodeErr = errors.Join(barcodeErr, fmt.Errorf("LMS CancelRequestItem compensation failed: %w", cancelErr))
		}
		status, result := logActionErrorAndReturnResult(ctx, "LMS RequestItem returned an empty barcode", barcodeErr)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}

	sendStatus, sendResult, sendErr := a.messageSender.sendSupplyingAgencyMessage(ctx, parentEventID, pr,
		iso18626.MessageInfo{
			ReasonForMessage: iso18626.TypeReasonForMessageStatusChange,
			Note:             params.Note,
		},
		iso18626.StatusInfo{Status: iso18626.TypeStatusLoanCompleted},
		nil)
	setSupplierMessageFromIllSend(sendResult, &pr)
	return actionResultFromIllSend(ctx, sendStatus, sendResult, sendErr, pr)
}

func (a *PatronRequestActionService) validatePatronLenderRequest(ctx common.ExtendedContext, pr pr_db.PatronRequest, lmsAdapter lms.LmsAdapter) actionExecutionResult {
	institutionalPatron := lmsAdapter.InstitutionalPatron(pr.RequesterSymbol.String)
	_, err := lmsAdapter.LookupUser(institutionalPatron, lms.LookupUserOptions{})
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "LMS LookupUser failed", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	return actionExecutionResult{status: events.EventStatusSuccess, pr: pr}
}

func (a *PatronRequestActionService) requestItemLenderRequest(ctx common.ExtendedContext, pr pr_db.PatronRequest, lmsAdapter lms.LmsAdapter, illRequest iso18626.Request) actionExecutionResult {
	pr, message, err := a.ensureLenderRequestItem(ctx, pr, lmsAdapter, illRequest)
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, message, err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	return actionExecutionResult{status: events.EventStatusSuccess, pr: pr}
}

func (a *PatronRequestActionService) willSupplyLenderRequest(ctx common.ExtendedContext, parentEventID string, pr pr_db.PatronRequest, params actionParams) actionExecutionResult {
	sendStatus, sendResult, sendErr := a.messageSender.sendSupplyingAgencyMessage(ctx, parentEventID, pr,
		iso18626.MessageInfo{
			ReasonForMessage: iso18626.TypeReasonForMessageStatusChange,
			Note:             params.Note,
		},
		iso18626.StatusInfo{Status: iso18626.TypeStatusWillSupply},
		nil)
	setSupplierMessageFromIllSend(sendResult, &pr)
	return actionResultFromIllSend(ctx, sendStatus, sendResult, sendErr, pr)
}

// ensureLenderRequestItem is idempotent so retrying request-item after its LMS
// work was saved does not create a second reservation. CopyOrLoan defers this
// work until ship, because choosing supply-document must not leave an LMS item
// behind.
func (a *PatronRequestActionService) ensureLenderRequestItem(ctx common.ExtendedContext, pr pr_db.PatronRequest, lmsAdapter lms.LmsAdapter, illRequest iso18626.Request) (pr_db.PatronRequest, string, error) {
	requestID := strings.TrimSpace(illRequest.Header.RequestingAgencyRequestId)
	items := []pr_db.Item{}
	if requestID != "" {
		var err error
		items, err = a.prRepo.GetItemsByPrId(ctx, pr.ID)
		if err != nil {
			return pr, "failed to get existing items", err
		}
		for _, item := range items {
			if item.LmsRequestID.Valid && strings.TrimSpace(item.LmsRequestID.String) != "" {
				return pr, "", nil
			}
		}
	}
	identifier, err := requestItemIdentifierFromISO(illRequest)
	if err != nil {
		return pr, "Invalid request identifiers", err
	}
	userID := lmsAdapter.InstitutionalPatron(pr.RequesterSymbol.String)
	response, err := lmsAdapter.RequestItem(
		requestID,
		identifier,
		userID,
		lmsAdapter.SupplierPickupLocation(),
		lmsAdapter.ItemLocation(),
	)
	if err != nil {
		return pr, "LMS RequestItem failed", err
	}
	if response == nil {
		if requestID == "" {
			items, err = a.prRepo.GetItemsByPrId(ctx, pr.ID)
			if err != nil {
				return pr, "failed to get existing items", err
			}
		}
		if err := a.attachSelectedLenderItem(ctx, pr, illRequest, identifier.ItemID, items); err != nil {
			return pr, "failed to save selected item", err
		}
		return pr, "", nil
	}
	lmsRequestID := strings.TrimSpace(response.RequestID)
	if lmsRequestID == "" {
		lmsRequestID = requestID
	}
	barcode := strings.TrimSpace(response.Barcode)
	if barcode == "" {
		barcodeErr := errors.New("missing item barcode")
		if cancelErr := lmsAdapter.CancelRequestItem(lmsRequestID, userID); cancelErr != nil {
			barcodeErr = errors.Join(barcodeErr, fmt.Errorf("LMS CancelRequestItem compensation failed: %w", cancelErr))
		}
		return pr, "LMS RequestItem returned an empty barcode", barcodeErr
	}
	for _, existingItem := range items {
		if strings.TrimSpace(existingItem.Barcode) == barcode {
			duplicateErr := errors.New("item barcode is already attached to the request")
			if cancelErr := lmsAdapter.CancelRequestItem(lmsRequestID, userID); cancelErr != nil {
				duplicateErr = errors.Join(duplicateErr, fmt.Errorf("LMS CancelRequestItem compensation failed: %w", cancelErr))
			}
			return pr, "LMS RequestItem returned a duplicate barcode", duplicateErr
		}
	}
	title := response.Title
	if title == "" {
		title = illRequest.BibliographicInfo.Title
	}
	callNumber := response.CallNumber
	itemID := identifier.ItemID
	if itemID == "" {
		itemID = identifier.BibliographicID
	}
	// Commit the reservation identifier and LMS status together, after the LMS call.
	err = a.prRepo.WithTxFunc(ctx, func(repo pr_db.PrRepo) error {
		savedItem, err := repo.SaveItem(ctx, pr_db.SaveItemParams{
			ID:               uuid.NewString(),
			CreatedAt:        pgtype.Timestamp{Valid: true, Time: time.Now()},
			PrID:             pr.ID,
			ItemID:           getDbText(itemID),
			LmsRequestID:     getDbText(lmsRequestID),
			LmsItemID:        getDbText(response.ItemID),
			Title:            getDbTextPtr(&title),
			CallNumber:       getDbTextPtr(&callNumber),
			Location:         getDbTextPtr(&response.Location),
			ShelvingLocation: getDbTextPtr(&response.ShelvingLocation),
			Barcode:          barcode,
		})
		if err != nil {
			return err
		}
		return repo.SetItemLmsStatus(ctx, pr_db.SetItemLmsStatusParams{ID: savedItem.ID, LmsStatus: pr_db.LmsStatusRequested, LmsDueDate: savedItem.LmsDueDate})
	})
	if err != nil {
		if cancelErr := lmsAdapter.CancelRequestItem(lmsRequestID, userID); cancelErr != nil {
			err = errors.Join(err, fmt.Errorf("LMS CancelRequestItem compensation failed: %w", cancelErr))
		}
		return pr, "failed to save item", err
	}
	return pr, "", nil
}

// attachSelectedLenderItem uses the policy-selected copy when the LMS skips
// RequestItem. Existing volumes take precedence, including staff replacements.
// No LMS reservation or requested status is recorded for this manual item.
func (a *PatronRequestActionService) attachSelectedLenderItem(ctx common.ExtendedContext, pr pr_db.PatronRequest, request iso18626.Request, itemID string, items []pr_db.Item) error {
	barcode := strings.TrimSpace(itemID)
	if barcode == "" || len(items) != 0 {
		return nil
	}
	var callNumber string
	for _, supplier := range request.SupplierInfo {
		if supplier.BibliographicRecordId != nil && supplier.BibliographicRecordId.BibliographicRecordIdentifier == itemID {
			callNumber = strings.TrimSpace(supplier.CallNumber)
			break
		}
	}
	_, err := a.prRepo.SaveItem(ctx, pr_db.SaveItemParams{
		ID:         uuid.NewString(),
		CreatedAt:  pgtype.Timestamp{Valid: true, Time: time.Now()},
		PrID:       pr.ID,
		ItemID:     getDbText(itemID),
		Barcode:    barcode,
		Title:      getDbText(request.BibliographicInfo.Title),
		CallNumber: getDbText(callNumber),
	})
	return err
}

func (a *PatronRequestActionService) addItemLenderRequest(ctx common.ExtendedContext, pr pr_db.PatronRequest, params actionParams) actionExecutionResult {
	barcode := strings.TrimSpace(params.Barcode)
	if barcode == "" {
		status, result := logActionErrorAndReturnResult(ctx, "barcode is required", nil)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	items, err := a.prRepo.GetItemsByPrId(ctx, pr.ID)
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "failed to get existing items", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	for _, item := range items {
		if strings.TrimSpace(item.Barcode) == barcode {
			status, result := logActionErrorAndReturnResult(ctx, "item barcode is already attached to the request", nil)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
	}
	title := strings.TrimSpace(params.Title)
	if title == "" {
		title = pr.IllRequest.BibliographicInfo.Title
	}
	callNumber := strings.TrimSpace(params.CallNumber)
	itemID := strings.TrimSpace(params.ItemID)
	updatedPr, err := a.editSupplierItems(ctx, pr, func(repo pr_db.PrRepo) error {
		_, err := repo.SaveItem(ctx, pr_db.SaveItemParams{
			ID:         uuid.NewString(),
			CreatedAt:  pgtype.Timestamp{Valid: true, Time: time.Now()},
			PrID:       pr.ID,
			ItemID:     getDbTextPtr(&itemID),
			Title:      getDbTextPtr(&title),
			CallNumber: getDbTextPtr(&callNumber),
			Barcode:    barcode,
		})
		return err
	})
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "failed to save item", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	return actionExecutionResult{status: events.EventStatusSuccess, pr: updatedPr}
}

func (a *PatronRequestActionService) removeItemLenderRequest(ctx common.ExtendedContext, pr pr_db.PatronRequest, params actionParams, lmsAdapter lms.LmsAdapter) actionExecutionResult {
	barcode := strings.TrimSpace(params.Barcode)
	if barcode == "" {
		status, result := logActionErrorAndReturnResult(ctx, "barcode is required", nil)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	items, err := a.prRepo.GetItemsByPrId(ctx, pr.ID)
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "failed to get existing items", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	var matchedItems []pr_db.Item
	for _, item := range items {
		if strings.TrimSpace(item.Barcode) == barcode {
			matchedItems = append(matchedItems, item)
		}
	}
	if len(matchedItems) == 0 {
		status, result := logActionErrorAndReturnResult(ctx, "item barcode is not attached to the request", nil)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	if len(matchedItems) > 1 {
		status, result := logActionErrorAndReturnResult(ctx, "multiple items with the same barcode are attached to the request", nil)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	item := matchedItems[0]
	if item.LmsRequestID.Valid && strings.TrimSpace(item.LmsRequestID.String) != "" {
		if !pr.RequesterSymbol.Valid || strings.TrimSpace(pr.RequesterSymbol.String) == "" {
			status, result := logActionErrorAndReturnResult(ctx, "invalid requester symbol", nil)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		userID := lmsAdapter.InstitutionalPatron(pr.RequesterSymbol.String)
		if err := lmsAdapter.CancelRequestItem(strings.TrimSpace(item.LmsRequestID.String), userID); err != nil {
			status, result := logActionErrorAndReturnResult(ctx, "LMS CancelRequestItem failed", err)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
	}
	updatedPr, err := a.editSupplierItems(ctx, pr, func(repo pr_db.PrRepo) error {
		return repo.DeleteItemById(ctx, item.ID)
	})
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "failed to delete item", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	return actionExecutionResult{status: events.EventStatusSuccess, pr: updatedPr}
}

func (a *PatronRequestActionService) cancelLenderRequestItems(ctx common.ExtendedContext, pr pr_db.PatronRequest, lmsAdapter lms.LmsAdapter) error {
	items, err := a.prRepo.GetItemsByPrId(ctx, pr.ID)
	if err != nil {
		return fmt.Errorf("failed to get items: %w", err)
	}
	requestIDs := make(map[string]struct{})
	for _, item := range items {
		requestID := strings.TrimSpace(item.LmsRequestID.String)
		if item.LmsRequestID.Valid && requestID != "" {
			requestIDs[requestID] = struct{}{}
		}
	}
	if len(requestIDs) == 0 {
		return nil
	}
	if !pr.RequesterSymbol.Valid || strings.TrimSpace(pr.RequesterSymbol.String) == "" {
		return errors.New("invalid requester symbol")
	}
	userID := lmsAdapter.InstitutionalPatron(pr.RequesterSymbol.String)
	var cancelErrors []error
	for requestID := range requestIDs {
		if err := lmsAdapter.CancelRequestItem(requestID, userID); err != nil {
			cancelErrors = append(cancelErrors, fmt.Errorf("cancel LMS request %s: %w", requestID, err))
		}
	}
	return errors.Join(cancelErrors...)
}

func (a *PatronRequestActionService) cannotSupplyLenderRequest(ctx common.ExtendedContext, parentEventID string, pr pr_db.PatronRequest, lmsAdapter lms.LmsAdapter, illRequest iso18626.Request, params actionParams) actionExecutionResult {
	compensationErr := a.cancelLenderRequestItems(ctx, pr, lmsAdapter)
	var reasonUnfilled *iso18626.TypeSchemeValuePair
	if params.ReasonUnfilled != "" {
		reasonUnfilled = &iso18626.TypeSchemeValuePair{Text: params.ReasonUnfilled}
	}
	sendStatus, sendResult, sendErr := a.messageSender.sendSupplyingAgencyMessage(ctx, parentEventID, pr,
		iso18626.MessageInfo{
			ReasonForMessage: iso18626.TypeReasonForMessageStatusChange,
			Note:             params.Note,
			ReasonUnfilled:   reasonUnfilled,
		},
		iso18626.StatusInfo{Status: iso18626.TypeStatusUnfilled},
		nil)
	execResult := actionResultFromIllSend(ctx, sendStatus, sendResult, sendErr, pr)
	if execResult.status == events.EventStatusSuccess {
		a.saveSentReasonNotification(ctx, pr, pr.SupplierSymbol.String, pr.RequesterSymbol.String,
			pr_db.NotificationKindUnfilledReason, strings.TrimSpace(params.ReasonUnfilled), params.Note)
	}
	return withCompensationFailure(execResult, "CancelRequestItem", compensationErr)
}

func (a *PatronRequestActionService) addConditionsLenderRequest(ctx common.ExtendedContext, parentEventID string, pr pr_db.PatronRequest, params actionParams) actionExecutionResult {
	if params.LoanCondition == "" && params.Cost == nil {
		status, result := logActionErrorAndReturnResult(ctx, "loanCondition or cost is required", nil)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	var offeredCosts *iso18626.TypeCosts
	if params.Cost != nil {
		if params.Currency == "" {
			status, result := logActionErrorAndReturnResult(ctx, "currency is required when cost is provided", nil)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		var monetaryValue utils.XSDDecimal
		err := monetaryValue.UnmarshalText([]byte(strconv.FormatFloat(*params.Cost, 'f', -1, 64)))
		if err != nil {
			status, result := logActionErrorAndReturnResult(ctx, "failed to parse cost", err)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		if !pr.SupplierSymbol.Valid || pr.SupplierSymbol.String == "" {
			status, result := logActionErrorAndReturnResult(ctx, "missing supplier symbol for minimum cost check", nil)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		peers, _, err := a.illRepo.GetCachedPeersBySymbols(ctx, []string{pr.SupplierSymbol.String}, a.directoryLookupAdapter)
		if err != nil {
			status, result := logActionErrorAndReturnResult(ctx, "failed to look up lender for minimum cost check", err)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		if len(peers) == 0 {
			status, result := logActionErrorAndReturnResult(ctx, "no lender found for minimum cost check", nil)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		if config := peers[0].CustomData.IllConfig; config != nil {
			if minimumCost, err := config.MinimumCost.Get(); err == nil && *params.Cost < minimumCost {
				status, result := logActionErrorAndReturnResult(ctx, fmt.Sprintf("offered cost %g is below lender minimum cost %g", *params.Cost, minimumCost), nil)
				return actionExecutionResult{status: status, result: result, pr: pr}
			}
		}
		offeredCosts = &iso18626.TypeCosts{
			CurrencyCode:  iso18626.TypeSchemeValuePair{Text: params.Currency},
			MonetaryValue: monetaryValue,
		}
	}
	var deliveryInfo *iso18626.DeliveryInfo
	if params.LoanCondition != "" {
		deliveryInfo = &iso18626.DeliveryInfo{
			LoanCondition: &iso18626.TypeSchemeValuePair{Text: params.LoanCondition},
		}
	}
	var note string
	if params.Note == "" {
		note = shim.RESHARE_ADD_LOAN_CONDITION
	} else {
		note = params.Note + "\n" + shim.RESHARE_ADD_LOAN_CONDITION
	}
	sendStatus, sendResult, sendErr := a.messageSender.sendSupplyingAgencyMessage(ctx, parentEventID, pr,
		iso18626.MessageInfo{
			ReasonForMessage: iso18626.TypeReasonForMessageStatusChange,
			Note:             note,
			OfferedCosts:     offeredCosts,
		},
		iso18626.StatusInfo{Status: iso18626.TypeStatusWillSupply},
		deliveryInfo)
	setSupplierMessageFromIllSend(sendResult, &pr)
	execResult := actionResultFromIllSend(ctx, sendStatus, sendResult, sendErr, pr)
	if execResult.status != events.EventStatusSuccess {
		return execResult
	}
	if err := a.saveLendingAddConditionNotification(ctx, pr, params); err != nil {
		failStatus, failResult := logActionErrorAndReturnResult(ctx, "failed to save add-condition notification", err)
		return actionExecutionResult{status: failStatus, result: failResult, pr: pr}
	}
	return execResult
}

func (a *PatronRequestActionService) shipLenderRequest(ctx common.ExtendedContext, parentEventID string, pr pr_db.PatronRequest, lmsAdapter lms.LmsAdapter, illRequest iso18626.Request, params actionParams) actionExecutionResult {
	if err := validateLoanDueDateParam(params.DueDate); err != nil {
		return loanActionError(ctx, pr, err)
	}
	entry, err := a.supplierLoanEntry(ctx, pr)
	if err != nil {
		return loanActionError(ctx, pr, err)
	}
	var manualDue *time.Time
	if params.DueDate != nil {
		manualDue, err = parseLoanDate(*params.DueDate, entry)
		if err != nil {
			return loanActionError(ctx, pr, err)
		}
	}
	if illRequest.ServiceInfo != nil && illRequest.ServiceInfo.ServiceType == iso18626.TypeServiceTypeCopyOrLoan {
		var message string
		var err error
		pr, message, err = a.ensureLenderRequestItem(ctx, pr, lmsAdapter, illRequest)
		if err != nil {
			status, result := logActionErrorAndReturnResult(ctx, message, err)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
	}
	userId := lmsAdapter.InstitutionalPatron(pr.RequesterSymbol.String)
	externalReferenceValue := ""

	items, err := a.getItems(ctx, pr)
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "no items for shipping in the request", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	for i := range items {
		item := &items[i]
		if item.LmsStatus == pr_db.LmsStatusCheckedOut {
			continue
		}
		requestId := ""
		if item.LmsRequestID.Valid {
			requestId = item.LmsRequestID.String
		}
		checkedOutItem, err := lmsAdapter.CheckOutItem(requestId, lmsItemID(*item), userId, externalReferenceValue)
		if err != nil {
			status, result := logActionErrorAndReturnResult(ctx, "LMS CheckOutItem failed", err)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		var dueDate *time.Time
		if checkedOutItem != nil {
			dueDate = checkedOutItem.DueDate
		}
		if err = a.recordItemLmsStatus(ctx, *item, pr_db.LmsStatusCheckedOut, checkedOutItem != nil, dueDate); err != nil {
			return loanActionError(ctx, pr, err)
		}
		if checkedOutItem == nil {
			continue
		}
		item.LmsStatus = pr_db.LmsStatusCheckedOut
		if checkedOutItem.DueDate != nil && !checkedOutItem.DueDate.IsZero() {
			item.LmsDueDate = pgtype.Timestamptz{Time: *checkedOutItem.DueDate, Valid: true}
		}
		if checkedOutItem.Title != "" {
			item.Title = getDbText(checkedOutItem.Title)
			_, err = a.prRepo.SaveItem(ctx, pr_db.SaveItemParams{
				ID:               item.ID,
				CreatedAt:        item.CreatedAt,
				PrID:             item.PrID,
				ItemID:           item.ItemID,
				LmsRequestID:     item.LmsRequestID,
				LmsItemID:        item.LmsItemID,
				Title:            item.Title,
				CallNumber:       item.CallNumber,
				Location:         item.Location,
				ShelvingLocation: item.ShelvingLocation,
				Barcode:          item.Barcode,
			})
			if err != nil {
				status, result := logActionErrorAndReturnResult(ctx, "failed to save item", err)
				return actionExecutionResult{status: status, result: result, pr: pr}
			}
		}
	}
	var dueDateResolution map[string]any
	resolvedAt := time.Now().UTC()
	due, source, err := resolveLoanDueDate(items, manualDue, entry, resolvedAt)
	if err != nil {
		return loanActionError(ctx, pr, err)
	}
	pr.DueAt = pgtype.Timestamptz{}
	if due != nil {
		pr.DueAt = pgtype.Timestamptz{Time: *due, Valid: true}
		dueDateResolution = map[string]any{"dueDate": *due, "source": source, "resolvedAt": resolvedAt, "timeZone": entry.TimeZone}
		if entry.IllConfig != nil {
			if days, err := entry.IllConfig.DefaultLoanPeriod.Get(); err == nil {
				dueDateResolution["defaultLoanPeriod"] = days
			}
		}
	}
	var note string
	if params.Note == "" {
		note = encodeItemsNote(items)
	} else {
		note = params.Note + "\n" + encodeItemsNote(items)
	}
	sendStatus, sendResult, sendErr := a.messageSender.sendSupplyingAgencyMessage(ctx, parentEventID, pr,
		iso18626.MessageInfo{
			ReasonForMessage: iso18626.TypeReasonForMessageStatusChange,
			Note:             note,
		},
		iso18626.StatusInfo{Status: iso18626.TypeStatusLoaned, DueDate: isoLoanDate(pr.DueAt)},
		nil)
	setSupplierMessageFromIllSend(sendResult, &pr)
	execution := actionResultFromIllSend(ctx, sendStatus, sendResult, sendErr, pr)
	if dueDateResolution != nil {
		if execution.result.CustomData == nil {
			execution.result.CustomData = make(map[string]any)
		}
		execution.result.CustomData["dueDateResolution"] = dueDateResolution
	}
	return execution
}

func (a *PatronRequestActionService) supplyDocumentRequest(ctx common.ExtendedContext, parentEventID string, pr pr_db.PatronRequest, params actionParams) actionExecutionResult {
	deliveryURL, err := normalizeDeliveryURL(params.DeliveryURL)
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, err.Error(), err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}

	sendStatus, sendResult, sendErr := a.messageSender.sendSupplyingAgencyMessage(ctx, parentEventID, pr,
		iso18626.MessageInfo{
			ReasonForMessage: iso18626.TypeReasonForMessageStatusChange,
			Note:             params.Note,
		},
		iso18626.StatusInfo{Status: iso18626.TypeStatusCopyCompleted},
		&iso18626.DeliveryInfo{
			ItemId: deliveryURL,
			SentVia: &iso18626.TypeSchemeValuePair{
				Text: string(iso18626.SentViaUrl),
			},
		})
	setSupplierMessageFromIllSend(sendResult, &pr)
	return actionResultFromIllSend(ctx, sendStatus, sendResult, sendErr, pr)
}

func normalizeDeliveryURL(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("deliveryUrl is required")
	}
	parsed, err := url.ParseRequestURI(value)
	if err != nil || parsed.Host == "" ||
		(!strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https")) {
		return "", errors.New("deliveryUrl must be an absolute HTTP(S) URL")
	}
	return value, nil
}

func encodeItemsNote(items []pr_db.Item) string {
	var list [][]string
	for _, item := range items {
		title := ""
		if item.Title.Valid {
			title = item.Title.String
		}
		callnumber := ""
		if item.CallNumber.Valid {
			callnumber = item.CallNumber.String
		}
		list = append(list, []string{item.Barcode, callnumber, title})
	}
	return common.PackItemsNote(list)
}

func (a *PatronRequestActionService) markReceivedLenderRequest(ctx common.ExtendedContext, parentEventID string, pr pr_db.PatronRequest, lmsAdapter lms.LmsAdapter) actionExecutionResult {
	items, err := a.getItems(ctx, pr)
	if err != nil {
		status, result := logActionErrorAndReturnResult(ctx, "no items for check-in in the request", err)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	for _, item := range items {
		performed, err := lmsAdapter.CheckInItem(lmsItemID(item))
		if err != nil {
			status, result := logActionErrorAndReturnResult(ctx, "LMS CheckInItem failed", err)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		if err = a.recordItemLmsStatus(ctx, item, pr_db.LmsStatusCheckedIn, performed, nil); err != nil {
			return loanActionError(ctx, pr, err)
		}
	}
	sendStatus, sendResult, sendErr := a.messageSender.sendSupplyingAgencyMessage(ctx, parentEventID, pr,
		iso18626.MessageInfo{
			ReasonForMessage: iso18626.TypeReasonForMessageStatusChange,
		},
		iso18626.StatusInfo{Status: iso18626.TypeStatusLoanCompleted},
		nil)
	return actionResultFromIllSend(ctx, sendStatus, sendResult, sendErr, pr)
}

func (a *PatronRequestActionService) rejectCancelLenderRequest(ctx common.ExtendedContext, parentEventID string, pr pr_db.PatronRequest) actionExecutionResult {
	no := iso18626.TypeYesNoN
	sendStatus, sendResult, sendErr := a.messageSender.sendSupplyingAgencyMessage(ctx, parentEventID, pr,
		iso18626.MessageInfo{
			ReasonForMessage: iso18626.TypeReasonForMessageCancelResponse,
			AnswerYesNo:      &no,
		},
		iso18626.StatusInfo{Status: iso18626.TypeStatusWillSupply},
		nil)
	return actionResultFromIllSend(ctx, sendStatus, sendResult, sendErr, pr)
}

func (a *PatronRequestActionService) acceptCancelLenderRequest(ctx common.ExtendedContext, parentEventID string, pr pr_db.PatronRequest, lmsAdapter lms.LmsAdapter, illRequest iso18626.Request) actionExecutionResult {
	compensationErr := a.cancelLenderRequestItems(ctx, pr, lmsAdapter)
	yes := iso18626.TypeYesNoY
	sendStatus, sendResult, sendErr := a.messageSender.sendSupplyingAgencyMessage(ctx, parentEventID, pr,
		iso18626.MessageInfo{
			ReasonForMessage: iso18626.TypeReasonForMessageCancelResponse,
			AnswerYesNo:      &yes,
		},
		iso18626.StatusInfo{Status: iso18626.TypeStatusCancelled},
		nil)
	execResult := actionResultFromIllSend(ctx, sendStatus, sendResult, sendErr, pr)
	return withCompensationFailure(execResult, "CancelRequestItem", compensationErr)
}

func (a *PatronRequestActionService) askRetryLenderRequest(ctx common.ExtendedContext, parentEventID string, pr pr_db.PatronRequest, lmsAdapter lms.LmsAdapter, illRequest iso18626.Request, params actionParams) actionExecutionResult {
	var deliveryInfo *iso18626.DeliveryInfo
	switch params.ReasonRetry {
	case "":
		status, result := logActionErrorAndReturnResult(ctx, "missing reasonRetry for ask-retry action", nil)
		return actionExecutionResult{status: status, result: result, pr: pr}
	case string(iso18626.ReasonRetryNotFoundAsCited):
		if params.ItemID == "" {
			status, result := logActionErrorAndReturnResult(ctx, "missing itemId for ask-retry action when reasonRetry is NotFoundAsCited", nil)
			return actionExecutionResult{status: status, result: result, pr: pr}
		}
		deliveryInfo = &iso18626.DeliveryInfo{
			ItemId: params.ItemID,
		}
	default:
		status, result := logActionErrorAndReturnResult(ctx, fmt.Sprintf("unsupported reasonRetry %q for ask-retry action (supported: %q)", params.ReasonRetry, iso18626.ReasonRetryNotFoundAsCited), nil)
		return actionExecutionResult{status: status, result: result, pr: pr}
	}
	compensationErr := a.cancelLenderRequestItems(ctx, pr, lmsAdapter)
	reasonRetry := iso18626.TypeSchemeValuePair{Text: params.ReasonRetry}
	sendStatus, sendResult, sendErr := a.messageSender.sendSupplyingAgencyMessage(ctx, parentEventID, pr,
		iso18626.MessageInfo{
			ReasonRetry:      &reasonRetry,
			ReasonForMessage: iso18626.TypeReasonForMessageStatusChange,
			Note:             params.Note,
		},
		iso18626.StatusInfo{Status: iso18626.TypeStatusRetryPossible},
		deliveryInfo)
	setSupplierMessageFromIllSend(sendResult, &pr)
	execResult := actionResultFromIllSend(ctx, sendStatus, sendResult, sendErr, pr)
	return withCompensationFailure(execResult, "CancelRequestItem", compensationErr)
}

func (a *PatronRequestActionService) sendNotificationLenderRequest(ctx common.ExtendedContext, pr pr_db.PatronRequest, params actionParams) actionExecutionResult {
	if !a.emailService.IsReadyToSend() {
		return logNotificationProblem(ctx, pr, "email service is not ready to send", nil)
	}
	return a.sendEmailNotification(ctx, pr, params, pr.SupplierSymbol.String)
}

func logNotificationProblem(_ common.ExtendedContext, pr pr_db.PatronRequest, msg string, err error) actionExecutionResult {
	details := msg
	if err != nil {
		var templateErr *templateRenderError
		if errors.As(err, &templateErr) {
			details += ": " + templateErr.UserMessage()
		} else {
			details += ": " + err.Error()
		}
	}
	status, result := events.NewProblemResult(msg, details)
	result.ActionResult = &events.ActionResult{Outcome: ActionOutcomeFailure}
	return actionExecutionResult{status: status, result: result, pr: pr}
}

func (a *PatronRequestActionService) sendEmailNotification(ctx common.ExtendedContext, pr pr_db.PatronRequest, params actionParams, symbol string) actionExecutionResult {
	result := events.EventResult{}
	if params.StaticActionParams != nil && params.StaticActionParams.SendTo != nil && len(*params.StaticActionParams.SendTo) > 0 {
		if params.StaticActionParams.TemplateLabel == nil {
			return logNotificationProblem(ctx, pr, "template label is not set", nil)
		}
		from, to, err := a.getDirectoryEmailData(ctx, symbol, slices.Contains(*params.StaticActionParams.SendTo, proapi.ModelActionParamsSendToStaff))
		if err != nil {
			return logNotificationProblem(ctx, pr, "error getting directory email data", err)
		}
		if slices.Contains(*params.StaticActionParams.SendTo, proapi.ModelActionParamsSendToPatron) {
			recipients := patronEmail(pr)
			if len(recipients) == 0 {
				result.Note = "no recipients found for patron"
			} else {
				sendErr := a.createAndSendEmail(ctx, pr, symbol, from, recipients, *params.StaticActionParams.TemplateLabel, proapi.ModelActionParamsSendToPatron)
				if sendErr != nil {
					return logNotificationProblem(ctx, pr, "error sending email to patron", sendErr)
				}
				result.Note = "patron email sent successfully"
			}
		}
		if slices.Contains(*params.StaticActionParams.SendTo, proapi.ModelActionParamsSendToStaff) {
			var recipients []string
			for _, r := range strings.Split(*to, ";") {
				if trimmed := strings.TrimSpace(r); trimmed != "" {
					recipients = append(recipients, trimmed)
				}
			}
			if len(recipients) == 0 {
				if result.Note != "" {
					result.Note += "; "
				}
				result.Note += "no recipients found for staff"
			} else {
				sendErr := a.createAndSendEmail(ctx, pr, symbol, from, recipients, *params.StaticActionParams.TemplateLabel, proapi.ModelActionParamsSendToStaff)
				if sendErr != nil {
					return logNotificationProblem(ctx, pr, "error sending email to staff", sendErr)
				}
				result.Note = "staff email sent successfully"
			}
		}
	}
	return actionExecutionResult{status: events.EventStatusSuccess, result: &result, pr: pr}
}

func (a *PatronRequestActionService) createAndSendEmail(ctx common.ExtendedContext, pr pr_db.PatronRequest, symbol string, from string, recipients []string, label string, audience proapi.ModelActionParamsSendTo) error {
	template, err := ResolveTemplate(ctx, a.prRepo, pr_db.GetTemplateByPurposeAudienceLabelAndOwnerParams{
		Purpose:  string(proapi.Email),
		Owner:    symbol,
		Label:    label,
		Audience: string(audience),
	})
	if err != nil {
		return fmt.Errorf("load email template with label %q for %s: %w", label, audience, err)
	}
	notes, conditions, err := pr_db.GetTemplateNotifications(ctx, a.prRepo, pr.ID)
	if err != nil {
		return fmt.Errorf("load email notifications: %w", err)
	}
	if err := ValidateTemplateRenderingForContext(
		proapi.Email,
		proapi.TemplateContentType(template.ContentType),
		template.Body,
		&template.Subject.String,
		template.Labels,
		PatronRequestTemplateContext,
	); err != nil {
		var contentErr *TemplateContentError
		if errors.As(err, &contentErr) {
			return &templateRenderError{templateID: template.ID, label: label, audience: audience, part: contentErr.Part, err: contentErr.Err}
		}
		return fmt.Errorf("validate email template %q (label %q, audience %s): %w", template.ID, label, audience, err)
	}
	data := email.GetPullSlipData(pr, notes, conditions, "")
	var body string
	if template.ContentType == string(proapi.Html) {
		body, err = email.RenderHtmlTemplate(data, template.Labels, template.Body)
	} else {
		body, err = email.RenderTextTemplate(data, template.Labels, template.Body)
	}
	if err != nil {
		return &templateRenderError{templateID: template.ID, label: label, audience: audience, part: "body", err: err}
	}
	subject, err := email.RenderTextTemplate(data, template.Labels, template.Subject.String)
	if err != nil {
		return &templateRenderError{templateID: template.ID, label: label, audience: audience, part: "subject", err: err}
	}
	emailData := email.EmailData{
		To:         recipients,
		Subject:    subject,
		Body:       body,
		IsHTML:     template.ContentType == string(proapi.Html),
		IncludePdf: false,
	}
	raw, messageErr := email.BuildRawMessage(from, emailData, nil)
	if messageErr != nil {
		return fmt.Errorf("build email message: %w", messageErr)
	}
	sendErr := email.SendWithContext(ctx, a.emailService, from, recipients, raw)
	if sendErr != nil {
		return fmt.Errorf("send email: %w", sendErr)
	}
	return nil
}

func patronEmail(pr pr_db.PatronRequest) []string {
	var addresses []string
	if pr.IllRequest.PatronInfo == nil {
		return addresses
	}

	for _, address := range pr.IllRequest.PatronInfo.Address {
		if address.ElectronicAddress == nil {
			continue
		}

		email := address.ElectronicAddress
		if email.ElectronicAddressData == "" {
			continue
		}

		if email.ElectronicAddressType.Text == string(iso18626.ElectronicAddressTypeEmail) {
			addresses = append(addresses, email.ElectronicAddressData)
		}
	}

	return addresses
}

func (a *PatronRequestActionService) getDirectoryEmailData(ctx common.ExtendedContext, symbol string, toNeeded bool) (string, *string, error) {
	dir, err := a.illRepo.GetPeerBySymbol(ctx, symbol)
	toEmail := ""
	if err != nil {
		return "", &toEmail, err
	}
	if dir.CustomData.FromEmail == nil || *dir.CustomData.FromEmail == "" {
		return "", &toEmail, errors.New("from email is not configured")
	}
	if !toNeeded {
		return *dir.CustomData.FromEmail, nil, nil
	}
	return *dir.CustomData.FromEmail, dir.CustomData.FromEmail, nil
}

func (a *PatronRequestActionService) markActionChainFailure(ctx common.ExtendedContext, prID string, fallbackAction pr_db.PatronRequestAction) {
	err := a.prRepo.WithTxFunc(ctx, func(repo pr_db.PrRepo) error {
		prToUpdate, err := repo.GetPatronRequestByIdForUpdate(ctx, prID)
		if err != nil {
			return err
		}
		prToUpdate.NeedsAttention = true
		prToUpdate.LastAction = getDbText(string(fallbackAction))
		prToUpdate.LastActionOutcome = getDbText(ActionOutcomeFailure)
		prToUpdate.LastActionResult = getDbText(string(events.EventStatusError))
		_, err = repo.UpdatePatronRequest(ctx, pr_db.UpdatePatronRequestParams(prToUpdate))
		return err
	})
	if err != nil {
		ctx.Logger().Error("failed to mark action chain failure", "pr_id", prID, "error", err)
	}
}

func (a *PatronRequestActionService) getItems(ctx common.ExtendedContext, pr pr_db.PatronRequest) ([]pr_db.Item, error) {
	items, err := a.prRepo.GetItemsByPrId(ctx, pr.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to get items: %w", err)
	}
	if len(items) == 0 {
		return nil, errNoItemsFound
	}
	return items, nil
}

func (a *PatronRequestActionService) saveLendingAddConditionNotification(ctx common.ExtendedContext, pr pr_db.PatronRequest, params actionParams) error {
	var note pgtype.Text
	if params.Note != "" {
		note = getDbText(params.Note)
	}
	var condition pgtype.Text
	if params.LoanCondition != "" {
		condition = getDbText(params.LoanCondition)
	}

	var cost pgtype.Numeric
	var currency pgtype.Text
	if params.Cost != nil {
		if err := cost.Scan(strconv.FormatFloat(*params.Cost, 'f', -1, 64)); err != nil {
			return err
		}
		currency = getDbText(params.Currency)
	}
	if !note.Valid && !condition.Valid && !cost.Valid {
		return nil
	}

	return a.saveSentNotification(ctx, pr_db.SaveNotificationParams{
		PrID:       pr.ID,
		FromSymbol: pr.SupplierSymbol.String,
		ToSymbol:   pr.RequesterSymbol.String,
		Kind:       pr_db.NotificationKindCondition,
		Note:       note,
		Code:       condition,
		Cost:       cost,
		Currency:   currency,
	})
}

// saveSentReasonNotification records a cancellation or unfilled reason this
// broker has already sent. The ISO message has gone out, so a failure to
// record it is logged rather than failing the action.
func (a *PatronRequestActionService) saveSentReasonNotification(ctx common.ExtendedContext, pr pr_db.PatronRequest, fromSymbol, toSymbol string, kind pr_db.NotificationKind, reason, note string) {
	if reason == "" {
		return
	}
	now := pgtype.Timestamp{Valid: true, Time: time.Now()}
	err := a.saveSentNotification(ctx, pr_db.SaveNotificationParams{
		PrID:           pr.ID,
		FromSymbol:     fromSymbol,
		ToSymbol:       toSymbol,
		Kind:           kind,
		Note:           getDbTextPtr(&note),
		Code:           getDbText(reason),
		Receipt:        pr_db.NotificationSent,
		AcknowledgedAt: now,
	})
	if err != nil {
		ctx.Logger().Error("failed to save sent reason notification", "pr_id", pr.ID, "kind", kind, "error", err)
	}
}

// saveSentNotification stores n as a new sent notification, snapshotting the
// code description from the sender's own Directory entry.
func (a *PatronRequestActionService) saveSentNotification(ctx common.ExtendedContext, n pr_db.SaveNotificationParams) error {
	n.ID = uuid.NewString()
	n.Direction = pr_db.NotificationDirectionSent
	n.CodeDescription = notificationCodeDescription(ctx, a.illRepo, n.FromSymbol, n.Kind, n.Code)
	if !n.CreatedAt.Valid {
		n.CreatedAt = pgtype.Timestamp{Valid: true, Time: time.Now()}
	}
	_, err := a.prRepo.SaveNotification(ctx, n)
	return err
}

// applyPickupLocationAddress changes only delivery information, leaving agency identity intact.
func (a *PatronRequestActionService) applyPickupLocationAddress(ctx common.ExtendedContext, pr pr_db.PatronRequest, request iso18626.Request) (iso18626.Request, error) {
	if !pr.RequesterPickupLocationID.Valid || (request.PatronInfo != nil && request.PatronInfo.SendToPatron != nil && *request.PatronInfo.SendToPatron == iso18626.TypeYesNoY) {
		return request, nil
	}
	entry, err := a.pickupLocationEntry(ctx, pr)
	if err != nil {
		return request, err
	}
	address := common.DirectoryShippingAddress(entry)
	if address.Line1 == "" {
		return request, fmt.Errorf("pickup location %s has no shipping address", uuid.UUID(pr.RequesterPickupLocationID.Bytes))
	}
	request, err = deepCopyISO18626Request(request)
	if err != nil {
		return request, err
	}
	// Replace physical delivery addresses while preserving delivery options and electronic addresses.
	replaced := false
	for i := range request.RequestedDeliveryInfo {
		info := &request.RequestedDeliveryInfo[i]
		if info.Address != nil && info.Address.PhysicalAddress != nil {
			info.Address.PhysicalAddress = &address
			replaced = true
		}
	}
	if !replaced {
		request.RequestedDeliveryInfo = append(request.RequestedDeliveryInfo, iso18626.RequestedDeliveryInfo{Address: &iso18626.Address{PhysicalAddress: &address}})
	}
	return request, nil
}

// applyDeliveryEmail adds a delivery email to requests from requesters whose
// illConfig.requesterSource is Staff, unless the request already carries one.
// The address is the first nonblank Directory email of the selected pickup
// location, its parents up to the requester entry, and the requester entry.
// Requests sent to the patron use the patron's own email from PatronInfo when
// there is one, else the requester entry, skipping the pickup location as
// applyPickupLocationAddress does. The email is added here rather than left to
// the client's forwarding, which skips the patron email when any electronic
// delivery address (such as FTP) exists. Finding no address, or failing to look up
// the requester, leaves the request unchanged: the email is optional and must
// not stop the request being sent.
func (a *PatronRequestActionService) applyDeliveryEmail(ctx common.ExtendedContext, pr pr_db.PatronRequest, request iso18626.Request) (iso18626.Request, error) {
	sendToPatron := request.PatronInfo != nil && request.PatronInfo.SendToPatron != nil && *request.PatronInfo.SendToPatron == iso18626.TypeYesNoY
	if hasDeliveryEmail(request) {
		return request, nil
	}
	requester, err := a.requesterPeer(ctx, pr)
	if err != nil {
		ctx.Logger().Warn("cannot read requester source, sending request without a Directory delivery email", "pr_id", pr.ID, "requester", pr.RequesterSymbol.String, "error", err)
		return request, nil
	}
	if !common.RequesterSourceIsStaff(requester.CustomData) {
		return request, nil
	}
	address := ""
	if sendToPatron {
		address = patronDeliveryEmail(request)
	}
	if address == "" {
		var candidates []dirapi.Entry
		if pr.RequesterPickupLocationID.Valid && !sendToPatron {
			candidates, err = a.pickupLocationChain(ctx, pr)
			if err != nil {
				return request, err
			}
		}
		candidates = append(candidates, requester.CustomData)
		for _, entry := range candidates {
			if entry.Email != nil && strings.TrimSpace(*entry.Email) != "" {
				address = strings.TrimSpace(*entry.Email)
				break
			}
		}
	}
	if address == "" {
		ctx.Logger().Debug("no Directory email for staff request delivery", "pr_id", pr.ID, "requester", pr.RequesterSymbol.String)
		return request, nil
	}
	request, err = deepCopyISO18626Request(request)
	if err != nil {
		return request, err
	}
	// Rank the email below every existing delivery option (lower sortOrder is
	// preferred), so enrichment does not change the requested delivery method.
	var sortOrder int64
	for _, info := range request.RequestedDeliveryInfo {
		sortOrder = max(sortOrder, info.SortOrder)
	}
	request.RequestedDeliveryInfo = append(request.RequestedDeliveryInfo, iso18626.RequestedDeliveryInfo{
		SortOrder: sortOrder + 1,
		Address: &iso18626.Address{ElectronicAddress: &iso18626.ElectronicAddress{
			ElectronicAddressType: iso18626.TypeSchemeValuePair{Text: string(iso18626.ElectronicAddressTypeEmail)},
			ElectronicAddressData: address,
		}},
	})
	return request, nil
}

// patronDeliveryEmail returns the first nonblank Email electronic address in
// PatronInfo.Address, or "" when there is none.
func patronDeliveryEmail(request iso18626.Request) string {
	if request.PatronInfo == nil {
		return ""
	}
	for _, addr := range request.PatronInfo.Address {
		electronic := addr.ElectronicAddress
		if electronic != nil && strings.EqualFold(electronic.ElectronicAddressType.Text, string(iso18626.ElectronicAddressTypeEmail)) &&
			strings.TrimSpace(electronic.ElectronicAddressData) != "" {
			return strings.TrimSpace(electronic.ElectronicAddressData)
		}
	}
	return ""
}

func hasDeliveryEmail(request iso18626.Request) bool {
	for _, info := range request.RequestedDeliveryInfo {
		if info.Address == nil || info.Address.ElectronicAddress == nil {
			continue
		}
		electronic := info.Address.ElectronicAddress
		if strings.EqualFold(electronic.ElectronicAddressType.Text, string(iso18626.ElectronicAddressTypeEmail)) &&
			strings.TrimSpace(electronic.ElectronicAddressData) != "" {
			return true
		}
	}
	return false
}

// ErrInvalidPickupLocation identifies a selection the client can correct.
// Directory availability, consistency, and database errors are not validation errors.
var ErrInvalidPickupLocation = errors.New("invalid pickup location")

// ValidateRequesterPickupLocation checks the selected entry's existence and ancestry
// without requiring shipping or LMS data that a later operation may not consume.
func (a *PatronRequestActionService) ValidateRequesterPickupLocation(ctx common.ExtendedContext, pr pr_db.PatronRequest) error {
	if !pr.RequesterPickupLocationID.Valid {
		return nil
	}
	_, err := a.pickupLocationEntry(ctx, pr)
	return err
}

func (a *PatronRequestActionService) pickupLocationEntry(ctx common.ExtendedContext, pr pr_db.PatronRequest) (dirapi.Entry, error) {
	chain, err := a.pickupLocationChain(ctx, pr)
	if err != nil {
		return dirapi.Entry{}, err
	}
	return chain[0], nil
}

// pickupLocationChain returns the selected pickup location followed by its
// parents, ending with the entry that holds the requester symbol.
func (a *PatronRequestActionService) pickupLocationChain(ctx common.ExtendedContext, pr pr_db.PatronRequest) ([]dirapi.Entry, error) {
	requesterSymbol := strings.TrimSpace(pr.RequesterSymbol.String)
	if !pr.RequesterSymbol.Valid || requesterSymbol == "" {
		return nil, fmt.Errorf("%w: pickup location requires a requester symbol", ErrInvalidPickupLocation)
	}
	id := uuid.UUID(pr.RequesterPickupLocationID.Bytes)
	peer, _, err := a.illRepo.GetCachedPeerByDirectoryEntryID(ctx, id, a.directoryLookupAdapter)
	if err != nil {
		if errors.Is(err, ill_db.ErrDirectoryEntryNotFound) {
			return nil, fmt.Errorf("%w: %w", ErrInvalidPickupLocation, err)
		}
		return nil, err
	}
	// UUID lookups use a shared cache. Require the requester
	// symbol on the entry or an ancestor even on cache hits; tenant membership alone does not prove ownership.
	chain := []dirapi.Entry{peer.CustomData}
	visited := map[uuid.UUID]bool{id: true}
	for {
		owner := chain[len(chain)-1]
		if owner.Symbols != nil {
			for _, symbol := range *owner.Symbols {
				authority := symbol.Authority
				if authority == "" {
					authority = "ISIL" // Match the directory adapter's default authority.
				}
				if authority+":"+symbol.Symbol == requesterSymbol {
					return chain, nil
				}
			}
		}
		if owner.Parent == nil {
			break
		}
		parentID := *owner.Parent
		if visited[parentID] {
			return nil, fmt.Errorf("pickup location %s: cycle in directory parent chain", id)
		}
		visited[parentID] = true
		parent, _, err := a.illRepo.GetCachedPeerByDirectoryEntryID(ctx, parentID, a.directoryLookupAdapter)
		if err != nil {
			if errors.Is(err, ill_db.ErrDirectoryEntryNotFound) {
				return nil, fmt.Errorf("%w: pickup location %s: cannot resolve parent: %w", ErrInvalidPickupLocation, id, err)
			}
			return nil, fmt.Errorf("pickup location %s: cannot resolve parent: %w", id, err)
		}
		chain = append(chain, parent.CustomData)
	}
	return nil, fmt.Errorf("%w: pickup location %s is not requester institution %q or one of its branches", ErrInvalidPickupLocation, id, requesterSymbol)
}

func (a *PatronRequestActionService) requesterPickupCode(ctx common.ExtendedContext, pr pr_db.PatronRequest, lmsAdapter lms.LmsAdapter, usesPickupLocation bool) (string, error) {
	if !usesPickupLocation {
		return "", nil
	}
	if !pr.RequesterPickupLocationID.Valid {
		return lmsAdapter.RequesterPickupLocation(), nil
	}
	entry, err := a.pickupLocationEntry(ctx, pr)
	if err != nil {
		return "", err
	}
	if entry.LmsConfig == nil || entry.LmsConfig.RequesterPickupLocation == nil || *entry.LmsConfig.RequesterPickupLocation == "" {
		return "", fmt.Errorf("pickup location %s has no LMS pickup location code", uuid.UUID(pr.RequesterPickupLocationID.Bytes))
	}
	return *entry.LmsConfig.RequesterPickupLocation, nil
}
