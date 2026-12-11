package common

import "strings"

const (
	summaryHoldingsLocation  = "Location: "
	summaryHoldingsShelving  = "Shelving: "
	summaryHoldingsSeparator = " | "
)

// FormatSummaryHoldings writes a holding's location and shelving location for the ISO18626
// supplierInfo summaryHoldings field, as "Location: <location> | Shelving: <shelving>".
// An empty value is left out with its label, and so is a value that contains " | ",
// which could not be read back. Both values empty, or both left out, give an empty string.
func FormatSummaryHoldings(location, shelvingLocation string) string {
	var parts []string
	if summaryHoldingsValue(location) {
		parts = append(parts, summaryHoldingsLocation+location)
	}
	if summaryHoldingsValue(shelvingLocation) {
		parts = append(parts, summaryHoldingsShelving+shelvingLocation)
	}
	return strings.Join(parts, summaryHoldingsSeparator)
}

func summaryHoldingsValue(value string) bool {
	return value != "" && !strings.Contains(value, summaryHoldingsSeparator)
}

// ParseSummaryHoldings reads text written by FormatSummaryHoldings. It returns empty
// strings for text in any other form.
//
// The location ends at the separator together with the shelving label, not at the
// separator alone, so a value that starts or ends with "|" is read back whole.
func ParseSummaryHoldings(text string) (location, shelvingLocation string) {
	rest, hasLocation := strings.CutPrefix(text, summaryHoldingsLocation)
	if !hasLocation {
		shelving, ok := strings.CutPrefix(text, summaryHoldingsShelving)
		if !ok || !summaryHoldingsValue(shelving) {
			return "", ""
		}
		return "", shelving
	}
	location, shelvingLocation, hasShelving := strings.Cut(rest, summaryHoldingsSeparator+summaryHoldingsShelving)
	if !summaryHoldingsValue(location) || hasShelving && !summaryHoldingsValue(shelvingLocation) {
		return "", ""
	}
	return location, shelvingLocation
}
