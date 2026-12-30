package common

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSummaryHoldingsRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name, location, shelving, text string
	}{
		{"both", "MAIN", "Stacks", "Location: MAIN | Shelving: Stacks"},
		{"location only", "MAIN", "", "Location: MAIN"},
		{"shelving only", "", "Stacks", "Shelving: Stacks"},
		{"neither", "", "", ""},
		{"case and inner spaces kept", "Main Library", "Floor 2", "Location: Main Library | Shelving: Floor 2"},
		{"pipe without spaces kept", "A|B", "C", "Location: A|B | Shelving: C"},
		{"location ending with a pipe", "A |", "Stacks", "Location: A | | Shelving: Stacks"},
		{"location starting with a pipe", "| A", "Stacks", "Location: | A | Shelving: Stacks"},
		{"shelving starting with a pipe", "MAIN", "| B", "Location: MAIN | Shelving: | B"},
		{"lone pipe", "|", "", "Location: |"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := FormatSummaryHoldings(tc.location, tc.shelving)
			assert.Equal(t, tc.text, text)
			location, shelving := ParseSummaryHoldings(text)
			assert.Equal(t, tc.location, location)
			assert.Equal(t, tc.shelving, shelving)
		})
	}
}

func TestFormatSummaryHoldingsLeavesOutSeparator(t *testing.T) {
	for _, tc := range []struct {
		name, location, shelving, text, readLocation, readShelving string
	}{
		{"location contains separator", "A | B", "Stacks", "Shelving: Stacks", "", "Stacks"},
		{"shelving contains separator", "MAIN", "X | Y", "Location: MAIN", "MAIN", ""},
		{"both contain separator", "A | B", "X | Y", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := FormatSummaryHoldings(tc.location, tc.shelving)
			assert.Equal(t, tc.text, text)
			location, shelving := ParseSummaryHoldings(text)
			assert.Equal(t, tc.readLocation, location)
			assert.Equal(t, tc.readShelving, shelving)
		})
	}
}

func TestSummaryHoldingsTrimsValues(t *testing.T) {
	assert.Equal(t, "Location: MAIN | Shelving: Stacks", FormatSummaryHoldings(" MAIN ", " Stacks "))

	location, shelving := ParseSummaryHoldings("Location:  MAIN  | Shelving:  Stacks ")
	assert.Equal(t, "MAIN", location)
	assert.Equal(t, "Stacks", shelving)
}

func TestParseSummaryHoldingsIgnoresOtherText(t *testing.T) {
	for _, text := range []string{
		"",
		"v.1-10 (1990-1999)",
		"MAIN",
		"Location:",
		"Location: ",
		"location: MAIN",
		" Location: MAIN",
		"Shelving: Stacks | Location: MAIN",
		"Location: MAIN | Stacks",
		"Location: MAIN | Shelving: Stacks | Shelving: Other",
		"Location: MAIN | Shelving: ",
	} {
		location, shelving := ParseSummaryHoldings(text)
		assert.Empty(t, location, text)
		assert.Empty(t, shelving, text)
	}
}
