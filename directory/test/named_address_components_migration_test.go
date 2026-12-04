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

const namedAddressComponentsVersion = 31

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
	address := uuid.New()
	exec("INSERT INTO entries (id, name, type) VALUES ($1, 'Address migration test', 'Institution')", entry)
	exec("INSERT INTO addresses (id, entry, type) VALUES ($1, $2, 'Shipping')", address, entry)
	// Components as the Directory UI wrote them before named types existed.
	for _, c := range []component{
		{0, "Other", "a department"},
		{1, "Other", "b premise"},
		{2, "Thoroughfare", "c thoroughfare"},
		{3, "Other", "d postal code or town"},
		{4, "Locality", "e locality"},
		{5, "Other", "f unclassified"},
		{7, "Other", "g post box"},
		{8, "Other", "h post office"},
		{9, "CountryCode", "i Denmark"},
		{10, "CountryCode", "j"},
	} {
		exec("INSERT INTO address_components (address, seq, type, value) VALUES ($1, $2, $3, $4)", address, c.Seq, c.Type, c.Value)
	}
	exec("INSERT INTO address_components (address, seq, type, value) VALUES ($1, 11, 'CountryCode', 'DK')", address)
	exec("INSERT INTO address_components (address, seq, type, value) VALUES ($1, 12, 'CountryCode', ' us ')", address)
	exec("INSERT INTO address_components (address, seq, type, value) VALUES ($1, 13, 'CountryCode', ' ')", address)

	exec(readMigration(namedAddressComponentsVersion, "up"))
	require.Equal(t, []component{
		{0, "Department", "a department"},
		{1, "Premise", "b premise"},
		{2, "Thoroughfare", "c thoroughfare"},
		{3, "PostalCodeOrTown", "d postal code or town"},
		{4, "Locality", "e locality"},
		{5, "Other", "f unclassified"},
		{7, "PostBox", "g post box"},
		{8, "PostOffice", "h post office"},
		{9, "Country", "i Denmark"},
		{10, "Country", "j"},
		{11, "CountryCode", "DK"},
		{12, "CountryCode", "US"},
		{13, "CountryCode", " "},
	}, readComponents(address))

	// Named types written after the migration return to the UI's reserved
	// Other positions on downgrade.
	exec("UPDATE address_components SET seq = 20 WHERE address = $1 AND type = 'Premise'", address)
	exec(readMigration(namedAddressComponentsVersion, "down"))
	require.Equal(t, []component{
		{0, "Other", "a department"},
		{1, "Other", "b premise"},
		{2, "Thoroughfare", "c thoroughfare"},
		{3, "Other", "d postal code or town"},
		{4, "Locality", "e locality"},
		{5, "Other", "f unclassified"},
		{7, "Other", "g post box"},
		{8, "Other", "h post office"},
		{9, "CountryCode", "i Denmark"},
		{10, "CountryCode", "j"},
		{11, "CountryCode", "DK"},
		{12, "CountryCode", "US"},
		{13, "CountryCode", " "},
	}, readComponents(address))
}
