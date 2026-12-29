package prservice

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/indexdata/crosslink/broker/adapter"
	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/ill_db"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	"github.com/indexdata/crosslink/broker/patron_request/proapi"
	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWorkflowConditionsCombineListsAndExplicitBooleans(t *testing.T) {
	condition := &proapi.AppliesTo{
		ServiceTypes: []proapi.StateModelServiceType{proapi.Loan, proapi.CopyOrLoan},
		RequestTypes: []proapi.StateModelRequestType{proapi.StateModelRequestNew, proapi.StateModelRequestReminder},
		IllConfig:    &proapi.WorkflowIllConfigCondition{AutoAcceptRetry: ptr(true), AutoAcceptCancellation: ptr(false)},
	}
	for _, tc := range []struct {
		name        string
		serviceType proapi.StateModelServiceType
		requestType *iso18626.TypeRequestType
		settings    workflowSettings
		matches     bool
	}{
		{"new", proapi.Loan, ptr(iso18626.TypeRequestTypeNew), workflowSettings{AutoAcceptRetry: true}, true},
		{"omitted", proapi.CopyOrLoan, nil, workflowSettings{AutoAcceptRetry: true}, true},
		{"reminder", proapi.Loan, ptr(iso18626.TypeRequestTypeReminder), workflowSettings{AutoAcceptRetry: true}, true},
		{"retry", proapi.Loan, ptr(iso18626.TypeRequestTypeRetry), workflowSettings{AutoAcceptRetry: true}, false},
		{"copy", proapi.Copy, nil, workflowSettings{AutoAcceptRetry: true}, false},
		{"both true", proapi.Loan, nil, workflowSettings{AutoAcceptRetry: true, AutoAcceptCancellation: true}, false},
		{"defaults", proapi.Loan, nil, workflowSettings{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := iso18626.Request{ServiceInfo: &iso18626.ServiceInfo{RequestType: tc.requestType}}
			ctx := workflowContext{serviceType: tc.serviceType, requestType: workflowRequestType(request), illConfig: tc.settings}
			assert.Equal(t, tc.matches, ctx.matches(condition))
		})
	}
}

func TestWorkflowConditionValidationRejectsInvalidCriteria(t *testing.T) {
	for _, tc := range []struct {
		condition proapi.AppliesTo
		wantError string
	}{
		{proapi.AppliesTo{}, "must specify at least one criterion"},
		{proapi.AppliesTo{RequestTypes: []proapi.StateModelRequestType{}}, "requestTypes must not be empty"},
		{proapi.AppliesTo{RequestTypes: []proapi.StateModelRequestType{"Other"}}, "unsupported request type"},
		{proapi.AppliesTo{RequestTypes: []proapi.StateModelRequestType{proapi.StateModelRequestNew, proapi.StateModelRequestNew}}, "duplicate request type"},
		{proapi.AppliesTo{IllConfig: &proapi.WorkflowIllConfigCondition{}}, "must specify at least one workflow setting"},
	} {
		t.Run(tc.wantError, func(t *testing.T) {
			assert.ErrorContains(t, validateWorkflowCondition("autoWhen", &tc.condition), tc.wantError)
		})
	}
}

func TestWorkflowSettingsLookupUsesLocalSide(t *testing.T) {
	for _, tc := range []struct {
		name   string
		side   pr_db.PatronRequestSide
		symbol string
		config *dirapi.IllConfig
		want   workflowSettings
	}{
		{"requester retry enabled", SideBorrowing, "ISIL:requester",
			&dirapi.IllConfig{AutoAcceptRetry: ptr(true), AutoAcceptCancellation: ptr(false)}, workflowSettings{AutoAcceptRetry: true}},
		{"supplier cancellation enabled", SideLending, "ISIL:supplier",
			&dirapi.IllConfig{AutoAcceptRetry: ptr(false), AutoAcceptCancellation: ptr(true)}, workflowSettings{AutoAcceptCancellation: true}},
		{"settings omitted", SideBorrowing, "ISIL:requester", &dirapi.IllConfig{IncludeSupplierInfo: ptr(true)}, workflowSettings{}},
		{"no ILL configuration", SideLending, "ISIL:supplier", nil, workflowSettings{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peerCache := &workflowPeerCacheStub{peer: ill_db.Peer{CustomData: dirapi.Entry{IllConfig: tc.config}}}
			request := pr_db.PatronRequest{Side: tc.side, RequesterSymbol: getDbText("ISIL:requester"), SupplierSymbol: getDbText("ISIL:supplier")}
			settings, err := cachedWorkflowSettings(peerCache, nil)(appCtx, request)
			require.NoError(t, err)
			assert.Equal(t, tc.want, settings)
			assert.Equal(t, []string{tc.symbol}, peerCache.symbols)
		})
	}
}

