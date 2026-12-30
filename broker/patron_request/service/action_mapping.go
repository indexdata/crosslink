package prservice

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/indexdata/crosslink/broker/adapter"
	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/events"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	"github.com/indexdata/crosslink/broker/patron_request/proapi"
	"github.com/indexdata/crosslink/iso18626"
)

type ActionMappingService struct {
	SMService      *StateModelService
	lookupSettings workflowSettingsLookup
}

var defaultStateModelService StateModelService

// NewActionMappingService configures request mappings to use the resolved local peer.
func NewActionMappingService(cache WorkflowPeerCache, directory adapter.DirectoryLookupAdapter) ActionMappingService {
	service := ActionMappingService{SMService: &StateModelService{}}
	if cache != nil && directory != nil {
		service.lookupSettings = cachedWorkflowSettings(cache, directory)
	}
	return service
}

func (r *ActionMappingService) GetActionMapping(request iso18626.Request) (*ActionMapping, error) {
	_, mapping, err := r.ResolveActionMapping(request)
	return mapping, err
}

// ForRequest resolves a request's eligibility without changing the shared mapping.
func (r *ActionMappingService) ForRequest(ctx common.ExtendedContext, pr pr_db.PatronRequest) (*ActionMapping, error) {
	_, mapping, err := r.ResolveForRequest(ctx, pr)
	return mapping, err
}

// ResolveForRequest returns the persisted model key and the request's effective mapping.
func (r *ActionMappingService) ResolveForRequest(ctx common.ExtendedContext, pr pr_db.PatronRequest) (string, *ActionMapping, error) {
	modelKey, mapping, err := r.ResolveActionMapping(pr.IllRequest)
	if err != nil {
		return "", nil, err
	}
	if r.lookupSettings == nil || !mapping.needsIllConfig(pr) {
		return modelKey, mapping, nil
	}
	settings, err := r.lookupSettings(ctx, pr)
	resolved := *mapping
	if err != nil {
		if ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
		ctx.Logger().Debug("workflow ILL settings unavailable", "error", err)
		resolved.context.settingsUnavailable = true
		return modelKey, &resolved, nil
	}
	resolved.context.illConfig = settings
	return modelKey, &resolved, nil
}

func (r *ActionMappingService) GetStateModelForRequest(request iso18626.Request) (*proapi.StateModel, error) {
	name, _, err := r.ResolveActionMapping(request)
	if err != nil {
		return nil, err
	}
	return r.getStateModelService().GetStateModel(name)
}

// ResolveActionMapping selects the state model once and returns both the
// persisted model key and the effective mapping for the request's service type.
func (r *ActionMappingService) ResolveActionMapping(request iso18626.Request) (string, *ActionMapping, error) {
	modelName, serviceType, err := selectStateModel(request)
	if err != nil {
		return "", nil, err
	}
	mapping, err := r.getStateModelService().GetActionMapping(modelName, serviceType)
	if err != nil {
		return "", nil, err
	}
	requestType := workflowRequestType(request)
	if requestType == mapping.context.requestType {
		return modelName, mapping, nil
	}
	resolved := *mapping
	resolved.context.requestType = requestType
	return modelName, &resolved, nil
}

func selectStateModel(request iso18626.Request) (string, proapi.StateModelServiceType, error) {
	if request.ServiceInfo == nil {
		// Preserve the state model used by legacy requests created before service
		// type based model selection was introduced. New ISO requests require
		// serviceInfo and are selected by service type below.
		if _, ok := stateModelsConfig.StateModels[defaultStateModelName]; ok {
			return defaultStateModelName, workflowServiceType(request), nil
		}
		return "", "", fmt.Errorf("cannot select state model without service info: default model not found")
	}

	serviceType := workflowServiceType(request)
	var matches []string
	for name, stateModel := range stateModelsConfig.StateModels {
		if stateModel.Selector != nil && slices.Contains(stateModel.Selector.ServiceType, serviceType) {
			matches = append(matches, name)
		}
	}
	sort.Strings(matches)

	switch len(matches) {
	case 0:
		return "", "", fmt.Errorf("no state model matches service type %q", serviceType)
	case 1:
		return matches[0], serviceType, nil
	default:
		return "", "", fmt.Errorf("multiple state models match service type %q: %s", serviceType, strings.Join(matches, ", "))
	}
}

