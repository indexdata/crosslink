package client

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	prservice "github.com/indexdata/crosslink/broker/patron_request/service"
	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/stretchr/testify/mock"

	"github.com/google/uuid"
	"github.com/indexdata/crosslink/broker/test/mocks"

	"github.com/indexdata/crosslink/broker/common"

	"github.com/indexdata/crosslink/broker/events"
	"github.com/indexdata/crosslink/broker/ill_db"
	"github.com/indexdata/crosslink/broker/shim"
	"github.com/indexdata/crosslink/broker/vcs"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
)

func TestCreateMessageHeaderTransparent(t *testing.T) {
	illTrans := ill_db.IllTransaction{RequesterSymbol: pgtype.Text{String: "ISIL:REQ"}}
	sup := ill_db.LocatedSupplier{SupplierSymbol: "ISIL:SUP"}

	reqHeader := createMessageHeader(illTrans, &sup, true, string(common.BrokerModeTransparent))
	assert.Equal(t, "REQ", reqHeader.RequestingAgencyId.AgencyIdValue)
	assert.Equal(t, "SUP", reqHeader.SupplyingAgencyId.AgencyIdValue)

	supHeader := createMessageHeader(illTrans, &sup, false, string(common.BrokerModeTransparent))
	assert.Equal(t, "REQ", supHeader.RequestingAgencyId.AgencyIdValue)
	assert.Equal(t, "SUP", supHeader.SupplyingAgencyId.AgencyIdValue)
}

func TestCreateMessageHeaderOpaque(t *testing.T) {
	illTrans := ill_db.IllTransaction{RequesterSymbol: pgtype.Text{String: "ISIL:REQ"}}
	sup := ill_db.LocatedSupplier{SupplierSymbol: "ISIL:SUP"}

	reqHeader := createMessageHeader(illTrans, &sup, true, string(common.BrokerModeOpaque))
	assert.Equal(t, "BROKER", reqHeader.RequestingAgencyId.AgencyIdValue)
	assert.Equal(t, "SUP", reqHeader.SupplyingAgencyId.AgencyIdValue)

	supHeader := createMessageHeader(illTrans, &sup, false, string(common.BrokerModeOpaque))
	assert.Equal(t, "REQ", supHeader.RequestingAgencyId.AgencyIdValue)
	assert.Equal(t, "BROKER", supHeader.SupplyingAgencyId.AgencyIdValue)
}

func TestCreateMessageHeaderWithSymbolWithoutAuthority(t *testing.T) {
	illTrans := ill_db.IllTransaction{RequesterSymbol: pgtype.Text{String: "REQ"}}
	sup := ill_db.LocatedSupplier{SupplierSymbol: "SUP"}

	header := createMessageHeader(illTrans, &sup, true, string(common.BrokerModeTransparent))

	assert.Equal(t, "", header.RequestingAgencyId.AgencyIdType.Text)
	assert.Equal(t, "REQ", header.RequestingAgencyId.AgencyIdValue)
	assert.Equal(t, "", header.SupplyingAgencyId.AgencyIdType.Text)
	assert.Equal(t, "SUP", header.SupplyingAgencyId.AgencyIdValue)
}

func TestSendHttpPost(t *testing.T) {
	headers := map[string]string{
		"X-Okapi-Tenant": "mytenant",
		"X-Other":        "myother",
		"User-Agent":     vcs.GetSignature(),
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		for k, v := range headers {
			assert.Equal(t, v, r.Header.Get(k))
		}
		msg := iso18626.NewISO18626Message()
		buf, err := xml.Marshal(msg)
		assert.NoError(t, err)
		_, err = w.Write(buf)
		assert.NoError(t, err)
	})
	server := httptest.NewServer(handler)
	defer server.Close()

	var client = CreateIso18626Client(new(events.PostgresEventBus), new(ill_db.PgIllRepo), *new(prservice.PatronRequestMessageHandler), 0, 0*time.Second)

	msg := iso18626.NewISO18626Message()
	peer := ill_db.Peer{
		Url:         server.URL,
		HttpHeaders: headers,
	}
	_, err := client.SendHttpPost(&peer, msg)
	assert.NoError(t, err)
}

func TestGetPeerShimUsesDirectoryConfiguration(t *testing.T) {
	enabled := true
	separator := " | "
	peer := &ill_db.Peer{
		Vendor: string(dirapi.ReShare),
		CustomData: dirapi.Entry{IllConfig: &dirapi.IllConfig{
			UseOfferedCosts:    &enabled,
			NoteFieldSeparator: &separator,
		}},
	}

	configuredShim := getPeerShim(peer).(*shim.Iso18626ReShareShim)

	assert.True(t, configuredShim.UseOfferedCosts)
	assert.Equal(t, separator, configuredShim.NoteFieldSeparator)
}

func TestGetPeerNameAndAddress(t *testing.T) {
	jsonString := "{\"id\":\"758f6cc5-0a5a-5d34-922a-8e981d7902f5\",\"name\":\"ACTLegislativeAssemblyLibrary\",\"description\":\"act\",\"type\":\"institution\",\"email\":\"LALibrary@parliament.act.gov.au\",\"fromEmail\":\"LALibrary@parliament.act.gov.au\",\"symbols\":[{\"id\":\"f4ea1bf8-8278-5c0f-8e0f-9db9b35fa3cf\",\"symbol\":\"AU-ACT\",\"authority\":\"ISIL\"}],\"endpoints\":[{\"id\":\"e7c5c06b-d1ce-5294-a07c-ae13522ed0e3\",\"entry\":\"758f6cc5-0a5a-5d34-922a-8e981d7902f5\",\"name\":\"ACTISO18626Service\",\"type\":\"ISO18626\",\"address\":\"https://act-okapi.au.reshare.indexdata.com/_/invoke/tenant/act/rs/externalApi/iso18626\"}],\"networks\":[{\"id\":\"b35cf98c-2341-5f64-8a7c-a0e6343413ff\",\"name\":\"NSW&ACTGovt&Arts\",\"consortium\":\"d5ab4617-d503-588e-802c-df8d25bb411f\",\"priority\":1}],\"tiers\":[{\"id\":\"6bb0026f-8127-528f-bb39-30d8d90e47bd\",\"name\":\"ReciprocalPeertoPeer-CoreLoan\",\"consortium\":\"d5ab4617-d503-588e-802c-df8d25bb411f\",\"type\":\"Loan\",\"level\":\"Standard\",\"cost\":0.0}],\"addresses\":[{\"id\":\"1ef3063a-8ec6-587e-bbc3-fdb59024f471\",\"entry\":\"758f6cc5-0a5a-5d34-922a-8e981d7902f5\",\"type\":\"Shipping\",\"addressComponents\":[{\"id\":\"06f2dbed-6e86-5627-9305-1e0dfc773521\",\"address\":\"1ef3063a-8ec6-587e-bbc3-fdb59024f471\",\"type\":\"Thoroughfare\",\"value\":\"196LondonCircuit\"},{\"id\":\"e69b518d-1b03-528e-a1fb-8dc92385aff5\",\"address\":\"1ef3063a-8ec6-587e-bbc3-fdb59024f471\",\"type\":\"Locality\",\"value\":\"Canberra\"},{\"id\":\"8a585d89-f37d-5827-bfac-e7cfb3cdbbb5\",\"address\":\"1ef3063a-8ec6-587e-bbc3-fdb59024f471\",\"type\":\"AdministrativeArea\",\"value\":\"ACT\"},{\"id\":\"b7883220-3110-57c0-9895-61abbbe0d830\",\"address\":\"1ef3063a-8ec6-587e-bbc3-fdb59024f471\",\"type\":\"PostalCode\",\"value\":\"2601\"},{\"id\":\"af5b9560-4562-52a8-bdfc-100191a712ca\",\"address\":\"1ef3063a-8ec6-587e-bbc3-fdb59024f471\",\"type\":\"CountryCode\",\"value\":\"AUS\"}]}]}"
	var data dirapi.Entry
	err := json.Unmarshal([]byte(jsonString), &data)
	assert.Nil(t, err)
	peer := ill_db.Peer{
		Name:       "ACTLegislativeAssemblyLibrary",
		CustomData: data,
	}
	name, agencyId, address, email := getPeerInfo(&peer, "")
	assert.Equal(t, "ACTLegislativeAssemblyLibrary", name)
	assert.Equal(t, "", agencyId.AgencyIdValue)
	assert.Equal(t, "", agencyId.AgencyIdType.Text)
	assert.Equal(t, "196LondonCircuit", address.Line1)
	assert.Equal(t, "Canberra", address.Locality)
	assert.Equal(t, "2601", address.PostalCode)
	assert.Equal(t, "ACT", address.Region.Text)
	assert.Equal(t, "AUS", address.Country.Text)
	assert.Equal(t, "LALibrary@parliament.act.gov.au", email.ElectronicAddressData)

	name, agencyId, address, email = getPeerInfo(&peer, "ISIL:ACT")
	assert.Equal(t, "ACTLegislativeAssemblyLibrary (ISIL:ACT)", name)
	assert.Equal(t, "ACT", agencyId.AgencyIdValue)
	assert.Equal(t, "ISIL", agencyId.AgencyIdType.Text)
	assert.Equal(t, "196LondonCircuit", address.Line1)
	assert.Equal(t, "LALibrary@parliament.act.gov.au", email.ElectronicAddressData)
}

