package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	prservice "github.com/indexdata/crosslink/broker/patron_request/service"
	dirapi "github.com/indexdata/crosslink/directory/api"

	"github.com/indexdata/crosslink/broker/shim"
	"github.com/indexdata/crosslink/broker/vcs"

	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/events"
	"github.com/indexdata/crosslink/broker/ill_db"
	"github.com/indexdata/crosslink/httpclient"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/indexdata/go-utils/utils"
	"github.com/jackc/pgx/v5/pgtype"
)

const CLIENT_COMP = "iso18626_client"

const FailedToReadTransaction = "failed to read ILL transaction"
const FailedToSendMessage = "failed to send ISO18626 message"
const FailedToGetSupplier = "failed to get supplier"
const FailedToGetRequester = "failed to get requester"
const FailedToGetTrCtx = "failed to get transaction context"
const FailedToUpdateSupplierStatus = "failed to update supplier status"
const FailedToResolveStatus = "failed to resolve status for value: %s"
const BrokerDoesNotSendInThisMode = "broker does not send %s in mode %s"
const InvalidState = "invalid state"
const FailedToDetermineTarget = "failed to determine target"

const KindConfirmationError = "confirmation-error"

const BrokerInfoStatus = iso18626.TypeStatusExpectToSupply

var brokerSymbol = utils.GetEnv("BROKER_SYMBOL", "ISIL:BROKER")
var appendSupplierInfo, _ = common.GetDeprecatedEnvBool("SUPPLIER_INFO", true, "use illConfig.includeSupplierInfo in the supplier directory entry instead")
var appendRequestingAgencyInfo, _ = common.GetDeprecatedEnvBool("REQ_AGENCY_INFO", true, "use illConfig.includeRequestingAgencyInfo in the requester directory entry instead")
var appendReturnInfo, _ = common.GetDeprecatedEnvBool("RETURN_INFO", true, "use illConfig.includeReturnInfo in the supplier directory entry instead")
var vendorNote, _ = common.GetDeprecatedEnvBool("VENDOR_NOTE", true, "use illConfig.includeVendorNote in the requester directory entry instead")

type Iso18626Client struct {
	eventBus         events.EventBus
	illRepo          ill_db.IllRepo
	prMessageHandler prservice.PatronRequestMessageHandler
	client           *http.Client
	maxMsgSize       int
	sendDelay        time.Duration
}

type transactionContext struct {
	transaction          *ill_db.IllTransaction
	requester            *ill_db.Peer
	selectedSupplier     *ill_db.LocatedSupplier
	selectedSupplierPeer *ill_db.Peer
	event                events.Event
}

type messageTarget struct {
	supplier          *ill_db.LocatedSupplier
	peer              *ill_db.Peer
	status            iso18626.TypeStatus
	brokerInfoMessage bool
	note              string
	problemDetails    *string
}

func CreateIso18626Client(eventBus events.EventBus, illRepo ill_db.IllRepo, prMessageHandler prservice.PatronRequestMessageHandler, maxMsgSize int, delay time.Duration) Iso18626Client {
	return Iso18626Client{
		eventBus:         eventBus,
		illRepo:          illRepo,
		prMessageHandler: prMessageHandler,
		client:           http.DefaultClient,
		maxMsgSize:       maxMsgSize,
		sendDelay:        delay,
	}
}

func CreateIso18626ClientWithHttpClient(client *http.Client) Iso18626Client {
	return Iso18626Client{
		client: client,
	}
}

func (c *Iso18626Client) MessageRequester(ctx common.ExtendedContext, event events.Event) {
	ctx = ctx.WithArgs(ctx.LoggerArgs().WithComponent(CLIENT_COMP))
	_, _ = c.eventBus.ProcessTask(ctx, event, events.SignalAll, c.createAndSendSupplyingAgencyMessage)
}

func (c *Iso18626Client) MessageSupplier(ctx common.ExtendedContext, event events.Event) {
	ctx = ctx.WithArgs(ctx.LoggerArgs().WithComponent(CLIENT_COMP))
	_, _ = c.eventBus.ProcessTask(ctx, event, events.SignalAll, c.createAndSendRequestOrRequestingAgencyMessage)
}

func (c *Iso18626Client) getSkippedSupplierAndPeer(ctx common.ExtendedContext, illTransId, symbol string) (*ill_db.LocatedSupplier, *ill_db.Peer, error) {
	skipped, err := c.illRepo.GetLocatedSupplierByIllTransactionAndSymbol(ctx, illTransId, symbol)
	if err != nil {
		return nil, nil, err
	}
	if skipped.SupplierStatus != ill_db.SupplierStateSkippedPg {
		return nil, nil, fmt.Errorf("supplier %s is not in skipped state", symbol)
	}
	skippedPeer, err := c.illRepo.GetPeerById(ctx, skipped.SupplierID)
	if err != nil {
		return nil, nil, err
	}
	return &skipped, &skippedPeer, nil
}

func isNotification(msg *iso18626.ISO18626Message) bool {
	return msg != nil && msg.SupplyingAgencyMessage != nil &&
		msg.SupplyingAgencyMessage.MessageInfo.ReasonForMessage == iso18626.TypeReasonForMessageNotification
}

func getSymbol(msg *iso18626.ISO18626Message) string {
	symbol := ""
	if msg != nil && msg.SupplyingAgencyMessage != nil {
		symbol = msg.SupplyingAgencyMessage.Header.SupplyingAgencyId.AgencyIdType.Text + ":" +
			msg.SupplyingAgencyMessage.Header.SupplyingAgencyId.AgencyIdValue
	}
	return symbol
}

