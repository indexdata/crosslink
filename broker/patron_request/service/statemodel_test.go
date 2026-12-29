package prservice

import (
	"encoding/json"
	"slices"
	"sync"
	"testing"

	"github.com/indexdata/crosslink/broker/email"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	"github.com/indexdata/crosslink/broker/patron_request/proapi"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/stretchr/testify/assert"
)

func TestBuiltInStateModelCapabilities(t *testing.T) {
	c := BuiltInStateModelCapabilities()
	assert.True(t, slices.Contains(c.RequesterStates, string(BorrowerStateValidated)))
	assert.True(t, slices.Contains(c.RequesterStates, string(BorrowerStateOverLimit)))
	assert.True(t, slices.Contains(c.RequesterStates, string(BorrowerStateLimitChecked)))
	assert.True(t, slices.Contains(c.RequesterStates, string(BorrowerStateInvalidPatron)))
	assert.True(t, slices.Contains(c.RequesterStates, string(BorrowerStateLocalSupply)))
	assert.True(t, slices.Contains(c.RequesterStates, string(BorrowerStateDuplicate)))
	assert.True(t, slices.Contains(c.RequesterStates, string(BorrowerStateReadyToSend)))
	assert.True(t, slices.Contains(c.SupplierStates, string(LenderStateValidated)))
	assert.True(t, slices.Contains(c.SupplierStates, string(LenderStateItemPending)))
	assert.True(t, slices.Contains(c.SupplierStates, string(LenderStateWillSupplyPending)))
	assert.True(t, slices.Contains(c.SupplierStates, string(LenderStateReceived)))

	assert.True(t, slices.ContainsFunc(c.RequesterActions, func(a proapi.ActionCapability) bool {
		return a.Name == string(BorrowerActionValidatePatron) && !isTransitionCapability(a)
	}))
	assert.True(t, slices.ContainsFunc(c.RequesterActions, func(a proapi.ActionCapability) bool {
		return a.Name == string(BorrowerActionCheckLimit) && !isTransitionCapability(a)
	}))
	assert.True(t, slices.ContainsFunc(c.RequesterActions, func(a proapi.ActionCapability) bool {
		return a.Name == string(BorrowerActionReceive)
	}))
	assert.True(t, slices.ContainsFunc(c.RequesterActions, func(a proapi.ActionCapability) bool {
		return a.Name == string(BorrowerActionSupplyDocument) && slices.Equal(a.Parameters, []string{"note", "deliveryUrl"})
	}))
	assert.True(t, slices.ContainsFunc(c.RequesterActions, func(a proapi.ActionCapability) bool {
		return a.Name == string(BorrowerActionCancelRequest) && slices.Equal(a.Parameters, []string{"note"})
	}))
	for _, transitionAction := range []pr_db.PatronRequestAction{
		BorrowerActionSkipPatronValidation,
		BorrowerActionSkipMetadataUpdate,
		BorrowerActionOverrideLimit,
		BorrowerActionCloseRequest,
		BorrowerActionRejectRetry,
	} {
		assert.True(t, slices.ContainsFunc(c.RequesterActions, func(a proapi.ActionCapability) bool {
			return a.Name == string(transitionAction) && isTransitionCapability(a)
		}))
	}

	assert.True(t, slices.ContainsFunc(c.SupplierActions, func(a proapi.ActionCapability) bool {
		return a.Name == string(LenderActionRequestItem) && len(a.Parameters) == 0
	}))
	assert.True(t, slices.ContainsFunc(c.SupplierActions, func(a proapi.ActionCapability) bool {
		return a.Name == string(LenderActionWillSupply)
	}))
	assert.True(t, slices.ContainsFunc(c.SupplierActions, func(a proapi.ActionCapability) bool {
		return a.Name == string(LenderActionWillSupply) && slices.Contains(a.Parameters, "note")
	}))
	assert.True(t, slices.ContainsFunc(c.SupplierActions, func(a proapi.ActionCapability) bool {
		return a.Name == string(LenderActionSupplyDocument) && slices.Equal(a.Parameters, []string{"note", "deliveryUrl"})
	}))
	assert.True(t, slices.ContainsFunc(c.SupplierActions, func(a proapi.ActionCapability) bool {
		return a.Name == string(LenderActionAddItem) && slices.Equal(a.Parameters, []string{"barcode", "callNumber", "title", "itemId"})
	}))
	assert.True(t, slices.ContainsFunc(c.SupplierActions, func(a proapi.ActionCapability) bool {
		return a.Name == string(LenderActionRemoveItem) && slices.Equal(a.Parameters, []string{"barcode"})
	}))

	assert.True(t, slices.Contains(c.SupplierMessageEvents, string(SupplierWillSupply)))
	assert.True(t, slices.Contains(c.SupplierMessageEvents, string(SupplierNewExpectToSupply)))
	assert.True(t, slices.Contains(c.SupplierMessageEvents, string(SupplierNewExpectToSupplyLocal)))
	for _, label := range []string{LocalSupplyCompleted, LocalSupplyUnfilled, LocalSupplyCancelled} {
		assert.NotContains(t, c.SupplierMessageEvents, label)
	}
	assert.True(t, slices.Contains(c.RequesterMessageEvents, string(RequesterCancelRequest)))
	assert.True(t, slices.Contains(c.RequesterMessageEvents, string(RequesterReceived)))
	assert.True(t, slices.Contains(c.SupplierMessageEvents, string(SupplierCancelRejected)))
}

