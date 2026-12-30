package prservice

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"testing"

	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/events"
	"github.com/indexdata/crosslink/broker/lms"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	"github.com/indexdata/crosslink/broker/patron_request/proapi"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func conditionalCancellationModel(t *testing.T) *proapi.StateModel {
	t.Helper()
	model, err := LoadStateModelByName(defaultStateModelName)
	require.NoError(t, err)
	for i := range model.States {
		state := &model.States[i]
		if state.Side == proapi.SUPPLIER && state.Name == string(LenderStateCancelRequested) {
			(*state.Actions)[0].AutoWhen = &proapi.AppliesTo{
				IllConfig: &proapi.WorkflowIllConfigCondition{AutoAcceptCancellation: ptr(true)},
			}
		}
	}
	require.NoError(t, ValidateStateModel(model))
	return model
}

func TestConditionalStateEntryActionAndManualRecovery(t *testing.T) {
	model := conditionalCancellationModel(t)
	for _, tc := range []struct {
		name         string
		actionErr    error
		createErr    error
		initialEntry bool
	}{
		{name: "automatic success"},
		{name: "initial entry has a parent", initialEntry: true},
		{name: "automatic failure", actionErr: errors.New("LMS unavailable")},
		{name: "task creation failure", createErr: errors.New("event repository unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr := pr_db.PatronRequest{
				ID: patronRequestId, State: LenderStateCancelRequested, Side: SideLending,
				SupplierSymbol: getDbText("ISIL:SUP1"), RequesterSymbol: getDbText("ISIL:REQ1"), RequesterReqID: getDbText("req-1"),
				IllRequest: iso18626.Request{Header: iso18626.Header{RequestingAgencyRequestId: "req-1"}}, NeedsAttention: true,
			}
			requestRepo := &workflowAttentionRepo{MockPrRepo: MockPrRepo{savedPr: pr}}
			bus := &workflowActionBus{MockEventBus: MockEventBus{createTaskErr: tc.createErr}}
			creator := new(MockLmsCreator)
			lmsAdapter := lms.CreateLmsAdapterMockOK()
			if tc.createErr == nil {
				creator.On("GetAdapter", "ISIL:SUP1").Run(func(_ mock.Arguments) {
					assert.False(t, requestRepo.savedPr.NeedsAttention, "running action is out of the attention queue")
				}).Return(lmsAdapter, tc.actionErr).Once()
			}
			requestRepo.On("GetItemsByPrId", pr.ID).Return([]pr_db.Item{}, nil)

			enabled := false
			svc := CreatePatronRequestActionService(requestRepo, new(IllRepoMock), bus, new(MockIso18626Handler), creator, new(EmailSenderMock), nil, nil)
			svc.actionMappingService = ActionMappingService{
				SMService: &StateModelService{stateMap: map[string]*proapi.StateModel{defaultStateModelName: model}},
				lookupSettings: func(common.ExtendedContext, pr_db.PatronRequest) (workflowSettings, error) {
					return workflowSettings{AutoAcceptCancellation: enabled}, nil
				},
			}

			parent := ptr("incoming-cancellation")
			if tc.initialEntry {
				parent = nil
			}
			require.NoError(t, svc.RunAutoActionsOnStateEntry(appCtx, pr, parent, "requester"))
			require.Empty(t, bus.createdTaskData)
			enabled = true
			mapping, err := svc.actionMappingService.ForRequest(appCtx, pr)
			require.NoError(t, err)
			assert.True(t, mapping.IsActionAvailable(pr, LenderActionAcceptCancel))
			assert.Empty(t, bus.createdTaskData, "editing a setting and reading actions does not schedule automation")
			assert.True(t, requestRepo.savedPr.NeedsAttention)

			err = svc.RunAutoActionsOnStateEntry(appCtx, pr, parent, "requester")
			require.Len(t, bus.createdTaskData, 1)
			assert.Equal(t, workflowSystemUser, bus.createdTaskData[0].User)
			assert.Equal(t, LenderActionAcceptCancel, *bus.createdTaskData[0].Action)
			if tc.initialEntry {
				require.NotEmpty(t, bus.createdNoticeNames)
				assert.Equal(t, events.EventNamePatronRequestStateEntry, bus.createdNoticeNames[0])
				assert.Equal(t, []string{pr.ID}, bus.parents)
			} else {
				assert.Equal(t, []string{*parent}, bus.parents)
			}
			if tc.actionErr != nil || tc.createErr != nil {
				require.Error(t, err)
				assert.Equal(t, LenderStateCancelRequested, requestRepo.savedPr.State)
				assert.True(t, requestRepo.savedPr.NeedsAttention)
				assert.Equal(t, string(LenderActionAcceptCancel), requestRepo.savedPr.LastAction.String)
				assert.True(t, mapping.IsActionAvailable(requestRepo.savedPr, LenderActionAcceptCancel))
				creator.On("GetAdapter", "ISIL:SUP1").Return(lmsAdapter, nil).Once()
				action := LenderActionAcceptCancel
				status, _ := svc.handleInvokeAction(appCtx, events.Event{PatronRequestID: getDbText(pr.ID), EventData: events.EventData{
					CommonEventData: events.CommonEventData{Action: &action, User: "staff"},
				}})
				assert.Equal(t, events.EventStatusSuccess, status)
				assert.Len(t, bus.createdTaskData, 1)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, LenderStateCancelled, requestRepo.savedPr.State)
			assert.False(t, requestRepo.savedPr.NeedsAttention)
			creator.AssertExpectations(t)
		})
	}
}

