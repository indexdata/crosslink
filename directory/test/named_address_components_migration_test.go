package test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const namedAddressComponentsVersion = 32

func TestNamedAddressComponentsMigration(t *testing.T) {
	ctx := context.Background()
	tx, err := dbpool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()

	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(ctx, query, args...)
		require.NoError(t, err)
	}
	readMigration := func(version int, direction string) string {
		t.Helper()
		paths, err := filepath.Glob(fmt.Sprintf("../migrations/%03d_*.%s.sql", version, direction))
		require.NoError(t, err)
		require.Len(t, paths, 1)
		data, err := os.ReadFile(paths[0])
		require.NoError(t, err)
		return string(data)
	}
	type component struct {
		Seq   int32
		Type  string
		Value string
	}
	readComponents := func(address uuid.UUID) []component {
		t.Helper()
		rows, err := tx.Query(ctx, "SELECT seq, type, value FROM address_components WHERE address = $1 ORDER BY seq", address)
		require.NoError(t, err)
		defer rows.Close()
		var result []component
		for rows.Next() {
			var c component
			require.NoError(t, rows.Scan(&c.Seq, &c.Type, &c.Value))
			result = append(result, c)
		}
		require.NoError(t, rows.Err())
		return result
	}

	exec("CREATE SCHEMA named_address_components_migration_test; SET LOCAL search_path TO named_address_components_migration_test")
	// Apply every earlier migration, whatever versions precede this one.
	earlier, err := filepath.Glob("../migrations/*.up.sql")
	require.NoError(t, err)
	sort.Strings(earlier)
	for _, path := range earlier {
		if filepath.Base(path) >= fmt.Sprintf("%03d_", namedAddressComponentsVersion) {
			break
		}
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		exec(string(data))
	}
	entry := uuid.New()
	exec("INSERT INTO entries (id, name, type) VALUES ($1, 'Address migration test', 'Institution')", entry)

	cases := []struct {
		name    string
		before  []component
		up      []component
		down    []component // nil when the down migration leaves the up result unchanged
		address uuid.UUID
	}{
		{
			name: "UI layout with a country name",
			before: []component{
				{0, "Other", "ILL Office"}, {1, "Other", "Main Building"}, {2, "Thoroughfare", "Njalsgade 76"},
				{3, "Other", "2300 København S"}, {4, "Locality", "København"}, {5, "AdministrativeArea", "Hovedstaden"},
				{6, "PostalCode", "2300"}, {7, "Other", "PO Box 1"}, {8, "Other", "Central"}, {9, "CountryCode", "Denmark"},
			},
			up: []component{
				{0, "Department", "ILL Office"}, {1, "Premise", "Main Building"}, {2, "Thoroughfare", "Njalsgade 76"},
				{3, "PostalCodeOrTown", "2300 København S"}, {4, "Locality", "København"}, {5, "AdministrativeArea", "Hovedstaden"},
				{6, "PostalCode", "2300"}, {7, "PostBox", "PO Box 1"}, {8, "PostOffice", "Central"}, {9, "Country", "Denmark"},
			},
			down: []component{
				{0, "Other", "ILL Office"}, {1, "Other", "Main Building"}, {2, "Thoroughfare", "Njalsgade 76"},
				{3, "Other", "2300 København S"}, {4, "Locality", "København"}, {5, "AdministrativeArea", "Hovedstaden"},
				{6, "PostalCode", "2300"}, {7, "Other", "PO Box 1"}, {8, "Other", "Central"}, {9, "CountryCode", "Denmark"},
			},
		},
		{
			name:   "UI layout with a padded lowercase code",
			before: []component{{2, "Thoroughfare", "Main Street"}, {9, "CountryCode", " us "}},
			up:     []component{{2, "Thoroughfare", "Main Street"}, {9, "CountryCode", "US"}},
		},
		{
			name:   "UI layout with a blank code",
			before: []component{{0, "Other", "ILL Office"}, {9, "CountryCode", " "}},
			up:     []component{{0, "Department", "ILL Office"}, {9, "CountryCode", " "}},
			down:   []component{{0, "Other", "ILL Office"}, {9, "CountryCode", " "}},
		},
		{
			// The earlier export kept legacy plugin positions and typed
			// unnamed lines as Other.
			name: "earlier export of a North America address",
			before: []component{
				{0, "Other", "Mann Library"}, {1, "Thoroughfare", "237 Mann Dr"}, {2, "Locality", "Ithaca"},
				{3, "AdministrativeArea", "NY"}, {4, "PostalCode", "14853"}, {5, "Other", "United States"},
				{6, "CountryCode", "US"},
			},
			up: []component{
				{0, "Other", "Mann Library"}, {1, "Thoroughfare", "237 Mann Dr"}, {2, "Locality", "Ithaca"},
				{3, "AdministrativeArea", "NY"}, {4, "PostalCode", "14853"}, {5, "Other", "United States"},
				{6, "CountryCode", "US"},
			},
		},
		{
			name: "earlier export of a generic address",
			before: []component{
				{0, "Other", "ILL Office"}, {2, "Thoroughfare", "Njalsgade 76"}, {9, "Other", "Denmark"},
				{10, "CountryCode", "generic"},
			},
			up: []component{
				{0, "Other", "ILL Office"}, {2, "Thoroughfare", "Njalsgade 76"}, {9, "Other", "Denmark"},
				{10, "CountryCode", "generic"},
			},
		},
		{
			name:   "UI address carrying an unrecognised Other",
			before: []component{{0, "Other", "ILL Office"}, {2, "Thoroughfare", "Main Street"}, {5, "Other", "Loading dock"}},
			up:     []component{{0, "Other", "ILL Office"}, {2, "Thoroughfare", "Main Street"}, {5, "Other", "Loading dock"}},
		},
		{
			// Written by the current UI: the code is kept, so the name
			// becomes Other on the way down rather than a second code.
			name:   "country name beside a code",
			before: []component{{2, "Thoroughfare", "Main Street"}, {9, "Country", "Denmark"}, {10, "CountryCode", "DK"}},
			up:     []component{{2, "Thoroughfare", "Main Street"}, {9, "Country", "Denmark"}, {10, "CountryCode", "DK"}},
			down:   []component{{2, "Thoroughfare", "Main Street"}, {9, "Other", "Denmark"}, {10, "CountryCode", "DK"}},
		},
		{
			name:   "country name without a code",
			before: []component{{1, "Thoroughfare", "Main Street"}, {4, "Country", "Denmark"}},
			up:     []component{{1, "Thoroughfare", "Main Street"}, {4, "Country", "Denmark"}},
			down:   []component{{1, "Thoroughfare", "Main Street"}, {9, "CountryCode", "Denmark"}},
		},
		{
			name:   "lowercase code outside the UI layout",
			before: []component{{1, "Thoroughfare", "Main Street"}, {2, "CountryCode", "dk"}},
			up:     []component{{1, "Thoroughfare", "Main Street"}, {2, "CountryCode", "DK"}},
		},
	}
	for i := range cases {
		cases[i].address = uuid.New()
		exec("INSERT INTO addresses (id, entry, type) VALUES ($1, $2, 'Shipping')", cases[i].address, entry)
		for _, c := range cases[i].before {
			exec("INSERT INTO address_components (address, seq, type, value) VALUES ($1, $2, $3, $4)",
				cases[i].address, c.Seq, c.Type, c.Value)
		}
	}

	exec(readMigration(namedAddressComponentsVersion, "up"))
	for _, tc := range cases {
		require.Equal(t, tc.up, readComponents(tc.address), tc.name+" after up")
	}

	exec(readMigration(namedAddressComponentsVersion, "down"))
	for _, tc := range cases {
		want := tc.down
		if want == nil {
			want = tc.up
		}
		require.Equal(t, want, readComponents(tc.address), tc.name+" after down")
	}
}
