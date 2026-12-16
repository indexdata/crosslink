package prservice

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/events"
	"github.com/indexdata/crosslink/broker/ill_db"
	"github.com/indexdata/crosslink/broker/lms"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func requesterSourceConfig(source dirapi.RequesterSource) *dirapi.IllConfig {
	return &dirapi.IllConfig{RequesterSource: &source}
}

func deliveryEmails(request iso18626.Request) []string {
	var emails []string
	for _, info := range request.RequestedDeliveryInfo {
		if info.Address != nil && info.Address.ElectronicAddress != nil {
			emails = append(emails, info.Address.ElectronicAddress.ElectronicAddressData)
		}
	}
	return emails
}

func TestRequesterSourceIsStaff(t *testing.T) {
	require.False(t, common.RequesterSourceIsStaff(dirapi.Entry{}))
	require.False(t, common.RequesterSourceIsStaff(dirapi.Entry{IllConfig: &dirapi.IllConfig{}}))
	require.False(t, common.RequesterSourceIsStaff(dirapi.Entry{IllConfig: requesterSourceConfig(dirapi.RequesterSourcePatron)}))
	require.True(t, common.RequesterSourceIsStaff(dirapi.Entry{IllConfig: requesterSourceConfig(dirapi.RequesterSourceStaff)}))
}

func TestApplyDeliveryEmail(t *testing.T) {
	branchID, institutionID := uuid.New(), uuid.New()
	for _, tc := range []struct {
		name            string
		source          dirapi.RequesterSource
		pickup          bool
		branchEmail     string
		parentEmail     string
		requesterEmail  string
		existing        []iso18626.RequestedDeliveryInfo
		want            []string
		wantParentQuery bool
	}{
		{name: "pickup location email", source: dirapi.RequesterSourceStaff, pickup: true, branchEmail: "branch@example.org", parentEmail: "inst@example.org", requesterEmail: "tenant@example.org", want: []string{"branch@example.org"}},
		{name: "branch falls back to parent institution", source: dirapi.RequesterSourceStaff, pickup: true, branchEmail: "  ", parentEmail: " inst@example.org ", requesterEmail: "tenant@example.org", want: []string{"inst@example.org"}},
		{name: "falls back to requester entry", source: dirapi.RequesterSourceStaff, pickup: true, requesterEmail: "tenant@example.org", want: []string{"tenant@example.org"}},
		{name: "no pickup location uses requester entry", source: dirapi.RequesterSourceStaff, requesterEmail: "tenant@example.org", want: []string{"tenant@example.org"}},
		{name: "no email anywhere", source: dirapi.RequesterSourceStaff, pickup: true},
		{name: "patron mode unchanged", source: dirapi.RequesterSourcePatron, pickup: true, branchEmail: "branch@example.org", requesterEmail: "tenant@example.org"},
		{name: "unset mode unchanged", pickup: true, branchEmail: "branch@example.org", requesterEmail: "tenant@example.org"},
		{
			name: "existing delivery email kept", source: dirapi.RequesterSourceStaff, pickup: true, branchEmail: "branch@example.org",
			existing: []iso18626.RequestedDeliveryInfo{{Address: &iso18626.Address{ElectronicAddress: &iso18626.ElectronicAddress{
				ElectronicAddressType: iso18626.TypeSchemeValuePair{Text: "email"}, ElectronicAddressData: "staff@example.org"}}}},
			want: []string{"staff@example.org"},
		},
		{
			name: "non-email electronic address is not a delivery email", source: dirapi.RequesterSourceStaff, pickup: true, branchEmail: "branch@example.org",
			existing: []iso18626.RequestedDeliveryInfo{{Address: &iso18626.Address{ElectronicAddress: &iso18626.ElectronicAddress{
				ElectronicAddressType: iso18626.TypeSchemeValuePair{Text: "URL"}, ElectronicAddressData: "https://example.org"}}}},
			want: []string{"https://example.org", "branch@example.org"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := new(IllRepoMock)
			requester := dirapi.Entry{Id: &institutionID, Symbols: pickupSymbols("MAIN"), Email: &tc.requesterEmail}
			if tc.source != "" {
				requester.IllConfig = requesterSourceConfig(tc.source)
			}
			lookup := !hasDeliveryEmail(iso18626.Request{RequestedDeliveryInfo: tc.existing})
			if lookup {
				repo.On("GetCachedPeersBySymbols", []string{"ISIL:MAIN"}, mock.Anything).Return([]ill_db.Peer{{CustomData: requester}}, "", nil).Once()
			}
			staffLookup := lookup && tc.source == dirapi.RequesterSourceStaff
			pr := pr_db.PatronRequest{ID: "pr-1", RequesterSymbol: pgtype.Text{String: "ISIL:MAIN", Valid: true}}
			if tc.pickup {
				pr.RequesterPickupLocationID = pgtype.UUID{Bytes: branchID, Valid: true}
				if staffLookup {
					branch := dirapi.Entry{Id: &branchID, Parent: &institutionID, Email: &tc.branchEmail}
					parent := dirapi.Entry{Id: &institutionID, Symbols: pickupSymbols("MAIN"), Email: &tc.parentEmail}
					repo.On("GetCachedPeerByDirectoryEntryID", branchID, mock.Anything).Return(ill_db.Peer{CustomData: branch}, "<cached>", nil).Once()
					repo.On("GetCachedPeerByDirectoryEntryID", institutionID, mock.Anything).Return(ill_db.Peer{CustomData: parent}, "<cached>", nil).Once()
				}
			}
			service := PatronRequestActionService{illRepo: repo}
			physical := iso18626.RequestedDeliveryInfo{Address: &iso18626.Address{PhysicalAddress: &iso18626.PhysicalAddress{Line1: "Branch Street 1"}}}
			request := iso18626.Request{RequestedDeliveryInfo: append([]iso18626.RequestedDeliveryInfo{physical}, tc.existing...)}

			result, err := service.applyDeliveryEmail(appCtx, pr, request)
			require.NoError(t, err)
			require.Equal(t, tc.want, deliveryEmails(result))
			require.Equal(t, "Branch Street 1", result.RequestedDeliveryInfo[0].Address.PhysicalAddress.Line1)
			require.Len(t, request.RequestedDeliveryInfo, 1+len(tc.existing), "the input request is not modified")
			if len(tc.want) > len(tc.existing) {
				added := result.RequestedDeliveryInfo[len(result.RequestedDeliveryInfo)-1].Address.ElectronicAddress
				require.Equal(t, string(iso18626.ElectronicAddressTypeEmail), added.ElectronicAddressType.Text)
			}
			if !tc.pickup || !staffLookup {
				repo.AssertNotCalled(t, "GetCachedPeerByDirectoryEntryID", mock.Anything, mock.Anything)
			}
			repo.AssertExpectations(t)
		})
	}
}

