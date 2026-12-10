package test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestDirectoryExportAddresses(t *testing.T) {
	// Execute the exporter's actual address projection against minimal legacy
	// tables, then import its output to check the contract.
	source, err := os.ReadFile("../../migration/export-crosslink-directory.sql")
	require.NoError(t, err)
	_, projection, found := strings.Cut(string(source), "SELECT jsonb_agg(address_record")
	require.True(t, found)
	projection, _, found = strings.Cut(projection, ") AS addresses ON true")
	require.True(t, found)
	query := `WITH
		entry AS (SELECT $1::uuid AS entry_id),
		address AS (SELECT 'address-1'::text AS addr_id, $1::uuid AS owner_id, $2::text AS addr_label, $3::text AS addr_country_code),
		address_line AS (
			SELECT * FROM jsonb_to_recordset($4::jsonb)
				AS line(al_id text, owner_id text, al_seq integer, al_type_rv_fk integer, al_value text)
		),
		refdata_value AS (SELECT * FROM jsonb_to_recordset($5::jsonb) AS rdv(rdv_id integer, rdv_value text))
		SELECT addresses.items FROM entry LEFT JOIN LATERAL (SELECT jsonb_agg(address_record` + projection + ") AS addresses ON true"

	type line struct {
		Type  string
		Seq   int
		Value string
	}
	type component struct {
		Seq   int    `json:"seq"`
		Type  string `json:"type"`
		Value string `json:"value"`
	}
	resetImportState(t)
	consortium := symbolObject("ISIL", "CON")
	response, result := importRequest(t, []any{entryImportRecord(consortium, "Consortium", nil, "Consortium")}, "", standardHeaders)
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Empty(t, result.Errors)
	for i, tc := range []struct {
		name        string
		label       string
		countryCode string
		lines       []line
		wantType    string
		want        []component
	}{
		{
			name: "north america plugin", label: "shipping", countryCode: "US",
			lines: []line{
				{"premise", 0, "Mann Library"}, {"thoroughfare", 1, "237 Mann Dr"}, {"locality", 2, "Ithaca"},
				{"administrativearea", 3, "NY"}, {"postalcode", 4, "14853"}, {"country", 5, "United States"},
			},
			wantType: "Shipping",
			want: []component{
				{0, "Premise", "Mann Library"}, {1, "Thoroughfare", "237 Mann Dr"}, {2, "Locality", "Ithaca"},
				{3, "AdministrativeArea", "NY"}, {4, "PostalCode", "14853"}, {5, "Country", "United States"},
				{6, "CountryCode", "US"},
			},
		},
		{
			name: "british isles subdivision", label: "Main library", countryCode: "gb-eng",
			lines:    []line{{"Premise", 0, "Bodleian"}, {" PostalCodeOrTown ", 2, "Oxford"}},
			wantType: "Other",
			want:     []component{{0, "Premise", "Bodleian"}, {2, "PostalCodeOrTown", "Oxford"}, {3, "CountryCode", "GB"}},
		},
		{
			name: "generic plugin", label: "Default", countryCode: "generic",
			lines: []line{
				{"department", 0, "ILL Office"}, {"postbox", 7, "PO Box 1"}, {"postoffice", 8, "Main"},
				{"country", 9, "Denmark"},
			},
			wantType: "Default",
			want: []component{
				{0, "Department", "ILL Office"}, {7, "PostBox", "PO Box 1"}, {8, "PostOffice", "Main"},
				{9, "Country", "Denmark"},
			},
		},
		{
			name: "unknown line type and padded lowercase code", label: "billing", countryCode: " de ",
			lines:    []line{{"floor", 1, "3rd floor"}},
			wantType: "Billing",
			want:     []component{{1, "Other", "3rd floor"}, {2, "CountryCode", "DE"}},
		},
		{
			name: "existing country code line", label: "other", countryCode: "US",
			lines:    []line{{"countrycode", 4, "DK"}},
			wantType: "Other",
			want:     []component{{4, "CountryCode", "DK"}},
		},
		{
			name: "lowercase country code line", label: "other", countryCode: "US",
			lines:    []line{{"countrycode", 4, " dk "}},
			wantType: "Other",
			want:     []component{{4, "CountryCode", "DK"}},
		},
		{
			name: "country code line holding a name", label: "other", countryCode: "US",
			lines:    []line{{"countrycode", 4, "Denmark"}},
			wantType: "Other",
			want:     []component{{4, "Country", "Denmark"}, {5, "CountryCode", "US"}},
		},
		{
			name: "blank country code line", label: "other", countryCode: "US",
			lines:    []line{{"countrycode", 4, " "}},
			wantType: "Other",
			want:     []component{{4, "CountryCode", " "}, {5, "CountryCode", "US"}},
		},
		{
			name: "no lines", label: "shipping", countryCode: "CA",
			wantType: "Shipping",
			want:     []component{{1, "CountryCode", "CA"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entryID := uuid.New()
			lines := []map[string]any{}
			refdata := []map[string]any{}
			for index, l := range tc.lines {
				lines = append(lines, map[string]any{
					"al_id": fmt.Sprintf("line-%d", index), "owner_id": "address-1", "al_seq": l.Seq,
					"al_type_rv_fk": index, "al_value": l.Value,
				})
				refdata = append(refdata, map[string]any{"rdv_id": index, "rdv_value": l.Type})
			}
			linesJSON, err := json.Marshal(lines)
			require.NoError(t, err)
			refdataJSON, err := json.Marshal(refdata)
			require.NoError(t, err)

			var exported []byte
			require.NoError(t, dbpool.QueryRow(context.Background(), query, entryID, tc.label, tc.countryCode,
				string(linesJSON), string(refdataJSON)).Scan(&exported))
			var addresses []struct {
				Type       string      `json:"type"`
				Components []component `json:"addressComponents"`
			}
			require.NoError(t, json.Unmarshal(exported, &addresses))
			require.Len(t, addresses, 1)
			require.Equal(t, tc.wantType, addresses[0].Type)
			require.Equal(t, tc.want, addresses[0].Components)

			var importedAddresses []any
			require.NoError(t, json.Unmarshal(exported, &importedAddresses))
			key := symbolObject("ISIL", fmt.Sprintf("ADDRESS%d", i))
			record := entryImportRecord(key, tc.name, consortium, "Institution")
			record["data"].(map[string]any)["addresses"] = importedAddresses
			response, result := importRequest(t, []any{record}, "", standardHeaders)
			require.Equal(t, http.StatusOK, response.StatusCode)
			require.Empty(t, result.Errors)
			id := importedEntryID(t, "ISIL", key["symbol"].(string))
			var stored []component
			rows, err := dbpool.Query(context.Background(), `SELECT c.seq, c.type, c.value FROM address_components c
				JOIN addresses a ON a.id = c.address WHERE a.entry = $1 ORDER BY c.seq`, id)
			require.NoError(t, err)
			defer rows.Close()
			for rows.Next() {
				var c component
				require.NoError(t, rows.Scan(&c.Seq, &c.Type, &c.Value))
				stored = append(stored, c)
			}
			require.NoError(t, rows.Err())
			require.Equal(t, tc.want, stored)
		})
	}
}