func TestPopulateRequesterInfo(t *testing.T) {
	message := iso18626.NewISO18626Message()
	message.Request = &iso18626.Request{}
	name := "Requester 1"
	address := iso18626.PhysicalAddress{
		Line1: "Home 1",
	}
	email := iso18626.ElectronicAddress{
		ElectronicAddressData: "me@box.com",
		ElectronicAddressType: iso18626.TypeSchemeValuePair{
			Text: string(iso18626.ElectronicAddressTypeEmail),
		},
	}
	populateRequesterInfo(message, name, address, email)

	assert.Equal(t, name, message.Request.RequestingAgencyInfo.Name)
	assert.Equal(t, address.Line1, message.Request.RequestingAgencyInfo.Address[0].PhysicalAddress.Line1)
	assert.Equal(t, email.ElectronicAddressData, message.Request.RequestingAgencyInfo.Address[1].ElectronicAddress.ElectronicAddressData)
	// does not override if already set
	populateRequesterInfo(message, "other", iso18626.PhysicalAddress{Line2: "Home 2"}, iso18626.ElectronicAddress{ElectronicAddressData: "me2@box.com"})
	assert.Equal(t, name, message.Request.RequestingAgencyInfo.Name)
	assert.Equal(t, address.Line1, message.Request.RequestingAgencyInfo.Address[0].PhysicalAddress.Line1)
	assert.Equal(t, email.ElectronicAddressData, message.Request.RequestingAgencyInfo.Address[1].ElectronicAddress.ElectronicAddressData)
}

func TestPopulateDeliveryAddress(t *testing.T) {
	message := iso18626.NewISO18626Message()
	message.Request = &iso18626.Request{}
	address := iso18626.PhysicalAddress{
		Line1: "Home 1",
	}
	email := iso18626.ElectronicAddress{
		ElectronicAddressData: "me@box.com",
		ElectronicAddressType: iso18626.TypeSchemeValuePair{
			Text: string(iso18626.ElectronicAddressTypeEmail),
		},
	}
	populateDeliveryAddress(message, address, email)
	assert.Equal(t, 2, len(message.Request.RequestedDeliveryInfo))
	assert.Equal(t, address.Line1, message.Request.RequestedDeliveryInfo[0].Address.PhysicalAddress.Line1)
	assert.Equal(t, email.ElectronicAddressData, message.Request.RequestedDeliveryInfo[1].Address.ElectronicAddress.ElectronicAddressData)
	// does override if already set
	populateDeliveryAddress(message, iso18626.PhysicalAddress{Line2: "Home 2"}, iso18626.ElectronicAddress{ElectronicAddressData: "me2@box.com"})
	assert.Equal(t, 2, len(message.Request.RequestedDeliveryInfo))
	assert.Equal(t, address.Line1, message.Request.RequestedDeliveryInfo[0].Address.PhysicalAddress.Line1)
	assert.Equal(t, email.ElectronicAddressData, message.Request.RequestedDeliveryInfo[1].Address.ElectronicAddress.ElectronicAddressData)
}

func TestPopulateDeliveryAddressPatron(t *testing.T) {
	yes := iso18626.TypeYesNoY
	message := iso18626.NewISO18626Message()
	message.Request = &iso18626.Request{
		PatronInfo: &iso18626.PatronInfo{
			GivenName:    "Patron 1",
			SendToPatron: &yes,
			Address: []iso18626.Address{
				{
					PhysicalAddress: &iso18626.PhysicalAddress{
						Line1: "Patron Home 1",
					},
				},
				{
					ElectronicAddress: &iso18626.ElectronicAddress{
						ElectronicAddressData: "patron@email.com",
						ElectronicAddressType: iso18626.TypeSchemeValuePair{
							Text: string(iso18626.ElectronicAddressTypeEmail),
						},
					},
				},
			},
		},
	}
	address := iso18626.PhysicalAddress{
		Line1: "Home 1",
	}
	email := iso18626.ElectronicAddress{
		ElectronicAddressData: "me@box.com",
		ElectronicAddressType: iso18626.TypeSchemeValuePair{
			Text: string(iso18626.ElectronicAddressTypeEmail),
		},
	}
	populateDeliveryAddress(message, address, email)
	assert.Equal(t, 2, len(message.Request.RequestedDeliveryInfo))
	assert.Equal(t, message.Request.PatronInfo.Address[0].PhysicalAddress.Line1, message.Request.RequestedDeliveryInfo[0].Address.PhysicalAddress.Line1)
	assert.Equal(t, message.Request.PatronInfo.Address[1].ElectronicAddress.ElectronicAddressData, message.Request.RequestedDeliveryInfo[1].Address.ElectronicAddress.ElectronicAddressData)
}

func TestPopulateSupplierAddress(t *testing.T) {
	message := iso18626.NewISO18626Message()
	message.SupplyingAgencyMessage = &iso18626.SupplyingAgencyMessage{}
	name := "Requester 1"
	address := iso18626.PhysicalAddress{
		Line1: "Home 1",
	}
	agencyId := iso18626.TypeAgencyId{
		AgencyIdValue: "SUP1",
		AgencyIdType: iso18626.TypeSchemeValuePair{
			Text: "ISIL",
		},
	}
	populateReturnAddress(message, name, agencyId, address)
	assert.Equal(t, "SUP1", message.SupplyingAgencyMessage.ReturnInfo.ReturnAgencyId.AgencyIdValue)
	assert.Equal(t, "ISIL", message.SupplyingAgencyMessage.ReturnInfo.ReturnAgencyId.AgencyIdType.Text)
	assert.Equal(t, name, message.SupplyingAgencyMessage.ReturnInfo.Name)
	assert.Equal(t, address.Line1, message.SupplyingAgencyMessage.ReturnInfo.PhysicalAddress.Line1)

	name = "Requester 2"
	address = iso18626.PhysicalAddress{
		Line1: "Home 2",
	}
	agencyId = iso18626.TypeAgencyId{
		AgencyIdValue: "SUP2",
		AgencyIdType: iso18626.TypeSchemeValuePair{
			Text: "ISIL",
		},
	}
	// Don't override if already set
	populateReturnAddress(message, name, agencyId, address)
	assert.Equal(t, "SUP1", message.SupplyingAgencyMessage.ReturnInfo.ReturnAgencyId.AgencyIdValue)
	assert.Equal(t, "ISIL", message.SupplyingAgencyMessage.ReturnInfo.ReturnAgencyId.AgencyIdType.Text)
	assert.Equal(t, "Requester 1", message.SupplyingAgencyMessage.ReturnInfo.Name)
	assert.Equal(t, "Home 1", message.SupplyingAgencyMessage.ReturnInfo.PhysicalAddress.Line1)
}

func TestPopulateSupplierInfo(t *testing.T) {
	message := iso18626.NewISO18626Message()
	message.Request = &iso18626.Request{
		SupplierInfo: []iso18626.SupplierInfo{
			{XMLName: xml.Name{Local: "supplierInfo"}},
		},
	}
	name := "Supplier 1"
	address := iso18626.PhysicalAddress{
		Line1: "Home 1",
	}
	agencyId := iso18626.TypeAgencyId{
		AgencyIdValue: "SUP1",
		AgencyIdType: iso18626.TypeSchemeValuePair{
			Text: "ISIL",
		},
	}
	desc := shim.RETURN_ADDRESS_BEGIN + "\n" + name + "\n" + address.Line1 + "\n" + shim.RETURN_ADDRESS_END + "\n"
	populateSupplierInfo(message, name, agencyId, address)
	assert.Equal(t, 1, len(message.Request.SupplierInfo))
	assert.Equal(t, "SUP1", message.Request.SupplierInfo[0].SupplierCode.AgencyIdValue)
	assert.Equal(t, "ISIL", message.Request.SupplierInfo[0].SupplierCode.AgencyIdType.Text)
	assert.Equal(t, desc, message.Request.SupplierInfo[0].SupplierDescription)
	assert.Contains(t, message.Request.SupplierInfo[0].SupplierDescription, name)
	assert.Contains(t, message.Request.SupplierInfo[0].SupplierDescription, address.Line1)

	name2 := "Supplier 2"
	address2 := iso18626.PhysicalAddress{
		Line1: "Home 2",
	}
	agencyId2 := iso18626.TypeAgencyId{
		AgencyIdValue: "SUP2",
		AgencyIdType: iso18626.TypeSchemeValuePair{
			Text: "ISIL",
		},
	}
	// Don't override if already set
	populateSupplierInfo(message, name2, agencyId2, address2)
	assert.Equal(t, 1, len(message.Request.SupplierInfo))
	assert.Equal(t, "SUP1", message.Request.SupplierInfo[0].SupplierCode.AgencyIdValue)
	assert.Equal(t, "ISIL", message.Request.SupplierInfo[0].SupplierCode.AgencyIdType.Text)
	assert.Contains(t, message.Request.SupplierInfo[0].SupplierDescription, name)
	assert.Contains(t, message.Request.SupplierInfo[0].SupplierDescription, address.Line1)
}

func TestIsEmptySupplierInfo(t *testing.T) {
	assert.True(t, isEmptySupplierInfo(nil))
	assert.True(t, isEmptySupplierInfo([]iso18626.SupplierInfo{
		{XMLName: xml.Name{Local: "supplierInfo"}},
		{XMLName: xml.Name{Local: "supplierInfo"}},
	}))
	assert.False(t, isEmptySupplierInfo([]iso18626.SupplierInfo{
		{XMLName: xml.Name{Local: "supplierInfo"}},
		{
			XMLName:             xml.Name{Local: "supplierInfo"},
			SupplierDescription: "not empty",
		},
	}))
}

