package common

import (
	"testing"

	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/stretchr/testify/require"
)

func TestDirectoryShippingAddressUsesFirstShippingAddressWithComponents(t *testing.T) {
	for _, tc := range []struct {
		name       string
		components *[]dirapi.AddressComponent
		want       iso18626.PhysicalAddress
	}{
		{
			name: "later addresses cannot overwrite or supplement fields",
			components: &[]dirapi.AddressComponent{
				{Type: "Thoroughfare", Value: "First Street"},
				{Type: "Locality", Value: "First City"},
				{Type: "AdministrativeArea", Value: "First Region"},
				{Type: "CountryCode", Value: "DK"},
			},
			want: iso18626.PhysicalAddress{
				Line1: "First Street", Locality: "First City",
				Region:  &iso18626.TypeSchemeValuePair{Text: "First Region"},
				Country: &iso18626.TypeSchemeValuePair{Text: "DK"},
			},
		},
		{
			name: "nil components skip to the next shipping address",
			want: iso18626.PhysicalAddress{Line1: "Second Street", PostalCode: "12345"},
		},
		{name: "empty components stop selection", components: &[]dirapi.AddressComponent{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := dirapi.Entry{Addresses: &[]dirapi.Address{
				{Type: "Billing", AddressComponents: &[]dirapi.AddressComponent{{Type: "Thoroughfare", Value: "Billing Street"}}},
				{Type: "Shipping", AddressComponents: tc.components},
				{Type: "Shipping", AddressComponents: &[]dirapi.AddressComponent{
					{Type: "Thoroughfare", Value: "Second Street"},
					{Type: "PostalCode", Value: "12345"},
				}},
			}}
			require.Equal(t, tc.want, DirectoryShippingAddress(entry))
		})
	}
}