func TestUnifiedStateModelDeclaresConditionalCopyWorkflow(t *testing.T) {
	model, err := LoadStateModelByName("default")
	if !assert.NoError(t, err) || !assert.NotNil(t, model) {
		return
	}

	assert.Equal(t, "CrossLink State Model", model.Name)
	if assert.NotNil(t, model.Selector) {
		assert.ElementsMatch(t, []proapi.StateModelServiceType{
			proapi.StateModelServiceType(iso18626.TypeServiceTypeLoan),
			proapi.StateModelServiceType(iso18626.TypeServiceTypeCopy),
			proapi.StateModelServiceType(iso18626.TypeServiceTypeCopyOrLoan),
		}, model.Selector.ServiceType)
	}
	assert.True(t, slices.ContainsFunc(model.States, func(state proapi.ModelState) bool {
		return state.Name == string(LenderStateShipped) && state.AppliesTo != nil &&
			slices.Contains(state.AppliesTo.ServiceTypes, proapi.Loan)
	}))
	assert.True(t, slices.ContainsFunc(model.States, func(state proapi.ModelState) bool {
		if state.Side != proapi.SUPPLIER || state.Name != string(LenderStateWillSupply) || state.Actions == nil {
			return false
		}
		return slices.ContainsFunc(*state.Actions, func(action proapi.ModelAction) bool {
			return action.Name == string(LenderActionSupplyDocument) && action.PrimaryFor != nil &&
				slices.Equal(action.PrimaryFor.ServiceTypes, []proapi.StateModelServiceType{proapi.Copy}) &&
				action.AppliesTo != nil && slices.Equal(action.AppliesTo.ServiceTypes, []proapi.StateModelServiceType{proapi.Copy, proapi.CopyOrLoan})
		})
	}))
	assert.True(t, slices.ContainsFunc(model.States, func(state proapi.ModelState) bool {
		if state.Side != proapi.REQUESTER || state.Name != string(BorrowerStateLocalSupply) || state.Actions == nil {
			return false
		}
		return slices.ContainsFunc(*state.Actions, func(action proapi.ModelAction) bool {
			return action.Name == string(BorrowerActionSupplyDocument) && action.PrimaryFor != nil &&
				slices.Equal(action.PrimaryFor.ServiceTypes, []proapi.StateModelServiceType{proapi.Copy}) &&
				action.AppliesTo != nil && slices.Equal(action.AppliesTo.ServiceTypes, []proapi.StateModelServiceType{proapi.Copy, proapi.CopyOrLoan})
		})
	}))
}

func TestCompletedDocumentNotificationAutoAction(t *testing.T) {
	service := &StateModelService{}
	for _, serviceType := range []proapi.StateModelServiceType{proapi.Copy, proapi.CopyOrLoan, proapi.Loan} {
		t.Run(string(serviceType), func(t *testing.T) {
			mapping, err := service.GetActionMapping("default", serviceType)
			if !assert.NoError(t, err) {
				return
			}
			actions := mapping.GetAutoActionsForState(pr_db.PatronRequest{Side: SideBorrowing, State: BorrowerStateCompleted})
			if serviceType == proapi.Loan {
				assert.Empty(t, actions)
			} else if assert.Len(t, actions, 1) {
				action := actions[0]
				assert.Equal(t, string(BorrowerActionSendNotification), action.Name)
				if assert.NotNil(t, action.Params) {
					if assert.NotNil(t, action.Params.TemplateLabel) {
						assert.Equal(t, "copy-completed-notification", *action.Params.TemplateLabel)
					}
					if assert.NotNil(t, action.Params.SendTo) {
						assert.Equal(t, []proapi.ModelActionParamsSendTo{proapi.ModelActionParamsSendToPatron}, *action.Params.SendTo)
					}
				}
			}
			assert.Empty(t, mapping.GetAutoActionsForState(pr_db.PatronRequest{Side: SideLending, State: LenderStateCompleted}))
		})
	}
}

func TestValidatedRequestNotificationAutoAction(t *testing.T) {
	service := &StateModelService{}
	for _, serviceType := range []proapi.StateModelServiceType{proapi.Copy, proapi.CopyOrLoan, proapi.Loan} {
		t.Run(string(serviceType), func(t *testing.T) {
			mapping, err := service.GetActionMapping("default", serviceType)
			if !assert.NoError(t, err) {
				return
			}
			actions := mapping.GetAutoActionsForState(pr_db.PatronRequest{Side: SideBorrowing, State: BorrowerStateValidated})
			if assert.Len(t, actions, 2) {
				notification := actions[0]
				assert.Equal(t, string(BorrowerActionSendNotification), notification.Name)
				if assert.NotNil(t, notification.Params) {
					if assert.NotNil(t, notification.Params.TemplateLabel) {
						assert.Equal(t, "new-request-notification", *notification.Params.TemplateLabel)
					}
					if assert.NotNil(t, notification.Params.SendTo) {
						assert.Equal(t, []proapi.ModelActionParamsSendTo{proapi.ModelActionParamsSendToPatron}, *notification.Params.SendTo)
					}
				}
				assert.Equal(t, string(BorrowerActionCheckLimit), actions[1].Name)
			}
		})
	}
}

func TestOverLimitNotificationAutoAction(t *testing.T) {
	service := &StateModelService{}
	for _, serviceType := range []proapi.StateModelServiceType{proapi.Copy, proapi.CopyOrLoan, proapi.Loan} {
		t.Run(string(serviceType), func(t *testing.T) {
			mapping, err := service.GetActionMapping("default", serviceType)
			if !assert.NoError(t, err) {
				return
			}
			actions := mapping.GetAutoActionsForState(pr_db.PatronRequest{Side: SideBorrowing, State: BorrowerStateOverLimit})
			if !assert.Len(t, actions, 1) {
				return
			}
			notification := actions[0]
			assert.Equal(t, string(BorrowerActionSendNotification), notification.Name)
			if assert.NotNil(t, notification.Params) {
				if assert.NotNil(t, notification.Params.TemplateLabel) {
					assert.Equal(t, "over-limit-notification", *notification.Params.TemplateLabel)
				}
				if assert.NotNil(t, notification.Params.SendTo) {
					assert.Equal(t, []proapi.ModelActionParamsSendTo{proapi.ModelActionParamsSendToPatron}, *notification.Params.SendTo)
				}
			}
			if assert.NotNil(t, notification.ContinueOn) {
				assert.ElementsMatch(t, []proapi.ModelActionContinueOn{proapi.PROBLEM, proapi.ERROR}, *notification.ContinueOn)
			}
		})
	}
}