type workflowAttentionRepo struct {
	MockPrRepo
}

func (r *workflowAttentionRepo) WithTxFunc(_ common.ExtendedContext, fn func(pr_db.PrRepo) error) error {
	return fn(r)
}

func (r *workflowAttentionRepo) GetPatronRequestByIdForUpdate(_ common.ExtendedContext, _ string) (pr_db.PatronRequest, error) {
	return r.savedPr, nil
}

type workflowActionBus struct {
	MockEventBus
	parents []string
}

func (b *workflowActionBus) ProcessConditionalActionTask(ctx common.ExtendedContext, requestID string, parentID *string, data events.EventData, h func(common.ExtendedContext, events.Event) (events.EventStatus, *events.EventResult)) (events.Event, error) {
	if parentID != nil {
		b.parents = append(b.parents, *parentID)
	}
	return b.MockEventBus.ProcessConditionalActionTask(ctx, requestID, parentID, data, h)
}

func (b *workflowActionBus) CreateTask(id string, name events.EventName, data events.EventData, domain events.EventDomain, parent *string, target events.SignalTarget) (string, error) {
	if parent != nil {
		b.parents = append(b.parents, *parent)
	}
	return b.MockEventBus.CreateTask(id, name, data, domain, parent, target)
}

func TestRunAutoActionsUsesPersistedContinuationDecision(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     events.EventStatus
		outcome    string
		target     string
		tolerated  bool
		childError bool
		processErr bool
		readErr    bool
		wantErr    string
		wantTasks  int
	}{
		{name: "unbound success continues", status: events.EventStatusSuccess, outcome: ActionOutcomeSuccess, wantTasks: 2},
		{name: "successful failure outcome continues", status: events.EventStatusSuccess, outcome: ActionOutcomeFailure, wantTasks: 2},
		{name: "unbound tolerated problem continues", status: events.EventStatusProblem, outcome: ActionOutcomeFailure, tolerated: true, wantTasks: 2},
		{name: "bound tolerated problem review continues", status: events.EventStatusProblem, outcome: ActionOutcomeReview, target: string(LenderStateNew), tolerated: true, wantTasks: 2},
		{name: "unbound tolerated error continues", status: events.EventStatusError, outcome: ActionOutcomeFailure, tolerated: true, wantTasks: 2},
		{name: "bound tolerated error success outcome continues", status: events.EventStatusError, outcome: ActionOutcomeSuccess, target: string(LenderStateNew), tolerated: true, wantTasks: 2},
		{name: "tolerated problem changes state", status: events.EventStatusProblem, outcome: ActionOutcomeReview, target: string(LenderStateValidated), tolerated: true, wantTasks: 1},
		{name: "tolerated error changes state", status: events.EventStatusError, outcome: ActionOutcomeFailure, target: string(LenderStateValidated), tolerated: true, wantTasks: 1},
		{name: "unbound problem propagates", status: events.EventStatusProblem, outcome: ActionOutcomeFailure, wantErr: "failed with status PROBLEM", wantTasks: 1},
		{name: "bound problem propagates", status: events.EventStatusProblem, outcome: ActionOutcomeReview, target: string(LenderStateValidated), wantErr: "failed with status PROBLEM", wantTasks: 1},
		{name: "unbound error propagates", status: events.EventStatusError, outcome: ActionOutcomeFailure, wantErr: "failed with status ERROR", wantTasks: 1},
		{name: "bound error propagates", status: events.EventStatusError, outcome: ActionOutcomeSuccess, target: string(LenderStateValidated), wantErr: "failed with status ERROR", wantTasks: 1},
		{name: "tolerated problem child error propagates", status: events.EventStatusProblem, outcome: ActionOutcomeFailure, tolerated: true, childError: true, wantErr: "child failed", wantTasks: 1},
		{name: "tolerated error child error propagates", status: events.EventStatusError, outcome: ActionOutcomeReview, tolerated: true, childError: true, wantErr: "child failed", wantTasks: 1},
		{name: "task processing error propagates", status: events.EventStatusProblem, outcome: ActionOutcomeFailure, tolerated: true, processErr: true, wantErr: "task completion failed", wantTasks: 1},
		{name: "request reload error propagates", status: events.EventStatusError, outcome: ActionOutcomeFailure, tolerated: true, readErr: true, wantErr: "reload failed", wantTasks: 1},
		{name: "incomplete status propagates even with continuation flag", status: events.EventStatusProcessing, outcome: ActionOutcomeFailure, tolerated: true, wantErr: "failed with status PROCESSING", wantTasks: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr := pr_db.PatronRequest{ID: patronRequestId, State: LenderStateNew, Side: SideLending}
			prRepo := new(MockPrRepo)
			bus := new(MockEventBus)
			result := &events.ActionResult{Outcome: tc.outcome, ContinuationAllowed: tc.tolerated}
			if tc.target != "" {
				result.ToState = &tc.target
			}
			if tc.childError {
				result.ChildActionError = ptr("child failed")
			}
			var processErr error
			if tc.processErr {
				processErr = errors.New("task completion failed")
			}
			bus.On("ProcessExclusiveTask", patronRequestId+"-task-1").Return(events.Event{
				EventStatus: tc.status,
				ResultData:  events.EventResult{CommonEventData: events.CommonEventData{ActionResult: result}},
			}, processErr).Once()
			if tc.wantTasks == 2 || (tc.target == string(LenderStateValidated) && tc.wantErr == "") || tc.readErr {
				updatedPr := pr
				if tc.target != "" {
					updatedPr.State = pr_db.PatronRequestState(tc.target)
				}
				var readErr error
				if tc.readErr {
					readErr = errors.New("reload failed")
				}
				prRepo.On("GetPatronRequestById", pr.ID).Return(updatedPr, readErr)
			}
			if tc.wantTasks == 2 {
				bus.On("ProcessExclusiveTask", patronRequestId+"-task-2").Return(events.Event{EventStatus: events.EventStatusSuccess}, nil).Once()
			}
			svc := CreatePatronRequestActionService(prRepo, new(IllRepoMock), bus, new(MockIso18626Handler), nil, new(EmailSenderMock), nil, nil)

			err := svc.RunAutoActionsOnStateEntry(appCtx, pr, nil, "test-user")

			if tc.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tc.wantErr)
			}
			assert.Len(t, bus.createdTaskData, tc.wantTasks)
			bus.AssertExpectations(t)
			prRepo.AssertExpectations(t)
		})
	}
}

