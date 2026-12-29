package test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWorkflowAutomationSettingsInheritance(t *testing.T) {
	tree := setupInheritanceTree(t)
	institution := entryPath(tree.institution)
	branch := entryPath(tree.branch)
	assertSettings := func(path string, retry, cancellation any) {
		t.Helper()
		config := getEntryJSON(t, path, systemHeaders)["illConfig"].(map[string]any)
		require.Equal(t, retry, config["autoAcceptRetry"])
		require.Equal(t, cancellation, config["autoAcceptCancellation"])
	}

	assertSettings(institution, nil, nil)
	patchEntry(t, "/entries/by-id/"+fixtureConsortium, `{"illConfig":{"autoAcceptRetry":true,"autoAcceptCancellation":true}}`)
	assertSettings(institution, true, true)
	assertSettings(branch, true, true)

	patchEntry(t, institution, `{"illConfig":{"autoAcceptRetry":false,"autoAcceptCancellation":false}}`)
	assertSettings(institution, false, false)
	assertSettings(branch, false, false)
	patchEntry(t, institution, `{"illConfig":{"autoAcceptCancellation":null}}`)
	assertSettings(institution, false, true)
	assertSettings(branch, false, true)

	for _, patch := range []string{
		`{"illConfig":{"autoAcceptRetry":"false"}}`,
		`{"illConfig":{"autoAcceptCancellation":1}}`,
	} {
		response, body := jsonReq(t, http.MethodPatch, institution, patch, consortialHeaders)
		require.Equal(t, http.StatusBadRequest, response.StatusCode, body)
	}
	assertSettings(institution, false, true)
}

func TestImportWorkflowAutomationSettings(t *testing.T) {
	resetImportState(t)
	key := symbolObject("ISIL", "WORKFLOW")
	record := entryImportRecord(key, "Workflow settings", nil, "Institution")
	config := map[string]any{
		"iso18626Url": nil, "iso18626Vendor": nil,
		"includeRequestingAgencyInfo": nil, "includeSupplierInfo": nil, "includeReturnInfo": nil,
		"includeVendorNote": nil, "useOfferedCosts": nil, "noteFieldSeparator": nil,
		"supplierPatronPattern": nil, "duplicateCheckWindowHours": nil,
		"autoAcceptRetry": true, "autoAcceptCancellation": false,
	}
	record["data"].(map[string]any)["illConfig"] = config
	_, result := importRequest(t, []any{record}, "", standardHeaders)
	require.Empty(t, result.Errors)
	path := "/entries/by-id/" + importEntryUUID(key).String() + "?resolve-inherit=false"
	entry := getEntryJSON(t, path, systemHeaders)
	require.Equal(t, map[string]any{"autoAcceptRetry": true, "autoAcceptCancellation": false}, entry["illConfig"])
}