func populateReturnAddress(message *iso18626.ISO18626Message, name string, agencyId iso18626.TypeAgencyId, address iso18626.PhysicalAddress) {
	if message.SupplyingAgencyMessage.ReturnInfo == nil {
		message.SupplyingAgencyMessage.ReturnInfo = &iso18626.ReturnInfo{}
	}
	if message.SupplyingAgencyMessage.ReturnInfo.ReturnAgencyId == nil {
		message.SupplyingAgencyMessage.ReturnInfo.ReturnAgencyId = &agencyId
	}
	if message.SupplyingAgencyMessage.ReturnInfo.Name == "" {
		message.SupplyingAgencyMessage.ReturnInfo.Name = name
	}
	if message.SupplyingAgencyMessage.ReturnInfo.PhysicalAddress == nil {
		message.SupplyingAgencyMessage.ReturnInfo.PhysicalAddress = &address
	}
}

func prependVendorNote(message *iso18626.SupplyingAgencyMessage, vendor string) {
	prependVendorNoteWithSeparator(message, vendor, shim.NOTE_FIELD_SEP)
}

func prependVendorNoteWithSeparator(message *iso18626.SupplyingAgencyMessage, vendor string, noteFieldSeparator string) {
	if message.MessageInfo.Note != "" {
		sep := noteFieldSeparator
		if strings.HasPrefix(message.MessageInfo.Note, "#") {
			sep = ""
		}
		message.MessageInfo.Note = "Vendor: " + vendor + sep + message.MessageInfo.Note
	} else {
		message.MessageInfo.Note = "Vendor: " + vendor
	}
}

func (c *Iso18626Client) updateSupplierStatus(ctx common.ExtendedContext, id string, status string) error {
	err := c.illRepo.WithTxFunc(ctx, func(repo ill_db.IllRepo) error {
		illTrans, err := repo.GetIllTransactionByIdForUpdate(ctx, id)
		if err != nil {
			return err
		}
		illTrans.PrevSupplierStatus = illTrans.LastSupplierStatus
		illTrans.LastSupplierStatus = pgtype.Text{
			String: status,
			Valid:  true,
		}
		_, err = repo.SaveIllTransaction(ctx, ill_db.SaveIllTransactionParams(illTrans))
		return err
	})
	return err
}

func populateRequesterInfo(message *iso18626.ISO18626Message, name string, address iso18626.PhysicalAddress, email iso18626.ElectronicAddress) {
	if message.Request.RequestingAgencyInfo == nil || message.Request.RequestingAgencyInfo.Name == "" {
		if message.Request.RequestingAgencyInfo == nil {
			message.Request.RequestingAgencyInfo = &iso18626.RequestingAgencyInfo{}
		}
		message.Request.RequestingAgencyInfo.Name = name
		var hasAddress, hasEmail bool
		for _, addr := range message.Request.RequestingAgencyInfo.Address {
			if addr.PhysicalAddress != nil && len(addr.PhysicalAddress.Line1) > 0 {
				hasAddress = true
			}
			if addr.ElectronicAddress != nil && len(addr.ElectronicAddress.ElectronicAddressData) > 0 {
				hasEmail = true
			}
		}
		if !hasAddress && address.Line1 != "" {
			message.Request.RequestingAgencyInfo.Address = append(message.Request.RequestingAgencyInfo.Address, iso18626.Address{
				PhysicalAddress: &address,
			})
		}
		if !hasEmail && email.ElectronicAddressData != "" {
			message.Request.RequestingAgencyInfo.Address = append(message.Request.RequestingAgencyInfo.Address, iso18626.Address{
				ElectronicAddress: &email,
			})
		}
	}
}

func populateDeliveryAddress(message *iso18626.ISO18626Message, address iso18626.PhysicalAddress, email iso18626.ElectronicAddress) {
	var hasAddress, hasEmail bool
	for _, di := range message.Request.RequestedDeliveryInfo {
		if di.Address != nil {
			addr := di.Address
			if addr.PhysicalAddress != nil && len(addr.PhysicalAddress.Line1) > 0 {
				hasAddress = true
			}
			if addr.ElectronicAddress != nil && len(addr.ElectronicAddress.ElectronicAddressData) > 0 {
				hasEmail = true
			}
		}
	}
	//send to patron
	if message.Request.PatronInfo != nil && message.Request.PatronInfo.SendToPatron != nil &&
		*message.Request.PatronInfo.SendToPatron == iso18626.TypeYesNoY {
		address = iso18626.PhysicalAddress{}
		email = iso18626.ElectronicAddress{}
		for _, addr := range message.Request.PatronInfo.Address {
			if addr.PhysicalAddress != nil {
				address = *addr.PhysicalAddress
			}
			if addr.ElectronicAddress != nil {
				email = *addr.ElectronicAddress
			}
		}
	}
	if !hasAddress && address.Line1 != "" {
		message.Request.RequestedDeliveryInfo = append(message.Request.RequestedDeliveryInfo, iso18626.RequestedDeliveryInfo{
			Address: &iso18626.Address{
				PhysicalAddress: &address,
			},
		})
	}
	if !hasEmail && email.ElectronicAddressData != "" {
		message.Request.RequestedDeliveryInfo = append(message.Request.RequestedDeliveryInfo, iso18626.RequestedDeliveryInfo{
			Address: &iso18626.Address{
				ElectronicAddress: &email,
			},
		})
	}
}

func populateSupplierInfo(message *iso18626.ISO18626Message, name string, agencyId iso18626.TypeAgencyId, address iso18626.PhysicalAddress) {
	if isEmptySupplierInfo(message.Request.SupplierInfo) {
		var sb strings.Builder
		shim.MarshalReturnLabel(&sb, name, &address)
		suppInfo := iso18626.SupplierInfo{
			SupplierDescription: sb.String(),
			SupplierCode:        &agencyId,
		}
		message.Request.SupplierInfo = []iso18626.SupplierInfo{suppInfo}
	}
}