func TestApplyDeliveryEmailLookupErrors(t *testing.T) {
	pr := pr_db.PatronRequest{RequesterSymbol: pgtype.Text{String: "ISIL:MAIN", Valid: true}}
	request := iso18626.Request{RequestedDeliveryInfo: []iso18626.RequestedDeliveryInfo{{Address: &iso18626.Address{PhysicalAddress: &iso18626.PhysicalAddress{Line1: "Main Street 1"}}}}}

	// Requester lookup failures send the request unchanged, whatever the mode.
	for _, tc := range []struct {
		name  string
		peers []ill_db.Peer
		err   error
	}{
		{name: "directory down", peers: []ill_db.Peer{}, err: errors.New("directory down")},
		{name: "no peer found", peers: []ill_db.Peer{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := new(IllRepoMock)
			repo.On("GetCachedPeersBySymbols", []string{"ISIL:MAIN"}, mock.Anything).Return(tc.peers, "", tc.err)
			result, err := (&PatronRequestActionService{illRepo: repo}).applyDeliveryEmail(appCtx, pr, request)
			require.NoError(t, err)
			require.Equal(t, request, result)
		})
	}

	t.Run("pickup location outside requester institution", func(t *testing.T) {
		pickupID := uuid.New()
		pr := pr
		pr.RequesterPickupLocationID = pgtype.UUID{Bytes: pickupID, Valid: true}
		repo := new(IllRepoMock)
		repo.On("GetCachedPeersBySymbols", []string{"ISIL:MAIN"}, mock.Anything).
			Return([]ill_db.Peer{{CustomData: dirapi.Entry{Symbols: pickupSymbols("MAIN"), IllConfig: requesterSourceConfig(dirapi.RequesterSourceStaff)}}}, "", nil)
		repo.On("GetCachedPeerByDirectoryEntryID", pickupID, mock.Anything).
			Return(ill_db.Peer{CustomData: dirapi.Entry{Id: &pickupID, Symbols: pickupSymbols("OTHER")}}, "<cached>", nil)
		_, err := (&PatronRequestActionService{illRepo: repo}).applyDeliveryEmail(appCtx, pr, request)
		require.ErrorIs(t, err, ErrInvalidPickupLocation)
	})
}