func TestFinalizeActionContinueOnIndependentOfOutcomeBinding(t *testing.T) {
	for _, status := range []events.EventStatus{events.EventStatusSuccess, events.EventStatusProblem, events.EventStatusError} {
		for _, tolerated := range []bool{false, true} {
			for _, target := range []string{"", string(LenderStateNew), string(LenderStateValidated)} {
				t.Run(fmt.Sprintf("%s/tolerated=%t/target=%s", status, tolerated, target), func(t *testing.T) {
					pr := pr_db.PatronRequest{ID: patronRequestId, State: LenderStateNew, Side: SideLending}
					model, err := LoadStateModelByName("default")
					require.NoError(t, err)
					mapping := NewActionMappingForServiceType(model, proapi.Loan)
					declaration := proapi.ModelAction{Name: string(LenderActionSendNotification)}
					if target != "" {
						require.NoError(t, json.Unmarshal([]byte(fmt.Sprintf(`{"name":"send-notification","transitions":{"review":%q}}`, target)), &declaration))
					}
					if tolerated {
						declaration.ContinueOn = ptr([]proapi.ModelActionContinueOn{proapi.PROBLEM, proapi.ERROR})
					} else if status == events.EventStatusProblem {
						declaration.ContinueOn = ptr([]proapi.ModelActionContinueOn{proapi.ERROR})
					} else if status == events.EventStatusError {
						declaration.ContinueOn = ptr([]proapi.ModelActionContinueOn{proapi.PROBLEM})
					}
					mapping.lenderStateConfig[pr.State].actions[LenderActionSendNotification] = declaration
					repo := &MockPrRepo{savedPr: pr}
					bus := new(MockEventBus)
					wantEntry := target == string(LenderStateValidated) && (tolerated || status == events.EventStatusSuccess)
					if wantEntry {
						bus.On("ProcessExclusiveTask", patronRequestId+"-task-1").Return(events.Event{EventStatus: events.EventStatusSuccess}, nil).Once()
					}
					svc := CreatePatronRequestActionService(repo, new(IllRepoMock), bus, new(MockIso18626Handler), nil, new(EmailSenderMock), nil, nil)
					gotStatus, result := svc.finalizeActionExecution(appCtx, events.Event{}, mapping, LenderActionSendNotification, pr, actionExecutionResult{
						status: status, pr: pr,
						result: &events.EventResult{CommonEventData: events.CommonEventData{ActionResult: &events.ActionResult{Outcome: ActionOutcomeReview}}},
					})
					assert.Equal(t, status, gotStatus)
					assert.Equal(t, ActionOutcomeReview, result.ActionResult.Outcome)
					assert.Equal(t, tolerated && status != events.EventStatusSuccess, result.ActionResult.ContinuationAllowed)
					assert.Equal(t, status != events.EventStatusSuccess, repo.savedPr.NeedsAttention)
					if target == "" {
						assert.Nil(t, result.ActionResult.ToState)
						assert.Equal(t, pr.State, repo.savedPr.State)
					} else {
						require.NotNil(t, result.ActionResult.ToState)
						assert.Equal(t, target, *result.ActionResult.ToState)
						assert.Equal(t, pr_db.PatronRequestState(target), repo.savedPr.State)
					}
					assert.Equal(t, string(status), repo.savedPr.LastActionResult.String)
					if wantEntry {
						assert.Len(t, bus.createdTaskData, 1)
					} else {
						assert.Empty(t, bus.createdTaskData, "non-tolerated results and self-transitions must not start entry actions")
					}
					bus.AssertExpectations(t)
				})
			}
		}
	}
}

