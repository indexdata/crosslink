package test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func TestExportItemsAndPickingState(t *testing.T) {
	for _, setting := range []struct {
		name, value, defaultValue string
	}{
		{"explicit Symphony", "symphony", "manual"},
		{"empty override", "", "symphony"},
		{"whitespace override", "   ", " Symphony "},
	} {
		t.Run(setting.name, func(t *testing.T) {
			testExportItemsAndPickingState(t, setting.value, setting.defaultValue)
		})
	}
}

func testExportItemsAndPickingState(t *testing.T, settingValue, settingDefault string) {
	t.Helper()
	source, err := os.ReadFile("../../../migration/export-crosslink-open-patron-requests.sql")
	require.NoError(t, err)

	// Run the production views against a minimal ReShare schema.
	const mapStart = "CREATE TEMP TABLE crosslink_state_map"
	_, setup, found := strings.Cut(string(source), mapStart)
	require.True(t, found, "state mapping setup must exist")
	setup, _, found = strings.Cut(setup, "-- A rota entry's lastStatus")
	require.True(t, found, "state mapping setup end must exist")
	const viewStart = "CREATE TEMP VIEW crosslink_request_ids"
	_, views, found := strings.Cut(string(source), viewStart)
	require.True(t, found, "request export views must exist")
	views, _, found = strings.Cut(views, "DO $skipped$")
	require.True(t, found, "request export views end must exist")
	_, itemsProjection, found := strings.Cut(string(source), "'items', ")
	require.True(t, found, "item export projection must exist")
	itemsProjection, _, found = strings.Cut(itemsProjection, ",\n            'notifications',")
	require.True(t, found, "item export projection end must exist")
	query := "SELECT import_state, " + itemsProjection + `
		FROM crosslink_open_requests AS request WHERE import_patron_request_id = $1`

	ctx := context.Background()
	tx, err := importTestPool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tx.Rollback(ctx)) })
	_, err = tx.Exec(ctx, `
		CREATE TEMP TABLE patron_request (
			pr_id text PRIMARY KEY, pr_is_requester boolean DEFAULT false, pr_hrid text,
			pr_state_fk text, pr_state_model_fk text DEFAULT 'responder', pr_service_type_fk text,
			pr_selected_item_barcode text, pr_needs_attention boolean,
			pr_succeeded_by_fk text, pr_preceded_by_fk text, pr_peer_request_identifier text,
			pr_sup_inst_symbol text, pr_req_inst_symbol text, pr_rota_position integer,
			pr_service_level_fk text, pr_pub_type_fk text, pr_copyright_type_fk text,
			pr_maximum_costs_code_fk text, pr_cost_currency_fk text,
			pr_resolved_sup_inst_symbol_fk text, pr_resolved_pickup_location_fk text,
			pr_pick_location_fk text, pr_pick_shelving_location_fk text,
			pr_patron_email text, pr_local_call_number text, pr_title text,
			pr_external_hold_request_id text, pr_date_created timestamp DEFAULT '2026-01-01'
		);
		CREATE TEMP TABLE request_volume (
			rv_id text PRIMARY KEY, rv_patron_request_fk text, rv_status_fk text,
			rv_item_id text, rv_temporary_item_barcode text, rv_call_number text,
			rv_name text, rv_date_created timestamp
		);
		CREATE TEMP TABLE protocol_audit (
			pa_id text PRIMARY KEY, pa_patron_request text, pa_protocol_type text,
			pa_date_created timestamp, pa_response_body text
		);
		CREATE TEMP TABLE app_setting (st_key text, st_value text, st_default_value text);
		CREATE TEMP TABLE host_lms_location (hll_id text PRIMARY KEY, hll_code text, hll_name text);
		CREATE TEMP TABLE host_lms_shelving_loc (hlsl_id text PRIMARY KEY, hlsl_code text, hlsl_name text);
		CREATE TEMP TABLE status (st_id text PRIMARY KEY, st_code text, st_needs_attention boolean);
		CREATE TEMP TABLE state_model (sm_id text PRIMARY KEY, sm_shortcode text);
		CREATE TEMP TABLE state_model_status (sms_state_model text, sms_state text, sms_is_terminal boolean);
		CREATE TEMP TABLE refdata_value (rdv_id text PRIMARY KEY, rdv_value text);
		CREATE TEMP TABLE crosslink_rota_suppliers (
			prr_patron_request_fk text, prr_rota_position integer, supplier_symbol text
		);
		CREATE TEMP TABLE symbol (sym_id text, sym_authority_fk text, sym_symbol text, sym_owner_fk text);
		CREATE TEMP TABLE naming_authority (na_id text, na_symbol text);
		CREATE TEMP TABLE directory_entry (de_id text, de_parent text);
		CREATE TEMP TABLE directory_entry_tag (directory_entry_tags_id text, tag_id text);
		CREATE TEMP TABLE tag (id text, norm_value text);

		INSERT INTO status (st_id, st_code) VALUES
			('picking', 'RES_AWAIT_PICKING'), ('pull-slip', 'RES_NEW_AWAIT_PULL_SLIP'),
			('error', 'RES_ERROR'), ('received', 'REQ_BORROWING_LIBRARY_RECEIVED'),
			('lending-shipped', 'RES_ITEM_SHIPPED'), ('lending-received', 'RES_ITEM_RETURNED'),
			('lending-overdue', 'RES_OVERDUE');
		INSERT INTO state_model VALUES ('responder', 'Responder');
		INSERT INTO state_model_status SELECT 'responder', st_id, false FROM status;
		INSERT INTO refdata_value VALUES
			('loan', 'Loan'), ('copy-or-loan', 'Copy or Loan'), ('copy', 'Copy'),
			('requested', 'requested_from_the_ils'), ('cancelled', 'ils_request_cancelled');
	`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, "INSERT INTO app_setting VALUES ('host_lms_integration', $1, $2)", settingValue, settingDefault)
	require.NoError(t, err)

	type exportedItem struct {
		ID               string  `json:"id"`
		Barcode          string  `json:"barcode"`
		Title            *string `json:"title"`
		CallNumber       string  `json:"callNumber"`
		Location         string  `json:"location"`
		ShelvingLocation string  `json:"shelvingLocation"`
		LMSRequestID     string  `json:"lmsRequestId"`
		ItemID           string  `json:"itemId"`
	}
	type itemExport struct {
		State string
		Items []exportedItem
	}
	cases := []struct {
		name, state, service string
		barcode              *string
		wantState            string
		wantItems            []exportedItem
	}{
		{"selected barcode", "picking", "loan", new("123456"), "SEARCHING",
			[]exportedItem{{ID: "selected barcode:selected-item", Barcode: "123456", Title: new("Selected item title"), Location: "RUM_RIVER", ShelvingLocation: "NF", LMSRequestID: "hold"}}},
		{"multiple volumes", "picking", "loan", new("first"), "SEARCHING",
			[]exportedItem{
				{ID: "volume-1", Barcode: "first", Title: new("First volume title"), Location: "Northtown", ShelvingLocation: "Audiovisual", LMSRequestID: "hold"},
				{ID: "volume-2", Barcode: "second", Title: new("Multi-volume request title"), Location: "Northtown", ShelvingLocation: "Audiovisual"},
			}},
		{"volume without selected barcode", "picking", "loan", nil, "SEARCHING",
			[]exportedItem{{ID: "volume-3", Barcode: "third", LMSRequestID: "hold"}}},
		{"cancelled selected volume", "picking", "loan", new("cancelled"), "ITEM_PENDING", nil},
		{"no usable barcode", "picking", "loan", new("  "), "ITEM_PENDING", nil},
		{"barcode from current hold", "picking", "loan", new("  "), "SEARCHING",
			[]exportedItem{{ID: "barcode from current hold:selected-item", Barcode: "32085000000001", CallNumber: "CD781.66",
				Location: "Northtown", ShelvingLocation: "Audiovisual", LMSRequestID: "hold"}}},
		{"audit with another hold", "picking", "loan", nil, "ITEM_PENDING", nil},
		{"audit with a problem", "picking", "loan", nil, "ITEM_PENDING", nil},
		{"malformed audit", "picking", "loan", nil, "ITEM_PENDING", nil},
		{"audit with a cancelled barcode", "picking", "loan", nil, "ITEM_PENDING", nil},
		{"copy or loan", "picking", "copy-or-loan", nil, "SEARCHING", nil},
		{"copy", "picking", "copy", nil, "WILL_SUPPLY", nil},
		{"awaiting pull slip", "pull-slip", "loan", nil, "WILL_SUPPLY",
			[]exportedItem{{ID: "awaiting pull slip:selected-item", Barcode: "audit-barcode", Title: new("Pull slip title"), CallNumber: "746.14 KES", LMSRequestID: "hold"}}},
		{"awaiting pull slip without audit", "pull-slip", "loan", nil, "WILL_SUPPLY", nil},
		{"shipped volume with barcode name", "lending-shipped", "loan", nil, "SHIPPED",
			[]exportedItem{{ID: "volume-10", Barcode: "32085034499783", Title: new("Shipped request title"), CallNumber: "DVD FAT"}}},
		{"received volume without title", "lending-received", "loan", nil, "RECEIVED",
			[]exportedItem{{ID: "volume-11", Barcode: "received-barcode"}}},
		{"overdue volume with two barcode titles", "lending-overdue", "loan", nil, "OVERDUE",
			[]exportedItem{{ID: "volume-12", Barcode: "overdue-barcode"}}},
		{"selected barcode with duplicate title", "lending-shipped", "loan", new("selected-barcode"), "SHIPPED",
			[]exportedItem{{ID: "selected barcode with duplicate title:selected-item", Barcode: "selected-barcode", LMSRequestID: "hold"}}},
		{"errored loan with a volume", "error", "loan", nil, "ITEM_PENDING",
			[]exportedItem{{ID: "volume-7", Barcode: "seventh"}}},
		{"borrowed volume", "received", "loan", nil, "RECEIVED",
			[]exportedItem{{ID: "volume-8", Barcode: "temporary", LMSRequestID: "hold", ItemID: "supplier-barcode"}}},
	}
	for _, tc := range cases {
		_, err := tx.Exec(ctx, `INSERT INTO patron_request
			(pr_id, pr_state_fk, pr_service_type_fk, pr_selected_item_barcode, pr_external_hold_request_id)
			VALUES ($1, $2, $3, $4, 'hold')`, tc.name, tc.state, tc.service, tc.barcode)
		require.NoError(t, err)
	}
	_, err = tx.Exec(ctx, `
		UPDATE patron_request SET pr_is_requester = true WHERE pr_id = 'borrowed volume';
		INSERT INTO host_lms_location VALUES ('north', 'NORTHTOWN', 'Northtown'), ('river', 'RUM_RIVER', ' ');
		INSERT INTO host_lms_shelving_loc VALUES ('av', 'AV', 'Audiovisual'), ('nf', 'NF', NULL);
		UPDATE patron_request SET pr_pick_location_fk = 'north', pr_pick_shelving_location_fk = 'av'
		WHERE pr_id IN ('multiple volumes', 'barcode from current hold', 'borrowed volume');
		UPDATE patron_request SET pr_pick_location_fk = 'river', pr_pick_shelving_location_fk = 'nf'
		WHERE pr_id = 'selected barcode';
		INSERT INTO request_volume
		(rv_id, rv_patron_request_fk, rv_item_id, rv_status_fk) VALUES
		('volume-1', 'multiple volumes', 'first', NULL),
		('volume-2', 'multiple volumes', ' second ', NULL),
		('volume-3', 'volume without selected barcode', 'third', 'requested'),
		('volume-4', 'cancelled selected volume', 'cancelled', 'cancelled'),
		('volume-5', 'no usable barcode', '  ', NULL),
		('volume-6', 'selected barcode', '  ', NULL),
		('volume-7', 'errored loan with a volume', 'seventh', NULL),
			('volume-8', 'borrowed volume', 'supplier-barcode', NULL),
		('volume-9', 'audit with a cancelled barcode', '32085000000009', 'cancelled'),
		('volume-10', 'shipped volume with barcode name', '32085034499783', NULL),
		('volume-11', 'received volume without title', 'received-barcode', NULL),
		('volume-12', 'overdue volume with two barcode titles', 'overdue-barcode', NULL);
		UPDATE request_volume SET rv_name = 'First volume title' WHERE rv_id = 'volume-1';
		UPDATE request_volume SET rv_name = '   ' WHERE rv_id = 'volume-2';
		UPDATE request_volume SET rv_name = ' 32085034499783 ', rv_call_number = 'DVD FAT' WHERE rv_id = 'volume-10';
		UPDATE request_volume SET rv_name = rv_item_id WHERE rv_id IN ('volume-11', 'volume-12');
		UPDATE patron_request SET pr_title = title FROM (VALUES
			('multiple volumes', 'Multi-volume request title'),
			('selected barcode', 'Selected item title'),
			('awaiting pull slip', 'Pull slip title'),
			('shipped volume with barcode name', 'Shipped request title'),
			('overdue volume with two barcode titles', 'overdue-barcode'),
			('selected barcode with duplicate title', 'selected-barcode')
		) AS titles(request_id, title) WHERE pr_id = request_id;
		UPDATE request_volume SET rv_temporary_item_barcode = 'temporary' WHERE rv_id = 'volume-8';
		UPDATE patron_request SET pr_local_call_number = 'CD781.66' WHERE pr_id = 'barcode from current hold';
		UPDATE patron_request SET pr_local_call_number = '746.14 KES' WHERE pr_id = 'awaiting pull slip';

		INSERT INTO protocol_audit (pa_id, pa_patron_request, pa_protocol_type, pa_date_created, pa_response_body)
		SELECT audit_id, request_id, 'NCIP', occurred_at::timestamp, format(
		    '<NCIPMessage xmlns="urn:test:ncip"><RequestItemResponse>%s<UniqueRequestId><RequestIdentifierValue>%s</RequestIdentifierValue></UniqueRequestId><UniqueItemId><ItemIdentifierValue>%s</ItemIdentifierValue></UniqueItemId></RequestItemResponse></NCIPMessage>',
		    problem, hold_id, barcode)
		FROM (VALUES
		    ('older', 'barcode from current hold', '2026-01-01', '', 'hold', 'old-barcode'),
		    ('current', 'barcode from current hold', '2026-01-02', '', 'hold', ' 32085000000001 '),
		    ('later', 'barcode from current hold', '2026-01-03', '', 'another-hold', 'wrong-barcode'),
		    ('other', 'audit with another hold', '2026-01-01', '', 'another-hold', 'wrong-barcode'),
		    ('failed', 'audit with a problem', '2026-01-01', '<Problem/>', 'hold', 'failed-barcode'),
		    ('cancelled', 'audit with a cancelled barcode', '2026-01-01', '', 'hold', '32085000000009'),
		    ('selected-precedence', 'selected barcode', '2026-01-01', '', 'hold', 'audit-barcode'),
		    ('volume-precedence', 'volume without selected barcode', '2026-01-01', '', 'hold', 'audit-barcode'),
		    ('pull-slip', 'awaiting pull slip', '2026-01-01', '', 'hold', 'audit-barcode')
		) AS fixture(audit_id, request_id, occurred_at, problem, hold_id, barcode);
		INSERT INTO protocol_audit VALUES
		    ('malformed', 'malformed audit', 'NCIP', '2026-01-01', '<NCIPMessage><RequestItemResponse>');
	`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, mapStart+setup)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, viewStart+strings.ReplaceAll(views, ":'broker'", "'ISIL:BROKER'"))
	require.NoError(t, err)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := tx.Query(ctx, query, tc.name)
			require.NoError(t, err)
			got, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[itemExport])
			require.NoError(t, err, "expected exactly one export row for the request")
			require.Equal(t, tc.wantState, got.State)
			require.ElementsMatch(t, tc.wantItems, got.Items)
		})
	}
}
