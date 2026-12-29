package prservice

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	"github.com/indexdata/crosslink/broker/patron_request/proapi"
	"github.com/indexdata/crosslink/iso18626"
)

var errNotFound = fmt.Errorf("state model not found")

const (
	defaultStateModelName = "default"
	legacyStateModelName  = "returnables"
)

func canonicalStateModelName(modelName string) string {
	if modelName == legacyStateModelName {
		return defaultStateModelName
	}
	return modelName
}

type StateModelService struct {
	stateMap         map[string]*proapi.StateModel
	actionMappingMap map[actionMappingKey]*ActionMapping
	mu               sync.RWMutex
	actionMappingMu  sync.RWMutex
}

type actionMappingKey struct {
	modelName   string
	serviceType proapi.StateModelServiceType
}

type StateModelsConfig struct {
	StateModels         map[string]proapi.StateModel `json:"stateModels"`
	BatchActionDefaults []proapi.BatchActionDefault  `json:"batchActionDefaults"`
	TemplateDefaults    []proapi.TemplateProperties  `json:"templateDefaults"`
}

func (s *StateModelService) GetStateModel(modelName string) (*proapi.StateModel, error) {
	modelName = canonicalStateModelName(modelName)
	s.mu.RLock()
	if s.stateMap != nil {
		if stateModel, ok := s.stateMap[modelName]; ok {
			s.mu.RUnlock()
			return stateModel, nil
		}
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.stateMap == nil {
		s.stateMap = make(map[string]*proapi.StateModel)
	}

	stateModel, ok := s.stateMap[modelName]

	if ok {
		return stateModel, nil
	}

	stateModel, err := LoadStateModelByName(modelName)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return nil, nil
		}
		return nil, err
	}
	s.stateMap[modelName] = stateModel
	return stateModel, nil
}

// ValidateImportState verifies that an imported patron-request state belongs to
// the selected model, side, service type, and request type. An import restores
// existing state, so it remains valid after a change to institution settings.
// The return value is the state declaration's terminal flag.
func (s *StateModelService) ValidateImportState(
	modelName string,
	request iso18626.Request,
	side pr_db.PatronRequestSide,
	state pr_db.PatronRequestState,
) (bool, error) {
	stateModel, err := s.GetStateModel(modelName)
	if err != nil {
		return false, fmt.Errorf("load state model %q: %w", modelName, err)
	}
	if stateModel == nil {
		return false, fmt.Errorf("state model %q not found", modelName)
	}

	var modelSide proapi.ModelStateSide
	switch side {
	case SideBorrowing:
		modelSide = proapi.REQUESTER
	case SideLending:
		modelSide = proapi.SUPPLIER
	default:
		return false, fmt.Errorf("unsupported patron request side %q", side)
	}

	if request.ServiceInfo == nil {
		return false, fmt.Errorf("service info is required to validate imported state %q", state)
	}
	serviceType := proapi.StateModelServiceType(request.ServiceInfo.ServiceType)
	ctx := workflowContext{serviceType: serviceType, requestType: workflowRequestType(request)}

	for _, modelState := range stateModel.States {
		if modelState.Name == string(state) && modelState.Side == modelSide &&
			ctx.matchesRequest(modelState.AppliesTo) {
			return modelState.Terminal != nil && *modelState.Terminal, nil
		}
	}

	return false, fmt.Errorf(
		"state %q is not supported by state model %q for side %q and service type %q",
		state, modelName, side, serviceType,
	)
}

func (s *StateModelService) GetActionMapping(modelName string, serviceType proapi.StateModelServiceType) (*ActionMapping, error) {
	modelName = canonicalStateModelName(modelName)
	key := actionMappingKey{modelName: modelName, serviceType: serviceType}
	s.actionMappingMu.RLock()
	if mapping, ok := s.actionMappingMap[key]; ok {
		s.actionMappingMu.RUnlock()
		return mapping, nil
	}
	s.actionMappingMu.RUnlock()

	stateModel, err := s.GetStateModel(modelName)
	if err != nil {
		return nil, err
	}
	if stateModel == nil {
		return nil, errNotFound
	}
	mapping := NewActionMappingForServiceType(stateModel, serviceType)

	s.actionMappingMu.Lock()
	defer s.actionMappingMu.Unlock()
	if existing, ok := s.actionMappingMap[key]; ok {
		return existing, nil
	}
	if s.actionMappingMap == nil {
		s.actionMappingMap = make(map[actionMappingKey]*ActionMapping)
	}
	s.actionMappingMap[key] = mapping
	return mapping, nil
}