func TestFinalizeActionAttentionUsesStatusAndResultingState(t *testing.T) {
	for _, tc := range []struct {
		name           string
		status         events.EventStatus
		outcome        string
		bound          bool
		stateAttention bool
		wantAttention  bool
	}{
		{name: "unbound problem review forces attention", status: events.EventStatusProblem, outcome: ActionOutcomeReview, wantAttention: true},
		{name: "bound error review forces attention", status: events.EventStatusError, outcome: ActionOutcomeReview, bound: true, wantAttention: true},
		{name: "unbound error success outcome forces attention", status: events.EventStatusError, outcome: ActionOutcomeSuccess, wantAttention: true},
		{name: "problem self transition forces attention", status: events.EventStatusProblem, outcome: ActionOutcomeFailure, bound: true, wantAttention: true},
		{name: "successful failure outcome does not force attention", status: events.EventStatusSuccess, outcome: ActionOutcomeFailure},
		{name: "success clears prior attention without transition", status: events.EventStatusSuccess, outcome: ActionOutcomeSuccess},
		{name: "success preserves state attention without transition", status: events.EventStatusSuccess, outcome: ActionOutcomeSuccess, stateAttention: true, wantAttention: true},
		{name: "success preserves state attention with self transition", status: events.EventStatusSuccess, outcome: ActionOutcomeReview, bound: true, stateAttention: true, wantAttention: true},
		{name: "success self transition clears prior attention", status: events.EventStatusSuccess, outcome: ActionOutcomeSuccess, bound: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr := pr_db.PatronRequest{ID: patronRequestId, State: BorrowerStateNew, Side: SideBorrowing, NeedsAttention: true}
			stateModel, err := LoadStateModelByName("default")
			require.NoError(t, err)
			mapping := NewActionMappingForServiceType(stateModel, proapi.Loan)
			config := mapping.borrowerStateConfig[pr.State]
			config.needsAttention = tc.stateAttention
			action := proapi.ModelAction{Name: string(BorrowerActionValidatePatron)}
			if tc.bound {
				require.NoError(t, json.Unmarshal([]byte(fmt.Sprintf(`{"name":"validate-patron","transitions":{"%s":"NEW"}}`, tc.outcome)), &action))
			}
			config.actions[BorrowerActionValidatePatron] = action
			mapping.borrowerStateConfig[pr.State] = config
			repo := new(MockPrRepo)
			svc := CreatePatronRequestActionService(repo, new(IllRepoMock), new(MockEventBus), new(MockIso18626Handler), nil, new(EmailSenderMock), nil, nil)
			status, result := svc.finalizeActionExecution(appCtx, events.Event{}, mapping, BorrowerActionValidatePatron, pr, actionExecutionResult{
				status: tc.status, pr: pr,
				result: &events.EventResult{CommonEventData: events.CommonEventData{ActionResult: &events.ActionResult{Outcome: tc.outcome}}},
			})
			assert.Equal(t, tc.status, status)
			assert.Equal(t, tc.outcome, result.ActionResult.Outcome)
			assert.Equal(t, tc.wantAttention, repo.savedPr.NeedsAttention)
			assert.Equal(t, pr.State, repo.savedPr.State)
		})
	}
}

func TestUnboundToleratedNotificationProblemContinuesValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		smtp bool
	}{
		{name: "template expansion", body: "{{.UnknownPlaceholder}}"},
		{name: "SMTP", body: "New request", smtp: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// RequestItem stops the downstream loan workflow in ITEM_PENDING, so
			// this exercises notification, validation, and recovery end to end.
			pr := pr_db.PatronRequest{ID: patronRequestId, State: LenderStateNew, Side: SideLending,
				SupplierSymbol: getDbText("ISIL:SUP1"), RequesterSymbol: getDbText("ISIL:REQ1")}
			repo := &actionHistoryRepo{MockPrRepo: &MockPrRepo{savedPr: pr}}
			bus := new(MockEventBus)
			lmsCreator := new(MockLmsCreator)
			lmsCreator.On("GetAdapter", "ISIL:SUP1").Return(&MockLmsAdapterLog{requestItemErr: errors.New("reservation failed")}, nil)
			emailSvc := new(EmailSenderMock)
			emailSvc.On("IsReadyToSend").Return(true)
			if tc.smtp {
				emailSvc.On("SendEmail", testFrom).Return(errors.New("SMTP failed")).Once()
			}
			illRepo := new(IllRepoMock)
			illRepo.On("GetPeerBySymbol", "ISIL:SUP1").Return(peerWithFromEmailOnly(testFrom), nil)
			repo.On("GetTemplateByPurposeAudienceLabelAndOwner", mock.Anything).Return(pr_db.Template{ID: "template-1", Body: tc.body}, nil)
			repo.On("GetItemsByPrId", pr.ID).Return([]pr_db.Item{}, nil)
			svc := CreatePatronRequestActionService(repo, illRepo, bus, new(MockIso18626Handler), lmsCreator, emailSvc, nil, nil)

			require.NoError(t, svc.RunAutoActionsOnStateEntry(appCtx, pr, nil, "test-user"))

			require.Len(t, bus.processedTaskEvents, 3)
			var notification, validation events.Event
			for _, event := range bus.processedTaskEvents {
				switch *event.EventData.Action {
				case LenderActionSendNotification:
					notification = event
				case LenderActionValidatePatron:
					validation = event
				}
			}
			assert.Equal(t, events.EventStatusProblem, notification.EventStatus)
			assert.Equal(t, ActionOutcomeFailure, notification.ResultData.ActionResult.Outcome)
			assert.Nil(t, notification.ResultData.ActionResult.ToState)
			assert.True(t, notification.ResultData.ActionResult.ContinuationAllowed)
			assert.Contains(t, notification.ResultData.Problem.Details, "error sending email to staff")
			if tc.smtp {
				assert.Contains(t, notification.ResultData.Problem.Details, "SMTP failed")
			} else {
				assert.Equal(t,
					`error sending email to staff: Template "new-supply-request-notification" could not be rendered: unknown placeholder "UnknownPlaceholder" in body.`,
					notification.ResultData.Problem.Details,
				)
			}
			assert.Equal(t, events.EventStatusSuccess, validation.EventStatus)
			assert.Nil(t, validation.ResultData.ActionResult.ChildActionError)
			require.Len(t, repo.savedRequests, 3)
			assert.True(t, repo.savedRequests[0].NeedsAttention)
			assert.Equal(t, LenderStateNew, repo.savedRequests[0].State)
			assert.False(t, repo.savedRequests[1].NeedsAttention)
			assert.Equal(t, LenderStateValidated, repo.savedRequests[1].State)
			assert.Equal(t, LenderStateItemPending, repo.savedPr.State)
			emailSvc.AssertExpectations(t)
		})
	}
}