func (r *ActionMappingService) GetStateModel(modelName string) (*proapi.StateModel, error) {
	return r.getStateModelService().GetStateModel(modelName)
}

func (r *ActionMappingService) getStateModelService() *StateModelService {
	if r.SMService == nil {
		return &defaultStateModelService
	}
	return r.SMService
}

type PatronRequestAction struct {
	actionName pr_db.PatronRequestAction
	auto       bool
	primary    bool
}

type ActionMapping struct {
	StateModelName             string
	context                    workflowContext
	usesIllConfig              bool
	borrowerStateActionMapping map[pr_db.PatronRequestState][]PatronRequestAction
	lenderStateActionMapping   map[pr_db.PatronRequestState][]PatronRequestAction
	borrowerStateConfig        map[pr_db.PatronRequestState]stateConfig
	lenderStateConfig          map[pr_db.PatronRequestState]stateConfig
	borrowerManualCloseStates  []pr_db.PatronRequestState
	lenderManualCloseStates    []pr_db.PatronRequestState
	borrowerInitialStates      []pr_db.PatronRequestState
	lenderInitialStates        []pr_db.PatronRequestState
}

type stateConfig struct {
	appliesTo      *proapi.AppliesTo
	actions        map[pr_db.PatronRequestAction]proapi.ModelAction
	events         map[string]proapi.ModelEvent
	terminal       bool
	needsAttention bool
	closingAction  *pr_db.PatronRequestAction
	editable       bool
}

// NewActionMappingForServiceType builds a mapping containing only states,
// actions, and events that apply to serviceType. The source model is immutable;
// applicability is resolved while the mapping indexes are built.
func NewActionMappingForServiceType(stateModel *proapi.StateModel, serviceType proapi.StateModelServiceType) *ActionMapping {
	r := &ActionMapping{context: workflowContext{serviceType: serviceType, requestType: proapi.StateModelRequestNew}}
	if stateModel == nil || stateModel.States == nil {
		return r
	}
	r.StateModelName = stateModel.Name

	borrowerMap := make(map[pr_db.PatronRequestState][]PatronRequestAction)
	lenderMap := make(map[pr_db.PatronRequestState][]PatronRequestAction)
	borrowerConfig := make(map[pr_db.PatronRequestState]stateConfig)
	lenderConfig := make(map[pr_db.PatronRequestState]stateConfig)

	for _, state := range stateModel.States {
		if !appliesToServiceType(state.AppliesTo, serviceType) {
			continue
		}
		stateName := pr_db.PatronRequestState(state.Name)
		currentStateConfig := stateConfig{
			appliesTo:      state.AppliesTo,
			actions:        make(map[pr_db.PatronRequestAction]proapi.ModelAction),
			events:         make(map[string]proapi.ModelEvent),
			terminal:       false,
			needsAttention: false,
		}
		r.noteIllConfig(state.AppliesTo)
		if state.Terminal != nil && *state.Terminal {
			currentStateConfig.terminal = true
		}
		if state.NeedsAttention != nil && *state.NeedsAttention {
			currentStateConfig.needsAttention = true
		}
		if state.Editable != nil && *state.Editable {
			currentStateConfig.editable = true
		}
		if state.ClosingAction != nil && *state.ClosingAction != "" {
			closingAction := pr_db.PatronRequestAction(*state.ClosingAction)
			currentStateConfig.closingAction = &closingAction
		}
		actionEntries := make([]PatronRequestAction, 0)
		if state.Actions != nil {
			for _, action := range *state.Actions {
				if !appliesToServiceType(action.AppliesTo, serviceType) {
					continue
				}
				entry := PatronRequestAction{actionName: pr_db.PatronRequestAction(action.Name)}
				r.noteIllConfig(action.AppliesTo)
				currentStateConfig.actions[entry.actionName] = action
				if action.Trigger != nil && strings.EqualFold(string(*action.Trigger), string(proapi.Auto)) {
					entry.auto = true
				}
				if (state.PrimaryAction != nil && string(*state.PrimaryAction) == action.Name) ||
					(action.PrimaryFor != nil && matchesServiceType(action.PrimaryFor.ServiceTypes, serviceType)) {
					entry.primary = true
				}
				actionEntries = append(actionEntries, entry)
			}
		}
		if state.Events != nil {
			for _, event := range *state.Events {
				if !appliesToServiceType(event.AppliesTo, serviceType) {
					continue
				}
				r.noteIllConfig(event.AppliesTo)
				currentStateConfig.events[event.Name] = event
			}
		}

		switch state.Side {
		case proapi.REQUESTER:
			borrowerMap[stateName] = actionEntries
			borrowerConfig[stateName] = currentStateConfig
			if state.ManualClose != nil && *state.ManualClose {
				r.borrowerManualCloseStates = append(r.borrowerManualCloseStates, stateName)
			}
			if state.Initial != nil && *state.Initial {
				r.borrowerInitialStates = append(r.borrowerInitialStates, stateName)
			}
		case proapi.SUPPLIER:
			lenderMap[stateName] = actionEntries
			lenderConfig[stateName] = currentStateConfig
			if state.ManualClose != nil && *state.ManualClose {
				r.lenderManualCloseStates = append(r.lenderManualCloseStates, stateName)
			}
			if state.Initial != nil && *state.Initial {
				r.lenderInitialStates = append(r.lenderInitialStates, stateName)
			}
		}
	}

	r.borrowerStateActionMapping = borrowerMap
	r.lenderStateActionMapping = lenderMap
	r.borrowerStateConfig = borrowerConfig
	r.lenderStateConfig = lenderConfig

	return r
}