func TestDefaultCheckLimitCountedStatesExcludeShippedReturned(t *testing.T) {
	model, err := LoadStateModelByName("default")
	if !assert.NoError(t, err) {
		return
	}

	actions := checkLimitActions(t, model)
	if !assert.Len(t, actions, 2) {
		return
	}
	for _, action := range actions {
		states := countedStatesFromParams(t, action.Params)
		assert.NotEmpty(t, states)
		assert.Contains(t, states, string(BorrowerStateValidated))
		assert.NotContains(t, states, string(BorrowerStateShippedReturned))
		assert.NotContains(t, states, string(BorrowerStateCompleted))
	}
}

func TestValidateStateModelCheckLimitCountedStates(t *testing.T) {
	tests := []struct {
		name      string
		configure func(t *testing.T, actions []*proapi.ModelAction)
		errorText string
	}{
		{
			name: "missing",
			configure: func(t *testing.T, actions []*proapi.ModelAction) {
				actions[0].Params = nil
			},
			errorText: "action check-limit in state VALIDATED must define non-empty params.countedStates",
		},
		{
			name: "empty",
			configure: func(t *testing.T, actions []*proapi.ModelAction) {
				setCountedStates(t, actions[0], []string{})
			},
			errorText: "action check-limit in state VALIDATED must define non-empty params.countedStates",
		},
		{
			name: "duplicate",
			configure: func(t *testing.T, actions []*proapi.ModelAction) {
				setCountedStates(t, actions[0], []string{string(BorrowerStateNew), string(BorrowerStateNew)})
			},
			errorText: "action check-limit in state VALIDATED params.countedStates contains duplicate requester state NEW",
		},
		{
			name: "unknown",
			configure: func(t *testing.T, actions []*proapi.ModelAction) {
				setCountedStates(t, actions[0], []string{"MISSING"})
			},
			errorText: "action check-limit in state VALIDATED params.countedStates contains unknown requester state MISSING",
		},
		{
			name: "inconsistent declarations",
			configure: func(t *testing.T, actions []*proapi.ModelAction) {
				setCountedStates(t, actions[0], []string{string(BorrowerStateNew)})
				setCountedStates(t, actions[1], []string{string(BorrowerStateValidated)})
			},
			errorText: "all check-limit actions must define the same params.countedStates",
		},
		{
			name: "accepts the same set in a different order",
			configure: func(t *testing.T, actions []*proapi.ModelAction) {
				states := countedStatesFromParams(t, actions[1].Params)
				slices.Reverse(states)
				setCountedStates(t, actions[1], states)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model, err := LoadStateModelByName("default")
			if !assert.NoError(t, err) {
				return
			}
			actions := checkLimitActions(t, model)
			if !assert.Len(t, actions, 2) {
				return
			}
			tt.configure(t, actions)

			err = ValidateStateModel(model)
			if tt.errorText == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tt.errorText)
			}
		})
	}
}

func checkLimitActions(t *testing.T, model *proapi.StateModel) []*proapi.ModelAction {
	t.Helper()
	actions := make([]*proapi.ModelAction, 0, 2)
	for stateIndex := range model.States {
		state := &model.States[stateIndex]
		if state.Side != proapi.REQUESTER || state.Actions == nil {
			continue
		}
		for actionIndex := range *state.Actions {
			action := &(*state.Actions)[actionIndex]
			if action.Name == string(BorrowerActionCheckLimit) {
				actions = append(actions, action)
			}
		}
	}
	return actions
}

func setCountedStates(t *testing.T, action *proapi.ModelAction, states []string) {
	t.Helper()
	data, err := json.Marshal(struct {
		CountedStates []string `json:"countedStates"`
	}{CountedStates: states})
	if !assert.NoError(t, err) {
		return
	}
	var params proapi.ModelAction_Params
	if !assert.NoError(t, json.Unmarshal(data, &params)) {
		return
	}
	action.Params = &params
}

func countedStatesFromParams(t *testing.T, params *proapi.ModelAction_Params) []string {
	t.Helper()
	if params == nil {
		return nil
	}
	data, err := json.Marshal(params)
	if !assert.NoError(t, err) {
		return nil
	}
	var decoded struct {
		CountedStates []string `json:"countedStates"`
	}
	if !assert.NoError(t, json.Unmarshal(data, &decoded)) {
		return nil
	}
	return decoded.CountedStates
}

func TestDocumentDeliveredNotificationTemplate(t *testing.T) {
	templates := GetStateModelTemplateDefaults()
	idx := slices.IndexFunc(templates, func(template proapi.TemplateProperties) bool {
		return slices.Contains(template.Labels, "copy-completed-notification")
	})
	if !assert.NotEqual(t, -1, idx) {
		return
	}
	template := templates[idx]
	assert.Equal(t, "Document delivered notification", template.Title)
	assert.Equal(t, proapi.Email, template.Purpose)
	assert.Equal(t, proapi.Text, template.ContentType)
	if assert.NotNil(t, template.Audience) {
		assert.Equal(t, proapi.TemplateAudiencePatron, *template.Audience)
	}
	if assert.NotNil(t, template.Subject) {
		assert.Equal(t, "Your requested document is ready", *template.Subject)
	}
	body, err := email.RenderTextTemplate(email.PullSlipData{ReqId: "REQ-123", Title: "Requested article"}, template.Labels, template.Body)
	assert.NoError(t, err)
	assert.Equal(t, "Your document is now available.\n\nRequest number: REQ-123\n\nItem Title: Requested article\n", body)
}