type workflowPeerCacheStub struct {
	symbols []string
	peer    ill_db.Peer
}

func (c *workflowPeerCacheStub) GetCachedPeersBySymbols(_ common.ExtendedContext, symbols []string, _ adapter.DirectoryLookupAdapter) ([]ill_db.Peer, string, error) {
	c.symbols = symbols
	return []ill_db.Peer{c.peer}, "", nil
}

func TestWorkflowMappingKeepsSettingsPerRequest(t *testing.T) {
	model, err := LoadStateModelByName(defaultStateModelName)
	require.NoError(t, err)
	for i := range model.States {
		state := &model.States[i]
		switch {
		case state.Side == proapi.REQUESTER && state.Name == string(BorrowerStateRetryPending):
			(*state.Actions)[0].AutoWhen = &proapi.AppliesTo{IllConfig: &proapi.WorkflowIllConfigCondition{AutoAcceptRetry: ptr(true)}}
		case state.Side == proapi.REQUESTER && state.Name == string(BorrowerStateValidated):
			(*state.Actions)[0].AppliesTo = &proapi.AppliesTo{RequestTypes: []proapi.StateModelRequestType{proapi.StateModelRequestNew}}
		}
	}
	require.NoError(t, ValidateStateModel(model))
	mappings := ActionMappingService{SMService: &StateModelService{stateMap: map[string]*proapi.StateModel{defaultStateModelName: model}}}
	mappings.lookupSettings = func(_ common.ExtendedContext, request pr_db.PatronRequest) (workflowSettings, error) {
		if request.RequesterSymbol.String == "ISIL:unavailable" {
			return workflowSettings{}, errors.New("Directory unavailable")
		}
		return workflowSettings{AutoAcceptRetry: request.RequesterSymbol.String == "ISIL:on"}, nil
	}
	for _, institution := range []string{"on", "off", "missing", "unavailable", "on"} {
		request := pr_db.PatronRequest{Side: SideBorrowing, State: BorrowerStateRetryPending, RequesterSymbol: getDbText("ISIL:" + institution)}
		mapping, err := mappings.ForRequest(appCtx, request)
		require.NoError(t, err)
		auto := mapping.GetAutoActionsForState(request)
		if institution == "on" {
			require.Len(t, auto, 1)
			assert.Equal(t, string(BorrowerActionAcceptRetry), auto[0].Name)
		} else {
			assert.Empty(t, auto)
		}
		assert.True(t, mapping.IsActionAvailable(request, BorrowerActionAcceptRetry), institution)
	}

	for _, requestType := range []*iso18626.TypeRequestType{nil, ptr(iso18626.TypeRequestTypeNew), ptr(iso18626.TypeRequestTypeRetry)} {
		request := pr_db.PatronRequest{Side: SideBorrowing, State: BorrowerStateValidated, IllRequest: iso18626.Request{
			ServiceInfo: &iso18626.ServiceInfo{ServiceType: iso18626.TypeServiceTypeLoan, RequestType: requestType},
		}}
		mapping, err := mappings.ForRequest(appCtx, request)
		require.NoError(t, err)
		shouldNotify := requestType == nil || *requestType == iso18626.TypeRequestTypeNew
		assert.Equal(t, shouldNotify, mapping.IsActionSupported(request, BorrowerActionSendNotification))
		auto := mapping.GetAutoActionsForState(request)
		if shouldNotify {
			require.Len(t, auto, 2)
			assert.Equal(t, string(BorrowerActionSendNotification), auto[0].Name)
		} else {
			require.Len(t, auto, 1)
			assert.Equal(t, string(BorrowerActionCheckLimit), auto[0].Name)
		}
	}
}