func appliesToServiceType(appliesTo *proapi.AppliesTo, serviceType proapi.StateModelServiceType) bool {
	return appliesTo == nil || matchesServiceType(appliesTo.ServiceTypes, serviceType)
}

func (r *ActionMapping) noteIllConfig(condition *proapi.AppliesTo) {
	r.usesIllConfig = r.usesIllConfig || (condition != nil && condition.IllConfig != nil)
}

func (r *ActionMapping) needsIllConfig(pr pr_db.PatronRequest) bool {
	if r.usesIllConfig {
		return true
	}
	config, _ := r.getStateConfig(pr)
	for _, action := range config.actions {
		if action.AutoWhen != nil && action.AutoWhen.IllConfig != nil && r.context.matchesRequest(action.AutoWhen) {
			return true
		}
	}
	return false
}

func (r *ActionMapping) GetActionsForPatronRequest(pr pr_db.PatronRequest) []pr_db.PatronRequestAction {
	info := r.GetAllowedActionsForPatronRequest(pr, true)
	actions := make([]pr_db.PatronRequestAction, 0, len(info.Actions))
	for _, action := range info.Actions {
		actions = append(actions, pr_db.PatronRequestAction(action.Name))
	}
	return actions
}

func (r *ActionMapping) GetAllowedActionsForPatronRequest(pr pr_db.PatronRequest, available bool) proapi.AllowedActions {
	prLastActionFailed := strings.EqualFold(pr.LastActionResult.String, string(events.EventStatusError)) ||
		strings.EqualFold(pr.LastActionResult.String, string(events.EventStatusProblem))
	hasFailed := false
	var actionEntries []PatronRequestAction
	var builtInActions []proapi.ActionCapability
	capabilities := BuiltInStateModelCapabilities()
	if pr.Side == SideBorrowing {
		builtInActions = capabilities.RequesterActions
		actionEntries = r.borrowerStateActionMapping[pr.State]
	} else {
		builtInActions = capabilities.SupplierActions
		actionEntries = r.lenderStateActionMapping[pr.State]
	}
	allowedActions := proapi.AllowedActions{
		Actions: []proapi.AllowedAction{},
	}
	config, _ := r.getStateConfig(pr)
	for _, action := range actionEntries {
		declaration := config.actions[action.actionName]
		if !r.IsActionSupported(pr, action.actionName) {
			continue
		}
		name := string(action.actionName)
		if pr.LastAction.String == name && prLastActionFailed {
			hasFailed = true
		}
		if trigger := declaration.Trigger; trigger != nil && strings.EqualFold(string(*trigger), string(proapi.Background)) {
			continue
		}
		if action.auto && !hasFailed {
			continue
		}
		for _, capability := range builtInActions {
			if capability.Name == name {
				var primary *bool
				if action.primary {
					primary = new(bool)
					*primary = true
				}
				allowedActions.Actions = append(allowedActions.Actions,
					proapi.AllowedAction{
						Name:       capability.Name,
						Parameters: capability.Parameters,
						Primary:    primary,
						Available:  available,
					})
			}
		}
	}
	return allowedActions
}