func TestPatronRequestProcessingNotificationTemplate(t *testing.T) {
	templates := GetStateModelTemplateDefaults()
	idx := slices.IndexFunc(templates, func(template proapi.TemplateProperties) bool {
		return slices.Contains(template.Labels, "new-request-notification")
	})
	if !assert.NotEqual(t, -1, idx) {
		return
	}
	template := templates[idx]
	assert.Equal(t, "Patron request processing started", template.Title)
	assert.Equal(t, proapi.Email, template.Purpose)
	assert.Equal(t, proapi.Text, template.ContentType)
	if assert.NotNil(t, template.Audience) {
		assert.Equal(t, proapi.TemplateAudiencePatron, *template.Audience)
	}
	if assert.NotNil(t, template.Subject) {
		assert.Equal(t, "Your request is now being processed", *template.Subject)
	}
	body, err := email.RenderTextTemplate(email.PullSlipData{ReqId: "REQ-123", Title: "Requested article"}, template.Labels, template.Body)
	assert.NoError(t, err)
	assert.Equal(t, "Your request is now being processed.\n\nRequest number: REQ-123\nItem title: Requested article\n\nWe’ll notify you when there is an update.\n", body)
}

func TestOverLimitNotificationTemplate(t *testing.T) {
	template, err := GetStateModelTemplateDefault(proapi.Email, proapi.TemplateAudiencePatron, "over-limit-notification")
	if !assert.NoError(t, err) {
		return
	}
	assert.Equal(t, "Request exceeds active limit", template.Title)
	assert.Equal(t, "Interlibrary loan request: Active request limit reached", template.Subject.String)
	assert.Equal(t, string(proapi.Html), template.ContentType)
	body, err := email.RenderHtmlTemplate(email.PullSlipData{
		PatronGivenName: "Ann", PatronSurname: "Reader", ReqId: "REQ-123",
		Title: "Requested article", MaterialType: "JournalArticle",
	}, template.Labels, template.Body)
	if assert.NoError(t, err) {
		assert.Contains(t, body, "Ann Reader")
		assert.Contains(t, body, "REQ-123")
		assert.Contains(t, body, "Requested article")
		assert.Contains(t, body, "JournalArticle")
		assert.Contains(t, body, "awaiting library review")
		assert.Contains(t, body, "You do not need to place another request")
		assert.NotContains(t, body, "canceled")
		assert.NotContains(t, body, "cancelled")
	}
}

func TestLegacyReturnablesStateModelAlias(t *testing.T) {
	service := &StateModelService{}
	defaultModel, err := service.GetStateModel("default")
	assert.NoError(t, err)
	legacyModel, err := service.GetStateModel("returnables")
	assert.NoError(t, err)
	assert.Same(t, defaultModel, legacyModel)
}

func TestValidateImportState(t *testing.T) {
	service := &StateModelService{}

	tests := []struct {
		name        string
		modelName   string
		serviceType proapi.StateModelServiceType
		side        pr_db.PatronRequestSide
		state       pr_db.PatronRequestState
		terminal    bool
		errorText   string
	}{
		{
			name:        "accepts a non-initial requester state",
			modelName:   "default",
			serviceType: proapi.Loan,
			side:        SideBorrowing,
			state:       BorrowerStateSent,
		},
		{
			name:        "returns the configured terminal flag",
			modelName:   "default",
			serviceType: proapi.Loan,
			side:        SideLending,
			state:       LenderStateCompleted,
			terminal:    true,
		},
		{
			name:        "supports the legacy model alias",
			modelName:   "returnables",
			serviceType: proapi.Loan,
			side:        SideBorrowing,
			state:       BorrowerStateSent,
		},
		{
			name:        "rejects an unknown model",
			modelName:   "missing",
			serviceType: proapi.Loan,
			side:        SideBorrowing,
			state:       BorrowerStateSent,
			errorText:   `state model "missing" not found`,
		},
		{
			name:        "rejects an unknown state",
			modelName:   "default",
			serviceType: proapi.Loan,
			side:        SideBorrowing,
			state:       pr_db.PatronRequestState("NOT_A_STATE"),
			errorText:   `state "NOT_A_STATE" is not supported`,
		},
		{
			name:        "rejects a state from the other side",
			modelName:   "default",
			serviceType: proapi.Loan,
			side:        SideBorrowing,
			state:       LenderStateItemPending,
			errorText:   `state "ITEM_PENDING" is not supported`,
		},
		{
			name:        "rejects a state inapplicable to the service type",
			modelName:   "default",
			serviceType: proapi.Copy,
			side:        SideLending,
			state:       LenderStateShipped,
			errorText:   `state "SHIPPED" is not supported`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			terminal, err := service.ValidateImportState(tt.modelName, iso18626.Request{ServiceInfo: &iso18626.ServiceInfo{ServiceType: iso18626.TypeServiceType(tt.serviceType)}}, tt.side, tt.state)
			assert.Equal(t, tt.terminal, terminal)
			if tt.errorText == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tt.errorText)
			}
		})
	}
}

func TestValidateStateModelRejectsEmptyAppliesToServiceTypes(t *testing.T) {
	model, err := LoadStateModelByName("default")
	if !assert.NoError(t, err) {
		return
	}

	for stateIndex := range model.States {
		state := &model.States[stateIndex]
		if state.Side == proapi.REQUESTER && state.Name == string(BorrowerStateShipped) {
			state.AppliesTo = &proapi.AppliesTo{ServiceTypes: []proapi.StateModelServiceType{}}
			break
		}
	}

	err = ValidateStateModel(model)
	assert.EqualError(t, err, "state SHIPPED side REQUESTER appliesTo.serviceTypes must not be empty")
}

func TestValidateStateModelRejectsTransitionToInapplicableState(t *testing.T) {
	model, err := LoadStateModelByName("default")
	if !assert.NoError(t, err) {
		return
	}

	for stateIndex := range model.States {
		state := &model.States[stateIndex]
		if state.Side != proapi.REQUESTER || state.Name != string(BorrowerStateSent) || state.Events == nil {
			continue
		}
		for eventIndex := range *state.Events {
			event := &(*state.Events)[eventIndex]
			if event.Name == string(SupplierCompleted) {
				target := string(BorrowerStateShipped)
				event.Transition = &target
			}
		}
	}

	err = ValidateStateModel(model)
	assert.ErrorContains(t, err, "state model is invalid for service type Copy")
	assert.ErrorContains(t, err, "event completed in state SENT has invalid transition target SHIPPED")
}

