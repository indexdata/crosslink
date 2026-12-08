package test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestIso18626PeerMigrationMovesEndpointsIntoIllConfig(t *testing.T) {
	ctx := context.Background()
	tx, err := dbpool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()

	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(ctx, query, args...)
		require.NoError(t, err)
	}
	// Build a real pre-031 schema without changing the integration suite's tables.
	exec("CREATE SCHEMA iso18626_peer_migration_test; SET LOCAL search_path TO iso18626_peer_migration_test")
	apply := func(version int) {
		t.Helper()
		paths, err := filepath.Glob(fmt.Sprintf("../migrations/%03d_*.up.sql", version))
		require.NoError(t, err)
		require.Len(t, paths, 1)
		data, err := os.ReadFile(paths[0])
		require.NoError(t, err)
		exec(string(data))
	}
	for version := 1; version <= 30; version++ {
		apply(version)
	}

	type endpoint struct{ name, typ, address string }
	entry := func(name, entryType string, parent *uuid.UUID, vendor *string, configs string, endpoints ...endpoint) uuid.UUID {
		t.Helper()
		id := uuid.New()
		exec("INSERT INTO entries (id, name, type, parent, vendor, configs) VALUES ($1, $2, $3, $4, $5, $6)",
			id, name, entryType, parent, vendor, configs)
		for _, ep := range endpoints {
			exec("INSERT INTO service_endpoints (entry, name, type, address) VALUES ($1, $2, $3, $4)", id, ep.name, ep.typ, ep.address)
		}
		return id
	}
	reshare := "ReShare"
	alma := "Alma"
	crossLink := "CrossLink"

	// The broker took the last ISO18626 endpoint in (type, name, address) order.
	several := entry("several", "Institution", nil, &reshare, `{}`,
		endpoint{"b", "ISO18626", "https://b/iso"},
		endpoint{"a", "ISO18626", "https://a/iso"},
		endpoint{"z", "ISO18626", ""},
		endpoint{"stats", "RS_STATS", "https://stats"},
	)
	// A stored URL wins, so its endpoint and vendor are dropped.
	stored := entry("stored", "Institution", nil, &alma, `{"illConfig":{"iso18626Url":"https://stored/iso"}}`,
		endpoint{"iso", "ISO18626", "https://endpoint/iso"},
	)
	// Without a URL the broker ignored a stored iso18626Vendor and used the
	// top-level vendor, here unset, so the stale value goes.
	staleVendor := entry("stale vendor", "Institution", nil, nil, `{"illConfig":{"iso18626Vendor":"Alma","maxRequestsPerPatron":3}}`,
		endpoint{"iso", "ISO18626", "https://stale/iso"},
	)
	// Branches inherit their institution's peer.
	branch := entry("branch", "Branch", &several, &alma, `{"illConfig":{"isPickupLocation":true}}`,
		endpoint{"iso", "ISO18626", "https://branch/iso"},
	)
	noPeer := entry("no peer", "Institution", nil, nil, `{}`,
		endpoint{"ncip", "NCIP", "https://ncip"},
	)
	// With no URL and no vendor the broker ignored a stored iso18626Vendor.
	staleNoPeer := entry("stale no peer", "Institution", nil, nil, `{"illConfig":{"iso18626Vendor":"Alma","maxRequestsPerPatron":4}}`)
	// Without a URL the vendor alone identifies a peer the broker hosts.
	hosted := entry("hosted", "Institution", nil, &crossLink, `{"illConfig":{"iso18626Vendor":"Alma","maxRequestsPerPatron":2}}`)
	hostedBranch := entry("hosted branch", "Branch", &hosted, &crossLink, `{}`)

	apply(31)

	configs := func(id uuid.UUID) string {
		t.Helper()
		var value string
		require.NoError(t, tx.QueryRow(ctx, "SELECT configs::text FROM entries WHERE id = $1", id).Scan(&value))
		return value
	}
	require.JSONEq(t, `{"illConfig":{"iso18626Url":"https://b/iso","iso18626Vendor":"ReShare"}}`, configs(several))
	require.JSONEq(t, `{"illConfig":{"iso18626Url":"https://stored/iso"}}`, configs(stored))
	require.JSONEq(t, `{"illConfig":{"iso18626Url":"https://stale/iso","maxRequestsPerPatron":3}}`, configs(staleVendor))
	require.JSONEq(t, `{"illConfig":{"isPickupLocation":true}}`, configs(branch))
	require.JSONEq(t, `{}`, configs(noPeer))
	require.JSONEq(t, `{"illConfig":{"maxRequestsPerPatron":4}}`, configs(staleNoPeer))
	require.JSONEq(t, `{"illConfig":{"iso18626Vendor":"CrossLink","maxRequestsPerPatron":2}}`, configs(hosted))
	require.JSONEq(t, `{}`, configs(hostedBranch))

	var remaining int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables
		WHERE table_schema = 'iso18626_peer_migration_test' AND table_name = 'service_endpoints'`).Scan(&remaining))
	require.Zero(t, remaining, "service_endpoints is dropped")
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'iso18626_peer_migration_test' AND table_name = 'entries' AND column_name = 'vendor'`).Scan(&remaining))
	require.Zero(t, remaining, "entries.vendor is dropped")
}