func (r *ActionMapping) IsActionAvailable(pr pr_db.PatronRequest, action pr_db.PatronRequestAction) bool {
	actions := r.GetActionsForPatronRequest(pr)
	return slices.Contains(actions, action)
}

func (r *ActionMapping) IsActionSupported(pr pr_db.PatronRequest, action pr_db.PatronRequestAction) bool {
	stateConfig, ok := r.getStateConfig(pr)
	if !ok || (action == BorrowerActionRerequest && pr.NextReqID.Valid) {
		return false
	}
	declaration, ok := stateConfig.actions[action]
	if !ok || !r.context.matches(declaration.AppliesTo) {
		return false
	}
	transitions := declaration.Transitions
	return transitions == nil || (r.canTransition(pr, transitions.Success) &&
		r.canTransition(pr, transitions.Failure) && r.canTransition(pr, transitions.Review))
}

func (r *ActionMapping) IsTransitionAction(pr pr_db.PatronRequest, action pr_db.PatronRequestAction) bool {
	if !r.IsActionSupported(pr, action) {
		return false
	}
	capability, ok := getActionCapability(pr.Side, action)
	return ok && isTransitionCapability(capability)
}

func (r *ActionMapping) GetActionTransition(pr pr_db.PatronRequest, action pr_db.PatronRequestAction, outcome string) (pr_db.PatronRequestState, bool) {
	if !r.IsActionSupported(pr, action) {
		return "", false
	}
	stateConfig, _ := r.getStateConfig(pr)
	actionConfig := stateConfig.actions[action]
	if actionConfig.Transitions == nil {
		return "", false
	}
	switch outcome {
	case ActionOutcomeSuccess:
		if actionConfig.Transitions.Success != nil && *actionConfig.Transitions.Success != "" {
			return pr_db.PatronRequestState(*actionConfig.Transitions.Success), true
		}
	case ActionOutcomeFailure:
		if actionConfig.Transitions.Failure != nil && *actionConfig.Transitions.Failure != "" {
			return pr_db.PatronRequestState(*actionConfig.Transitions.Failure), true
		}
	case ActionOutcomeReview:
		if actionConfig.Transitions.Review != nil && *actionConfig.Transitions.Review != "" {
			return pr_db.PatronRequestState(*actionConfig.Transitions.Review), true
		}
	}
	return "", false
}

// canContinueAction uses the source state's declaration independently of the
// outcome binding. Only completed action results can be tolerated.
func (r *ActionMapping) canContinueAction(pr pr_db.PatronRequest, action pr_db.PatronRequestAction, status events.EventStatus) bool {
	if status == events.EventStatusSuccess {
		return true
	}
	if status != events.EventStatusProblem && status != events.EventStatusError {
		return false
	}
	config, ok := r.getStateConfig(pr)
	if !ok {
		return false
	}
	declaration, ok := config.actions[action]
	return ok && declaration.ContinueOn != nil &&
		slices.Contains(*declaration.ContinueOn, proapi.ModelActionContinueOn(status))
}

func (r *ActionMapping) GetEventTransition(pr pr_db.PatronRequest, eventName string) (pr_db.PatronRequestState, bool, bool) {
	stateConfig, ok := r.getStateConfig(pr)
	if !ok {
		return "", false, false
	}
	eventConfig, ok := stateConfig.events[eventName]
	if !ok || !r.context.matches(eventConfig.AppliesTo) || !r.canTransition(pr, eventConfig.Transition) {
		return "", false, false
	}
	if eventConfig.Transition == nil || *eventConfig.Transition == "" {
		return "", false, true
	}
	return pr_db.PatronRequestState(*eventConfig.Transition), true, true
}