func TestValidateSelectorlessStateModelPerServiceType(t *testing.T) {
	model, err := LoadStateModelByName("default")
	if !assert.NoError(t, err) {
		return
	}
	model.Selector = nil

	for stateIndex := range model.States {
		state := &model.States[stateIndex]
		if state.Side != proapi.REQUESTER || state.Name != string(BorrowerStateSent) || state.Events == nil {
			continue
		}
		for eventIndex := range *state.Events {
			event := &(*state.Events)[eventIndex]
			if event.Name == string(SupplierCompleted) {
				target := string(BorrowerStateShipped)
				event.Transition = &target
			}
		}
	}

	err = ValidateStateModel(model)
	assert.ErrorContains(t, err, "state model is invalid for service type Copy")
	assert.ErrorContains(t, err, "event completed in state SENT has invalid transition target SHIPPED")
}

func TestValidateStateModelRejectsChildApplicabilityOutsideState(t *testing.T) {
	model, err := LoadStateModelByName("default")
	if !assert.NoError(t, err) {
		return
	}

	for stateIndex := range model.States {
		state := &model.States[stateIndex]
		if state.Side == proapi.REQUESTER && state.Name == string(BorrowerStateShipped) && state.Actions != nil {
			(*state.Actions)[0].AppliesTo = &proapi.AppliesTo{ServiceTypes: []proapi.StateModelServiceType{proapi.Copy}}
			break
		}
	}

	err = ValidateStateModel(model)
	assert.EqualError(t, err, "action receive in state SHIPPED side REQUESTER includes service type Copy excluded by its parent")
}

func TestDefaultIncludesLocalSupplyRequesterState(t *testing.T) {
	model, err := LoadStateModelByName("default")
	if !assert.NoError(t, err) || !assert.NotNil(t, model) {
		return
	}

	stateIndex := slices.IndexFunc(model.States, func(state proapi.ModelState) bool {
		return state.Name == string(BorrowerStateLocalSupply) && state.Side == proapi.REQUESTER
	})
	assert.NotEqual(t, -1, stateIndex)
}

func TestReturnablesPullslipPdfTemplateLabel(t *testing.T) {
	model, err := LoadStateModelByName("returnables")
	if !assert.NoError(t, err) || !assert.NotNil(t, model) {
		return
	}

	if assert.NotNil(t, model.PullslipPdfTemplateLabel) {
		assert.Equal(t, "pullslip-pdf", *model.PullslipPdfTemplateLabel)
	}
}

func TestStateModelTemplateDefaultsIncludePullslipPdf(t *testing.T) {
	templates := GetStateModelTemplateDefaults()

	idx := slices.IndexFunc(templates, func(template proapi.TemplateProperties) bool {
		return slices.Contains(template.Labels, "pullslip-pdf")
	})
	if !assert.NotEqual(t, -1, idx) {
		return
	}

	template := templates[idx]
	assert.Equal(t, "Pullslip PDF template", template.Title)
	assert.Equal(t, proapi.Pullslip, template.Purpose)
	assert.Equal(t, proapi.Html, template.ContentType)
	if assert.NotNil(t, template.Audience) {
		assert.Equal(t, proapi.TemplateAudienceStaff, *template.Audience)
	}
	assert.Contains(t, template.Body, "{{.BarcodeBase64}}")
	assert.Contains(t, template.Body, "{{.ReqId}}")
}

func TestStateModelTemplateDefaultsExcludeResponseFields(t *testing.T) {
	data, err := json.Marshal(GetStateModelTemplateDefaults())
	assert.NoError(t, err)
	assert.NotContains(t, string(data), `"id"`)
	assert.NotContains(t, string(data), `"createdAt"`)
	assert.NotContains(t, string(data), `"updatedAt"`)
}

func TestDefaultInvalidPatronStateIsEditableAndNeedsAttention(t *testing.T) {
	model, err := LoadStateModelByName("default")
	if !assert.NoError(t, err) || !assert.NotNil(t, model) {
		return
	}

	stateIndex := slices.IndexFunc(model.States, func(state proapi.ModelState) bool {
		return state.Name == string(BorrowerStateInvalidPatron) && state.Side == proapi.REQUESTER
	})
	if !assert.NotEqual(t, -1, stateIndex) {
		return
	}
	state := model.States[stateIndex]
	assert.NotNil(t, state.Editable)
	assert.True(t, *state.Editable)
	assert.NotNil(t, state.NeedsAttention)
	assert.True(t, *state.NeedsAttention)
	assert.NotNil(t, state.ClosingAction)
	assert.Equal(t, string(BorrowerActionCloseRequest), *state.ClosingAction)
	assert.True(t, slices.ContainsFunc(*state.Actions, func(action proapi.ModelAction) bool {
		return action.Name == string(BorrowerActionSkipPatronValidation)
	}))
	assert.True(t, slices.ContainsFunc(*state.Actions, func(action proapi.ModelAction) bool {
		return action.Name == string(BorrowerActionCloseRequest)
	}))
}

func TestDefaultNewRequesterStateIsEditable(t *testing.T) {
	model, err := LoadStateModelByName("default")
	if !assert.NoError(t, err) || !assert.NotNil(t, model) {
		return
	}

	stateIndex := slices.IndexFunc(model.States, func(state proapi.ModelState) bool {
		return state.Name == string(BorrowerStateNew) && state.Side == proapi.REQUESTER
	})
	if !assert.NotEqual(t, -1, stateIndex) {
		return
	}
	state := model.States[stateIndex]
	assert.NotNil(t, state.Editable)
	assert.True(t, *state.Editable)
	assert.NotNil(t, state.ClosingAction)
	assert.Equal(t, string(BorrowerActionCloseRequest), *state.ClosingAction)
	assert.True(t, slices.ContainsFunc(*state.Actions, func(action proapi.ModelAction) bool {
		return action.Name == string(BorrowerActionSkipPatronValidation)
	}))
	assert.True(t, slices.ContainsFunc(*state.Actions, func(action proapi.ModelAction) bool {
		return action.Name == string(BorrowerActionCloseRequest)
	}))
}