func TestWorkflowModelValidationAndTransitionEligibility(t *testing.T) {
	const source = `{"name":"example","states":[
		{"name":"NEW","side":"REQUESTER","initial":true,"actions":[
			{"name":"validate-patron","appliesTo":{"requestTypes":["New"],"illConfig":{"autoAcceptRetry":false}},"transitions":{"success":"VALIDATED"}},
			{"name":"close-request","transitions":{"success":"MANUALLY_CLOSED"}}
		],"events":[{"name":"completed","appliesTo":{"requestTypes":["New"],"illConfig":{"autoAcceptRetry":false}},"transition":"VALIDATED"}]},
		{"name":"VALIDATED","side":"REQUESTER","appliesTo":{"requestTypes":["New"],"illConfig":{"autoAcceptRetry":false}},"terminal":true},
		{"name":"MANUALLY_CLOSED","side":"REQUESTER","terminal":true}
	]}`
	var model proapi.StateModel
	require.NoError(t, json.Unmarshal([]byte(source), &model))
	require.NoError(t, ValidateStateModel(&model))
	pr := pr_db.PatronRequest{Side: SideBorrowing, State: BorrowerStateNew}
	for _, enabled := range []bool{false, true} {
		mapping := NewActionMappingForServiceType(&model, proapi.Copy)
		mapping.context.illConfig.AutoAcceptRetry = enabled
		assert.Equal(t, !enabled, mapping.IsActionAvailable(pr, BorrowerActionValidatePatron))
		_, actionOK := mapping.GetActionTransition(pr, BorrowerActionValidatePatron, ActionOutcomeSuccess)
		_, eventOK, eventDefined := mapping.GetEventTransition(pr, string(SupplierCompleted))
		assert.Equal(t, !enabled, actionOK)
		assert.Equal(t, !enabled, eventOK)
		assert.Equal(t, !enabled, eventDefined)
	}

	action := &(*model.States[0].Actions)[0]
	action.AutoWhen = action.AppliesTo
	for _, trigger := range []proapi.ModelActionTrigger{proapi.Auto, proapi.Background} {
		action.Trigger = &trigger
		assert.ErrorContains(t, ValidateStateModel(&model), "autoWhen requires a manual or omitted trigger")
	}
	action.Trigger = ptr(proapi.Manual)
	require.NoError(t, ValidateStateModel(&model))
	action.AppliesTo = nil
	assert.ErrorContains(t, ValidateStateModel(&model), "invalid success transition target VALIDATED")
	action.AppliesTo = action.AutoWhen
	(*model.States[0].Events)[0].AppliesTo = nil
	assert.ErrorContains(t, ValidateStateModel(&model), "invalid transition target VALIDATED")

	for _, condition := range []string{`{"unknown":true}`, `{"autoAcceptRetry":"false"}`, `{"autoAcceptRetry":null}`} {
		var modelAction proapi.ModelAction
		assert.Error(t, json.Unmarshal([]byte(`{"name":"validate-patron","autoWhen":{"illConfig":`+condition+`}}`), &modelAction))
	}
}