func TestToleratedPatronReviewDoesNotPropagate(t *testing.T) {
	pr := pr_db.PatronRequest{ID: patronRequestId, State: BorrowerStateNew, Side: SideBorrowing, RequesterSymbol: getDbText("ISIL:REC1")}
	repo := &MockPrRepo{savedPr: pr}
	bus := new(MockEventBus)
	lmsCreator := new(MockLmsCreator)
	lmsCreator.On("GetAdapter", "ISIL:REC1").Return(&MockLmsAdapterPatronProblem{}, nil)
	emailSvc := new(EmailSenderMock)
	svc := CreatePatronRequestActionService(repo, new(IllRepoMock), bus, new(MockIso18626Handler), lmsCreator, emailSvc, nil, nil)

	require.NoError(t, svc.RunAutoActionsOnStateEntry(appCtx, pr, nil, "test-user"))

	require.Len(t, bus.processedTaskEvents, 1)
	assert.Equal(t, BorrowerActionValidatePatron, *bus.processedTaskEvents[0].EventData.Action)
	assert.Equal(t, events.EventStatusProblem, bus.processedTaskEvents[0].EventStatus)
	assert.Equal(t, ActionOutcomeReview, bus.processedTaskEvents[0].ResultData.ActionResult.Outcome)
	assert.Equal(t, BorrowerStateInvalidPatron, repo.savedPr.State)
	assert.True(t, repo.savedPr.NeedsAttention)
	emailSvc.AssertNotCalled(t, "IsReadyToSend")
}

func TestManualNotificationRetryUsesStateModelParams(t *testing.T) {
	for _, tc := range []struct {
		name     string
		side     pr_db.PatronRequestSide
		state    pr_db.PatronRequestState
		audience proapi.ModelActionParamsSendTo
		label    string
		extra    bool
		override bool
	}{
		{name: "patron", side: SideBorrowing, state: BorrowerStateReceived, audience: proapi.ModelActionParamsSendToPatron, label: "received-notification"},
		{name: "staff", side: SideLending, state: LenderStateNew, audience: proapi.ModelActionParamsSendToStaff, label: "new-supply-request-notification"},
		{name: "other custom data", side: SideBorrowing, state: BorrowerStateReceived, audience: proapi.ModelActionParamsSendToPatron, label: "received-notification", extra: true},
		{name: "explicit parameters", side: SideBorrowing, state: BorrowerStateReceived, audience: proapi.ModelActionParamsSendToPatron, label: "retry-template", override: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr := prWithPatronEmail(testPatronTo)
			pr.ID, pr.Side, pr.State = patronRequestId, tc.side, tc.state
			pr.RequesterSymbol, pr.SupplierSymbol = getDbText(testSymbol), getDbText(testSymbol)
			repo := &MockPrRepo{savedPr: pr}
			bus := new(MockEventBus)
			lmsCreator := new(MockLmsCreator)
			lmsCreator.On("GetAdapter", testSymbol).Return(lms.CreateLmsAdapterMockOK(), nil)
			sender := new(notificationRetryEmailRecorder)
			illRepo := new(IllRepoMock)
			illRepo.On("GetPeerBySymbol", testSymbol).Return(peerWithFromEmailOnly(testFrom), nil).Once()
			repo.On("GetTemplateByPurposeAudienceLabelAndOwner", pr_db.GetTemplateByPurposeAudienceLabelAndOwnerParams{
				Purpose: string(proapi.Email), Owner: testSymbol, Label: tc.label, Audience: string(tc.audience),
			}).Return(pr_db.Template{Body: "Your notification", Subject: getDbText("Notification")}, nil).Once()
			svc := CreatePatronRequestActionService(repo, illRepo, bus, new(MockIso18626Handler), lmsCreator, sender, nil, nil)
			mapping, err := svc.actionMappingService.GetActionMapping(pr.IllRequest)
			require.NoError(t, err)
			action := BorrowerActionSendNotification // The action name is shared by both sides.
			event := events.Event{ID: "notification", PatronRequestID: pgtype.Text{String: pr.ID, Valid: true}, EventData: events.EventData{
				CommonEventData: events.CommonEventData{Action: &action},
				CustomData:      map[string]any{"staticActionParams": mapping.GetAutoActionsForState(pr)[0].Params},
			}}

			status, result := svc.handleInvokeAction(appCtx, event)

			require.Equal(t, events.EventStatusProblem, status)
			require.Equal(t, ActionOutcomeFailure, result.ActionResult.Outcome)
			require.True(t, repo.savedPr.NeedsAttention)
			require.Zero(t, sender.sends)
			var retryAvailable bool
			for _, allowed := range mapping.GetAllowedActionsForPatronRequest(repo.savedPr, true).Actions {
				if allowed.Name == string(action) {
					retryAvailable = true
					assert.Empty(t, allowed.Parameters)
				}
			}
			require.True(t, retryAvailable, "the failed notification must be available for manual retry")

			// Manual API calls carry no staticActionParams. Other custom data must
			// survive resolution, and explicitly supplied parameters still win.
			event.ID = "notification-retry"
			event.EventData.CustomData = nil
			if tc.extra {
				event.EventData.CustomData = map[string]any{"note": "retry notification"}
			}
			if tc.override {
				event.EventData.CustomData = map[string]any{"staticActionParams": staticParams(tc.label, tc.audience).StaticActionParams}
			}
			sender.ready = true

			status, result = svc.handleInvokeAction(appCtx, event)

			assert.Equal(t, events.EventStatusSuccess, status)
			assert.Equal(t, ActionOutcomeSuccess, result.ActionResult.Outcome)
			assert.False(t, repo.savedPr.NeedsAttention)
			assert.Equal(t, tc.state, repo.savedPr.State)
			require.Equal(t, 1, sender.sends)
			assert.Equal(t, testFrom, sender.from)
			recipient := testPatronTo
			if tc.audience == proapi.ModelActionParamsSendToStaff {
				recipient = testFrom
			}
			assert.Equal(t, []string{recipient}, sender.recipients)
			assert.Contains(t, string(sender.raw), "Your notification")
			assert.Empty(t, bus.createdTaskData, "a retry must not restart state entry actions")
			if tc.extra {
				assert.Equal(t, map[string]any{"note": "retry notification"}, event.EventData.CustomData)
			}
			repo.AssertExpectations(t)
			illRepo.AssertExpectations(t)
		})
	}
}