func TestDefaultDuplicateStateIsEditableAndNeedsAttention(t *testing.T) {
	model, err := LoadStateModelByName("default")
	if !assert.NoError(t, err) || !assert.NotNil(t, model) {
		return
	}

	stateIndex := slices.IndexFunc(model.States, func(state proapi.ModelState) bool {
		return state.Name == string(BorrowerStateDuplicate) && state.Side == proapi.REQUESTER
	})
	if !assert.NotEqual(t, -1, stateIndex) {
		return
	}
	state := model.States[stateIndex]
	assert.NotNil(t, state.Editable)
	assert.True(t, *state.Editable)
	assert.NotNil(t, state.NeedsAttention)
	assert.True(t, *state.NeedsAttention)
	assert.Nil(t, state.Terminal)
	assert.NotNil(t, state.PrimaryAction)
	assert.Equal(t, string(BorrowerActionSendRequest), *state.PrimaryAction)
	assert.NotNil(t, state.ClosingAction)
	assert.Equal(t, string(BorrowerActionCloseRequest), *state.ClosingAction)
	assert.True(t, slices.ContainsFunc(*state.Actions, func(action proapi.ModelAction) bool {
		return action.Name == string(BorrowerActionSendRequest)
	}))
}

func TestValidateStateModelMissingInitial(t *testing.T) {
	s := "validate-patron"
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name: "NEW",
				Side: proapi.REQUESTER,
				Actions: &[]proapi.ModelAction{
					{Name: s},
				},
			},
		},
	}

	err := ValidateStateModel(model)
	assert.Error(t, err)
	assert.Equal(t, "initial state not defined for side REQUESTER", err.Error())
}

func TestValidateStateModelDoubleInitial(t *testing.T) {
	s := "validate-patron"
	tt := true
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name: "NEW",
				Side: proapi.REQUESTER,
				Actions: &[]proapi.ModelAction{
					{Name: s},
				},
				Initial: &tt,
			},
			{
				Name: "OTHER",
				Side: proapi.REQUESTER,
				Actions: &[]proapi.ModelAction{
					{Name: s},
				},
				Initial: &tt,
			},
		},
	}

	err := ValidateStateModel(model)
	assert.Error(t, err)
	assert.Equal(t, "initial state defined multiple times for side REQUESTER: NEW and OTHER", err.Error())
}

func TestValidateStateModelWithPrimaryAction(t *testing.T) {
	s := "validate-patron"
	tt := true
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name:    "NEW",
				Side:    proapi.REQUESTER,
				Initial: &tt,
				Actions: &[]proapi.ModelAction{
					{Name: s},
				},
				PrimaryAction: &s,
			},
		},
	}

	err := ValidateStateModel(model)
	assert.NoError(t, err)
}

func TestValidateStateModelWithoutPrimaryAction(t *testing.T) {
	s := "validate-patron"
	tt := true
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name:    "NEW",
				Side:    proapi.REQUESTER,
				Initial: &tt,
				Actions: &[]proapi.ModelAction{
					{Name: s},
				},
			},
		},
	}

	err := ValidateStateModel(model)
	assert.NoError(t, err)
}

func TestValidateStateModelPrimaryActionUndefined(t *testing.T) {
	s := "other"
	tt := true
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name:    "NEW",
				Side:    proapi.REQUESTER,
				Initial: &tt,
				Actions: &[]proapi.ModelAction{
					{Name: "validate-patron"},
				},
				PrimaryAction: &s,
			},
		},
	}

	err := ValidateStateModel(model)
	assert.Error(t, err)
	assert.Equal(t, "primary action other undefined in state NEW side REQUESTER", err.Error())
}

func TestValidateStateModelPrimaryActionNoActionsDefined(t *testing.T) {
	s := "other"
	tt := true
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name:          "NEW",
				Side:          proapi.REQUESTER,
				Initial:       &tt,
				Actions:       nil,
				PrimaryAction: &s,
			},
		},
	}

	err := ValidateStateModel(model)
	assert.Error(t, err)
	assert.Equal(t, "primary action other undefined in state NEW side REQUESTER", err.Error())
}

func TestValidateStateModelClosingActionUndefined(t *testing.T) {
	s := "ship"
	valid := "will-supply"
	tt := true
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name:    "VALIDATED",
				Side:    proapi.SUPPLIER,
				Initial: &tt,
				Actions: &[]proapi.ModelAction{
					{Name: valid},
				},
				PrimaryAction: &valid,
				ClosingAction: &s,
			},
		},
	}

	err := ValidateStateModel(model)
	assert.Error(t, err)
	assert.Equal(t, "closing action ship undefined in state VALIDATED side SUPPLIER", err.Error())
}

func TestValidateStateModelClosingActionNoActionsDefined(t *testing.T) {
	s := "ship"
	tt := true
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name:          "VALIDATED",
				Side:          proapi.SUPPLIER,
				Initial:       &tt,
				ClosingAction: &s,
			},
		},
	}

	err := ValidateStateModel(model)
	assert.Error(t, err)
	assert.Equal(t, "closing action ship undefined in state VALIDATED side SUPPLIER", err.Error())
}

func TestValidateStateModelClosingActionWithoutSuccessTransition(t *testing.T) {
	closingAction := string(BorrowerActionValidatePatron)
	tt := true
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name:          string(BorrowerStateNew),
				Side:          proapi.REQUESTER,
				Initial:       &tt,
				ClosingAction: &closingAction,
				Actions: &[]proapi.ModelAction{
					{Name: closingAction},
				},
			},
		},
	}

	err := ValidateStateModel(model)
	assert.EqualError(t, err, "closing action validate-patron in state NEW side REQUESTER must define a success transition")
}