//go:embed statemodels/state-models.json
var stateModelsFile []byte
var stateModelsConfig StateModelsConfig

// LoadStateModelByName returns a deep copy of the named state model so that
// callers (and the validation/caching layer) cannot accidentally mutate the
// global embedded defaults through shared slice/map backing arrays.
func LoadStateModelByName(modelName string) (*proapi.StateModel, error) {
	modelName = canonicalStateModelName(modelName)
	src, ok := stateModelsConfig.StateModels[modelName]
	if !ok {
		return nil, errNotFound
	}
	// Deep-copy via JSON round-trip: marshal the source value then unmarshal
	// into a fresh struct, ensuring no slice or map is shared with the global
	// stateModelsConfig.
	raw, err := json.Marshal(src)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal state model %q: %w", modelName, err)
	}
	var stateModel proapi.StateModel
	if err := json.Unmarshal(raw, &stateModel); err != nil {
		return nil, fmt.Errorf("failed to unmarshal state model %q: %w", modelName, err)
	}
	if err := ValidateStateModel(&stateModel); err != nil {
		return nil, err
	}
	return &stateModel, nil
}

func init() {
	if err := json.Unmarshal(stateModelsFile, &stateModelsConfig); err != nil {
		panic("failed to parse state-models.json: " + err.Error())
	}
}

func ValidateStateModel(stateModel *proapi.StateModel) error {
	if stateModel == nil {
		return fmt.Errorf("state model is nil")
	}
	if err := validateCheckLimitCountedStates(stateModel); err != nil {
		return err
	}
	serviceTypes, contextualErrors, err := validateApplicability(stateModel)
	if err != nil {
		return err
	}
	for _, serviceType := range serviceTypes {
		if err := validateUniqueWorkflowDefinitions(stateModel, serviceType); err != nil {
			return err
		}
		mapping := NewActionMappingForServiceType(stateModel, serviceType)
		for _, requestType := range []proapi.StateModelRequestType{proapi.StateModelRequestNew, proapi.StateModelRequestRetry, proapi.StateModelRequestReminder} {
			for _, settings := range workflowSettingCombinations {
				ctx := workflowContext{serviceType: serviceType, requestType: requestType, illConfig: settings}
				if err := validateStateModelForContext(stateModel, ctx); err != nil {
					if !contextualErrors {
						return err
					}
					return fmt.Errorf("state model is invalid for service type %s, request type %s and ILL settings %+v: %w", serviceType, requestType, settings, err)
				}
			}
			mapping.context.requestType = requestType
			if err := validateSettingsRecovery(stateModel, mapping); err != nil {
				return fmt.Errorf("state model is invalid for service type %s, request type %s: %w", serviceType, requestType, err)
			}
		}
	}
	return nil
}

// A settings edit can affect the exits from a state even when the state itself
// is unconditional. Compare the available exits for requests in that state.
func validateSettingsRecovery(model *proapi.StateModel, mapping *ActionMapping) error {
	if !mapping.usesIllConfig {
		return nil
	}
	for _, state := range model.States {
		if (state.Terminal != nil && *state.Terminal) || !mapping.context.matchesRequest(state.AppliesTo) {
			continue
		}
		pr := pr_db.PatronRequest{Side: SideBorrowing, State: pr_db.PatronRequestState(state.Name)}
		if state.Side == proapi.SUPPLIER {
			pr.Side = SideLending
		}
		var hasExit, losesExit bool
		for _, settings := range workflowSettingCombinations {
			mapping.context.illConfig = settings
			if hasWorkflowExit(mapping, pr) {
				hasExit = true
			} else {
				losesExit = true
			}
		}
		if hasExit && losesExit {
			return fmt.Errorf("state %s side %s can lose all exits after ILL settings change", state.Name, state.Side)
		}
	}
	return nil
}