func TestValidateReason(t *testing.T) {
	// Valid reason
	reason := guessReason(iso18626.TypeReasonForMessageRequestResponse, string(ill_db.RequestAction), "", iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageRequestResponse, reason)
	reason = guessReason(iso18626.TypeReasonForMessageRequestResponse, string(ill_db.RequestAction), string(iso18626.TypeStatusExpectToSupply), iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageStatusChange, reason)
	reason = guessReason(iso18626.TypeReasonForMessageStatusChange, string(ill_db.RequestAction), "", iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageRequestResponse, reason)
	reason = guessReason(iso18626.TypeReasonForMessageStatusChange, string(ill_db.RequestAction), string(iso18626.TypeStatusExpectToSupply), iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageStatusChange, reason)
	reason = guessReason(iso18626.TypeReasonForMessageNotification, string(ill_db.RequestAction), "", iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageNotification, reason)
	reason = guessReason(iso18626.TypeReasonForMessageNotification, string(ill_db.RequestAction), string(iso18626.TypeStatusExpectToSupply), iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageNotification, reason)
	reason = guessReason(iso18626.TypeReasonForMessageNotification, string(ill_db.RequestAction), string(iso18626.TypeStatusWillSupply), iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageNotification, reason)
	reason = guessReason("", string(ill_db.RequestAction), "", iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageRequestResponse, reason)
	reason = guessReason("", string(ill_db.RequestAction), string(iso18626.TypeStatusExpectToSupply), iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageStatusChange, reason)
	reason = guessReason(iso18626.TypeReasonForMessageStatusChange, string(ill_db.RequestAction), string(iso18626.TypeStatusRetryPossible), iso18626.TypeStatusWillSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageRequestResponse, reason)
	reason = guessReason("", string(iso18626.TypeActionNotification), "", iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageStatusChange, reason)
	reason = guessReason("", string(iso18626.TypeActionNotification), string(iso18626.TypeStatusExpectToSupply), iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageStatusChange, reason)
	reason = guessReason(iso18626.TypeReasonForMessageStatusChange, string(iso18626.TypeActionCancel), "", iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageStatusChange, reason)
	reason = guessReason(iso18626.TypeReasonForMessageCancelResponse, string(iso18626.TypeActionCancel), "", iso18626.TypeStatusCancelled)
	assert.Equal(t, iso18626.TypeReasonForMessageCancelResponse, reason)
	reason = guessReason(iso18626.TypeReasonForMessageNotification, string(iso18626.TypeActionCancel), string(iso18626.TypeStatusWillSupply), iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageNotification, reason)
	reason = guessReason(iso18626.TypeReasonForMessageNotification, string(iso18626.TypeActionRenew), string(iso18626.TypeStatusWillSupply), iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageNotification, reason)
	reason = guessReason(iso18626.TypeReasonForMessageNotification, string(iso18626.TypeActionStatusRequest), string(iso18626.TypeStatusWillSupply), iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageNotification, reason)
	reason = guessReason(iso18626.TypeReasonForMessageStatusChange, string(iso18626.TypeActionCancel), string(iso18626.TypeStatusWillSupply), iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageStatusChange, reason)
	reason = guessReason("", string(iso18626.TypeActionCancel), string(iso18626.TypeStatusWillSupply), iso18626.TypeStatusUnfilled)
	assert.Equal(t, iso18626.TypeReasonForMessageStatusChange, reason)
	reason = guessReason("", string(iso18626.TypeActionCancel), string(iso18626.TypeStatusWillSupply), iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageStatusChange, reason)
	reason = guessReason(iso18626.TypeReasonForMessageStatusChange, string(iso18626.TypeActionRenew), string(iso18626.TypeStatusWillSupply), iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageStatusChange, reason)
	reason = guessReason(iso18626.TypeReasonForMessageStatusChange, string(iso18626.TypeActionStatusRequest), string(iso18626.TypeStatusWillSupply), iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageStatusChange, reason)
	reason = guessReason(iso18626.TypeReasonForMessageRequestResponse, string(iso18626.TypeActionCancel), string(iso18626.TypeStatusWillSupply), iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageStatusChange, reason)
	reason = guessReason(iso18626.TypeReasonForMessageRequestResponse, string(iso18626.TypeActionRenew), string(iso18626.TypeStatusWillSupply), iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageStatusChange, reason)
	reason = guessReason(iso18626.TypeReasonForMessageRequestResponse, string(iso18626.TypeActionStatusRequest), string(iso18626.TypeStatusWillSupply), iso18626.TypeStatusExpectToSupply)
	assert.Equal(t, iso18626.TypeReasonForMessageStatusChange, reason)
	reason = guessReason(iso18626.TypeReasonForMessageRequestResponse, string(iso18626.TypeActionStatusRequest), string(iso18626.TypeStatusWillSupply), iso18626.TypeStatusUnfilled)
	assert.Equal(t, iso18626.TypeReasonForMessageNotification, reason)
	reason = guessReason("", string(iso18626.TypeActionStatusRequest), string(iso18626.TypeStatusWillSupply), iso18626.TypeStatusUnfilled)
	assert.Equal(t, iso18626.TypeReasonForMessageStatusChange, reason)
}

func TestGuessReasonPreservesExplicitResponsesAfterRequesterAction(t *testing.T) {
	for _, reason := range []iso18626.TypeReasonForMessage{
		iso18626.TypeReasonForMessageCancelResponse,
		iso18626.TypeReasonForMessageRenewResponse,
		iso18626.TypeReasonForMessageStatusRequestResponse,
	} {
		for _, action := range []iso18626.TypeAction{iso18626.TypeActionRenew, iso18626.TypeActionStatusRequest, iso18626.TypeActionShippedReturn} {
			t.Run(string(reason)+"/"+string(action), func(t *testing.T) {
				assert.Equal(t, reason, guessReason(reason, string(action), string(iso18626.TypeStatusLoaned), iso18626.TypeStatusLoaned))
			})
		}
	}
}

func TestGuessReasonDoesNotInferResponsesFromLastAction(t *testing.T) {
	for _, action := range []iso18626.TypeAction{iso18626.TypeActionRenew, iso18626.TypeActionStatusRequest} {
		for _, reason := range []iso18626.TypeReasonForMessage{"", iso18626.TypeReasonForMessageStatusChange} {
			for _, status := range []iso18626.TypeStatus{iso18626.TypeStatusLoaned, iso18626.TypeStatusLoanCompleted} {
				t.Run(string(action)+"/"+string(reason)+"/"+string(status), func(t *testing.T) {
					assert.Equal(t, iso18626.TypeReasonForMessageStatusChange, guessReason(reason, string(action), string(iso18626.TypeStatusLoaned), status))
				})
			}
		}
	}
}

func TestPrependVendorInNote(t *testing.T) {
	message := iso18626.NewISO18626Message()
	message.SupplyingAgencyMessage = &iso18626.SupplyingAgencyMessage{}
	message.SupplyingAgencyMessage.MessageInfo.Note = ""
	prependVendorNote(message.SupplyingAgencyMessage, "Alma")
	assert.Equal(t, message.SupplyingAgencyMessage.MessageInfo.Note, "Vendor: Alma")
	message.SupplyingAgencyMessage.MessageInfo.Note = "some note"
	prependVendorNote(message.SupplyingAgencyMessage, "Alma")
	assert.Equal(t, message.SupplyingAgencyMessage.MessageInfo.Note, "Vendor: Alma, some note")
	message.SupplyingAgencyMessage.MessageInfo.Note = "#special note#"
	prependVendorNote(message.SupplyingAgencyMessage, "ReShare")
	assert.Equal(t, message.SupplyingAgencyMessage.MessageInfo.Note, "Vendor: ReShare#special note#")
}

func TestReadTransactionContextSuccess(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	client := CreateIso18626Client(new(events.PostgresEventBus), new(mocks.MockIllRepositorySuccess), *new(prservice.PatronRequestMessageHandler), 1, 0*time.Second)
	event := events.Event{IllTransactionID: pgtype.Text{String: "1", Valid: true}}
	trCtx, err := client.readTransactionContext(appCtx, event, true)
	assert.NoError(t, err)
	assert.NotNil(t, trCtx.transaction)
	assert.NotNil(t, trCtx.requester)
	assert.NotNil(t, trCtx.selectedSupplier)
	assert.NotNil(t, trCtx.selectedSupplierPeer)
	assert.Equal(t, event, trCtx.event)
}

func TestReadTransactionContextError(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	client := CreateIso18626Client(new(events.PostgresEventBus), new(mocks.MockIllRepositoryError), *new(prservice.PatronRequestMessageHandler), 1, 0*time.Second)
	event := events.Event{IllTransactionID: pgtype.Text{String: "1", Valid: true}}
	trCtx, err := client.readTransactionContext(appCtx, event, true)
	assert.Equal(t, FailedToReadTransaction+": DB error", err.Error())
	assert.Nil(t, trCtx.transaction)
	assert.Nil(t, trCtx.requester)
	assert.Nil(t, trCtx.selectedSupplier)
	assert.Nil(t, trCtx.selectedSupplierPeer)
	assert.Equal(t, event, trCtx.event)
}

func createSupplyingAgencyMessageEvent(notification bool) events.Event {
	reason := iso18626.TypeReasonForMessageStatusChange
	if notification {
		reason = iso18626.TypeReasonForMessageNotification
	}
	var iMessage = iso18626.NewISO18626Message()
	iMessage.SupplyingAgencyMessage = &iso18626.SupplyingAgencyMessage{
		Header: iso18626.Header{
			SupplyingAgencyId: iso18626.TypeAgencyId{
				AgencyIdType: iso18626.TypeSchemeValuePair{
					Text: "isil",
				},
				AgencyIdValue: "sup1",
			},
		},
		MessageInfo: iso18626.MessageInfo{
			ReasonForMessage: reason,
		},
	}
	return events.Event{
		EventData: events.EventData{
			CommonEventData: events.CommonEventData{
				IncomingMessage: iMessage,
			},
		},
	}
}

