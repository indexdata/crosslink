package test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRequesterSourceInheritanceAndPatch(t *testing.T) {
	tree := setupInheritanceTree(t)
	consortiumPath := "/entries/by-id/" + fixtureConsortium
	institutionPath := entryPath(tree.institution)
	branchPath := entryPath(tree.branch)
	patch := func(path, body string) (int, string) {
		t.Helper()
		response, data := jsonReq(t, http.MethodPatch, path, body, consortialHeaders)
		return response.StatusCode, data
	}
	merged := func(path string) any {
		t.Helper()
		return getEntryJSON(t, path, systemHeaders)["illConfig"].(map[string]any)["requesterSource"]
	}
	local := func(path string) any {
		t.Helper()
		return getEntryJSON(t, path+"?resolve-inherit=false", systemHeaders)["illConfig"].(map[string]any)["requesterSource"]
	}

	require.Nil(t, merged(branchPath), "unset everywhere means the default, Patron")

	status, body := patch(consortiumPath, `{"illConfig":{"requesterSource":"Staff"}}`)
	require.Equal(t, http.StatusNoContent, status, body)
	require.Equal(t, "Staff", merged(institutionPath), "institutions inherit the consortium value")
	require.Equal(t, "Staff", merged(branchPath), "branches inherit through their institution")
	require.Nil(t, local(institutionPath))

	status, body = patch(institutionPath, `{"illConfig":{"requesterSource":"Patron"}}`)
	require.Equal(t, http.StatusNoContent, status, body)
	require.Equal(t, "Patron", merged(institutionPath))
	require.Equal(t, "Patron", merged(branchPath))

	status, body = patch(institutionPath, `{"illConfig":{"useOfferedCosts":true}}`)
	require.Equal(t, http.StatusNoContent, status, body)
	require.Equal(t, "Patron", local(institutionPath), "omitting the field keeps the stored value")

	status, body = patch(institutionPath, `{"illConfig":{"requesterSource":null}}`)
	require.Equal(t, http.StatusNoContent, status, body)
	require.Nil(t, local(institutionPath))
	require.Equal(t, "Staff", merged(institutionPath), "null inherits again")

	status, body = patch(branchPath, `{"illConfig":{"requesterSource":"Patron"}}`)
	require.Equal(t, http.StatusBadRequest, status)
	require.JSONEq(t, errorJSON("illConfig.requesterSource is not editable on Branch"), body)

	for _, invalid := range []string{`"staff"`, `"Other"`, `""`, `1`} {
		status, body = patch(institutionPath, `{"illConfig":{"requesterSource":`+invalid+`}}`)
		require.Equal(t, http.StatusBadRequest, status, "%s: %s", invalid, body)
		response, body := jsonReq(t, http.MethodPost, "/entries",
			`{"name":"Invalid source","type":"Institution","parent":"`+fixtureConsortium+`","illConfig":{"requesterSource":`+invalid+`}}`, consortialHeaders)
		require.Equal(t, http.StatusBadRequest, response.StatusCode, "%s: %s", invalid, body)
	}
	require.Nil(t, local(institutionPath), "rejected requests change nothing")

	response, body := jsonReq(t, http.MethodPost, "/entries",
		`{"name":"Staff institution","type":"Institution","parent":"`+fixtureConsortium+`","illConfig":{"requesterSource":"Staff"}}`, consortialHeaders)
	require.Equal(t, http.StatusCreated, response.StatusCode, body)
	var created map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &created))
	require.Equal(t, "Staff", local("/entries/by-id/"+created["id"].(string)))
}

func TestImportRequesterSource(t *testing.T) {
	resetImportState(t)
	key := symbolObject("ISIL", "REQSOURCE")
	record := entryImportRecord(key, "Requester source", nil, "Consortium")
	config := map[string]any{
		"iso18626Url": nil, "iso18626Vendor": nil, "lendersOfLastResort": []any{},
		"includeRequestingAgencyInfo": nil, "includeSupplierInfo": nil, "includeReturnInfo": nil,
		"includeVendorNote": nil, "useOfferedCosts": nil, "noteFieldSeparator": nil,
		"supplierPatronPattern": nil, "duplicateCheckWindowHours": nil,
	}
	record["data"].(map[string]any)["illConfig"] = config
	read := func() map[string]any {
		t.Helper()
		response, body := jsonReq(t, http.MethodGet, "/entries/by-id/"+importEntryUUID(key).String(), "", standardHeaders)
		require.Equal(t, http.StatusOK, response.StatusCode, body)
		var stored map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &stored))
		return stored["illConfig"].(map[string]any)
	}

	config["requesterSource"] = "Staff"
	_, result := importRequest(t, []any{record}, "", standardHeaders)
	require.Empty(t, result.Errors)
	require.Equal(t, "Staff", read()["requesterSource"])

	config["requesterSource"] = "Bogus"
	_, result = importRequest(t, []any{record}, "update", standardHeaders)
	require.EqualValues(t, 1, result.Entries.Failed)
	require.NotEmpty(t, result.Errors)
	require.Equal(t, "Staff", read()["requesterSource"])

	for _, omit := range []bool{false, true} {
		config["requesterSource"] = "Staff"
		_, result = importRequest(t, []any{record}, "update", standardHeaders)
		require.Empty(t, result.Errors)
		require.Equal(t, "Staff", read()["requesterSource"])
		config["requesterSource"] = nil
		if omit {
			delete(config, "requesterSource")
		}
		_, result = importRequest(t, []any{record}, "update", standardHeaders)
		require.Empty(t, result.Errors)
		require.NotContains(t, read(), "requesterSource")
	}
}