// Requests sent to the patron skip the pickup location, as the physical
// address does, so an unresolvable selection cannot block them.
func TestApplyDeliveryEmailSendToPatronSkipsPickupLocation(t *testing.T) {
	pickupID := uuid.New()
	pr := pr_db.PatronRequest{RequesterSymbol: pgtype.Text{String: "ISIL:MAIN", Valid: true}, RequesterPickupLocationID: pgtype.UUID{Bytes: pickupID, Valid: true}}
	repo := new(IllRepoMock)
	repo.On("GetCachedPeersBySymbols", []string{"ISIL:MAIN"}, mock.Anything).
		Return([]ill_db.Peer{{CustomData: dirapi.Entry{Symbols: pickupSymbols("MAIN"), Email: new("tenant@example.org"), IllConfig: requesterSourceConfig(dirapi.RequesterSourceStaff)}}}, "", nil)
	yes := iso18626.TypeYesNoY
	request := iso18626.Request{PatronInfo: &iso18626.PatronInfo{SendToPatron: &yes}}

	result, err := (&PatronRequestActionService{illRepo: repo}).applyDeliveryEmail(appCtx, pr, request)
	require.NoError(t, err)
	require.Equal(t, []string{"tenant@example.org"}, deliveryEmails(result))
	repo.AssertNotCalled(t, "GetCachedPeerByDirectoryEntryID", mock.Anything, mock.Anything)
}

// The added email ranks below existing delivery options, so a preferred
// physical address keeps its delivery method.
func TestApplyDeliveryEmailSortOrder(t *testing.T) {
	pr := pr_db.PatronRequest{RequesterSymbol: pgtype.Text{String: "ISIL:MAIN", Valid: true}}
	physical := func(order int64) iso18626.RequestedDeliveryInfo {
		return iso18626.RequestedDeliveryInfo{SortOrder: order, Address: &iso18626.Address{PhysicalAddress: &iso18626.PhysicalAddress{Line1: "Main Street 1"}}}
	}
	for _, tc := range []struct {
		name     string
		existing []iso18626.RequestedDeliveryInfo
		want     int64
	}{
		{name: "no delivery info", want: 1},
		{name: "unordered physical address", existing: []iso18626.RequestedDeliveryInfo{physical(0)}, want: 1},
		{name: "ordered physical addresses", existing: []iso18626.RequestedDeliveryInfo{physical(3), physical(1)}, want: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := new(IllRepoMock)
			repo.On("GetCachedPeersBySymbols", []string{"ISIL:MAIN"}, mock.Anything).
				Return([]ill_db.Peer{{CustomData: dirapi.Entry{Symbols: pickupSymbols("MAIN"), Email: new("tenant@example.org"), IllConfig: requesterSourceConfig(dirapi.RequesterSourceStaff)}}}, "", nil)
			request := iso18626.Request{RequestedDeliveryInfo: tc.existing}
			result, err := (&PatronRequestActionService{illRepo: repo}).applyDeliveryEmail(appCtx, pr, request)
			require.NoError(t, err)
			require.Len(t, result.RequestedDeliveryInfo, len(tc.existing)+1)
			require.ElementsMatch(t, tc.existing, result.RequestedDeliveryInfo[:len(tc.existing)])
			added := result.RequestedDeliveryInfo[len(tc.existing)]
			require.Equal(t, "tenant@example.org", added.Address.ElectronicAddress.ElectronicAddressData)
			require.Equal(t, tc.want, added.SortOrder)
		})
	}
}