func hasWorkflowExit(mapping *ActionMapping, pr pr_db.PatronRequest) bool {
	if _, ok := mapping.GetManualCloseState(pr); ok {
		return true
	}
	config, _ := mapping.getStateConfig(pr)
	for action, declaration := range config.actions {
		// Recovery is evaluated for requests already in the state.
		if declaration.Trigger != nil && *declaration.Trigger == proapi.Auto {
			continue
		}
		for _, outcome := range []string{ActionOutcomeSuccess, ActionOutcomeReview, ActionOutcomeFailure} {
			if target, ok := mapping.GetActionTransition(pr, action, outcome); ok && target != pr.State {
				return true
			}
		}
	}
	for event := range config.events {
		if target, ok, _ := mapping.GetEventTransition(pr, event); ok && target != pr.State {
			return true
		}
	}
	return false
}

func validateCheckLimitCountedStates(stateModel *proapi.StateModel) error {
	requesterStates := make(map[string]struct{})
	for _, state := range stateModel.States {
		if state.Side == proapi.REQUESTER {
			requesterStates[state.Name] = struct{}{}
		}
	}

	var expected []string
	for _, state := range stateModel.States {
		if state.Side != proapi.REQUESTER || state.Actions == nil {
			continue
		}
		for _, action := range *state.Actions {
			if action.Name != string(BorrowerActionCheckLimit) {
				continue
			}
			if action.Params == nil || action.Params.CountedStates == nil || len(*action.Params.CountedStates) == 0 {
				return fmt.Errorf("action check-limit in state %s must define non-empty params.countedStates", state.Name)
			}

			seen := make(map[string]struct{}, len(*action.Params.CountedStates))
			for _, countedState := range *action.Params.CountedStates {
				if _, duplicate := seen[countedState]; duplicate {
					return fmt.Errorf("action check-limit in state %s params.countedStates contains duplicate requester state %s", state.Name, countedState)
				}
				seen[countedState] = struct{}{}
				if _, ok := requesterStates[countedState]; !ok {
					return fmt.Errorf("action check-limit in state %s params.countedStates contains unknown requester state %s", state.Name, countedState)
				}
			}

			normalized := slices.Clone(*action.Params.CountedStates)
			slices.Sort(normalized)
			if expected == nil {
				expected = normalized
			} else if !slices.Equal(expected, normalized) {
				return fmt.Errorf("all check-limit actions must define the same params.countedStates")
			}
		}
	}
	return nil
}

