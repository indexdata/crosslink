package pr_db

import (
	"testing"

	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
)

func TestPatronRequestForSlipReturnInfo(t *testing.T) {
	stored := &iso18626.ReturnInfo{Name: "Stored"}
	view := PatronRequestSearchView{
		Side:           SideLending,
		SupplierSymbol: pgtype.Text{String: "ISIL:SUP", Valid: true},
		SupplierName:   pgtype.Text{String: "Main", Valid: true},
		SupplierAddresses: []dirapi.Address{{Type: dirapi.AddressTypeShipping, AddressComponents: &[]dirapi.AddressComponent{
			{Type: dirapi.AddressComponentTypeThoroughfare, Value: "1 Main Street"},
		}}},
	}

	filled := PatronRequestForSlip(view).IllResponse.ReturnInfo
	if assert.NotNil(t, filled) {
		assert.Equal(t, "Main (ISIL:SUP)", filled.Name)
		assert.Equal(t, "1 Main Street", filled.PhysicalAddress.Line1)
	}

	shipped := view
	shipped.IllResponse.ReturnInfo = stored
	assert.Equal(t, stored, PatronRequestForSlip(shipped).IllResponse.ReturnInfo)

	for serviceType, wantFilled := range map[iso18626.TypeServiceType]bool{
		iso18626.TypeServiceTypeLoan:       true,
		iso18626.TypeServiceTypeCopyOrLoan: true,
		iso18626.TypeServiceTypeCopy:       false,
	} {
		typed := view
		typed.IllRequest.ServiceInfo = &iso18626.ServiceInfo{ServiceType: serviceType}
		assert.Equal(t, wantFilled, PatronRequestForSlip(typed).IllResponse.ReturnInfo != nil, serviceType)
	}

	borrowing := view
	borrowing.Side = SideBorrowing
	assert.Nil(t, PatronRequestForSlip(borrowing).IllResponse.ReturnInfo)
}

func TestLoanReturnInfo(t *testing.T) {
	address := func(typ dirapi.AddressType, line string) dirapi.Address {
		components := []dirapi.AddressComponent{}
		if line != "" {
			components = append(components, dirapi.AddressComponent{Type: dirapi.AddressComponentTypeThoroughfare, Value: line})
		}
		return dirapi.Address{Type: typ, AddressComponents: &components}
	}
	main := []dirapi.Address{address(dirapi.AddressTypeShipping, "1 Main Street")}
	for _, tc := range []struct {
		name          string
		pickName      string
		pickAddresses []dirapi.Address
		supAddresses  []dirapi.Address
		wantName      string
		wantLine1     string
	}{
		{"pick location with a Shipping address", "North", []dirapi.Address{address(dirapi.AddressTypeShipping, "2 Dock Road")}, main, "North", "2 Dock Road"},
		{"pick location with only a Default address", "North", []dirapi.Address{address(dirapi.AddressTypeDefault, "2 Dock Road")}, main, "Main (ISIL:SUP)", "1 Main Street"},
		{"pick location with an empty Shipping address", "North", []dirapi.Address{address(dirapi.AddressTypeShipping, "")}, main, "Main (ISIL:SUP)", "1 Main Street"},
		{"unnamed pick location", "", []dirapi.Address{address(dirapi.AddressTypeShipping, "2 Dock Road")}, main, "Main (ISIL:SUP)", "1 Main Street"},
		{"no pick location", "", nil, main, "Main (ISIL:SUP)", "1 Main Street"},
		{"no address anywhere", "North", nil, nil, "Main (ISIL:SUP)", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := PatronRequestSearchView{
				SupplierPickLocationName:      pgtype.Text{String: tc.pickName, Valid: tc.pickName != ""},
				SupplierPickLocationAddresses: tc.pickAddresses,
				SupplierName:                  pgtype.Text{String: "Main", Valid: true},
				SupplierAddresses:             tc.supAddresses,
				SupplierSymbol:                pgtype.Text{String: "ISIL:SUP", Valid: true},
			}
			assert.Equal(t, &iso18626.ReturnInfo{
				ReturnAgencyId:  &iso18626.TypeAgencyId{AgencyIdType: iso18626.TypeSchemeValuePair{Text: "ISIL"}, AgencyIdValue: "SUP"},
				Name:            tc.wantName,
				PhysicalAddress: &iso18626.PhysicalAddress{Line1: tc.wantLine1},
			}, view.LoanReturnInfo())
		})
	}
}