func TestDirectoryShippingAddressCountry(t *testing.T) {
	for _, tc := range []struct {
		name       string
		components []dirapi.AddressComponent
		want       *iso18626.TypeSchemeValuePair
	}{
		{name: "code", components: []dirapi.AddressComponent{{Type: "CountryCode", Value: "DK"}}, want: &iso18626.TypeSchemeValuePair{Text: "DK"}},
		{name: "name without code", components: []dirapi.AddressComponent{{Type: "Country", Value: "Denmark"}}, want: &iso18626.TypeSchemeValuePair{Text: "Denmark"}},
		{
			name: "code wins over name",
			components: []dirapi.AddressComponent{
				{Type: "Country", Value: "Denmark"},
				{Type: "CountryCode", Value: "DK"},
			},
			want: &iso18626.TypeSchemeValuePair{Text: "DK"},
		},
		{name: "empty code falls back to name", components: []dirapi.AddressComponent{{Type: "CountryCode"}, {Type: "Country", Value: "Denmark"}}, want: &iso18626.TypeSchemeValuePair{Text: "Denmark"}},
		{name: "padded lowercase code is normalized", components: []dirapi.AddressComponent{{Type: "CountryCode", Value: " dk "}, {Type: "Country", Value: "Denmark"}}, want: &iso18626.TypeSchemeValuePair{Text: "DK"}},
		{name: "alpha-3 code", components: []dirapi.AddressComponent{{Type: "CountryCode", Value: " aus "}, {Type: "Country", Value: "Australia"}}, want: &iso18626.TypeSchemeValuePair{Text: "AUS"}},
		{name: "subdivision code is reduced to its country", components: []dirapi.AddressComponent{{Type: "CountryCode", Value: " gb-eng "}, {Type: "Country", Value: "England"}}, want: &iso18626.TypeSchemeValuePair{Text: "GB"}},
		{name: "invalid code yields to name", components: []dirapi.AddressComponent{{Type: "CountryCode", Value: "generic"}, {Type: "Country", Value: "Denmark"}}, want: &iso18626.TypeSchemeValuePair{Text: "Denmark"}},
		{name: "plugin name without country name is ignored", components: []dirapi.AddressComponent{{Type: "CountryCode", Value: "generic"}}},
		{name: "country name in code without country name is ignored", components: []dirapi.AddressComponent{{Type: "CountryCode", Value: " Denmark "}}},
		{name: "unknown code yields to name", components: []dirapi.AddressComponent{{Type: "CountryCode", Value: "nil"}, {Type: "Country", Value: "Denmark"}}, want: &iso18626.TypeSchemeValuePair{Text: "Denmark"}},
		{name: "unknown alpha-3 code yields to name", components: []dirapi.AddressComponent{{Type: "CountryCode", Value: "ENG"}, {Type: "Country", Value: "England"}}, want: &iso18626.TypeSchemeValuePair{Text: "England"}},
		{name: "private-use code yields to name", components: []dirapi.AddressComponent{{Type: "CountryCode", Value: "XX"}, {Type: "Country", Value: "Denmark"}}, want: &iso18626.TypeSchemeValuePair{Text: "Denmark"}},
		{name: "non-country region code yields to name", components: []dirapi.AddressComponent{{Type: "CountryCode", Value: "EU"}, {Type: "Country", Value: "Denmark"}}, want: &iso18626.TypeSchemeValuePair{Text: "Denmark"}},
		{name: "subdivision of an unknown country is ignored", components: []dirapi.AddressComponent{{Type: "CountryCode", Value: "XX-ENG"}}},
		{name: "unknown code without name is ignored", components: []dirapi.AddressComponent{{Type: "CountryCode", Value: "NIL"}}},
		{name: "malformed subdivision code is ignored", components: []dirapi.AddressComponent{{Type: "CountryCode", Value: "GB-"}}},
		{name: "blank name is ignored", components: []dirapi.AddressComponent{{Type: "Country", Value: " "}}},
		{name: "neither", components: []dirapi.AddressComponent{{Type: "Thoroughfare", Value: "Street"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := dirapi.Entry{Addresses: &[]dirapi.Address{{Type: "Shipping", AddressComponents: &tc.components}}}
			require.Equal(t, tc.want, DirectoryShippingAddress(entry).Country)
		})
	}
}

func TestDirectoryShippingAddressIgnoresTypesWithoutISO18626Field(t *testing.T) {
	entry := dirapi.Entry{Addresses: &[]dirapi.Address{{Type: "Shipping", AddressComponents: &[]dirapi.AddressComponent{
		{Seq: 0, Type: "Department", Value: "ILL Office"},
		{Seq: 1, Type: "Premise", Value: "Main Building"},
		{Seq: 2, Type: "Thoroughfare", Value: "Main Street"},
		{Seq: 3, Type: "PostalCodeOrTown", Value: "Oxford"},
		{Seq: 7, Type: "PostBox", Value: "PO Box 1"},
		{Seq: 8, Type: "PostOffice", Value: "Central"},
		{Seq: 10, Type: "Other", Value: "Loading dock"},
	}}}}
	require.Equal(t, iso18626.PhysicalAddress{Line1: "Main Street"}, DirectoryShippingAddress(entry))
}

func TestDirectoryPickAddressText(t *testing.T) {
	shipping := dirapi.Address{Type: "Shipping", AddressComponents: &[]dirapi.AddressComponent{
		{Type: "Thoroughfare", Value: "1 Dock Road"},
		{Type: "Locality", Value: "Portsmouth"},
		{Type: "CountryCode", Value: "gb"},
	}}
	def := dirapi.Address{Type: "Default", AddressComponents: &[]dirapi.AddressComponent{
		{Type: "Thoroughfare", Value: "2 High Street"},
		{Type: "PostalCode", Value: "OX1 1AA"},
	}}
	emptyDefault := dirapi.Address{Type: "Default", AddressComponents: &[]dirapi.AddressComponent{}}
	billing := dirapi.Address{Type: "Billing", AddressComponents: &[]dirapi.AddressComponent{{Type: "Thoroughfare", Value: "3 Bill Lane"}}}
	for _, tc := range []struct {
		name      string
		addresses *[]dirapi.Address
		want      string
	}{
		{name: "no addresses"},
		{name: "shipping before default", addresses: &[]dirapi.Address{def, shipping}, want: "1 Dock Road, Portsmouth, GB"},
		{name: "default without shipping", addresses: &[]dirapi.Address{billing, def}, want: "2 High Street, OX1 1AA"},
		{name: "shipping with empty components", addresses: &[]dirapi.Address{
			{Type: "Shipping", AddressComponents: &[]dirapi.AddressComponent{}}, def,
		}, want: "2 High Street, OX1 1AA"},
		{name: "shipping with nil components", addresses: &[]dirapi.Address{{Type: "Shipping"}, def}, want: "2 High Street, OX1 1AA"},
		{name: "shipping with only unmapped components", addresses: &[]dirapi.Address{
			{Type: "Shipping", AddressComponents: &[]dirapi.AddressComponent{{Type: "Department", Value: "ILL Office"}}}, def,
		}, want: "2 High Street, OX1 1AA"},
		{name: "later default after an empty one", addresses: &[]dirapi.Address{emptyDefault, def}, want: "2 High Street, OX1 1AA"},
		{name: "billing only", addresses: &[]dirapi.Address{billing}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, DirectoryPickAddressText(dirapi.Entry{Addresses: tc.addresses}))
		})
	}
}

func TestFormatPhysicalAddress_Full(t *testing.T) {
	a := &iso18626.PhysicalAddress{
		Line1:      "1 Main St",
		Line2:      "Floor 2",
		Locality:   "Springfield",
		PostalCode: "12345",
		Region:     &iso18626.TypeSchemeValuePair{Text: "IL"},
		Country:    &iso18626.TypeSchemeValuePair{Text: "US"},
	}
	require.Equal(t, "1 Main St, Floor 2, Springfield, 12345, IL, US", FormatPhysicalAddress(a))
}

func TestFormatPhysicalAddress_Partial(t *testing.T) {
	// Only Line1 and Locality — Region/Country nil, Line2/PostalCode empty
	a := &iso18626.PhysicalAddress{
		Line1:    "42 Book Rd",
		Locality: "Shelbyville",
	}
	require.Equal(t, "42 Book Rd, Shelbyville", FormatPhysicalAddress(a))
}

func TestFormatPhysicalAddress_EmptyRegionText(t *testing.T) {
	// Region present but empty Text — should be skipped
	a := &iso18626.PhysicalAddress{
		Line1:   "1 St",
		Region:  &iso18626.TypeSchemeValuePair{Text: ""},
		Country: &iso18626.TypeSchemeValuePair{Text: ""},
	}
	require.Equal(t, "1 St", FormatPhysicalAddress(a))
}

func TestFormatPhysicalAddress_Empty(t *testing.T) {
	require.Empty(t, FormatPhysicalAddress(&iso18626.PhysicalAddress{}))
}