func validateApplicability(stateModel *proapi.StateModel) ([]proapi.StateModelServiceType, bool, error) {
	var serviceTypes []proapi.StateModelServiceType
	selected := make(map[proapi.StateModelServiceType]struct{})
	if stateModel.Selector != nil {
		if len(stateModel.Selector.ServiceType) == 0 {
			return nil, false, fmt.Errorf("state model selector serviceType must not be empty")
		}
		for _, serviceType := range stateModel.Selector.ServiceType {
			if !serviceType.Valid() {
				return nil, false, fmt.Errorf("state model selector contains unsupported service type %s", serviceType)
			}
			if _, duplicate := selected[serviceType]; duplicate {
				return nil, false, fmt.Errorf("state model selector contains duplicate service type %s", serviceType)
			}
			selected[serviceType] = struct{}{}
			serviceTypes = append(serviceTypes, serviceType)
		}
	}

	hasAppliesTo := false
	validateServiceTypes := func(label string, types []proapi.StateModelServiceType) error {
		if len(types) == 0 {
			return fmt.Errorf("%s must not be empty", label)
		}
		seen := make(map[proapi.StateModelServiceType]struct{})
		for _, serviceType := range types {
			if !serviceType.Valid() {
				return fmt.Errorf("%s contains unsupported service type %s", label, serviceType)
			}
			if _, duplicate := seen[serviceType]; duplicate {
				return fmt.Errorf("%s contains duplicate service type %s", label, serviceType)
			}
			seen[serviceType] = struct{}{}
			if stateModel.Selector != nil {
				if _, ok := selected[serviceType]; !ok {
					return fmt.Errorf("%s includes service type %s not handled by the state model selector", label, serviceType)
				}
			}
		}
		return nil
	}
	validate := func(label string, condition *proapi.AppliesTo) error {
		if condition == nil {
			return nil
		}
		hasAppliesTo = true
		if condition.ServiceTypes != nil {
			if err := validateServiceTypes(label+".serviceTypes", condition.ServiceTypes); err != nil {
				return err
			}
		}
		return validateWorkflowCondition(label, condition)
	}

	for _, state := range stateModel.States {
		stateLabel := fmt.Sprintf("state %s side %s", state.Name, state.Side)
		if err := validate(stateLabel+" appliesTo", state.AppliesTo); err != nil {
			return nil, false, err
		}
		if state.Actions != nil {
			for _, action := range *state.Actions {
				actionLabel := fmt.Sprintf("action %s in %s", action.Name, stateLabel)
				if err := validate(actionLabel+" appliesTo", action.AppliesTo); err != nil {
					return nil, false, err
				}
				if err := validate(actionLabel+" autoWhen", action.AutoWhen); err != nil {
					return nil, false, err
				}
				if action.Trigger != nil && !action.Trigger.Valid() {
					return nil, false, fmt.Errorf("%s has invalid trigger %q", actionLabel, *action.Trigger)
				}
				if action.AutoWhen != nil && action.Trigger != nil && *action.Trigger != proapi.Manual {
					return nil, false, fmt.Errorf("%s autoWhen requires a manual or omitted trigger", actionLabel)
				}
				if err := validateApplicabilitySubset(actionLabel, action.AppliesTo, state.AppliesTo); err != nil {
					return nil, false, err
				}
				if action.PrimaryFor != nil {
					hasAppliesTo = true
					if err := validateServiceTypes(actionLabel+" primaryFor.serviceTypes", action.PrimaryFor.ServiceTypes); err != nil {
						return nil, false, err
					}
					condition := &proapi.AppliesTo{ServiceTypes: action.PrimaryFor.ServiceTypes}
					if err := validateApplicabilitySubset(actionLabel+" primaryFor", condition, action.AppliesTo); err != nil {
						return nil, false, err
					}
					if err := validateApplicabilitySubset(actionLabel+" primaryFor", condition, state.AppliesTo); err != nil {
						return nil, false, err
					}
				}
			}
		}
		if state.Events != nil {
			for _, event := range *state.Events {
				eventLabel := fmt.Sprintf("event %s in %s", event.Name, stateLabel)
				if err := validate(eventLabel+" appliesTo", event.AppliesTo); err != nil {
					return nil, false, err
				}
				if err := validateApplicabilitySubset(eventLabel, event.AppliesTo, state.AppliesTo); err != nil {
					return nil, false, err
				}
			}
		}
	}
	if stateModel.Selector == nil {
		if hasAppliesTo {
			serviceTypes = []proapi.StateModelServiceType{proapi.Copy, proapi.Loan, proapi.CopyOrLoan}
		} else {
			// The choice is immaterial for an unconditional model and preserves the
			// historical, unqualified validation error messages.
			serviceTypes = []proapi.StateModelServiceType{proapi.Loan}
		}
	}
	return serviceTypes, stateModel.Selector != nil || hasAppliesTo, nil
}

func validateApplicabilitySubset(label string, child *proapi.AppliesTo, parent *proapi.AppliesTo) error {
	if child == nil || parent == nil {
		return nil
	}
	for _, serviceType := range child.ServiceTypes {
		if !matchesServiceType(parent.ServiceTypes, serviceType) {
			return fmt.Errorf("%s includes service type %s excluded by its parent", label, serviceType)
		}
	}
	for _, requestType := range child.RequestTypes {
		if parent.RequestTypes != nil && !slices.Contains(parent.RequestTypes, requestType) {
			return fmt.Errorf("%s includes request type %s excluded by its parent", label, requestType)
		}
	}
	for _, settings := range workflowSettingCombinations {
		if settings.matches(child.IllConfig) && settings.matches(parent.IllConfig) {
			return nil
		}
	}
	return fmt.Errorf("%s has ILL settings that conflict with its parent", label)
}