func TestValidateStateModelClosingActionTransitionsToNonTerminalState(t *testing.T) {
	closingAction := string(BorrowerActionCloseRequest)
	target := string(BorrowerStateValidated)
	tt := true
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name:          string(BorrowerStateNew),
				Side:          proapi.REQUESTER,
				Initial:       &tt,
				ClosingAction: &closingAction,
				Actions: &[]proapi.ModelAction{
					{
						Name: closingAction,
						Transitions: &struct {
							Failure *string `json:"failure,omitempty"`
							Review  *string `json:"review,omitempty"`
							Success *string `json:"success,omitempty"`
						}{
							Success: &target,
						},
					},
				},
			},
			{
				Name: string(BorrowerStateValidated),
				Side: proapi.REQUESTER,
			},
		},
	}

	err := ValidateStateModel(model)
	assert.EqualError(t, err, "closing action close-request in state NEW side REQUESTER has non-terminal success transition target VALIDATED")
}

func TestValidateStateModelManualCloseTerminal(t *testing.T) {
	tt := true
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name:        string(BorrowerStateManuallyClosed),
				Side:        proapi.REQUESTER,
				Initial:     &tt,
				Terminal:    &tt,
				ManualClose: &tt,
			},
		},
	}

	err := ValidateStateModel(model)
	assert.NoError(t, err)
}

func TestValidateStateModelManualCloseNonTerminal(t *testing.T) {
	tt := true
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name:        string(BorrowerStateNew),
				Side:        proapi.REQUESTER,
				Initial:     &tt,
				ManualClose: &tt,
			},
		},
	}

	err := ValidateStateModel(model)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "must be terminal")
}

func TestValidateStateModelManualCloseDuplicateSide(t *testing.T) {
	tt := true
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name:        string(BorrowerStateCancelled),
				Side:        proapi.REQUESTER,
				Terminal:    &tt,
				ManualClose: &tt,
			},
			{
				Name:        string(BorrowerStateManuallyClosed),
				Side:        proapi.REQUESTER,
				Terminal:    &tt,
				ManualClose: &tt,
			},
		},
	}

	err := ValidateStateModel(model)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "manualClose state defined multiple times")
}

func TestValidateStateModelInvalidRequesterAction(t *testing.T) {
	tt := true
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name:    "NEW",
				Side:    proapi.REQUESTER,
				Initial: &tt,
				Actions: &[]proapi.ModelAction{
					{Name: "not-an-action"},
				},
			},
		},
	}

	err := ValidateStateModel(model)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not a built-in requester action")
}

func TestValidateStateModelInvalidMessageEvent(t *testing.T) {
	tt := true
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name:    "SENT",
				Side:    proapi.REQUESTER,
				Initial: &tt,
				Events: &[]proapi.ModelEvent{
					{Name: "not-an-event"},
				},
			},
		},
	}

	err := ValidateStateModel(model)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not a built-in supplier message event")
}

func TestValidateStateModelUnsupportedSide(t *testing.T) {
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name: "NEW",
				Side: proapi.ModelStateSide("UNKNOWN"),
			},
		},
	}

	err := ValidateStateModel(model)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported side")
}

func TestValidateStateModelInvalidActionSuccessTransitionTarget(t *testing.T) {
	invalidTarget := "DOES_NOT_EXIST"
	tt := true
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name:    "NEW",
				Side:    proapi.REQUESTER,
				Initial: &tt,
				Actions: &[]proapi.ModelAction{
					{
						Name: string(BorrowerActionValidatePatron),
						Transitions: &struct {
							Failure *string `json:"failure,omitempty"`
							Review  *string `json:"review,omitempty"`
							Success *string `json:"success,omitempty"`
						}{
							Success: &invalidTarget,
						},
					},
				},
			},
		},
	}

	err := ValidateStateModel(model)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid success transition target")
}

func TestValidateStateModelInvalidActionFailureTransitionTarget(t *testing.T) {
	invalidTarget := "DOES_NOT_EXIST"
	tt := true
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name:    "VALIDATED",
				Side:    proapi.REQUESTER,
				Initial: &tt,
				Actions: &[]proapi.ModelAction{
					{
						Name: string(BorrowerActionSendRequest),
						Transitions: &struct {
							Failure *string `json:"failure,omitempty"`
							Review  *string `json:"review,omitempty"`
							Success *string `json:"success,omitempty"`
						}{
							Failure: &invalidTarget,
						},
					},
				},
			},
		},
	}

	err := ValidateStateModel(model)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid failure transition target")
}

func TestValidateStateModelInvalidEventTransitionTarget(t *testing.T) {
	invalidTarget := "DOES_NOT_EXIST"
	tt := true
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name:    "SENT",
				Side:    proapi.REQUESTER,
				Initial: &tt,
				Events: &[]proapi.ModelEvent{
					{
						Name:       string(SupplierWillSupply),
						Transition: &invalidTarget,
					},
				},
			},
		},
	}

	err := ValidateStateModel(model)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid transition target")
}

func TestValidateStateModelActionTransitionTargetMustExistInModelForSameSide(t *testing.T) {
	transition := string(BorrowerStateValidated)
	tt := true
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name:    string(BorrowerStateNew),
				Side:    proapi.REQUESTER,
				Initial: &tt,
				Actions: &[]proapi.ModelAction{
					{
						Name: string(BorrowerActionValidatePatron),
						Transitions: &struct {
							Failure *string `json:"failure,omitempty"`
							Review  *string `json:"review,omitempty"`
							Success *string `json:"success,omitempty"`
						}{
							Success: &transition,
						},
					},
				},
			},
		},
	}

	err := ValidateStateModel(model)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid success transition target")
}

