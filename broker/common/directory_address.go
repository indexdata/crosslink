package common

import (
	"strings"

	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/indexdata/crosslink/iso18626"
)

// DirectoryShippingAddress converts the first Shipping address with non-nil AddressComponents to ISO18626.
// An empty component list returns an empty address; later addresses are ignored.
// The country is the CountryCode component, trimmed and upper-cased, when it is an ISO 3166-1 alpha-2 code.
// Otherwise it is the free-text Country component, or failing that the unvalidated CountryCode value.
// Component types without an ISO18626 field are ignored.
func DirectoryShippingAddress(entry dirapi.Entry) iso18626.PhysicalAddress {
	address := iso18626.PhysicalAddress{}
	if entry.Addresses != nil {
		for _, addr := range *entry.Addresses {
			if addr.Type != dirapi.AddressTypeShipping || addr.AddressComponents == nil {
				continue
			}
			var countryCode, countryName, otherCountryCode string
			for _, comp := range *addr.AddressComponents {
				switch comp.Type {
				case dirapi.AddressComponentTypeThoroughfare:
					address.Line1 = comp.Value
				case dirapi.AddressComponentTypeLocality:
					address.Locality = comp.Value
				case dirapi.AddressComponentTypeAdministrativeArea:
					address.Region = &iso18626.TypeSchemeValuePair{
						Text: comp.Value,
					}
				case dirapi.AddressComponentTypePostalCode:
					address.PostalCode = comp.Value
				case dirapi.AddressComponentTypeCountryCode:
					value := strings.TrimSpace(comp.Value)
					if isAlpha2(value) {
						countryCode = strings.ToUpper(value)
					} else {
						otherCountryCode = value
					}
				case dirapi.AddressComponentTypeCountry:
					countryName = strings.TrimSpace(comp.Value)
				}
			}
			for _, country := range []string{countryCode, countryName, otherCountryCode} {
				if country != "" {
					address.Country = &iso18626.TypeSchemeValuePair{
						Text: country,
					}
					break
				}
			}
			return address
		}
	}
	return address
}

// isAlpha2 reports whether value has the shape of an ISO 3166-1 alpha-2 code.
func isAlpha2(value string) bool {
	if len(value) != 2 {
		return false
	}
	for _, r := range value {
		if (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') {
			return false
		}
	}
	return true
}
