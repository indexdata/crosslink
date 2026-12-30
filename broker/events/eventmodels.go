package events

import (
	"github.com/indexdata/crosslink/broker/catalog"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	"github.com/indexdata/crosslink/httpclient"
	"github.com/indexdata/crosslink/iso18626"
)

type EventStatus string

const (
	EventStatusNew        EventStatus = "NEW"
	EventStatusProcessing EventStatus = "PROCESSING"
	EventStatusSuccess    EventStatus = "SUCCESS"
	EventStatusProblem    EventStatus = "PROBLEM"
	EventStatusError      EventStatus = "ERROR"
)

type EventType string

const (
	EventTypeTask   EventType = "TASK"
	EventTypeNotice EventType = "NOTICE"
)

type EventDomain string

const (
	EventDomainPatronRequest  EventDomain = "PATRON_REQUEST"
	EventDomainIllTransaction EventDomain = "ILL_TRANSACTION"
	EventDomainScheduler      EventDomain = "SCHEDULER"
)

const (
	// LegacyIllTransactionParentID represents a missing ILL parent on older events.
	LegacyIllTransactionParentID = "00000000-0000-0000-0000-000000000001"
	// LegacyPatronRequestParentID represents a missing patron request parent on older events.
	LegacyPatronRequestParentID = "00000000-0000-0000-0000-000000000002"
)

type EventName string

const (
	EventNameSupplierAdded           EventName = "supplier-added"
	EventNameSupplierMoved           EventName = "supplier-moved"
	EventNameRequestTerminated       EventName = "request-terminated"
	EventNameRequestReceived         EventName = "request-received"
	EventNameLocateSuppliers         EventName = "locate-suppliers"
	EventNameSelectSupplier          EventName = "select-supplier"
	EventNameSupplierMsgReceived     EventName = "supplier-msg-received"
	EventNameMessageRequester        EventName = "message-requester"
	EventNameRequesterMsgReceived    EventName = "requester-msg-received"
	EventNameMessageSupplier         EventName = "message-supplier"
	EventNameConfirmRequesterMsg     EventName = "confirm-requester-msg"
	EventNameConfirmSupplierMsg      EventName = "confirm-supplier-msg"
	EventNameInvokeAction            EventName = "invoke-action"
	EventNamePatronRequestMessage    EventName = "patron-request-message"
	EventNamePatronRequestStateEntry EventName = "patron-request-state-entry"
	EventNameIllRequesterMessage     EventName = "ill-requester-message"
	EventNameIllSupplierMessage      EventName = "ill-supplier-message"
	EventNameLmsRequesterMessage     EventName = "lms-requester-message"
	EventNameLmsSupplierMessage      EventName = "lms-supplier-message"
	EventNameSendNotification        EventName = "send-notification"
	EventNameCheckAvailability       EventName = "check-availability"
	EventNameInvokeBatchAction       EventName = "invoke-batch-action"
	EventNameInvokeBackgroundAction  EventName = "invoke-background-action"
)

type Signal string

const (
	SignalTaskBegin     Signal = "task_begin"
	SignalTaskComplete  Signal = "task_complete"
	SignalTaskCreated   Signal = "task_created"
	SignalNoticeCreated Signal = "notice_created"
)

// SignalTarget controls which handler role receives the signal.
type SignalTarget string

const (
	// SignalBatchWorkers wakes the durable batch queue on every replica.
	SignalBatchWorkers SignalTarget = "batch_workers"
	// SignalInline creates a task for the caller to process without a creation notification.
	SignalInline    SignalTarget = "inline"
	SignalConsumers SignalTarget = "consumers"
	SignalObservers SignalTarget = "observers"
	SignalAll       SignalTarget = "all"
)

// HandlerRole controls which signal target this handler supports.
type HandlerRole string

const (
	HandlerRoleConsumer HandlerRole = "consumer" // claims/locks the event
	HandlerRoleObserver HandlerRole = "observer" // doesn't claim/lock the event
)