func createTransactionContext(event events.Event, selectedSupplier *ill_db.LocatedSupplier, selectedPeer *ill_db.Peer, brokerMode common.BrokerMode) transactionContext {
	if selectedPeer != nil {
		selectedPeer.BrokerMode = string(brokerMode)
	}
	return transactionContext{
		transaction: &ill_db.IllTransaction{
			RequesterSymbol: getPgText("ISIL:REQ"),
		},
		requester: &ill_db.Peer{
			Name:       "Requester",
			BrokerMode: string(brokerMode),
		},
		selectedSupplier:     selectedSupplier,
		selectedSupplierPeer: selectedPeer,
		event:                event,
	}
}

func getPgText(text string) pgtype.Text {
	return pgtype.Text{
		String: text,
		Valid:  true,
	}
}

type MockIllRepositorySkippedSup struct {
	mocks.MockIllRepositorySuccess
}

func (r *MockIllRepositorySkippedSup) GetLocatedSupplierByIllTransactionAndSymbol(_ common.ExtendedContext, illTransactionId string, symbol string) (ill_db.LocatedSupplier, error) {
	return ill_db.LocatedSupplier{
		ID:               uuid.NewString(),
		IllTransactionID: illTransactionId,
		SupplierSymbol:   symbol,
		SupplierID:       "skipped",
		SupplierStatus:   ill_db.SupplierStateSkippedPg,
	}, nil
}

func TestDetermineMessageTarget_handleSkippedSupplierNotification_BrokerModeTransparent(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	client := CreateIso18626Client(new(events.PostgresEventBus), new(MockIllRepositorySkippedSup), *new(prservice.PatronRequestMessageHandler), 1, 0*time.Second)
	event := createSupplyingAgencyMessageEvent(true)
	trCtx := createTransactionContext(event, nil, nil, common.BrokerModeTransparent)

	msgTarget, err := client.determineMessageTarget(appCtx, trCtx)

	assert.Nil(t, err)
	assert.Equal(t, "skipped", msgTarget.supplier.SupplierID)
}

func TestDetermineMessageTarget_handleSkippedSupplierNotification_BrokerModeOpaque(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	client := CreateIso18626Client(new(events.PostgresEventBus), new(MockIllRepositorySkippedSup), *new(prservice.PatronRequestMessageHandler), 1, 0*time.Second)
	event := createSupplyingAgencyMessageEvent(true)
	trCtx := createTransactionContext(event, nil, nil, common.BrokerModeOpaque)

	msgTarget, err := client.determineMessageTarget(appCtx, trCtx)

	assert.Nil(t, err)
	assert.Equal(t, "skipped", msgTarget.supplier.SupplierID)
}

func TestDetermineMessageTarget_handleSkippedSupplierNotification_Error(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	client := CreateIso18626Client(new(events.PostgresEventBus), new(mocks.MockIllRepositorySuccess), *new(prservice.PatronRequestMessageHandler), 1, 0*time.Second)
	event := createSupplyingAgencyMessageEvent(true)
	trCtx := createTransactionContext(event, nil, nil, common.BrokerModeOpaque)

	_, err := client.determineMessageTarget(appCtx, trCtx)

	assert.Equal(t, "supplier isil:sup1 is not in skipped state", err.Error())
}

func TestDetermineMessageTarget_handleNoSelectedSupplier_Unfilled(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	client := CreateIso18626Client(new(events.PostgresEventBus), new(mocks.MockIllRepositorySuccess), *new(prservice.PatronRequestMessageHandler), 1, 0*time.Second)
	event := createSupplyingAgencyMessageEvent(false)
	trCtx := createTransactionContext(event, nil, nil, common.BrokerModeOpaque)

	msgTarget, err := client.determineMessageTarget(appCtx, trCtx)

	assert.Nil(t, err)
	assert.Equal(t, iso18626.TypeStatusUnfilled, msgTarget.status)
	assert.False(t, msgTarget.brokerInfoMessage)
}