func validateUniqueWorkflowDefinitions(model *proapi.StateModel, serviceType proapi.StateModelServiceType) error {
	states := make(map[[2]string]bool)
	for _, state := range model.States {
		if !appliesToServiceType(state.AppliesTo, serviceType) {
			continue
		}
		key := [2]string{string(state.Side), state.Name}
		if states[key] {
			return fmt.Errorf("state %s is defined multiple times for side %s", state.Name, state.Side)
		}
		states[key] = true
		actions := make(map[string]bool)
		if state.Actions != nil {
			for _, action := range *state.Actions {
				if appliesToServiceType(action.AppliesTo, serviceType) {
					if actions[action.Name] {
						return fmt.Errorf("action %s is defined multiple times in state %s side %s", action.Name, state.Name, state.Side)
					}
					actions[action.Name] = true
				}
			}
		}
		events := make(map[string]bool)
		if state.Events != nil {
			for _, event := range *state.Events {
				if appliesToServiceType(event.AppliesTo, serviceType) {
					if events[event.Name] {
						return fmt.Errorf("event %s is defined multiple times in state %s side %s", event.Name, state.Name, state.Side)
					}
					events[event.Name] = true
				}
			}
		}
	}
	return nil
}

func validateStateModelForContext(stateModel *proapi.StateModel, ctx workflowContext) error {
	c := BuiltInStateModelCapabilities()
	definedStates := map[proapi.ModelStateSide]map[string]struct{}{
		proapi.REQUESTER: {},
		proapi.SUPPLIER:  {},
	}
	terminalStates := map[proapi.ModelStateSide]map[string]struct{}{
		proapi.REQUESTER: {},
		proapi.SUPPLIER:  {},
	}
	manualCloseStates := map[proapi.ModelStateSide]string{}
	initialStates := map[proapi.ModelStateSide]string{}
	sides := map[proapi.ModelStateSide]bool{}
	recoveryStates := []proapi.ModelState{}
	// Pass 1: validate all states and collect the state set defined in this model.

	for _, state := range stateModel.States {
		if !appliesToServiceType(state.AppliesTo, ctx.serviceType) {
			continue
		}
		sides[state.Side] = true
		if !ctx.matches(state.AppliesTo) {
			if state.AppliesTo != nil && state.AppliesTo.IllConfig != nil &&
				(state.Terminal == nil || !*state.Terminal) && ctx.matchesRequest(state.AppliesTo) {
				recoveryStates = append(recoveryStates, state)
			}
			continue
		}
		var builtInStates []string
		switch state.Side {
		case proapi.REQUESTER:
			builtInStates = c.RequesterStates
		case proapi.SUPPLIER:
			builtInStates = c.SupplierStates
		default:
			return fmt.Errorf("state %s has unsupported side %s", state.Name, state.Side)
		}
		if initial, ok := initialStates[state.Side]; ok && state.Initial != nil && *state.Initial {
			return fmt.Errorf("initial state defined multiple times for side %s: %s and %s", state.Side, initial, state.Name)
		}
		if state.Initial != nil && *state.Initial {
			initialStates[state.Side] = state.Name
		}
		if !slices.Contains(builtInStates, state.Name) {
			return fmt.Errorf("state %s is not a built-in %s state", state.Name, strings.ToLower(string(state.Side)))
		}
		definedStates[state.Side][state.Name] = struct{}{}
		if state.Terminal != nil && *state.Terminal {
			terminalStates[state.Side][state.Name] = struct{}{}
		}
		if state.ManualClose != nil && *state.ManualClose {
			if state.Terminal == nil || !*state.Terminal {
				return fmt.Errorf("manualClose state %s side %s must be terminal", state.Name, state.Side)
			}
			if existing, exists := manualCloseStates[state.Side]; exists {
				return fmt.Errorf("manualClose state defined multiple times for side %s: %s and %s", state.Side, existing, state.Name)
			}
			manualCloseStates[state.Side] = state.Name
		}
	}

	// Pass 2: check that each side has an initial state defined if it has any states defined.
	for side := range sides {
		if initialStates[side] == "" {
			return fmt.Errorf("initial state not defined for side %s", side)
		}
	}
	for _, state := range recoveryStates {
		if manualCloseStates[state.Side] == "" {
			return fmt.Errorf("state %s side %s needs a manual-close state available after ILL settings change", state.Name, state.Side)
		}
	}

	// Pass 3: validate actions/events and their transitions.
	for _, state := range stateModel.States {
		if !ctx.matches(state.AppliesTo) {
			continue
		}
		var allowedActions []proapi.ActionCapability
		var allowedEvents []string
		var allowedEventsSide string
		allowedTransitionTargets := definedStates[state.Side]
		if state.Side == proapi.REQUESTER {
			allowedActions = c.RequesterActions
			allowedEvents = c.SupplierMessageEvents
			allowedEventsSide = strings.ToLower(string(proapi.SUPPLIER))
		} else {
			allowedActions = c.SupplierActions
			allowedEvents = c.RequesterMessageEvents
			allowedEventsSide = strings.ToLower(string(proapi.REQUESTER))
		}
		if state.Actions != nil {
			for _, action := range *state.Actions {
				if !ctx.matches(action.AppliesTo) {
					continue
				}
				capabilityIndex := slices.IndexFunc(allowedActions, func(a proapi.ActionCapability) bool {
					return a.Name == action.Name
				})
				if capabilityIndex == -1 {
					return fmt.Errorf("action %s in state %s is not a built-in %s action", action.Name, state.Name, strings.ToLower(string(state.Side)))
				}
				if err := validateActionContinueOn(action, state.Name); err != nil {
					return err
				}
				if err := validateActionTransitions(action, state.Name, allowedTransitionTargets, isTransitionCapability(allowedActions[capabilityIndex])); err != nil {
					return err
				}
			}
		}
		primaryActions := make(map[string]struct{})
		if state.Actions != nil {
			for _, action := range *state.Actions {
				if !ctx.matches(action.AppliesTo) {
					continue
				}
				if action.PrimaryFor != nil && matchesServiceType(action.PrimaryFor.ServiceTypes, ctx.serviceType) {
					primaryActions[action.Name] = struct{}{}
				}
				if state.PrimaryAction != nil && action.Name == *state.PrimaryAction {
					primaryActions[action.Name] = struct{}{}
				}
			}
		}
		if state.PrimaryAction != nil {
			if _, found := primaryActions[*state.PrimaryAction]; !found {
				return fmt.Errorf("primary action %s undefined in state %s side %s", *state.PrimaryAction, state.Name, state.Side)
			}
		}
		if len(primaryActions) > 1 {
			return fmt.Errorf("primary action defined multiple times in state %s side %s", state.Name, state.Side)
		}

		if state.ClosingAction != nil {
			closingActionIndex := -1
			if state.Actions != nil {
				closingActionIndex = slices.IndexFunc(*state.Actions, func(a proapi.ModelAction) bool {
					return ctx.matches(a.AppliesTo) && a.Name == string(*state.ClosingAction)
				})
			}
			if closingActionIndex == -1 {
				return fmt.Errorf("closing action %s undefined in state %s side %s", *state.ClosingAction, state.Name, state.Side)
			}
			closingAction := (*state.Actions)[closingActionIndex]
			if closingAction.Transitions == nil || closingAction.Transitions.Success == nil || *closingAction.Transitions.Success == "" {
				return fmt.Errorf("closing action %s in state %s side %s must define a success transition", *state.ClosingAction, state.Name, state.Side)
			}
			target := *closingAction.Transitions.Success
			if _, terminal := terminalStates[state.Side][target]; !terminal {
				return fmt.Errorf("closing action %s in state %s side %s has non-terminal success transition target %s", *state.ClosingAction, state.Name, state.Side, target)
			}
		}
		if state.Events != nil {
			for _, event := range *state.Events {
				if !ctx.matches(event.AppliesTo) {
					continue
				}
				if !slices.Contains(allowedEvents, event.Name) {
					return fmt.Errorf("event %s in state %s is not a built-in %s message event", event.Name, state.Name, allowedEventsSide)
				}
				if err := validateEventTransition(event, state.Name, allowedTransitionTargets); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

func validateActionContinueOn(action proapi.ModelAction, stateName string) error {
	if action.ContinueOn == nil {
		return nil
	}
	seen := make(map[proapi.ModelActionContinueOn]bool)
	for _, status := range *action.ContinueOn {
		if !status.Valid() {
			return fmt.Errorf("action %s in state %s has invalid continueOn status %q", action.Name, stateName, status)
		}
		if seen[status] {
			return fmt.Errorf("action %s in state %s repeats continueOn status %q", action.Name, stateName, status)
		}
		seen[status] = true
	}
	return nil
}

func validateActionTransitions(action proapi.ModelAction, stateName string, allowedTransitionTargets map[string]struct{}, transitionAction bool) error {
	if transitionAction &&
		(action.Transitions == nil || action.Transitions.Success == nil || *action.Transitions.Success == "") {
		return fmt.Errorf("transition action %s in state %s must define a success transition", action.Name, stateName)
	}
	if action.Transitions == nil {
		return nil
	}
	if action.Transitions.Success != nil && *action.Transitions.Success != "" {
		target := *action.Transitions.Success
		if !hasTransitionTarget(allowedTransitionTargets, target) {
			return fmt.Errorf("action %s in state %s has invalid success transition target %s", action.Name, stateName, target)
		}
	}
	if action.Transitions.Failure != nil && *action.Transitions.Failure != "" {
		target := *action.Transitions.Failure
		if !hasTransitionTarget(allowedTransitionTargets, target) {
			return fmt.Errorf("action %s in state %s has invalid failure transition target %s", action.Name, stateName, target)
		}
	}
	if action.Transitions.Review != nil && *action.Transitions.Review != "" {
		target := *action.Transitions.Review
		if !hasTransitionTarget(allowedTransitionTargets, target) {
			return fmt.Errorf("action %s in state %s has invalid review transition target %s", action.Name, stateName, target)
		}
	}
	return nil
}

func validateEventTransition(event proapi.ModelEvent, stateName string, allowedTransitionTargets map[string]struct{}) error {
	if event.Transition == nil || *event.Transition == "" {
		return nil
	}
	target := *event.Transition
	if !hasTransitionTarget(allowedTransitionTargets, target) {
		return fmt.Errorf("event %s in state %s has invalid transition target %s", event.Name, stateName, target)
	}
	return nil
}

func hasTransitionTarget(allowedTransitionTargets map[string]struct{}, name string) bool {
	_, ok := allowedTransitionTargets[name]
	return ok
}

func GetStateModelBatchActionDefaults() []proapi.BatchActionDefault {
	// Return a defensive deep copy so callers can't mutate embedded defaults.
	data, err := json.Marshal(stateModelsConfig.BatchActionDefaults)
	if err != nil {
		return slices.Clone(stateModelsConfig.BatchActionDefaults)
	}
	var out []proapi.BatchActionDefault
	if err := json.Unmarshal(data, &out); err != nil {
		return slices.Clone(stateModelsConfig.BatchActionDefaults)
	}
	return out
}

func GetStateModelTemplateDefaults() []proapi.TemplateProperties {
	// Return a deep copy so callers can't mutate embedded defaults.
	data, err := json.Marshal(stateModelsConfig.TemplateDefaults)
	if err != nil {
		return slices.Clone(stateModelsConfig.TemplateDefaults)
	}
	var out []proapi.TemplateProperties
	if err := json.Unmarshal(data, &out); err != nil {
		return slices.Clone(stateModelsConfig.TemplateDefaults)
	}
	return out
}
