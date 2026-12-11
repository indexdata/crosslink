package storedconfig

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMergeHoldingsParsers checks that selecting a parser repairs a legacy
// two-parser configuration. An omitted or empty selection leaves it invalid.
func TestMergeHoldingsParsers(t *testing.T) {
	stored := json.RawMessage(`{"holdingsFormat":{"marc":{"mainField":"999"},"opac":{}}}`)
	for _, tc := range []struct {
		name, patch, want string
		valid             bool
	}{
		{"omitted parsers", `{}`, string(stored), false},
		{"empty parsers", `{"holdingsFormat":{}}`, string(stored), false},
		{"select a stored parser", `{"holdingsFormat":{"marc":{}}}`, `{"holdingsFormat":{"marc":{"mainField":"999"}}}`, true},
		{"select another parser", `{"holdingsFormat":{"reservoir":{}}}`, `{"holdingsFormat":{"reservoir":{}}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			merged, err := Merge(CatalogConfig, stored, json.RawMessage(tc.patch))
			require.NoError(t, err)
			require.JSONEq(t, tc.want, string(merged))
			if tc.valid {
				require.NoError(t, Check(CatalogConfig, merged))
			} else {
				require.ErrorContains(t, Check(CatalogConfig, merged), "at most one")
			}
		})
	}
}

func TestPickLocationCodes(t *testing.T) {
	for _, tc := range []struct {
		name, codes string
		want        []string
		err         string
	}{
		{"trimmed", `[" MAIN ", "main", "A B\t"]`, []string{"MAIN", "main", "A B"}, ""},
		{"empty list", `[]`, []string{}, ""},
		{"empty code", `["MAIN", "  "]`, nil, "must not contain an empty code"},
		{"repeated code", `["MAIN", "STACKS", "MAIN "]`, nil, `lists code "MAIN" more than once`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			normalized, err := Normalize(LmsConfig, json.RawMessage(`{"pickLocationCodes":`+tc.codes+`}`))
			require.NoError(t, err)
			err = Check(LmsConfig, normalized)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			codes, err := PickLocationCodes(normalized)
			require.NoError(t, err)
			require.Equal(t, tc.want, codes)
		})
	}
}