func TestDetermineMessageTargetWithSupplier_handleSkippedSupplierNotification_BrokerModeTransparent(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	client := CreateIso18626Client(new(events.PostgresEventBus), new(MockIllRepositorySkippedSup), *new(prservice.PatronRequestMessageHandler), 1, 0*time.Second)
	event := createSupplyingAgencyMessageEvent(true)
	trCtx := createTransactionContext(event, &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup2"}, &ill_db.Peer{}, common.BrokerModeTransparent)

	msgTarget, err := client.determineMessageTarget(appCtx, trCtx)

	assert.Nil(t, err)
	assert.Equal(t, "skipped", msgTarget.supplier.SupplierID)
}

func TestDetermineMessageTargetWithSupplier_handleSkippedSupplierNotification_BrokerModeOpaque(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	client := CreateIso18626Client(new(events.PostgresEventBus), new(MockIllRepositorySkippedSup), *new(prservice.PatronRequestMessageHandler), 1, 0*time.Second)
	event := createSupplyingAgencyMessageEvent(true)
	trCtx := createTransactionContext(event, &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup2"}, &ill_db.Peer{}, common.BrokerModeOpaque)

	msgTarget, err := client.determineMessageTarget(appCtx, trCtx)

	assert.Nil(t, err)
	assert.Equal(t, "skipped", msgTarget.supplier.SupplierID)
}

func TestDetermineMessageTargetWithSupplier_handleSkippedSupplierNotification_Error(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	client := CreateIso18626Client(new(events.PostgresEventBus), new(mocks.MockIllRepositorySuccess), *new(prservice.PatronRequestMessageHandler), 1, 0*time.Second)
	event := createSupplyingAgencyMessageEvent(true)
	trCtx := createTransactionContext(event, &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup2"}, &ill_db.Peer{}, common.BrokerModeOpaque)

	_, err := client.determineMessageTarget(appCtx, trCtx)

	assert.Equal(t, "supplier isil:sup1 is not in skipped state", err.Error())
}

func TestDetermineMessageTarget_handleSelectedSupplier_StatusLoaned(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	client := CreateIso18626Client(new(events.PostgresEventBus), new(MockIllRepositorySkippedSup), *new(prservice.PatronRequestMessageHandler), 1, 0*time.Second)
	event := createSupplyingAgencyMessageEvent(true)
	sup := &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup1", LastStatus: getPgText(string(iso18626.TypeStatusLoaned))}
	supPeer := &ill_db.Peer{}
	trCtx := createTransactionContext(event, sup, supPeer, common.BrokerModeOpaque)

	msgTarget, err := client.determineMessageTarget(appCtx, trCtx)

	assert.Nil(t, err)
	assert.Equal(t, sup, msgTarget.supplier)
	assert.Equal(t, supPeer, msgTarget.peer)
	assert.Equal(t, iso18626.TypeStatusLoaned, msgTarget.status)
	assert.False(t, msgTarget.brokerInfoMessage)
}

func TestDetermineMessageTarget_handleSelectedSupplier_StatusInvalid(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	client := CreateIso18626Client(new(events.PostgresEventBus), new(MockIllRepositorySkippedSup), *new(prservice.PatronRequestMessageHandler), 1, 0*time.Second)
	event := createSupplyingAgencyMessageEvent(true)
	sup := &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup1", LastStatus: getPgText("invalid")}
	supPeer := &ill_db.Peer{}
	trCtx := createTransactionContext(event, sup, supPeer, common.BrokerModeOpaque)

	_, err := client.determineMessageTarget(appCtx, trCtx)

	assert.Equal(t, "failed to resolve status for value: invalid", err.Error())
}

func TestDetermineMessageTarget_handleSelectedSupplier_NoStatus_NoMessage_BrokerModeOpaque(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	client := CreateIso18626Client(new(events.PostgresEventBus), new(MockIllRepositorySkippedSup), *new(prservice.PatronRequestMessageHandler), 1, 0*time.Second)
	event := createSupplyingAgencyMessageEvent(true)
	event.EventData.IncomingMessage = nil
	sup := &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup1"}
	supPeer := &ill_db.Peer{}
	trCtx := createTransactionContext(event, sup, supPeer, common.BrokerModeOpaque)

	msgTarget, err := client.determineMessageTarget(appCtx, trCtx)

	assert.Nil(t, err)
	assert.Equal(t, iso18626.TypeStatusExpectToSupply, msgTarget.status)
	assert.Equal(t, supPeer, msgTarget.peer)
	assert.Equal(t, sup, msgTarget.supplier)
	assert.True(t, msgTarget.brokerInfoMessage)
}
func TestDetermineMessageTarget_handleSelectedSupplier_NoStatus_NoMessage_BrokerModeTransparent(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	client := CreateIso18626Client(new(events.PostgresEventBus), new(MockIllRepositorySkippedSup), *new(prservice.PatronRequestMessageHandler), 1, 0*time.Second)
	event := createSupplyingAgencyMessageEvent(true)
	event.EventData.IncomingMessage = nil
	sup := &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup1"}
	supPeer := &ill_db.Peer{}
	trCtx := createTransactionContext(event, sup, supPeer, common.BrokerModeTransparent)

	msgTarget, err := client.determineMessageTarget(appCtx, trCtx)

	assert.Nil(t, err)
	assert.Equal(t, sup, msgTarget.supplier)
	assert.Equal(t, supPeer, msgTarget.peer)
	assert.Equal(t, iso18626.TypeStatusExpectToSupply, msgTarget.status)
	assert.True(t, msgTarget.brokerInfoMessage)
}

func TestBuildSupplyingAgencyMessage(t *testing.T) {
	event := createSupplyingAgencyMessageEvent(true)
	event.EventData.IncomingMessage.SupplyingAgencyMessage.DeliveryInfo = &iso18626.DeliveryInfo{
		ItemId: "testId1",
	}
	event.EventData.IncomingMessage.SupplyingAgencyMessage.MessageInfo.ReasonForMessage = iso18626.TypeReasonForMessageStatusChange
	sup := &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup1"}
	supPeer := &ill_db.Peer{
		Name:   "isil:sup1",
		Vendor: string(dirapi.Alma),
	}
	trCtx := createTransactionContext(event, sup, supPeer, common.BrokerModeTransparent)
	msgTarget := messageTarget{
		status:            iso18626.TypeStatusLoaned,
		brokerInfoMessage: true,
		supplier:          sup,
		peer:              supPeer,
	}
	message := createSupplyingAgencyMessage(trCtx, &msgTarget).SupplyingAgencyMessage
	assert.Equal(t, "testId1", message.DeliveryInfo.ItemId)
	assert.False(t, message.DeliveryInfo.DateSent.IsZero())
	assert.Equal(t, "sup1", message.Header.SupplyingAgencyId.AgencyIdValue)
	assert.Equal(t, "REQ", message.Header.RequestingAgencyId.AgencyIdValue)
	assert.Equal(t, iso18626.TypeReasonForMessageStatusChange, message.MessageInfo.ReasonForMessage)
	assert.Equal(t, "Vendor: Alma", message.MessageInfo.Note)
	assert.Equal(t, iso18626.TypeStatusLoaned, message.StatusInfo.Status)
	assert.Equal(t, "isil:sup1 (isil:sup1)", message.ReturnInfo.Name)
}

// The last requester action remains Renew even after the renewal is answered.
func TestBuildSupplyingAgencyMessageLoanStatusAfterRenew(t *testing.T) {
	for _, mode := range []common.BrokerMode{common.BrokerModeTransparent, common.BrokerModeOpaque} {
		for _, status := range []iso18626.TypeStatus{iso18626.TypeStatusRecalled, iso18626.TypeStatusOverdue} {
			t.Run(string(mode)+"/"+string(status), func(t *testing.T) {
				event := createSupplyingAgencyMessageEvent(true)
				sam := event.EventData.IncomingMessage.SupplyingAgencyMessage
				sam.MessageInfo = iso18626.MessageInfo{ReasonForMessage: iso18626.TypeReasonForMessageStatusChange}
				sam.StatusInfo.Status = status
				sup := &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup1"}
				peer := &ill_db.Peer{Vendor: string(dirapi.Alma)}
				trCtx := createTransactionContext(event, sup, peer, mode)
				trCtx.transaction.LastRequesterAction = getPgText(string(iso18626.TypeActionRenew))
				trCtx.transaction.LastSupplierStatus = getPgText(string(iso18626.TypeStatusLoaned))
				message := createSupplyingAgencyMessage(trCtx, &messageTarget{status: status, supplier: sup, peer: peer}).SupplyingAgencyMessage
				assert.Equal(t, iso18626.TypeReasonForMessageStatusChange, message.MessageInfo.ReasonForMessage)
				assert.Equal(t, status, message.StatusInfo.Status)
				assert.Nil(t, message.MessageInfo.AnswerYesNo)
			})
		}
	}
}

func TestBuildSupplyingAgencyMessageDateSentOnlyForLoaned(t *testing.T) {
	event := createSupplyingAgencyMessageEvent(true)
	event.EventData.IncomingMessage.SupplyingAgencyMessage.DeliveryInfo = &iso18626.DeliveryInfo{
		ItemId: "testId1",
	}
	event.EventData.IncomingMessage.SupplyingAgencyMessage.MessageInfo.ReasonForMessage = iso18626.TypeReasonForMessageStatusChange
	sup := &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup1"}
	supPeer := &ill_db.Peer{
		Name:   "isil:sup1",
		Vendor: string(dirapi.Alma),
	}
	trCtx := createTransactionContext(event, sup, supPeer, common.BrokerModeTransparent)
	msgTarget := messageTarget{
		status:            iso18626.TypeStatusWillSupply,
		brokerInfoMessage: true,
		supplier:          sup,
		peer:              supPeer,
	}

	message := createSupplyingAgencyMessage(trCtx, &msgTarget).SupplyingAgencyMessage
	if assert.NotNil(t, message.DeliveryInfo) {
		assert.True(t, message.DeliveryInfo.DateSent.IsZero())
	}
	assert.Equal(t, iso18626.TypeStatusWillSupply, message.StatusInfo.Status)
}

func TestBuildSupplyingAgencyMessage_NoIncomingMessage(t *testing.T) {
	event := createSupplyingAgencyMessageEvent(true)
	event.EventData.IncomingMessage = nil
	sup := &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup1"}
	supPeer := &ill_db.Peer{
		Name:   "isil:sup1",
		Vendor: string(dirapi.Alma),
	}
	trCtx := createTransactionContext(event, sup, supPeer, common.BrokerModeTransparent)
	msgTarget := messageTarget{
		status:            iso18626.TypeStatusLoaned,
		brokerInfoMessage: true,
		supplier:          sup,
		peer:              supPeer,
	}
	message := createSupplyingAgencyMessage(trCtx, &msgTarget).SupplyingAgencyMessage
	assert.Nil(t, message.DeliveryInfo)
	assert.Equal(t, "sup1", message.Header.SupplyingAgencyId.AgencyIdValue)
	assert.Equal(t, "REQ", message.Header.RequestingAgencyId.AgencyIdValue)
	assert.Equal(t, iso18626.TypeReasonForMessageStatusChange, message.MessageInfo.ReasonForMessage)
	assert.Equal(t, "Vendor: Alma", message.MessageInfo.Note)
	assert.Equal(t, iso18626.TypeStatusLoaned, message.StatusInfo.Status)
	assert.Equal(t, "isil:sup1 (isil:sup1)", message.ReturnInfo.Name)
}

func TestBuildSupplyingAgencyMessage_SkippedNotificationOpaqueUsesTargetSupplierNote(t *testing.T) {
	event := createSupplyingAgencyMessageEvent(true)
	event.EventData.IncomingMessage.SupplyingAgencyMessage.MessageInfo.Note = "already supplied elsewhere"
	selected := &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup2"}
	skipped := &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup1"}
	skippedPeer := &ill_db.Peer{
		Name:   "isil:sup1",
		Vendor: string(dirapi.Alma),
	}
	trCtx := createTransactionContext(event, selected, &ill_db.Peer{Vendor: string(dirapi.Alma)}, common.BrokerModeOpaque)
	msgTarget := messageTarget{
		status:            iso18626.TypeStatusLoaned,
		brokerInfoMessage: false,
		supplier:          skipped,
		peer:              skippedPeer,
	}

	message := createSupplyingAgencyMessage(trCtx, &msgTarget).SupplyingAgencyMessage

	assert.Equal(t, "BROKER", message.Header.SupplyingAgencyId.AgencyIdValue)
	assert.Equal(t, iso18626.TypeReasonForMessageNotification, message.MessageInfo.ReasonForMessage)
	assert.Equal(t, "Supplier: sup1, already supplied elsewhere", message.MessageInfo.Note)
	assert.Equal(t, iso18626.TypeStatusLoaned, message.StatusInfo.Status)
}

func TestBuildSupplyingAgencyMessage_SupplierAndVendorNoteForCrossLinkToAlma(t *testing.T) {
	event := createSupplyingAgencyMessageEvent(true)
	event.EventData.IncomingMessage = nil
	sup := &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup1"}
	supPeer := &ill_db.Peer{
		Name:   "isil:sup1",
		Vendor: string(dirapi.Alma),
	}
	trCtx := createTransactionContext(event, sup, supPeer, common.BrokerModeOpaque)
	trCtx.requester.Vendor = string(dirapi.CrossLink)
	msgTarget := messageTarget{
		status:            iso18626.TypeStatusLoaned,
		brokerInfoMessage: true,
		supplier:          sup,
		peer:              supPeer,
	}

	message := createSupplyingAgencyMessage(trCtx, &msgTarget).SupplyingAgencyMessage
	assert.Equal(t, "Vendor: Alma, Supplier: sup1", message.MessageInfo.Note)
}

func TestBuildSupplyingAgencyMessageUsesRequesterAndSupplierIllConfig(t *testing.T) {
	disabled := false
	separator := " | "
	event := createSupplyingAgencyMessageEvent(true)
	event.EventData.IncomingMessage.SupplyingAgencyMessage.MessageInfo.Note = "original"
	sup := &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup1"}
	supPeer := &ill_db.Peer{
		Name:   "isil:sup1",
		Vendor: string(dirapi.Alma),
		CustomData: dirapi.Entry{IllConfig: &dirapi.IllConfig{
			IncludeReturnInfo: &disabled,
		}},
	}
	trCtx := createTransactionContext(event, sup, supPeer, common.BrokerModeOpaque)
	trCtx.requester.Vendor = string(dirapi.CrossLink)
	trCtx.requester.CustomData.IllConfig = &dirapi.IllConfig{
		IncludeVendorNote:  &disabled,
		NoteFieldSeparator: &separator,
	}
	msgTarget := messageTarget{
		status:            iso18626.TypeStatusLoaned,
		brokerInfoMessage: true,
		supplier:          sup,
		peer:              supPeer,
	}

	message := createSupplyingAgencyMessage(trCtx, &msgTarget).SupplyingAgencyMessage

	assert.Nil(t, message.ReturnInfo)
	assert.Equal(t, "Supplier: sup1 | original", message.MessageInfo.Note)
}

func TestBuildSupplyingAgencyMessage_NoSupplierNoteForCrossLinkToCrossLink(t *testing.T) {
	event := createSupplyingAgencyMessageEvent(true)
	event.EventData.IncomingMessage.SupplyingAgencyMessage.MessageInfo.Note = "Original note"
	sup := &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup1"}
	supPeer := &ill_db.Peer{
		Name:   "isil:sup1",
		Vendor: string(dirapi.CrossLink),
	}
	trCtx := createTransactionContext(event, sup, supPeer, common.BrokerModeOpaque)
	trCtx.requester.Vendor = string(dirapi.CrossLink)
	msgTarget := messageTarget{
		status:            iso18626.TypeStatusLoaned,
		brokerInfoMessage: true,
		supplier:          sup,
		peer:              supPeer,
	}

	message := createSupplyingAgencyMessage(trCtx, &msgTarget).SupplyingAgencyMessage
	assert.Equal(t, "Original note", message.MessageInfo.Note)
}

func TestSendAndUpdateStatus_DontSend(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	event := createSupplyingAgencyMessageEvent(true)
	event.EventData.CustomData = map[string]any{common.DO_NOT_SEND: true}
	trCtx := createTransactionContext(event, nil, nil, common.BrokerModeTransparent)
	client := CreateIso18626Client(new(events.PostgresEventBus), new(MockIllRepositorySkippedSup), *new(prservice.PatronRequestMessageHandler), 1, 0*time.Second)

	status, resData := client.sendAndUpdateStatus(appCtx, trCtx, event.EventData.IncomingMessage)

	assert.Equal(t, events.EventStatusSuccess, status)
	assert.Nil(t, resData.OutgoingMessage)
	doNotSend, ok := resData.CustomData[common.DO_NOT_SEND].(bool)
	assert.True(t, doNotSend)
	assert.True(t, ok)
}

func TestCreateRequestMessage(t *testing.T) {
	sup := &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup1", LocalID: getPgText("id1")}
	supPeer := &ill_db.Peer{
		Name:   "isil:sup1",
		Vendor: string(dirapi.Alma),
	}
	trCtx := createTransactionContext(events.Event{}, sup, supPeer, common.BrokerModeTransparent)

	message, action := createRequestMessage(trCtx)

	assert.Equal(t, iso18626.TypeAction(ill_db.RequestAction), action)
	assert.Equal(t, "sup1", message.Request.Header.SupplyingAgencyId.AgencyIdValue)
	assert.Equal(t, "REQ", message.Request.Header.RequestingAgencyId.AgencyIdValue)
	assert.Equal(t, "id1", message.Request.BibliographicInfo.SupplierUniqueRecordId)
	assert.Equal(t, "#RETURN_TO#\nisil:sup1 (isil:sup1)\n#RT_END#\n", message.Request.SupplierInfo[0].SupplierDescription)
	assert.Equal(t, "Requester (ISIL:REQ)", message.Request.RequestingAgencyInfo.Name)
}

func TestCreateRequestMessageUsesDirectoryInfoFlags(t *testing.T) {
	disabled := false
	sup := &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup1", LocalID: getPgText("id1")}
	supPeer := &ill_db.Peer{
		Name: "isil:sup1",
		CustomData: dirapi.Entry{IllConfig: &dirapi.IllConfig{
			IncludeSupplierInfo: &disabled,
		}},
	}
	trCtx := createTransactionContext(events.Event{}, sup, supPeer, common.BrokerModeTransparent)
	trCtx.requester.CustomData.IllConfig = &dirapi.IllConfig{IncludeRequestingAgencyInfo: &disabled}

	message, _ := createRequestMessage(trCtx)

	assert.Empty(t, message.Request.SupplierInfo)
	assert.Nil(t, message.Request.RequestingAgencyInfo)
}

func TestCreateRequestingAgencyMessage(t *testing.T) {
	sup := &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup1", LocalID: getPgText("id1")}
	supPeer := &ill_db.Peer{
		Name:   "isil:sup1",
		Vendor: string(dirapi.Alma),
	}
	var iMessage = iso18626.NewISO18626Message()
	iMessage.RequestingAgencyMessage = &iso18626.RequestingAgencyMessage{
		Note: "This is note",
	}
	event := events.Event{
		EventData: events.EventData{
			CommonEventData: events.CommonEventData{
				IncomingMessage: iMessage,
			},
		},
	}
	trCtx := createTransactionContext(event, sup, supPeer, common.BrokerModeTransparent)
	trCtx.transaction.LastRequesterAction = getPgText("Received")

	message, action, errorMessage := createRequestingAgencyMessage(trCtx)

	assert.Equal(t, iso18626.TypeActionReceived, action)
	assert.NoError(t, errorMessage)
	assert.Equal(t, "sup1", message.RequestingAgencyMessage.Header.SupplyingAgencyId.AgencyIdValue)
	assert.Equal(t, "REQ", message.RequestingAgencyMessage.Header.RequestingAgencyId.AgencyIdValue)
	assert.Equal(t, iso18626.TypeActionReceived, message.RequestingAgencyMessage.Action)
	assert.Equal(t, "This is note", message.RequestingAgencyMessage.Note)
}

func TestCreateRequestingAgencyMessage_error(t *testing.T) {
	sup := &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup1", LocalID: getPgText("id1")}
	supPeer := &ill_db.Peer{
		Name:   "isil:sup1",
		Vendor: string(dirapi.Alma),
	}
	event := events.Event{}
	trCtx := createTransactionContext(event, sup, supPeer, common.BrokerModeTransparent)
	trCtx.transaction.LastRequesterAction = getPgText("NotFound")

	_, action, errorMessage := createRequestingAgencyMessage(trCtx)

	assert.Equal(t, iso18626.TypeAction(""), action)
	assert.Equal(t, "failed to resolve action for value: NotFound", errorMessage.Error())
}

func TestSendAndUpdateSupplier_DontSend(t *testing.T) {
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)
	event := createSupplyingAgencyMessageEvent(true)
	event.EventData.CustomData = map[string]any{common.DO_NOT_SEND: true}
	sup := &ill_db.LocatedSupplier{SupplierSymbol: "isil:sup1", LocalID: getPgText("id1")}
	supPeer := &ill_db.Peer{
		Name:   "isil:sup1",
		Vendor: string(dirapi.Alma),
	}
	trCtx := createTransactionContext(event, sup, supPeer, common.BrokerModeTransparent)
	client := CreateIso18626Client(new(events.PostgresEventBus), new(MockIllRepositorySkippedSup), *new(prservice.PatronRequestMessageHandler), 1, 0*time.Second)

	status, resData := client.sendAndUpdateSupplier(appCtx, trCtx, event.EventData.IncomingMessage, "Received")

	assert.Equal(t, events.EventStatusSuccess, status)
	assert.Nil(t, resData.OutgoingMessage)
	doNotSend, ok := resData.CustomData[common.DO_NOT_SEND].(bool)
	assert.True(t, doNotSend)
	assert.True(t, ok)
}

func TestBlockUnfilled(t *testing.T) {
	requester := ill_db.Peer{BrokerMode: string(common.BrokerModeTransparent)}
	trCtx := transactionContext{event: events.Event{
		EventData: events.EventData{},
	}, requester: &requester}
	assert.False(t, blockUnfilled(trCtx))

	trCtx.event.EventData.IncomingMessage = iso18626.NewISO18626Message()
	assert.False(t, blockUnfilled(trCtx))

	trCtx.event.EventData.IncomingMessage.SupplyingAgencyMessage = &iso18626.SupplyingAgencyMessage{}
	assert.False(t, blockUnfilled(trCtx))

	messageInfo := iso18626.MessageInfo{
		ReasonForMessage: iso18626.TypeReasonForMessageNotification,
	}
	trCtx.event.EventData.IncomingMessage.SupplyingAgencyMessage.MessageInfo = messageInfo
	trCtx.event.EventData.IncomingMessage.SupplyingAgencyMessage.StatusInfo = iso18626.StatusInfo{
		Status: iso18626.TypeStatusUnfilled,
	}
	assert.False(t, blockUnfilled(trCtx))

	trCtx.event.EventData.IncomingMessage.SupplyingAgencyMessage.StatusInfo.Status = iso18626.TypeStatusLoaned
	assert.False(t, blockUnfilled(trCtx))

	trCtx.event.EventData.IncomingMessage.SupplyingAgencyMessage.StatusInfo.Status = iso18626.TypeStatusUnfilled
	trCtx.event.EventData.IncomingMessage.SupplyingAgencyMessage.MessageInfo = iso18626.MessageInfo{
		ReasonForMessage: iso18626.TypeReasonForMessageStatusChange,
	}
	assert.True(t, blockUnfilled(trCtx))
}

func TestPrependSupplierSymbolNote(t *testing.T) {
	sam := iso18626.SupplyingAgencyMessage{}
	trCtx := transactionContext{}
	prependSupplierSymbolNote(trCtx, nil, &sam)
	assert.Equal(t, "", sam.MessageInfo.Note)

	requester := ill_db.Peer{BrokerMode: string(common.BrokerModeTransparent)}
	trCtx.requester = &requester
	prependSupplierSymbolNote(trCtx, nil, &sam)
	assert.Equal(t, "", sam.MessageInfo.Note)

	requester.BrokerMode = string(common.BrokerModeOpaque)
	prependSupplierSymbolNote(trCtx, nil, &sam)
	assert.Equal(t, "", sam.MessageInfo.Note)

	sam.StatusInfo.Status = iso18626.TypeStatusExpectToSupply
	prependSupplierSymbolNote(trCtx, nil, &sam)
	assert.Equal(t, "", sam.MessageInfo.Note)

	supplier := ill_db.LocatedSupplier{SupplierSymbol: "ISIL:SUP1"}
	target := messageTarget{supplier: &supplier}
	prependSupplierSymbolNote(trCtx, &target, &sam)
	assert.Equal(t, "Supplier: SUP1", sam.MessageInfo.Note)

	sam.MessageInfo.Note = "Original note"
	prependSupplierSymbolNote(trCtx, &target, &sam)
	assert.Equal(t, "Supplier: SUP1, Original note", sam.MessageInfo.Note)

	sam.StatusInfo.Status = iso18626.TypeStatusUnfilled
	sam.MessageInfo.Note = "#special note#"
	prependSupplierSymbolNote(trCtx, &target, &sam)
	assert.Equal(t, "Supplier: SUP1#special note#", sam.MessageInfo.Note)

	supplier.SupplierSymbol = "SUP2"
	sam.MessageInfo.Note = ""
	prependSupplierSymbolNote(trCtx, &target, &sam)
	assert.Equal(t, "Supplier: SUP2", sam.MessageInfo.Note)

	// Supplier attribution is mandatory in opaque mode, including internal CrossLink flows.
	requester.Vendor = string(dirapi.CrossLink)
	sam.MessageInfo.Note = "Original note"
	prependSupplierSymbolNote(trCtx, &target, &sam)
	assert.Equal(t, "Supplier: SUP2, Original note", sam.MessageInfo.Note)
}

func TestHandleIllMessage(t *testing.T) {
	mockPrMessageHandler := prservice.CreatePatronRequestMessageHandler(new(MockPrRepo), new(events.PgEventRepo), new(ill_db.PgIllRepo), new(events.PostgresEventBus))
	appCtx := common.CreateExtCtxWithArgs(context.Background(), nil)

	client := CreateIso18626Client(new(events.PostgresEventBus), new(MockIllRepositorySkippedSup), mockPrMessageHandler, 1, 0*time.Second)
	sam := iso18626.NewISO18626Message()
	sam.SupplyingAgencyMessage = &iso18626.SupplyingAgencyMessage{
		Header: iso18626.Header{
			RequestingAgencyRequestId: "req-1",
		},
	}

	_, err := client.HandleIllMessage(appCtx, nil, sam)
	assert.EqualError(t, err, "peer is nil")

	// To internal peer
	_, err = client.HandleIllMessage(appCtx, &ill_db.Peer{Vendor: string(dirapi.CrossLink)}, sam)
	assert.EqualError(t, err, "searching pr with id=req-1")

	// Internal, case insensitive
	_, err = client.HandleIllMessage(appCtx, &ill_db.Peer{Vendor: "crosslinK"}, sam)
	assert.EqualError(t, err, "searching pr with id=req-1")

	_, err = client.HandleIllMessage(appCtx, &ill_db.Peer{}, sam)
	assert.EqualError(t, err, "Post \"\": unsupported protocol scheme \"\"")
}

type MockPrRepo struct {
	mock.Mock
	pr_db.PgPrRepo
}

func (r *MockPrRepo) GetPatronRequestById(ctx common.ExtendedContext, id string) (pr_db.PatronRequest, error) {
	return pr_db.PatronRequest{}, errors.New("searching pr with id=" + id)
}

func (r *MockPrRepo) GetPatronRequestByIdAndSide(ctx common.ExtendedContext, id string, side pr_db.PatronRequestSide) (pr_db.PatronRequest, error) {
	return pr_db.PatronRequest{}, errors.New("searching pr with id=" + id)
}

func TestGetPeerInfoUsesContactEmail(t *testing.T) {
	contactEmail := "contact@example.org"
	fromEmail := "sender@example.org"
	peer := &ill_db.Peer{CustomData: dirapi.Entry{
		Email:     &contactEmail,
		FromEmail: &fromEmail,
	}}

	_, _, _, electronicAddress := getPeerInfo(peer, "")
	assert.Equal(t, contactEmail, electronicAddress.ElectronicAddressData)
}

func TestCancellationReasonDelivery(t *testing.T) {
	const note = "#CancellationReason: InvalidUser#keep this note"
	ctx := common.CreateExtCtxWithArgs(context.Background(), nil)
	t.Run("external", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var incoming iso18626.ISO18626Message
			if !assert.NoError(t, xml.NewDecoder(r.Body).Decode(&incoming)) {
				return
			}
			assert.Equal(t, "keep this note", incoming.SupplyingAgencyMessage.MessageInfo.Note)
			w.Header().Set("Content-Type", "application/xml")
			assert.NoError(t, xml.NewEncoder(w).Encode(iso18626.NewISO18626Message()))
		}))
		defer server.Close()
		client := CreateIso18626Client(nil, nil, prservice.PatronRequestMessageHandler{}, 1024*1024, 0)
		msg := iso18626.NewISO18626Message()
		msg.SupplyingAgencyMessage = &iso18626.SupplyingAgencyMessage{MessageInfo: iso18626.MessageInfo{ReasonForMessage: iso18626.TypeReasonForMessageCancelResponse, Note: note}, StatusInfo: iso18626.StatusInfo{Status: iso18626.TypeStatusCancelled}}
		_, err := client.HandleIllMessage(ctx, &ill_db.Peer{Url: server.URL, Vendor: string(dirapi.Alma)}, msg)
		assert.NoError(t, err)
		assert.Equal(t, note, msg.SupplyingAgencyMessage.MessageInfo.Note)
	})
	t.Run("local CrossLink", func(t *testing.T) {
		repo := &cancellationDeliveryRepo{}
		bus := &cancellationDeliveryBus{}
		handler := prservice.CreatePatronRequestMessageHandler(repo, nil, nil, bus)
		client := CreateIso18626Client(nil, nil, handler, 1024*1024, 0)
		msg := iso18626.NewISO18626Message()
		msg.SupplyingAgencyMessage = &iso18626.SupplyingAgencyMessage{Header: iso18626.Header{RequestingAgencyRequestId: "pr"}, MessageInfo: iso18626.MessageInfo{ReasonForMessage: iso18626.TypeReasonForMessageCancelResponse, Note: note}, StatusInfo: iso18626.StatusInfo{Status: iso18626.TypeStatusCancelled}}
		response, err := client.HandleIllMessage(ctx, &ill_db.Peer{Vendor: string(dirapi.CrossLink)}, msg)
		assert.NoError(t, err)
		if assert.NotNil(t, response) {
			assert.Equal(t, iso18626.TypeMessageStatusOK, response.SupplyingAgencyMessageConfirmation.ConfirmationHeader.MessageStatus)
		}
		assert.Equal(t, "InvalidUser", repo.saved.CancellationReason.String)
		assert.Equal(t, "keep this note", repo.notification.Note.String)
		assert.Equal(t, note, bus.receivedNote)
		assert.Equal(t, note, msg.SupplyingAgencyMessage.MessageInfo.Note)
	})
}

