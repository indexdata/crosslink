package common

import "strings"

const (
	summaryHoldingsLocation  = "Location: "
	summaryHoldingsShelving  = "Shelving: "
	summaryHoldingsSeparator = " | "
)

// FormatSummaryHoldings encodes location and shelf for ISO 18626 summaryHoldings.
// It trims both values and skips empty values and those containing " | ".
func FormatSummaryHoldings(location, shelvingLocation string) string {
	location, shelvingLocation = strings.TrimSpace(location), strings.TrimSpace(shelvingLocation)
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

// ParseSummaryHoldings reads and trims the tagged location and shelf.
// It returns two empty strings for unrecognized text.
func ParseSummaryHoldings(text string) (location, shelvingLocation string) {
	rest, hasLocation := strings.CutPrefix(text, summaryHoldingsLocation)
	if !hasLocation {
		shelving, ok := strings.CutPrefix(text, summaryHoldingsShelving)
		if !ok || !summaryHoldingsValue(shelving) {
			return "", ""
		}
		return "", strings.TrimSpace(shelving)
	}
	// Match the label too so a trailing pipe stays part of the location.
	location, shelvingLocation, hasShelving := strings.Cut(rest, summaryHoldingsSeparator+summaryHoldingsShelving)
	if !summaryHoldingsValue(location) || hasShelving && !summaryHoldingsValue(shelvingLocation) {
		return "", ""
	}
	return strings.TrimSpace(location), strings.TrimSpace(shelvingLocation)
}