func TestWorkflowSettingsChangeRequiresRecoveryFromUnconditionalState(t *testing.T) {
	const source = `{"name":"example","states":[
		{"name":"NEW","side":"REQUESTER","initial":true,"actions":[
			{"name":"skip-patron-validation","transitions":{"success":"VALIDATED"}}
		]},
		{"name":"VALIDATED","side":"REQUESTER","actions":[
			{"name":"close-request","appliesTo":{"illConfig":{"autoAcceptRetry":true}},"transitions":{"success":"MANUALLY_CLOSED"}}
		],"events":[
			{"name":"completed","appliesTo":{"illConfig":{"autoAcceptRetry":true}},"transition":"MANUALLY_CLOSED"}
		]},
		{"name":"MANUALLY_CLOSED","side":"REQUESTER","terminal":true}
	]}`
	t.Run("conditional action", func(t *testing.T) {
		var model proapi.StateModel
		require.NoError(t, json.Unmarshal([]byte(source), &model))
		model.States[1].Events = nil
		require.ErrorContains(t, ValidateStateModel(&model), "state VALIDATED side REQUESTER can lose all exits")
		model.States[2].ManualClose = ptr(true)
		require.NoError(t, ValidateStateModel(&model))
	})
	t.Run("conditional event", func(t *testing.T) {
		var model proapi.StateModel
		require.NoError(t, json.Unmarshal([]byte(source), &model))
		model.States[1].Actions = nil
		require.ErrorContains(t, ValidateStateModel(&model), "state VALIDATED side REQUESTER can lose all exits")
		(*model.States[1].Events)[0].AppliesTo = nil
		require.NoError(t, ValidateStateModel(&model))
	})
}

func TestWorkflowSettingsRecoveryRequiresExitAvailableAfterEntry(t *testing.T) {
	const source = `{"name":"example","states":[
		{"name":"NEW","side":"REQUESTER","initial":true,"actions":[
			{"name":"close-request","appliesTo":{"illConfig":{"autoAcceptRetry":true}},"transitions":{"success":"MANUALLY_CLOSED"}},
			{"name":"validate-patron","appliesTo":{"illConfig":{"autoAcceptRetry":false}},"transitions":{"success":"VALIDATED"}}
		]},
		{"name":"VALIDATED","side":"REQUESTER","actions":[
			{"name":"close-request","transitions":{"success":"MANUALLY_CLOSED"}}
		]},
		{"name":"MANUALLY_CLOSED","side":"REQUESTER","terminal":true}
	]}`
	for _, tc := range []struct {
		name    string
		trigger proapi.ModelActionTrigger
		wantErr bool
	}{
		{"entry-only automatic exit", proapi.Auto, true},
		{"manual exit", proapi.Manual, false},
		{"scheduled exit", proapi.Background, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var model proapi.StateModel
			require.NoError(t, json.Unmarshal([]byte(source), &model))
			(*model.States[0].Actions)[1].Trigger = &tc.trigger
			err := ValidateStateModel(&model)
			if tc.wantErr {
				require.ErrorContains(t, err, "state NEW side REQUESTER can lose all exits")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestWorkflowSettingsChangeRetainsEligibleManualExit(t *testing.T) {
	const source = `{"name":"example","states":[
		{"name":"NEW","side":"REQUESTER","initial":true,"actions":[
			{"name":"skip-patron-validation","appliesTo":{"illConfig":{"autoAcceptRetry":true}},"transitions":{"success":"VALIDATED"}}
		]},
		{"name":"VALIDATED","side":"REQUESTER","appliesTo":{"illConfig":{"autoAcceptRetry":true}},"actions":[
			{"name":"close-request","transitions":{"success":"MANUALLY_CLOSED"}}
		]},
		{"name":"MANUALLY_CLOSED","side":"REQUESTER","terminal":true,"manualClose":true}
	]}`
	var model proapi.StateModel
	require.NoError(t, json.Unmarshal([]byte(source), &model))
	require.NoError(t, ValidateStateModel(&model))
	mapping := NewActionMappingForServiceType(&model, proapi.Loan)
	pr := pr_db.PatronRequest{Side: SideBorrowing, State: BorrowerStateNew}
	mapping.context.illConfig.AutoAcceptRetry = true
	assert.True(t, mapping.IsActionAvailable(pr, BorrowerActionSkipPatronValidation))
	mapping.context.illConfig.AutoAcceptRetry = false
	assert.False(t, mapping.IsActionAvailable(pr, BorrowerActionSkipPatronValidation))
	pr.State = BorrowerStateValidated
	assert.True(t, mapping.IsActionAvailable(pr, BorrowerActionCloseRequest))
	state, ok := mapping.GetActionTransition(pr, BorrowerActionCloseRequest, ActionOutcomeSuccess)
	assert.True(t, ok)
	assert.Equal(t, BorrowerStateManuallyClosed, state)
}