// A staff request sent to the patron delivers to the patron's own email when
// there is one, added here because the client skips it when another electronic
// delivery address exists.
func TestApplyDeliveryEmailSendToPatronUsesPatronEmail(t *testing.T) {
	pr := pr_db.PatronRequest{RequesterSymbol: pgtype.Text{String: "ISIL:MAIN", Valid: true}}
	yes := iso18626.TypeYesNoY
	electronic := func(kind iso18626.ElectronicAddressType, data string) iso18626.Address {
		return iso18626.Address{ElectronicAddress: &iso18626.ElectronicAddress{
			ElectronicAddressType: iso18626.TypeSchemeValuePair{Text: string(kind)},
			ElectronicAddressData: data,
		}}
	}
	ftp := iso18626.RequestedDeliveryInfo{SortOrder: 1, Address: new(electronic(iso18626.ElectronicAddressTypeFtp, "ftp://example.org/in"))}
	requesterPeers := func(source dirapi.RequesterSource) []ill_db.Peer {
		return []ill_db.Peer{{CustomData: dirapi.Entry{Symbols: pickupSymbols("MAIN"), Email: new("tenant@example.org"), IllConfig: requesterSourceConfig(source)}}}
	}
	for _, tc := range []struct {
		name         string
		source       dirapi.RequesterSource
		sendToPatron bool
		patron       []iso18626.Address
		delivery     []iso18626.RequestedDeliveryInfo
		want         []string
	}{
		{name: "patron email used", source: dirapi.RequesterSourceStaff, sendToPatron: true,
			patron: []iso18626.Address{electronic(iso18626.ElectronicAddressTypeEmail, "patron@example.org")}, want: []string{"patron@example.org"}},
		{name: "patron email added beside FTP option", source: dirapi.RequesterSourceStaff, sendToPatron: true,
			patron:   []iso18626.Address{electronic(iso18626.ElectronicAddressTypeEmail, "patron@example.org")},
			delivery: []iso18626.RequestedDeliveryInfo{ftp}, want: []string{"ftp://example.org/in", "patron@example.org"}},
		{name: "non-email patron address falls back to requester", source: dirapi.RequesterSourceStaff, sendToPatron: true,
			patron: []iso18626.Address{electronic("URL", "https://example.org/patron")}, want: []string{"tenant@example.org"}},
		{name: "blank patron email falls back to requester", source: dirapi.RequesterSourceStaff, sendToPatron: true,
			patron: []iso18626.Address{electronic(iso18626.ElectronicAddressTypeEmail, " ")}, want: []string{"tenant@example.org"}},
		{name: "patron email ignored when not sent to patron", source: dirapi.RequesterSourceStaff,
			patron: []iso18626.Address{electronic(iso18626.ElectronicAddressTypeEmail, "patron@example.org")}, want: []string{"tenant@example.org"}},
		{name: "patron mode unchanged", source: dirapi.RequesterSourcePatron, sendToPatron: true,
			patron:   []iso18626.Address{electronic(iso18626.ElectronicAddressTypeEmail, "patron@example.org")},
			delivery: []iso18626.RequestedDeliveryInfo{ftp}, want: []string{"ftp://example.org/in"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := new(IllRepoMock)
			repo.On("GetCachedPeersBySymbols", []string{"ISIL:MAIN"}, mock.Anything).Return(requesterPeers(tc.source), "", nil)
			patronInfo := &iso18626.PatronInfo{Address: tc.patron}
			if tc.sendToPatron {
				patronInfo.SendToPatron = &yes
			}
			request := iso18626.Request{PatronInfo: patronInfo, RequestedDeliveryInfo: tc.delivery}
			result, err := (&PatronRequestActionService{illRepo: repo}).applyDeliveryEmail(appCtx, pr, request)
			require.NoError(t, err)
			require.Equal(t, tc.want, deliveryEmails(result))
			if tc.source == dirapi.RequesterSourcePatron {
				require.Equal(t, request, result)
			}
		})
	}
}

// A staff request without a patron, from a requester with NCIP disabled,
// passes patron validation and is sent with the Directory delivery email.
func TestStaffRequestWithoutPatronSendsDeliveryEmail(t *testing.T) {
	staff := dirapi.Entry{Symbols: pickupSymbols("REC1"), Email: new("ill@example.org"), IllConfig: requesterSourceConfig(dirapi.RequesterSourceStaff)}
	illRepo := new(IllRepoMock)
	illRepo.On("GetCachedPeersBySymbols", []string{"ISIL:REC1"}, mock.Anything).Return([]ill_db.Peer{{CustomData: staff}}, "", nil)
	lmsCreator := new(MockLmsCreator)
	lmsCreator.On("GetAdapter", "ISIL:REC1").Return(&lms.LmsAdapterManual{}, nil)
	handler := new(MockIso18626Handler)
	prAction := CreatePatronRequestActionService(new(MockPrRepo), illRepo, *new(events.EventBus), handler, lmsCreator, new(EmailSenderMock), nil, nil)
	pr := pr_db.PatronRequest{ID: patronRequestId, Side: SideBorrowing, RequesterSymbol: pgtype.Text{Valid: true, String: "ISIL:REC1"},
		IllRequest: iso18626.Request{PatronInfo: &iso18626.PatronInfo{GivenName: "Sam", Surname: "Staff"}}}

	validated := prAction.validatePatronBorrowingRequest(appCtx, pr, &lms.LmsAdapterManual{}, pr.IllRequest)
	require.Equal(t, events.EventStatusSuccess, validated.status)
	require.Equal(t, "Sam", validated.pr.IllRequest.PatronInfo.GivenName)

	pr.State = BorrowerStateReadyToSend
	prRepo := new(MockPrRepo)
	prRepo.On("GetPatronRequestById", patronRequestId).Return(pr, nil)
	prAction.prRepo = prRepo
	action := BorrowerActionSendRequest
	status, _ := prAction.handleInvokeAction(appCtx, events.Event{PatronRequestID: pgtype.Text{String: patronRequestId, Valid: true}, EventData: events.EventData{CommonEventData: events.CommonEventData{Action: &action}}})
	require.Equal(t, events.EventStatusSuccess, status)
	require.NotNil(t, handler.lastRequest)
	require.Equal(t, []string{"ill@example.org"}, deliveryEmails(*handler.lastRequest))
	require.Equal(t, BorrowerStateSent, prRepo.savedPr.State)
}
