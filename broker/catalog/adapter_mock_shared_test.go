package catalog

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMockLookupSharedEmptyIdentifierIsMissingLookupParameters(t *testing.T) {
	for _, identifier := range []string{"", "a;"} {
		_, err := (&MockLookupShared{}).Lookup(LookupParams{Identifier: identifier})
		assert.ErrorIs(t, err, ErrMissingLookupParameters, "identifier %q", identifier)
		assert.EqualError(t, err, "missing lookup parameter: identifier")
	}
}
