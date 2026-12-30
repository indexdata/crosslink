package common

import (
	"strings"

	"golang.org/x/text/language"

	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/indexdata/crosslink/iso18626"
)

// DirectoryShippingAddress converts the first Shipping address with non-nil AddressComponents to ISO18626.
// An empty component list returns an empty address; later addresses are ignored.
// The country is the CountryCode component, trimmed and upper-cased, when it is a recognized ISO 3166-1
// alpha-2 or alpha-3 country code, or an ISO 3166-2 subdivision code such as GB-ENG, which is reduced to
// its country. Otherwise it is the free-text Country component. Any other CountryCode value, such as the
// legacy plugin name "generic" or a placeholder such as "nil", is not a country and is ignored.
// Component types without an ISO18626 field are ignored.
func DirectoryShippingAddress(entry dirapi.Entry) iso18626.PhysicalAddress {
	if entry.Addresses != nil {
		for _, addr := range *entry.Addresses {
			if addr.Type == dirapi.AddressTypeShipping && addr.AddressComponents != nil {
				return directoryPhysicalAddress(*addr.AddressComponents)
			}
		}
	}
	return iso18626.PhysicalAddress{}
}

// DirectoryPickAddressText returns the first non-empty Shipping address on one line,
// falling back to the first non-empty Default address. It skips addresses that
// format to an empty string and returns "" if none remain.
func DirectoryPickAddressText(entry dirapi.Entry) string {
	if entry.Addresses == nil {
		return ""
	}
	for _, addrType := range []dirapi.AddressType{dirapi.AddressTypeShipping, dirapi.AddressTypeDefault} {
		for _, addr := range *entry.Addresses {
			if addr.Type != addrType || addr.AddressComponents == nil {
				continue
			}
			address := directoryPhysicalAddress(*addr.AddressComponents)
			if text := FormatPhysicalAddress(&address); text != "" {
				return text
			}
		}
	}
	return ""
}

// directoryPhysicalAddress applies the component mapping documented in DirectoryShippingAddress.
func directoryPhysicalAddress(components []dirapi.AddressComponent) iso18626.PhysicalAddress {
	address := iso18626.PhysicalAddress{}
	var countryCode, countryName string
	for _, comp := range components {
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
			if code, ok := isoCountryCode(comp.Value); ok {
				countryCode = code
			}
		case dirapi.AddressComponentTypeCountry:
			countryName = strings.TrimSpace(comp.Value)
		}
	}
	for _, country := range []string{countryCode, countryName} {
		if country != "" {
			address.Country = &iso18626.TypeSchemeValuePair{
				Text: country,
			}
			break
		}
	}
	return address
}

// FormatPhysicalAddress joins the address's non-empty fields with ", ", in the order line 1, line 2,
// locality, postal code, region and country.
func FormatPhysicalAddress(a *iso18626.PhysicalAddress) string {
	parts := []string{}
	if a.Line1 != "" {
		parts = append(parts, a.Line1)
	}
	if a.Line2 != "" {
		parts = append(parts, a.Line2)
	}
	if a.Locality != "" {
		parts = append(parts, a.Locality)
	}
	if a.PostalCode != "" {
		parts = append(parts, a.PostalCode)
	}
	if a.Region != nil && a.Region.Text != "" {
		parts = append(parts, a.Region.Text)
	}
	if a.Country != nil && a.Country.Text != "" {
		parts = append(parts, a.Country.Text)
	}
	return strings.Join(parts, ", ")
}

// isoCountryCode returns the upper-cased ISO 3166-1 country code in value, which may be padded. It
// accepts an alpha-2 or alpha-3 code, or an ISO 3166-2 subdivision code (an alpha-2 code, a hyphen and
// one to three letters or digits), which it reduces to its alpha-2 country. The code must name a
// country in the CLDR region data of golang.org/x/text; unknown, private-use (such as XX or ZZ) and
// non-country region codes (such as EU) are rejected. The code is returned in the form given, so an
// alpha-3 code stays alpha-3.
func isoCountryCode(value string) (string, bool) {
	value = strings.TrimSpace(value)
	if country, subdivision, found := strings.Cut(value, "-"); found {
		if len(country) != 2 || len(subdivision) < 1 || len(subdivision) > 3 || !isAlphanumeric(subdivision) {
			return "", false
		}
		value = country
	}
	if len(value) < 2 || len(value) > 3 || !isLetters(value) {
		return "", false
	}
	region, err := language.ParseRegion(value)
	if err != nil || !region.IsCountry() || region.IsPrivateUse() {
		return "", false
	}
	return strings.ToUpper(value), true
}

// isAlphanumeric reports whether value holds only ASCII letters and digits.
func isAlphanumeric(value string) bool {
	for _, r := range value {
		if (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

// isLetters reports whether value holds only ASCII letters.
func isLetters(value string) bool {
	for _, r := range value {
		if (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') {
			return false
		}
	}
	return true
}