func (r *ActionMapping) GetAutoActionsForState(pr pr_db.PatronRequest) []proapi.ModelAction {
	stateConfig, ok := r.getStateConfig(pr)
	actions := []proapi.ModelAction{}
	if !ok || !r.context.matches(stateConfig.appliesTo) {
		return actions
	}
	entries := r.borrowerStateActionMapping[pr.State]
	if pr.Side == SideLending {
		entries = r.lenderStateActionMapping[pr.State]
	}
	for _, entry := range entries {
		action := stateConfig.actions[entry.actionName]
		if r.IsActionSupported(pr, entry.actionName) &&
			(entry.auto || (action.AutoWhen != nil && r.context.matches(action.AutoWhen))) {
			actions = append(actions, action)
		}
	}
	return actions
}

// GetInitialState returns the initial state for the given side, as defined in the state model.
func (r *ActionMapping) GetInitialState(side pr_db.PatronRequestSide) (pr_db.PatronRequestState, bool) {
	switch side {
	case SideBorrowing:
		return r.eligibleState(side, r.borrowerInitialStates)
	case SideLending:
		return r.eligibleState(side, r.lenderInitialStates)
	}
	return "", false
}

func (r *ActionMapping) GetManualCloseState(pr pr_db.PatronRequest) (pr_db.PatronRequestState, bool) {
	switch pr.Side {
	case SideBorrowing:
		return r.eligibleState(pr.Side, r.borrowerManualCloseStates)
	case SideLending:
		return r.eligibleState(pr.Side, r.lenderManualCloseStates)
	}
	return "", false
}

func (r *ActionMapping) IsTerminalState(pr pr_db.PatronRequest) bool {
	stateConfig, ok := r.getStateConfig(pr)
	return ok && stateConfig.terminal
}

func (r *ActionMapping) IsEditableState(pr pr_db.PatronRequest) bool {
	stateConfig, ok := r.getStateConfig(pr)
	return ok && stateConfig.editable
}

// IsStateSupported checks whether a persisted state belongs to the request's
// side, service type, and request type. Settings edits may leave a request in
// a state that is no longer available for entry.
func (r *ActionMapping) IsStateSupported(pr pr_db.PatronRequest) bool {
	_, ok := r.getStateConfig(pr)
	return ok
}

func (r *ActionMapping) GetClosingAction(pr pr_db.PatronRequest) *pr_db.PatronRequestAction {
	config, ok := r.getStateConfig(pr)
	if !ok || config.closingAction == nil || !r.IsActionSupported(pr, *config.closingAction) {
		return nil
	}
	return config.closingAction
}

func (r *ActionMapping) eligibleState(side pr_db.PatronRequestSide, candidates []pr_db.PatronRequestState) (pr_db.PatronRequestState, bool) {
	for _, state := range candidates {
		if r.matchesState(side, state) {
			return state, true
		}
	}
	return "", false
}

func (r *ActionMapping) matchesState(side pr_db.PatronRequestSide, state pr_db.PatronRequestState) bool {
	config, ok := r.getStateConfig(pr_db.PatronRequest{Side: side, State: state})
	return ok && r.context.matches(config.appliesTo)
}

func (r *ActionMapping) canTransition(pr pr_db.PatronRequest, target *string) bool {
	return target == nil || *target == "" || *target == string(pr.State) ||
		r.matchesState(pr.Side, pr_db.PatronRequestState(*target))
}

// A persisted state may outlive its eligibility for entry after a settings edit.
// Keep its declaration available for manual recovery and check each exit anew.
func (r *ActionMapping) getStateConfig(pr pr_db.PatronRequest) (stateConfig, bool) {
	if pr.Side == SideBorrowing {
		cfg, ok := r.borrowerStateConfig[pr.State]
		return cfg, ok && r.context.matchesRequest(cfg.appliesTo)
	}
	if pr.Side == SideLending {
		cfg, ok := r.lenderStateConfig[pr.State]
		return cfg, ok && r.context.matchesRequest(cfg.appliesTo)
	}
	return stateConfig{}, false
}