type EventData struct {
	CommonEventData
	CustomData map[string]any `json:"customData,omitempty"`
	// RequesterActionID links an outgoing requester cancellation to the action that sent it.
	RequesterActionID string `json:"requesterActionId,omitempty"`
	// ConditionalAction identifies an inline task fenced by its own lease.
	ConditionalAction bool `json:"conditionalAction,omitempty"`
	// ConditionalAttentionState is held from task creation through request finalization.
	ConditionalAttentionState *pr_db.PatronRequestState `json:"conditionalAttentionState,omitempty"`
	// ConditionalAttentionTypes protects the recovery marker against edits to the request.
	ConditionalAttentionTypes *ConditionalAttentionTypes `json:"conditionalAttentionTypes,omitempty"`
}

// ConditionalAttentionTypes records the effective service and request types at state entry.
type ConditionalAttentionTypes struct {
	ServiceType string `json:"serviceType"`
	RequestType string `json:"requestType"`
}

type CommonEventData struct {
	// Charset records the incoming XML encoding and its source when known.
	Charset         string                     `json:"charset,omitempty"`
	IncomingMessage *iso18626.ISO18626Message  `json:"incomingMessage,omitempty"`
	OutgoingMessage *iso18626.ISO18626Message  `json:"outgoingMessage,omitempty"`
	Problem         *Problem                   `json:"problem,omitempty"`
	HttpFailure     *httpclient.HttpError      `json:"httpFailure,omitempty"`
	EventError      *EventError                `json:"eventError,omitempty"`
	Note            string                     `json:"note,omitempty"`
	User            string                     `json:"user,omitempty"`
	Action          *pr_db.PatronRequestAction `json:"action,omitempty"`
	ActionResult    *ActionResult              `json:"actionResult,omitempty"`
	Notification    *pr_db.Notification        `json:"notification,omitempty"`
	BatchActionData *BatchActionData           `json:"batchActionData,omitempty"`
}

type ActionResult struct {
	Outcome          string  `json:"outcome"`
	ToState          *string `json:"toState,omitempty"`
	ChildActionError *string `json:"childActionError,omitempty"`
	// ContinuationAllowed records a tolerated non-success result after the
	// request update commits. Request-update failures never set this flag;
	// task-processing and child-chain errors are checked separately.
	ContinuationAllowed bool `json:"continuationAllowed,omitempty"`
}

type EventError struct {
	Message string
	Cause   string
}

type Problem struct {
	Kind    string
	Details string
}

type EventResult struct {
	CommonEventData
	// StateModelEvent is the resolved patron-request message event, including
	// events rejected in the current state, or the audit label of a successful
	// local-supply action (e.g. completed-local). Empty means none was resolved.
	StateModelEvent string         `json:"stateModelEvent,omitempty"`
	CustomData      map[string]any `json:"customData,omitempty"`
}

type NotifyData struct {
	Event  string       `json:"event"`
	Signal Signal       `json:"signal"`
	Target SignalTarget `json:"target"`
}

type BatchActionData struct {
	ActionName string `json:"actionName"`
	Selector   string `json:"selector"`
	TaskId     string `json:"taskId"`
	Owner      string `json:"owner"`
}

func NewErrorResult(message string, cause string) (EventStatus, *EventResult) {
	return EventStatusError, &EventResult{
		CommonEventData: CommonEventData{
			EventError: &EventError{
				Message: message,
				Cause:   cause,
			},
		},
	}
}

func NewProblemResult(kind string, details string) (EventStatus, *EventResult) {
	return EventStatusProblem, &EventResult{
		CommonEventData: CommonEventData{
			Problem: &Problem{
				Kind:    kind,
				Details: details,
			},
		},
	}
}

const MUST_LOCATE = "mustLocate"

type DuplicateCheck struct {
	Enabled                bool                  `json:"enabled"`
	LookupParams           *catalog.LookupParams `json:"lookupParams"`
	WindowHours            *int32                `json:"windowHours"`
	CutoffTime             *string               `json:"cutoffTime"`
	Duplicate              bool                  `json:"duplicate"`
	MatchedTransactionId   *string               `json:"matchedTransactionId,omitempty"`
	MatchedPatronRequestId *string               `json:"matchedPatronRequestId,omitempty"`
	MatchedValues          *catalog.LookupParams `json:"matchedValues,omitempty"`
}
