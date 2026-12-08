package test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/indexdata/crosslink/iso18626"
	"github.com/stretchr/testify/require"
)

func TestExportLendingPickupLocation(t *testing.T) {
	source, err := os.ReadFile("../../../migration/export-crosslink-open-patron-requests.sql")
	require.NoError(t, err)
	_, projection, found := strings.Cut(string(source), "'requestedDeliveryInfo', ")
	require.True(t, found, "requested delivery info projection must exist")
	projection, _, found = strings.Cut(projection, ",\n            'patronInfo',")
	require.True(t, found, "requested delivery info projection end must exist")
	query := `SELECT jsonb_strip_nulls(jsonb_build_object('requestedDeliveryInfo', ` + projection + `))
		FROM (SELECT $1::text AS import_side, $2::text AS pr_pref_service_point) AS request`

	for _, tc := range []struct {
		name, side string
		pickup     *string
		want       []iso18626.RequestedDeliveryInfo
	}{
		{"lending pickup location", "lending", new("  Lonsdale Public Library  "), []iso18626.RequestedDeliveryInfo{{
			Address: &iso18626.Address{PhysicalAddress: &iso18626.PhysicalAddress{Line1: "Lonsdale Public Library"}},
		}}},
		{"lending blank pickup location", "lending", new("   "), nil},
		{"lending missing pickup location", "lending", nil, nil},
		{"borrowing pickup location", "borrowing", new("Lonsdale Public Library"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var request iso18626.Request
			require.NoError(t, importTestPool.QueryRow(context.Background(), query, tc.side, tc.pickup).Scan(&request))
			require.Equal(t, tc.want, request.RequestedDeliveryInfo)
		})
	}
}