func isEmptySupplierInfo(suppInfoList []iso18626.SupplierInfo) bool {
	for _, info := range suppInfoList {
		zero := iso18626.SupplierInfo{}
		zero.XMLName = info.XMLName
		if info != zero {
			return false
		}
	}
	return true
}

func isDoNotSend(event events.Event) bool {
	if event.EventData.CustomData != nil {
		if forward, ok := event.EventData.CustomData[common.DO_NOT_SEND].(bool); ok && forward {
			return true
		}
	}
	return false
}

func (c *Iso18626Client) updateSelectedSupplierAction(ctx common.ExtendedContext, supplierId string, action string) error {
	return c.illRepo.WithTxFunc(ctx, func(repo ill_db.IllRepo) error {
		locSup, err := repo.GetLocatedSupplierByIdForUpdate(ctx, supplierId)
		if err != nil {
			return err // transaction gone meanwhile
		}
		locSup.PrevAction = locSup.LastAction
		locSup.LastAction = pgtype.Text{
			String: action,
			Valid:  true,
		}
		_, err = repo.SaveLocatedSupplier(ctx, ill_db.SaveLocatedSupplierParams(locSup))
		return err
	})
}

func (c *Iso18626Client) getSelectedSupplierAndPeer(ctx common.ExtendedContext, transaction ill_db.IllTransaction) (*ill_db.LocatedSupplier, *ill_db.Peer, error) {
	selectedSupplier, err := c.illRepo.GetSelectedSupplierForIllTransaction(ctx, transaction.ID)
	if err != nil {
		return nil, nil, err
	}
	peer, err := c.illRepo.GetPeerById(ctx, selectedSupplier.SupplierID)
	if err != nil {
		return nil, nil, err
	}
	return &selectedSupplier, &peer, nil
}

func createMessageHeader(transaction ill_db.IllTransaction, sup *ill_db.LocatedSupplier, isRequestingMessage bool, brokerMode string) iso18626.Header {
	requesterSymbol := brokerSymbol
	if !isRequestingMessage || brokerMode == string(common.BrokerModeTransparent) {
		requesterSymbol = transaction.RequesterSymbol.String
	}
	supplierSymbol := brokerSymbol
	if sup != nil && sup.SupplierSymbol != "" && (isRequestingMessage || brokerMode == string(common.BrokerModeTransparent)) {
		supplierSymbol = sup.SupplierSymbol
	}
	requesterAgencyType, requesterAgencyValue := common.SplitSymbolLenient(requesterSymbol)
	supplierAgencyType, supplierAgencyValue := common.SplitSymbolLenient(supplierSymbol)
	return iso18626.Header{
		RequestingAgencyId: iso18626.TypeAgencyId{
			AgencyIdType:  iso18626.TypeSchemeValuePair{Text: requesterAgencyType},
			AgencyIdValue: requesterAgencyValue,
		},
		SupplyingAgencyId: iso18626.TypeAgencyId{
			AgencyIdType:  iso18626.TypeSchemeValuePair{Text: supplierAgencyType},
			AgencyIdValue: supplierAgencyValue,
		},
		Timestamp: utils.XSDDateTime{
			Time: time.Now(),
		},
		RequestingAgencyRequestId: transaction.RequesterRequestID.String,
		SupplyingAgencyRequestId:  transaction.SupplierRequestID.String,
	}
}

// guessReason preserves explicit responses and normalizes request and status messages.
func guessReason(reason iso18626.TypeReasonForMessage, requesterAction string, prevStatus string, targetStatus iso18626.TypeStatus) iso18626.TypeReasonForMessage {
	// Preserve explicit notifications, decision responses, and unsolicited loan status changes.
	switch reason {
	case iso18626.TypeReasonForMessageNotification,
		iso18626.TypeReasonForMessageCancelResponse,
		iso18626.TypeReasonForMessageRenewResponse,
		iso18626.TypeReasonForMessageStatusRequestResponse:
		return reason
	case iso18626.TypeReasonForMessageStatusChange:
		if targetStatus == iso18626.TypeStatusOverdue || targetStatus == iso18626.TypeStatusRecalled {
			return reason
		}
	}
	if reason != "" && targetStatus == iso18626.TypeStatusUnfilled { // For unfilled we want to send notification
		return iso18626.TypeReasonForMessageNotification
	}
	if requesterAction == string(ill_db.RequestAction) {
		if prevStatus == "" || prevStatus == string(iso18626.TypeStatusRetryPossible) {
			return iso18626.TypeReasonForMessageRequestResponse
		}
	}
	return iso18626.TypeReasonForMessageStatusChange
}