// Only the storage and task operations used by local cancellation delivery are implemented.
type cancellationDeliveryRepo struct {
	pr_db.PrRepo
	saved        pr_db.PatronRequest
	notification pr_db.Notification
}

func (r *cancellationDeliveryRepo) GetPatronRequestByIdAndSide(_ common.ExtendedContext, id string, side pr_db.PatronRequestSide) (pr_db.PatronRequest, error) {
	return pr_db.PatronRequest{ID: id, Side: side, State: prservice.BorrowerStateCancelPending}, nil
}
func (r *cancellationDeliveryRepo) UpdatePatronRequest(_ common.ExtendedContext, params pr_db.UpdatePatronRequestParams) (pr_db.PatronRequest, error) {
	r.saved = pr_db.PatronRequest(params)
	return r.saved, nil
}
func (r *cancellationDeliveryRepo) SaveNotification(_ common.ExtendedContext, params pr_db.SaveNotificationParams) (pr_db.Notification, error) {
	r.notification = pr_db.Notification(params)
	return r.notification, nil
}

type cancellationDeliveryBus struct {
	events.EventBus
	receivedNote string
}

func (b *cancellationDeliveryBus) CreateTask(_ string, _ events.EventName, data events.EventData, _ events.EventDomain, _ *string, _ events.SignalTarget) (string, error) {
	b.receivedNote = data.IncomingMessage.SupplyingAgencyMessage.MessageInfo.Note
	return "task", nil
}
func (b *cancellationDeliveryBus) ProcessTask(ctx common.ExtendedContext, event events.Event, _ events.SignalTarget, h func(common.ExtendedContext, events.Event) (events.EventStatus, *events.EventResult)) (events.Event, error) {
	event.EventStatus, _ = h(ctx, event)
	return event, nil
}

