package api

import (
	"testing"
	"time"

	"github.com/google/uuid"
	openapi_types "github.com/oapi-codegen/runtime/types"
	"github.com/stretchr/testify/require"

	"github.com/indexdata/crosslink/directory/policy"
)

func testClosure(reason, start string) Closure {
	id := uuid.New()
	date, err := time.Parse(time.DateOnly, start)
	if err != nil {
		panic(err)
	}
	return Closure{Id: &id, Reason: reason, StartDate: openapi_types.Date{Time: date}, EndDate: openapi_types.Date{Time: date}}
}

func closureNames(closures *[]Closure) []string {
	if closures == nil {
		return nil
	}
	names := make([]string, len(*closures))
	for i, closure := range *closures {
		names[i] = closure.Reason
	}
	return names
}

// TestResolveClosuresDoesNotSortSharedSlices checks that sorting a resolved
// list never reorders an ancestor's closures, which every entry on a page
// that shares the ancestor reads.
func TestResolveClosuresDoesNotSortSharedSlices(t *testing.T) {
	chain := []policy.Level{{Type: policy.TypeBranch}, {Type: policy.TypeInstitution}}
	shared := []Closure{testClosure("later", "2025-02-01"), testClosure("earlier", "2025-01-01")}

	hide := policy.Field{Root: policy.TypeConsortium, Lists: policy.ListsHide}
	resolved, err := resolveClosures(hide, chain, [][]Closure{nil, shared})
	require.NoError(t, err)
	require.Equal(t, []string{"earlier", "later"}, closureNames(resolved))
	require.Equal(t, "later", shared[0].Reason, "the ancestor's slice is left as stored")

	merge := policy.Field{Root: policy.TypeConsortium, Lists: policy.ListsMerge}
	resolved, err = resolveClosures(merge, chain, [][]Closure{{testClosure("own", "2024-12-01")}, shared})
	require.NoError(t, err)
	require.Equal(t, []string{"own", "earlier", "later"}, closureNames(resolved))
	require.Equal(t, "later", shared[0].Reason)

	resolved, err = resolveClosures(merge, chain, [][]Closure{{}, nil})
	require.NoError(t, err)
	require.Nil(t, resolved, "an empty result is omitted")
}