func TestValidateStateModelActionTransitionCannotCrossSides(t *testing.T) {
	transition := string(BorrowerStateValidated)
	tt := true
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name:    string(BorrowerStateNew),
				Side:    proapi.REQUESTER,
				Initial: &tt,
				Actions: &[]proapi.ModelAction{
					{
						Name: string(BorrowerActionValidatePatron),
						Transitions: &struct {
							Failure *string `json:"failure,omitempty"`
							Review  *string `json:"review,omitempty"`
							Success *string `json:"success,omitempty"`
						}{
							Success: &transition,
						},
					},
				},
			},
			{
				Name:    string(LenderStateValidated),
				Side:    proapi.SUPPLIER,
				Initial: &tt,
			},
		},
	}

	err := ValidateStateModel(model)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid success transition target")
}

func TestValidateStateModelEventTransitionCannotCrossSides(t *testing.T) {
	transition := string(BorrowerStateShipped)
	tt := true
	model := &proapi.StateModel{
		Type:    proapi.StateModelTypeStateModel,
		Name:    "test",
		Version: "1.0.0",
		States: []proapi.ModelState{
			{
				Name:    string(BorrowerStateSent),
				Side:    proapi.REQUESTER,
				Initial: &tt,
				Events: &[]proapi.ModelEvent{
					{
						Name:       string(SupplierLoaned),
						Transition: &transition,
					},
				},
			},
			{
				Name:    string(LenderStateShipped),
				Side:    proapi.SUPPLIER,
				Initial: &tt,
			},
		},
	}

	err := ValidateStateModel(model)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid transition target")
}

func TestValidateStateModelTransitionActionRequiresSuccessTransition(t *testing.T) {
	model, err := LoadStateModelByName("default")
	if !assert.NoError(t, err) {
		return
	}

	for stateIndex := range model.States {
		state := &model.States[stateIndex]
		if state.Name != string(BorrowerStateInvalidPatron) || state.Actions == nil {
			continue
		}
		for actionIndex := range *state.Actions {
			action := &(*state.Actions)[actionIndex]
			if action.Name == string(BorrowerActionSkipPatronValidation) {
				action.Transitions = nil
			}
		}
	}

	err = ValidateStateModel(model)
	assert.ErrorContains(t, err, "transition action skip-patron-validation in state INVALID_PATRON must define a success transition")
}

func TestStateModelServiceConcurrentGetStateModel(t *testing.T) {
	service := &StateModelService{}
	const goroutines = 50

	var wg sync.WaitGroup
	results := make(chan *proapi.StateModel, goroutines)
	errs := make(chan error, goroutines)

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			model, err := service.GetStateModel("default")
			if err != nil {
				errs <- err
				return
			}
			results <- model
		}()
	}

	wg.Wait()
	close(results)
	close(errs)

	for err := range errs {
		assert.NoError(t, err)
	}

	var first *proapi.StateModel
	for model := range results {
		assert.NotNil(t, model)
		if first == nil {
			first = model
			continue
		}
		assert.Same(t, first, model)
	}
	assert.NotNil(t, first)
}

func TestValidateStateModelContinueOn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		policy  *[]proapi.ModelActionContinueOn
		wantErr string
	}{
		{name: "omitted"},
		{name: "empty", policy: ptr([]proapi.ModelActionContinueOn{})},
		{name: "problem only", policy: ptr([]proapi.ModelActionContinueOn{proapi.PROBLEM})},
		{name: "error only", policy: ptr([]proapi.ModelActionContinueOn{proapi.ERROR})},
		{name: "both", policy: ptr([]proapi.ModelActionContinueOn{proapi.PROBLEM, proapi.ERROR})},
		{name: "success", policy: ptr([]proapi.ModelActionContinueOn{"SUCCESS"}), wantErr: "invalid continueOn status"},
		{name: "processing", policy: ptr([]proapi.ModelActionContinueOn{"PROCESSING"}), wantErr: "invalid continueOn status"},
		{name: "unknown", policy: ptr([]proapi.ModelActionContinueOn{"stop"}), wantErr: "invalid continueOn status"},
		{name: "duplicate", policy: ptr([]proapi.ModelActionContinueOn{proapi.PROBLEM, proapi.PROBLEM}), wantErr: "repeats continueOn status"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &proapi.StateModel{
				Type: proapi.StateModelTypeStateModel, Name: "test", Version: "1.0.0",
				States: []proapi.ModelState{{Name: "NEW", Side: proapi.REQUESTER, Initial: ptr(true), Actions: &[]proapi.ModelAction{
					{Name: string(BorrowerActionValidatePatron), ContinueOn: tc.policy},
				}}},
			}
			err := ValidateStateModel(model)
			if tc.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}

func TestDefaultStateModelContinuationPoliciesAndRecoveryTransition(t *testing.T) {
	model, err := LoadStateModelByName("default")
	if !assert.NoError(t, err) {
		return
	}
	var policyCount, failureCount int
	for _, state := range model.States {
		if state.Actions == nil {
			continue
		}
		for _, action := range *state.Actions {
			label := string(state.Side) + "/" + state.Name + "/" + action.Name
			switch {
			case action.Name == "send-notification", state.Side == proapi.SUPPLIER && (action.Name == "request-item" || action.Name == "will-supply"):
				if assert.NotNil(t, action.ContinueOn, label) {
					assert.ElementsMatch(t, []proapi.ModelActionContinueOn{proapi.PROBLEM, proapi.ERROR}, *action.ContinueOn, label)
				}
				policyCount++
			case state.Side == proapi.REQUESTER && action.Name == "validate-patron":
				if assert.NotNil(t, action.ContinueOn, label) {
					assert.Equal(t, []proapi.ModelActionContinueOn{proapi.PROBLEM}, *action.ContinueOn, label)
				}
				policyCount++
			default:
				assert.Nil(t, action.ContinueOn, label)
			}
			if action.Transitions != nil && action.Transitions.Failure != nil {
				failureCount++
				assert.Equal(t, proapi.SUPPLIER, state.Side)
				assert.Equal(t, "VALIDATED", state.Name)
				assert.Equal(t, "request-item", action.Name)
				assert.Equal(t, "ITEM_PENDING", *action.Transitions.Failure)
			}
		}
	}
	assert.Equal(t, 13, policyCount)
	assert.Equal(t, 1, failureCount)
}