func (c *Iso18626Client) checkConfirmationError(ctx common.ExtendedContext, response *iso18626.ISO18626Message, defaultStatus events.EventStatus, result *events.EventResult) events.EventStatus {
	status := defaultStatus
	if response.RequestConfirmation != nil &&
		response.RequestConfirmation.ConfirmationHeader.MessageStatus == iso18626.TypeMessageStatusERROR {
		msg := "request confirmation error"
		status = events.EventStatusProblem
		result.Problem = &events.Problem{
			Kind:    KindConfirmationError,
			Details: msg,
		}
		var errorType, errorValue string
		if response.RequestConfirmation.ErrorData != nil {
			errorType = string(response.RequestConfirmation.ErrorData.ErrorType)
			errorValue = response.RequestConfirmation.ErrorData.ErrorValue
		}
		var requesterSymbol string
		if response.RequestConfirmation.ConfirmationHeader.RequestingAgencyId != nil {
			requesterSymbol = response.RequestConfirmation.ConfirmationHeader.RequestingAgencyId.AgencyIdValue
		}
		var supplierSymbol string
		if response.RequestConfirmation.ConfirmationHeader.SupplyingAgencyId != nil {
			supplierSymbol = response.RequestConfirmation.ConfirmationHeader.SupplyingAgencyId.AgencyIdValue
		}
		ctx.Logger().Warn(msg,
			"errorType", errorType,
			"errorValue", errorValue,
			"requesterSymbol", requesterSymbol,
			"supplierSymbol", supplierSymbol,
			"requesterRequestId", response.RequestConfirmation.ConfirmationHeader.RequestingAgencyRequestId)
	} else if response.RequestingAgencyMessageConfirmation != nil &&
		response.RequestingAgencyMessageConfirmation.ConfirmationHeader.MessageStatus == iso18626.TypeMessageStatusERROR {
		msg := "requester message confirmation error"
		status = events.EventStatusProblem
		result.Problem = &events.Problem{
			Kind:    KindConfirmationError,
			Details: msg,
		}
		var errorType, errorValue string
		if response.RequestingAgencyMessageConfirmation.ErrorData != nil {
			errorType = string(response.RequestingAgencyMessageConfirmation.ErrorData.ErrorType)
			errorValue = response.RequestingAgencyMessageConfirmation.ErrorData.ErrorValue
		}
		var requesterSymbol string
		if response.RequestingAgencyMessageConfirmation.ConfirmationHeader.RequestingAgencyId != nil {
			requesterSymbol = response.RequestingAgencyMessageConfirmation.ConfirmationHeader.RequestingAgencyId.AgencyIdValue
		}
		var supplierSymbol string
		if response.RequestingAgencyMessageConfirmation.ConfirmationHeader.SupplyingAgencyId != nil {
			supplierSymbol = response.RequestingAgencyMessageConfirmation.ConfirmationHeader.SupplyingAgencyId.AgencyIdValue
		}
		var action iso18626.TypeAction
		if response.RequestingAgencyMessageConfirmation.Action != nil {
			action = *response.RequestingAgencyMessageConfirmation.Action
		}
		ctx.Logger().Warn(msg,
			"errorType", errorType,
			"errorValue", errorValue,
			"requesterSymbol", requesterSymbol,
			"supplierSymbol", supplierSymbol,
			"requesterRequestId", response.RequestingAgencyMessageConfirmation.ConfirmationHeader.RequestingAgencyRequestId,
			"action", action)
	} else if response.SupplyingAgencyMessageConfirmation != nil &&
		response.SupplyingAgencyMessageConfirmation.ConfirmationHeader.MessageStatus == iso18626.TypeMessageStatusERROR {
		msg := "supplier message confirmation error"
		status = events.EventStatusProblem
		result.Problem = &events.Problem{
			Kind:    KindConfirmationError,
			Details: msg,
		}
		var errorType, errorValue string
		if response.SupplyingAgencyMessageConfirmation.ErrorData != nil {
			errorType = string(response.SupplyingAgencyMessageConfirmation.ErrorData.ErrorType)
			errorValue = response.SupplyingAgencyMessageConfirmation.ErrorData.ErrorValue
		}
		var requesterSymbol string
		if response.SupplyingAgencyMessageConfirmation.ConfirmationHeader.RequestingAgencyId != nil {
			requesterSymbol = response.SupplyingAgencyMessageConfirmation.ConfirmationHeader.RequestingAgencyId.AgencyIdValue
		}
		var supplierSymbol string
		if response.SupplyingAgencyMessageConfirmation.ConfirmationHeader.SupplyingAgencyId != nil {
			supplierSymbol = response.SupplyingAgencyMessageConfirmation.ConfirmationHeader.SupplyingAgencyId.AgencyIdValue
		}
		var reason iso18626.TypeReasonForMessage
		if response.SupplyingAgencyMessageConfirmation.ReasonForMessage != nil {
			reason = *response.SupplyingAgencyMessageConfirmation.ReasonForMessage
		}
		ctx.Logger().Warn(msg,
			"errorType", errorType,
			"errorValue", errorValue,
			"requesterSymbol", requesterSymbol,
			"supplierSymbol", supplierSymbol,
			"requesterRequestId", response.SupplyingAgencyMessageConfirmation.ConfirmationHeader.RequestingAgencyRequestId,
			"reason", reason)
	}
	return status
}

func (c *Iso18626Client) HandleIllMessage(ctx common.ExtendedContext, peer *ill_db.Peer, msg *iso18626.ISO18626Message) (*iso18626.ISO18626Message, error) {
	if peer == nil {
		return nil, fmt.Errorf("peer is nil")
	}
	if strings.EqualFold(peer.Vendor, string(dirapi.CrossLink)) {
		return c.prMessageHandler.HandleMessage(ctx, msg, peer)
	}
	return c.sendHttpPost(ctx, peer, msg)
}

func (c *Iso18626Client) SendHttpPost(peer *ill_db.Peer, msg *iso18626.ISO18626Message) (*iso18626.ISO18626Message, error) {
	return c.sendHttpPost(context.Background(), peer, msg)
}