func TestStaticActionParamsPreserveTaskDataAndPrecedence(t *testing.T) {
	declared := &proapi.ModelAction_Params{AdditionalProperties: map[string]any{"location": "configured"}}
	explicit := &proapi.ModelAction_Params{AdditionalProperties: map[string]any{"location": "explicit"}}
	for _, tc := range []struct {
		name       string
		customData map[string]any
		params     *proapi.ModelAction_Params
		want       map[string]any
	}{
		{name: "parameterless task", params: declared, want: map[string]any{"staticActionParams": declared}},
		{name: "other task data", customData: map[string]any{"note": "staff input"}, params: declared,
			want: map[string]any{"note": "staff input", "staticActionParams": declared}},
		{name: "explicit task parameters", customData: map[string]any{"note": "staff input", "staticActionParams": explicit}, params: declared,
			want: map[string]any{"note": "staff input", "staticActionParams": explicit}},
		{name: "null task parameters", customData: map[string]any{"staticActionParams": nil}, params: declared,
			want: map[string]any{"staticActionParams": declared}},
		{name: "no declaration parameters", customData: map[string]any{"note": "staff input"}, want: map[string]any{"note": "staff input"}},
		{name: "no parameters or task data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := maps.Clone(tc.customData)

			resolved := withStaticActionParams(tc.customData, tc.params)

			assert.Equal(t, tc.want, resolved)
			assert.Equal(t, original, tc.customData, "resolving declaration parameters must not alter the original task data")
			assert.Equal(t, resolved, withStaticActionParams(resolved, tc.params), "parameters captured on automatic tasks must survive execution")
		})
	}
}

type notificationRetryEmailRecorder struct {
	ready      bool
	sends      int
	from       string
	recipients []string
	raw        []byte
}

func (s *notificationRetryEmailRecorder) IsReadyToSend() bool { return s.ready }

func (s *notificationRetryEmailRecorder) SendEmail(from string, recipients []string, raw []byte) error {
	s.sends++
	s.from, s.recipients, s.raw = from, recipients, raw
	return nil
}