func TestCreateRequestMessageSelectedItem(t *testing.T) {
	for _, vendor := range []string{string(dirapi.Alma), string(dirapi.CrossLink)} {
		for _, tc := range []struct {
			name string
			item pgtype.Text
			want string
		}{
			{"selected", getPgText("copy-1"), "bib-1"},
			{"empty", getPgText(""), "bib-1"},
			{"absent", pgtype.Text{}, "bib-1"},
		} {
			t.Run(vendor+"/"+tc.name, func(t *testing.T) {
				sup := &ill_db.LocatedSupplier{SupplierSymbol: "ISIL:SUP", LocalID: getPgText("bib-1"), ItemID: tc.item}
				peer := &ill_db.Peer{Name: "supplier", Vendor: vendor}
				ctx := createTransactionContext(events.Event{}, sup, peer, common.BrokerModeTransparent)
				msg, _ := createRequestMessage(ctx)
				assert.Equal(t, tc.want, msg.Request.BibliographicInfo.SupplierUniqueRecordId)
				if tc.item.Valid && tc.item.String != "" {
					if assert.NotEmpty(t, msg.Request.SupplierInfo) {
						assert.Equal(t, tc.item.String, msg.Request.SupplierInfo[0].BibliographicRecordId.BibliographicRecordIdentifier)
					}
				} else {
					for _, info := range msg.Request.SupplierInfo {
						assert.Nil(t, info.BibliographicRecordId)
					}
				}
				assert.Equal(t, "bib-1", sup.LocalID.String)
			})
		}
	}
}