func (c *Iso18626Client) sendHttpPost(ctx context.Context, peer *ill_db.Peer, msg *iso18626.ISO18626Message) (*iso18626.ISO18626Message, error) {
	httpClient := httpclient.NewClient().
		WithMaxSize(int64(c.maxMsgSize)).
		WithHeaders("User-Agent", vcs.GetSignature())
	for k, v := range peer.HttpHeaders {
		httpClient.WithHeaders(k, v)
	}
	if c.sendDelay > 0 {
		timer := time.NewTimer(c.sendDelay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	iso18626Shim := getPeerShim(peer)
	var resmsg iso18626.ISO18626Message
	err := httpClient.RequestResponseContext(ctx, c.client, http.MethodPost,
		[]string{httpclient.ContentTypeApplicationXml, httpclient.ContentTypeTextXml},
		peer.Url, msg, &resmsg, func(v any) ([]byte, error) {
			if isoM, ok := v.(*iso18626.ISO18626Message); ok {
				return iso18626Shim.ApplyToOutgoingRequest(isoM)
			} else {
				return []byte{}, fmt.Errorf("v is not a *iso18626.ISO18626Message: %v", v)
			}
		}, func(b []byte, v any) error {
			if isoM, ok := v.(*iso18626.ISO18626Message); ok {
				return iso18626Shim.ApplyToIncomingResponse(b, isoM)
			} else {
				return fmt.Errorf("v is not a *iso18626.ISO18626Message: %v", v)
			}
		})
	if err != nil {
		return nil, err
	}
	return &resmsg, nil
}

func getPeerShim(peer *ill_db.Peer) shim.Iso18626Shim {
	noteFieldSeparator := common.IllConfigString(peer.CustomData, shim.NOTE_FIELD_SEP, func(c dirapi.IllConfig) *string { return c.NoteFieldSeparator })
	useOfferedCosts := common.IllConfigBool(peer.CustomData, shim.OFFERED_COSTS, func(c dirapi.IllConfig) *bool { return c.UseOfferedCosts })
	return shim.GetShimWithConfig(peer.Vendor, noteFieldSeparator, useOfferedCosts)
}

func getPeerInfo(peer *ill_db.Peer, symbol string) (string, iso18626.TypeAgencyId, iso18626.PhysicalAddress, iso18626.ElectronicAddress) {
	name := peer.Name
	agencyId := iso18626.TypeAgencyId{}
	if symbol != "" {
		name = fmt.Sprintf("%v (%v)", peer.Name, symbol)
		agencyType, agencyValue := common.SplitSymbolLenient(symbol)
		agencyId.AgencyIdType = iso18626.TypeSchemeValuePair{Text: agencyType}
		agencyId.AgencyIdValue = agencyValue
	}
	address := common.DirectoryShippingAddress(peer.CustomData)
	email := iso18626.ElectronicAddress{}
	if peer.CustomData.Email != nil {
		email.ElectronicAddressData = *peer.CustomData.Email
		email.ElectronicAddressType = iso18626.TypeSchemeValuePair{
			Text: string(iso18626.ElectronicAddressTypeEmail),
		}
	}
	return name, agencyId, address, email
}

func (c *Iso18626Client) readTransactionContext(ctx common.ExtendedContext, event events.Event, supplierMandatory bool) (transactionContext, error) {
	transCtx := transactionContext{
		event: event,
	}
	illTrans, err := c.illRepo.GetIllTransactionById(ctx, event.IllTransactionID.String)
	if err != nil {
		return transCtx, fmt.Errorf("%s: %w", FailedToReadTransaction, err)
	}
	transCtx.transaction = &illTrans

	requester, err := c.illRepo.GetPeerById(ctx, illTrans.RequesterID.String)
	if err != nil {
		return transCtx, fmt.Errorf("%s: %w", FailedToGetRequester, err)
	}
	transCtx.requester = &requester

	selected, supplier, err := c.getSelectedSupplierAndPeer(ctx, illTrans)
	if err != nil && supplierMandatory {
		return transCtx, fmt.Errorf("%s: %w", FailedToGetSupplier, err)
	}
	transCtx.selectedSupplier = selected
	transCtx.selectedSupplierPeer = supplier
	return transCtx, nil
}

func (c *Iso18626Client) createAndSendSupplyingAgencyMessage(ctx common.ExtendedContext, event events.Event) (events.EventStatus, *events.EventResult) {
	if status, result := c.checkAvailabilityAttempt(ctx, event); result != nil {
		return status, result
	}

	trCtx, err := c.readTransactionContext(ctx, event, false)
	if err != nil {
		return events.LogErrorAndReturnResult(ctx, FailedToGetTrCtx, err)
	}

	msgTarget, err := c.determineMessageTarget(ctx, trCtx)
	if err != nil {
		if msgTarget != nil && msgTarget.problemDetails != nil {
			return events.LogProblemAndReturnResult(ctx, InvalidState, *msgTarget.problemDetails, nil)
		}
		return events.LogErrorAndReturnResult(ctx, FailedToDetermineTarget, err)
	}

	if msgTarget.status == "" {
		resData := events.EventResult{}
		resData.Note = msgTarget.note
		return events.EventStatusSuccess, &resData
	}

	message := createSupplyingAgencyMessage(trCtx, msgTarget)

	return c.sendAndUpdateStatus(ctx, trCtx, message)
}

func (c *Iso18626Client) determineMessageTarget(ctx common.ExtendedContext, trCtx transactionContext) (*messageTarget, error) {
	msgSupplierSymbol := getSymbol(trCtx.event.EventData.IncomingMessage)
	isNotification := isNotification(trCtx.event.EventData.IncomingMessage)
	if trCtx.selectedSupplier == nil {
		return c.handleNoSelectedSupplier(ctx, trCtx, msgSupplierSymbol, isNotification)
	}

	if isNotification && msgSupplierSymbol != "" && msgSupplierSymbol != trCtx.selectedSupplier.SupplierSymbol {
		return c.handleSkippedSupplierNotification(ctx, trCtx, msgSupplierSymbol)
	}

	return handleSelectedSupplier(trCtx)
}

// There is no selected supplier. This is either skipped supplier message or message that Ill Transaction is unfilled
func (c *Iso18626Client) handleNoSelectedSupplier(ctx common.ExtendedContext, trCtx transactionContext, msgSupplierSymbol string, isNotification bool) (*messageTarget, error) {
	if isNotification && msgSupplierSymbol != "" {
		return c.handleSkippedSupplierNotification(ctx, trCtx, msgSupplierSymbol)
	}
	// end-of-rota unfilled
	return &messageTarget{status: iso18626.TypeStatusUnfilled, brokerInfoMessage: false}, nil
}

// Handle message from skipped supplier
func (c *Iso18626Client) handleSkippedSupplierNotification(ctx common.ExtendedContext, trCtx transactionContext, msgSupplierSymbol string) (*messageTarget, error) {
	skipped, skippedPeer, err := c.getSkippedSupplierAndPeer(ctx, trCtx.transaction.ID, msgSupplierSymbol)
	if err != nil {
		return nil, err
	}

	return &messageTarget{
		supplier:          skipped,
		peer:              skippedPeer,
		status:            iso18626.TypeStatus(trCtx.transaction.LastSupplierStatus.String),
		brokerInfoMessage: false,
	}, nil
}

// Handle message from selected supplier
func handleSelectedSupplier(trCtx transactionContext) (*messageTarget, error) {
	lastReceivedStatus := trCtx.selectedSupplier.LastStatus
	if s, ok := iso18626.StatusMap[lastReceivedStatus.String]; ok {
		// Forward supplier message to requester
		return &messageTarget{supplier: trCtx.selectedSupplier, peer: trCtx.selectedSupplierPeer, status: s, brokerInfoMessage: false}, nil
	}

	if !lastReceivedStatus.Valid {
		if err := trCtx.selectedSupplier.ValidateHoldingsPolicy(trCtx.selectedSupplierPeer.CustomData); err != nil {
			return nil, err
		}
		// Send first ExpectToSupply message when supplier has confirmed
		return &messageTarget{supplier: trCtx.selectedSupplier, peer: trCtx.selectedSupplierPeer, status: BrokerInfoStatus, brokerInfoMessage: true}, nil
	}

	return nil, fmt.Errorf(FailedToResolveStatus, lastReceivedStatus.String)
}

func createSupplyingAgencyMessage(trCtx transactionContext, target *messageTarget) *iso18626.ISO18626Message {
	var message *iso18626.ISO18626Message
	if trCtx.event.EventData.IncomingMessage != nil && trCtx.event.EventData.IncomingMessage.SupplyingAgencyMessage != nil {
		message = trCtx.event.EventData.IncomingMessage
	} else {
		message = iso18626.NewISO18626Message()
		message.SupplyingAgencyMessage = &iso18626.SupplyingAgencyMessage{}
		if trCtx.requester.BrokerMode == string(common.BrokerModeOpaque) && target.brokerInfoMessage {
			message.SupplyingAgencyMessage.MessageInfo.ReasonForMessage = iso18626.TypeReasonForMessageNotification
		}
	}

	sam := message.SupplyingAgencyMessage
	sam.Header = createMessageHeader(*trCtx.transaction, target.supplier, false, trCtx.requester.BrokerMode)
	reason := sam.MessageInfo.ReasonForMessage
	sam.MessageInfo.ReasonForMessage = guessReason(reason, trCtx.transaction.LastRequesterAction.String, trCtx.transaction.LastSupplierStatus.String, target.status)
	sam.StatusInfo.Status = target.status
	sam.StatusInfo.LastChange = utils.XSDDateTime{Time: time.Now()}
	if sam.StatusInfo.Status == iso18626.TypeStatusLoaned && sam.MessageInfo.ReasonForMessage != iso18626.TypeReasonForMessageRenewResponse &&
		sam.DeliveryInfo != nil &&
		sam.DeliveryInfo.DateSent.IsZero() {
		sam.DeliveryInfo.DateSent = utils.XSDDateTime{Time: time.Now()}
	}

	includeReturnInfo := target.peer != nil && common.IllConfigBool(target.peer.CustomData, appendReturnInfo, func(c dirapi.IllConfig) *bool { return c.IncludeReturnInfo })
	if target.status == iso18626.TypeStatusLoaned && sam.MessageInfo.ReasonForMessage != iso18626.TypeReasonForMessageRenewResponse && includeReturnInfo {
		name, agencyId, address, _ := getPeerInfo(target.peer, target.supplier.SupplierSymbol)
		populateReturnAddress(message, name, agencyId, address)
	}
	if !isInternalCrossLinkMessage(trCtx, target) {
		prependSupplierSymbolNote(trCtx, target, sam)
	}
	includeVendorNote := common.IllConfigBool(trCtx.requester.CustomData, vendorNote, func(c dirapi.IllConfig) *bool { return c.IncludeVendorNote })
	noteFieldSeparator := common.IllConfigString(trCtx.requester.CustomData, shim.NOTE_FIELD_SEP, func(c dirapi.IllConfig) *string { return c.NoteFieldSeparator })
	if includeVendorNote && target.brokerInfoMessage && target.peer != nil && target.peer.Vendor != trCtx.requester.Vendor {
		prependVendorNoteWithSeparator(sam, target.peer.Vendor, noteFieldSeparator)
	}
	return message
}

func isInternalCrossLinkMessage(trCtx transactionContext, target *messageTarget) bool {
	return target != nil &&
		isCrossLinkVendor(trCtx.requester) &&
		isCrossLinkVendor(target.peer)
}

func isCrossLinkVendor(peer *ill_db.Peer) bool {
	return peer != nil && strings.EqualFold(peer.Vendor, string(dirapi.CrossLink))
}

func prependSupplierSymbolNote(trCtx transactionContext, target *messageTarget, sam *iso18626.SupplyingAgencyMessage) {
	if trCtx.requester != nil && trCtx.requester.BrokerMode == string(common.BrokerModeOpaque) &&
		target != nil && target.supplier != nil {
		_, symbol := common.SplitSymbolLenient(target.supplier.SupplierSymbol)
		if sam.MessageInfo.Note != "" {
			sep := common.IllConfigString(trCtx.requester.CustomData, shim.NOTE_FIELD_SEP, func(c dirapi.IllConfig) *string { return c.NoteFieldSeparator })
			if strings.HasPrefix(sam.MessageInfo.Note, "#") {
				sep = ""
			}
			sam.MessageInfo.Note = "Supplier: " + symbol + sep + sam.MessageInfo.Note
		} else {
			sam.MessageInfo.Note = "Supplier: " + symbol
		}
	}
}

func (c *Iso18626Client) sendAndUpdateStatus(ctx common.ExtendedContext, trCtx transactionContext, message *iso18626.ISO18626Message) (events.EventStatus, *events.EventResult) {
	if status, result := c.checkAvailabilityAttempt(ctx, trCtx.event); result != nil {
		return status, result
	}

	resData := &events.EventResult{}
	resData.OutgoingMessage = message

	if isDoNotSend(trCtx.event) || blockUnfilled(trCtx) {
		resData.CustomData = map[string]any{common.DO_NOT_SEND: true}
		resData.OutgoingMessage = nil
	} else {
		response, err := c.HandleIllMessage(ctx, trCtx.requester, message)
		if response != nil {
			resData.IncomingMessage = response
		}
		if err != nil {
			var httpErr *httpclient.HttpError
			if errors.As(err, &httpErr) {
				resData.HttpFailure = httpErr
			}
			return events.LogErrorAndReturnExistingResult(ctx, FailedToSendMessage, err, resData)
		}
		if status := c.checkConfirmationError(ctx, response, events.EventStatusSuccess, resData); status != events.EventStatusSuccess {
			return status, resData
		}
	}

	err := c.updateSupplierStatus(ctx, trCtx.event.IllTransactionID.String, string(message.SupplyingAgencyMessage.StatusInfo.Status))
	if err != nil {
		return events.LogErrorAndReturnExistingResult(ctx, FailedToUpdateSupplierStatus, err, resData)
	}

	return events.EventStatusSuccess, resData
}

func (c *Iso18626Client) createAndSendRequestOrRequestingAgencyMessage(ctx common.ExtendedContext, event events.Event) (events.EventStatus, *events.EventResult) {
	if status, result := c.checkAvailabilityAttempt(ctx, event); result != nil {
		return status, result
	}

	trCtx, err := c.readTransactionContext(ctx, event, true)
	if err != nil {
		return events.LogErrorAndReturnResult(ctx, FailedToGetTrCtx, err)
	}
	// if requester sends a message (e.g notification) to supplier and then a new supplier is selected,
	// the action on the transaction is not relevant and we need to look at the new supplier's last action
	// however, if requester sends a retry request it is captured on the transaction
	var isRequest = trCtx.selectedSupplier.LastAction.String == "" || trCtx.transaction.LastRequesterAction.String == string(ill_db.RequestAction)
	var message *iso18626.ISO18626Message
	var action iso18626.TypeAction
	if isRequest {
		if err := trCtx.selectedSupplier.ValidateHoldingsPolicy(trCtx.selectedSupplierPeer.CustomData); err != nil {
			return events.LogErrorAndReturnResult(ctx, "unresolved holdings policy", err)
		}
		message, action = createRequestMessage(trCtx)
		warnUnsentLocations(ctx, trCtx.selectedSupplier)
	} else {
		message, action, err = createRequestingAgencyMessage(trCtx)
		if err != nil {
			return events.LogErrorAndReturnResult(ctx, "", err)
		}
	}
	return c.sendAndUpdateSupplier(ctx, trCtx, message, action)
}

func createRequestMessage(trCtx transactionContext) (*iso18626.ISO18626Message, iso18626.TypeAction) {
	var message = iso18626.NewISO18626Message()
	message.Request = &iso18626.Request{
		Header:                createMessageHeader(*trCtx.transaction, trCtx.selectedSupplier, true, trCtx.selectedSupplierPeer.BrokerMode),
		BibliographicInfo:     trCtx.transaction.IllTransactionData.BibliographicInfo,
		PublicationInfo:       trCtx.transaction.IllTransactionData.PublicationInfo,
		ServiceInfo:           trCtx.transaction.IllTransactionData.ServiceInfo,
		SupplierInfo:          trCtx.transaction.IllTransactionData.SupplierInfo,
		RequestedDeliveryInfo: trCtx.transaction.IllTransactionData.RequestedDeliveryInfo,
		PatronInfo:            trCtx.transaction.IllTransactionData.PatronInfo,
		BillingInfo:           trCtx.transaction.IllTransactionData.BillingInfo,
		RequestingAgencyInfo:  trCtx.transaction.IllTransactionData.RequestingAgencyInfo,
	}
	message.Request.BibliographicInfo.SupplierUniqueRecordId = trCtx.selectedSupplier.LocalID.String
	requesterName, _, deliveryAddress, email := getPeerInfo(trCtx.requester, trCtx.transaction.RequesterSymbol.String)
	if common.IllConfigBool(trCtx.requester.CustomData, appendRequestingAgencyInfo, func(c dirapi.IllConfig) *bool { return c.IncludeRequestingAgencyInfo }) {
		populateRequesterInfo(message, requesterName, deliveryAddress, email)
	}
	populateDeliveryAddress(message, deliveryAddress, email)
	// Rota candidates share the stored request's SupplierInfo slice.
	message.Request.SupplierInfo = append([]iso18626.SupplierInfo(nil), message.Request.SupplierInfo...)
	// Stale holdings would prevent populateSupplierInfo from adding supplier details.
	for i := range message.Request.SupplierInfo {
		message.Request.SupplierInfo[i].BibliographicRecordId = nil
		message.Request.SupplierInfo[i].CallNumber = ""
		message.Request.SupplierInfo[i].SummaryHoldings = ""
	}
	if common.IllConfigBool(trCtx.selectedSupplierPeer.CustomData, appendSupplierInfo, func(c dirapi.IllConfig) *bool { return c.IncludeSupplierInfo }) {
		supplierName, suppAgencyId, supplierAddress, _ := getPeerInfo(trCtx.selectedSupplierPeer, trCtx.selectedSupplier.SupplierSymbol)
		populateSupplierInfo(message, supplierName, suppAgencyId, supplierAddress)
	}
	supplier := trCtx.selectedSupplier
	firstSupplierInfo := func() *iso18626.SupplierInfo {
		if len(message.Request.SupplierInfo) == 0 {
			message.Request.SupplierInfo = []iso18626.SupplierInfo{{}}
		}
		return &message.Request.SupplierInfo[0]
	}
	if supplier.CallNumber.String != "" {
		firstSupplierInfo().CallNumber = supplier.CallNumber.String
	}
	if holdings := common.FormatSummaryHoldings(supplier.Location.String, supplier.ShelvingLocation.String); holdings != "" {
		firstSupplierInfo().SummaryHoldings = holdings
	}
	if supplier.ItemID.Valid && supplier.ItemID.String != "" {
		firstSupplierInfo().BibliographicRecordId = &iso18626.BibliographicRecordId{
			BibliographicRecordIdentifierCode: iso18626.TypeSchemeValuePair{Text: "Local"},
			BibliographicRecordIdentifier:     supplier.ItemID.String,
		}
	}
	return message, ill_db.RequestAction
}

func warnUnsentLocations(ctx common.ExtendedContext, supplier *ill_db.LocatedSupplier) {
	for _, holding := range []struct{ field, value string }{
		{"location", supplier.Location.String},
		{"shelvingLocation", supplier.ShelvingLocation.String},
	} {
		if strings.TrimSpace(holding.value) != "" && common.FormatSummaryHoldings(holding.value, "") == "" {
			ctx.Logger().Warn("leaving holdings value out of the request because it contains the summaryHoldings separator",
				"field", holding.field, "value", holding.value, "supplierSymbol", supplier.SupplierSymbol)
		}
	}
}

func createRequestingAgencyMessage(trCtx transactionContext) (*iso18626.ISO18626Message, iso18626.TypeAction, error) {
	var message = iso18626.NewISO18626Message()
	found, ok := iso18626.ActionMap[trCtx.transaction.LastRequesterAction.String]
	if !ok {
		return message, "", fmt.Errorf("failed to resolve action for value: %s", trCtx.transaction.LastRequesterAction.String)
	}
	var note = ""
	if trCtx.event.EventData.IncomingMessage != nil && trCtx.event.EventData.IncomingMessage.RequestingAgencyMessage != nil {
		note = trCtx.event.EventData.IncomingMessage.RequestingAgencyMessage.Note
	}
	message.RequestingAgencyMessage = &iso18626.RequestingAgencyMessage{
		Header: createMessageHeader(*trCtx.transaction, trCtx.selectedSupplier, true, trCtx.selectedSupplierPeer.BrokerMode),
		Action: found,
		Note:   note,
	}
	return message, found, nil
}

func (c *Iso18626Client) sendAndUpdateSupplier(ctx common.ExtendedContext, trCtx transactionContext, message *iso18626.ISO18626Message, action iso18626.TypeAction) (events.EventStatus, *events.EventResult) {
	if status, result := c.checkAvailabilityAttempt(ctx, trCtx.event); result != nil {
		return status, result
	}

	eventStatus := events.EventStatusSuccess
	resData := events.EventResult{}
	resData.OutgoingMessage = message
	if !isDoNotSend(trCtx.event) {
		response, err := c.HandleIllMessage(ctx, trCtx.selectedSupplierPeer, message)
		if response != nil {
			resData.IncomingMessage = response
		}
		if err != nil {
			var httpErr *httpclient.HttpError
			if errors.As(err, &httpErr) {
				resData.HttpFailure = httpErr
			}
			return events.LogErrorAndReturnExistingResult(ctx, FailedToSendMessage, err, &resData)
		} else {
			eventStatus = c.checkConfirmationError(ctx, response, eventStatus, &resData)
		}
	} else {
		if resData.CustomData == nil {
			resData.CustomData = map[string]any{}
		}
		resData.CustomData[common.DO_NOT_SEND] = true
		resData.OutgoingMessage = nil
	}
	// check for status == EvenStatusError and NOT save??
	err := c.updateSelectedSupplierAction(ctx, trCtx.selectedSupplier.ID, string(action))
	if err != nil {
		return events.LogErrorAndReturnExistingResult(ctx, FailedToUpdateSupplierStatus, err, &resData)
	}
	return eventStatus, &resData
}

func blockUnfilled(trCtx transactionContext) bool {
	if trCtx.event.EventData.IncomingMessage == nil || trCtx.event.EventData.IncomingMessage.SupplyingAgencyMessage == nil ||
		trCtx.event.EventData.IncomingMessage.SupplyingAgencyMessage.StatusInfo.Status != iso18626.TypeStatusUnfilled {
		return false
	}
	return trCtx.event.EventData.IncomingMessage.SupplyingAgencyMessage.MessageInfo.ReasonForMessage != iso18626.TypeReasonForMessageNotification
}

// checkAvailabilityAttempt returns a terminal result only for stale or invalid
// tagged tasks. Recheck immediately before delivery after loading message context.
func (c *Iso18626Client) checkAvailabilityAttempt(ctx common.ExtendedContext, event events.Event) (events.EventStatus, *events.EventResult) {
	current, err := ill_db.CheckAvailabilityCurrent(ctx, c.illRepo, event.IllTransactionID.String, event.EventData.CustomData)
	if err != nil {
		return events.LogErrorAndReturnResult(ctx, "failed to validate availability attempt", err)
	}
	if !current {
		return events.EventStatusSuccess, &events.EventResult{CustomData: map[string]any{"availability": "superseded"}}
	}
	return "", nil
}