func TestToleratedActionCannotSuppressPersistenceFailure(t *testing.T) {
	for _, step := range []string{"update", "commit"} {
		t.Run(step, func(t *testing.T) {
			pr := pr_db.PatronRequest{ID: patronRequestId, State: LenderStateNew, Side: SideLending, SupplierSymbol: getDbText("ISIL:SUP1")}
			if step == "update" {
				pr.ID = "pr-error"
			}
			baseRepo := &MockPrRepo{savedPr: pr}
			var repo pr_db.PrRepo = baseRepo
			if step == "commit" {
				repo = &loanTxRepo{MockPrRepo: baseRepo, failStep: "commit"}
			}
			bus := new(MockEventBus)
			lmsCreator := new(MockLmsCreator)
			lmsCreator.On("GetAdapter", "ISIL:SUP1").Return(lms.CreateLmsAdapterMockOK(), nil)
			svc := CreatePatronRequestActionService(repo, new(IllRepoMock), bus, new(MockIso18626Handler), lmsCreator, &notificationRetryEmailRecorder{}, nil, nil)

			assert.ErrorContains(t, svc.RunAutoActionsOnStateEntry(appCtx, pr, nil, "test-user"), "failed to persist patron request")

			require.Len(t, bus.processedTaskEvents, 1)
			assert.Equal(t, events.EventStatusError, bus.processedTaskEvents[0].EventStatus)
			assert.Nil(t, bus.processedTaskEvents[0].ResultData.ActionResult.ToState)
			assert.False(t, bus.processedTaskEvents[0].ResultData.ActionResult.ContinuationAllowed)
			assert.Equal(t, LenderStateNew, baseRepo.savedPr.State)
		})
	}
}

type actionHistoryRepo struct {
	*MockPrRepo
	savedRequests []pr_db.PatronRequest
}

func (r *actionHistoryRepo) UpdatePatronRequest(ctx common.ExtendedContext, params pr_db.UpdatePatronRequestParams) (pr_db.PatronRequest, error) {
	pr, err := r.MockPrRepo.UpdatePatronRequest(ctx, params)
	if err == nil {
		r.savedRequests = append(r.savedRequests, pr)
	}
	return pr, err
}

func (r *actionHistoryRepo) WithTxFunc(ctx common.ExtendedContext, fn func(pr_db.PrRepo) error) error {
	return fn(r)
}

// Reason notifications keep their explanation text visible to staff even though
// the reason itself is stored as the notification's code.
func TestEmailStaffNotesIncludeReasonNotificationText(t *testing.T) {
	pr := prWithPatronEmail(testPatronTo)
	pr.ID, pr.Side, pr.State = patronRequestId, SideBorrowing, BorrowerStateReceived
	note := func(kind pr_db.NotificationKind, text, code string) pr_db.Notification {
		return pr_db.Notification{PrID: pr.ID, Kind: kind, Note: getDbTextPtr(&text), Code: getDbTextPtr(&code)}
	}
	repo := &MockPrRepo{savedPr: pr, savedNotifications: []pr_db.Notification{
		note(pr_db.NotificationKindNote, "plain note", ""),
		note(pr_db.NotificationKindCancellationReason, "please cancel", "InvalidUser"),
		note(pr_db.NotificationKindUnfilledReason, "searched the shelf", "NotOnShelf"),
		note(pr_db.NotificationKindCancellationReason, "", "Duplicate"),
		note(pr_db.NotificationKindCondition, "condition note", "NoReproduction"),
	}}
	repo.On("GetTemplateByPurposeAudienceLabelAndOwner", mock.Anything).
		Return(pr_db.Template{Body: "notes: [{{.StaffNotes}}] conditions: [{{.LoanConditions}}]", Subject: getDbText("Notification"), ContentType: "text"}, nil)
	sender := &notificationRetryEmailRecorder{ready: true}
	svc := CreatePatronRequestActionService(repo, new(IllRepoMock), new(MockEventBus), new(MockIso18626Handler), new(MockLmsCreator), sender, nil, nil)

	err := svc.createAndSendEmail(appCtx, pr, testSymbol, testFrom, []string{testPatronTo}, "received-notification", proapi.ModelActionParamsSendToPatron)

	require.NoError(t, err)
	// Quoted-printable bodies use CRLF line breaks.
	body := string(sender.raw)
	assert.Contains(t, body, "notes: [plain note\r\nplease cancel\r\nsearched the shelf]")
	assert.Contains(t, body, "conditions: [NoReproduction]")
	assert.NotContains(t, body, "InvalidUser", "reason codes render through their own placeholders")
}