type selectedItemScopeRepo struct {
	mocks.MockIllRepositorySuccess
	scope, url string
}

func (r *selectedItemScopeRepo) GetSelectedSupplierForIllTransaction(common.ExtendedContext, string) (ill_db.LocatedSupplier, error) {
	return ill_db.LocatedSupplier{ID: "selected", SupplierID: "supplier", SupplierSymbol: "ISIL:SUP", ItemID: getPgText("selected-copy"), LocalID: getPgText("bib")}, nil
}
func (r *selectedItemScopeRepo) GetPeerById(_ common.ExtendedContext, id string) (ill_db.Peer, error) {
	return ill_db.Peer{ID: id, Url: r.url, CustomData: dirapi.Entry{LmsConfig: &dirapi.LmsConfig{Address: "https://lms.example/ncip", FromAgency: "broker", RequestItemRequestScopeType: &r.scope}}}, nil
}
func TestSelectedItemBibliographicScopeSentOverISO(t *testing.T) {
	for _, scope := range []string{"Title", "Bibliographic Item"} {
		t.Run(scope, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var message iso18626.ISO18626Message
				if !assert.NoError(t, xml.NewDecoder(r.Body).Decode(&message)) || !assert.NotNil(t, message.Request) {
					return
				}
				assert.Equal(t, "bib", message.Request.BibliographicInfo.SupplierUniqueRecordId)
				if assert.NotEmpty(t, message.Request.SupplierInfo) && assert.NotNil(t, message.Request.SupplierInfo[0].BibliographicRecordId) {
					assert.Equal(t, "selected-copy", message.Request.SupplierInfo[0].BibliographicRecordId.BibliographicRecordIdentifier)
				}
				w.Header().Set("Content-Type", "application/xml")
				assert.NoError(t, xml.NewEncoder(w).Encode(iso18626.NewISO18626Message()))
			}))
			defer server.Close()
			repo := &selectedItemScopeRepo{scope: scope, url: server.URL}
			client := CreateIso18626Client(new(events.PostgresEventBus), repo, *new(prservice.PatronRequestMessageHandler), 1<<20, 0)
			ctx := common.CreateExtCtxWithArgs(context.Background(), nil)
			status, result := client.createAndSendRequestOrRequestingAgencyMessage(ctx, events.Event{IllTransactionID: pgtype.Text{String: "ill", Valid: true}})
			assert.Equal(t, events.EventStatusSuccess, status)
			assert.Nil(t, result.EventError)
			assert.NotNil(t, result.OutgoingMessage)
			assert.Equal(t, int32(1), calls.Load())
		})
	}
}

func TestSelectedSupplierPolicyReadinessBeforeExpectToSupply(t *testing.T) {
	for _, ready := range []bool{false, true} {
		supplier := &ill_db.LocatedSupplier{LocalSupplier: true, HoldingsPolicyResolved: pgtype.Bool{Valid: true, Bool: ready}}
		peer := &ill_db.Peer{CustomData: dirapi.Entry{HoldingsPolicy: &dirapi.HoldingsPolicy{}}}
		target, err := handleSelectedSupplier(transactionContext{selectedSupplier: supplier, selectedSupplierPeer: peer})
		if ready {
			assert.NoError(t, err)
			if assert.NotNil(t, target) {
				assert.Equal(t, iso18626.TypeStatusExpectToSupply, target.status)
			}
		} else {
			assert.ErrorContains(t, err, "unresolved")
			assert.Nil(t, target)
		}
	}
}

func TestRequestItemMappingClearsStaleSupplierCopy(t *testing.T) {
	old := &iso18626.BibliographicRecordId{BibliographicRecordIdentifier: "old-copy"}
	sup := &ill_db.LocatedSupplier{SupplierSymbol: "ISIL:SUP", LocalID: getPgText("bib"), ItemID: getPgText("new-copy"), CallNumber: getPgText("QA 76")}
	ctx := createTransactionContext(events.Event{}, sup, &ill_db.Peer{}, common.BrokerModeTransparent)
	// Each entry names a supplier, so both are kept once their stale copies are cleared.
	firstCode := &iso18626.TypeAgencyId{AgencyIdType: iso18626.TypeSchemeValuePair{Text: "ISIL"}, AgencyIdValue: "FIRST"}
	secondCode := &iso18626.TypeAgencyId{AgencyIdType: iso18626.TypeSchemeValuePair{Text: "ISIL"}, AgencyIdValue: "SECOND"}
	ctx.transaction.IllTransactionData.SupplierInfo = []iso18626.SupplierInfo{{SupplierCode: firstCode, BibliographicRecordId: old, CallNumber: "old call"}, {SupplierCode: secondCode, BibliographicRecordId: old, CallNumber: "other call"}}
	message, _ := createRequestMessage(ctx)
	assert.Equal(t, "new-copy", message.Request.SupplierInfo[0].BibliographicRecordId.BibliographicRecordIdentifier)
	assert.Equal(t, "QA 76", message.Request.SupplierInfo[0].CallNumber)
	assert.Empty(t, message.Request.SupplierInfo[1].CallNumber)
	assert.Equal(t, "old call", ctx.transaction.IllTransactionData.SupplierInfo[0].CallNumber)
	assert.Nil(t, message.Request.SupplierInfo[1].BibliographicRecordId)
	assert.Equal(t, "old-copy", ctx.transaction.IllTransactionData.SupplierInfo[0].BibliographicRecordId.BibliographicRecordIdentifier)
	sup.ItemID = pgtype.Text{}
	message, _ = createRequestMessage(ctx)
	for _, info := range message.Request.SupplierInfo {
		assert.Nil(t, info.BibliographicRecordId)
	}
	assert.Equal(t, "QA 76", message.Request.SupplierInfo[0].CallNumber)
	assert.Empty(t, message.Request.SupplierInfo[1].CallNumber)
	assert.Equal(t, "bib", message.Request.BibliographicInfo.SupplierUniqueRecordId)
}

func TestCreateRequestMessageSendsLocationWithoutItem(t *testing.T) {
	first := &ill_db.LocatedSupplier{SupplierSymbol: "ISIL:SUP1", LocalID: getPgText("bib"), CallNumber: getPgText("QA 76"),
		Location: getPgText("MAIN"), ShelvingLocation: getPgText("Stacks")}
	ctx := createTransactionContext(events.Event{}, first, &ill_db.Peer{}, common.BrokerModeTransparent)
	ctx.transaction.IllTransactionData.SupplierInfo = []iso18626.SupplierInfo{{SummaryHoldings: "requester holdings", CallNumber: "requester call"}}
	message, _ := createRequestMessage(ctx)
	if assert.Len(t, message.Request.SupplierInfo, 1) {
		info := message.Request.SupplierInfo[0]
		assert.Equal(t, "QA 76", info.CallNumber)
		assert.Equal(t, "Location: MAIN | Shelving: Stacks", info.SummaryHoldings)
		assert.Nil(t, info.BibliographicRecordId)
		// The requester's entry held only values that are cleared, so the supplier's details are added.
		if assert.NotNil(t, info.SupplierCode) {
			assert.Equal(t, "SUP1", info.SupplierCode.AgencyIdValue)
		}
	}
	assert.Equal(t, "requester holdings", ctx.transaction.IllTransactionData.SupplierInfo[0].SummaryHoldings)
	assert.Equal(t, "requester call", ctx.transaction.IllTransactionData.SupplierInfo[0].CallNumber)

	ctx.selectedSupplier = &ill_db.LocatedSupplier{SupplierSymbol: "ISIL:SUP2", LocalID: getPgText("bib")}
	message, _ = createRequestMessage(ctx)
	if assert.Len(t, message.Request.SupplierInfo, 1) {
		info := message.Request.SupplierInfo[0]
		assert.Empty(t, info.CallNumber)
		assert.Empty(t, info.SummaryHoldings)
		assert.Nil(t, info.BibliographicRecordId)
	}

	ctx.transaction.IllTransactionData.SupplierInfo = nil
	ctx.selectedSupplier = &ill_db.LocatedSupplier{SupplierSymbol: "ISIL:SUP3", LocalID: getPgText("bib"), ShelvingLocation: getPgText("Stacks")}
	message, _ = createRequestMessage(ctx)
	if assert.Len(t, message.Request.SupplierInfo, 1) {
		assert.Equal(t, "Shelving: Stacks", message.Request.SupplierInfo[0].SummaryHoldings)
	}

	ctx.selectedSupplier = &ill_db.LocatedSupplier{SupplierSymbol: "ISIL:SUP4", LocalID: getPgText("bib")}
	message, _ = createRequestMessage(ctx)
	for _, info := range message.Request.SupplierInfo {
		assert.Empty(t, info.CallNumber)
		assert.Empty(t, info.SummaryHoldings)
	}
}
