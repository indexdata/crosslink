package test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Closure IDs are ordered differently from their start dates, so that the
// assertions show closures are sorted by date rather than by ID.
const (
	consortiumClosure1  = "71000000-0000-0000-0000-000000000005"
	consortiumClosure2  = "71000000-0000-0000-0000-000000000001"
	institutionClosure3 = "71000000-0000-0000-0000-000000000004"
	institutionClosure4 = "71000000-0000-0000-0000-000000000003"
	branchClosure5      = "71000000-0000-0000-0000-000000000002"
)

// setupClosureTree adds closures to the inheritance tree: C1 and C2 on the
// consortium, C3 and C4 on the institution and C5 on the branch.
func setupClosureTree(t *testing.T) inheritanceTree {
	t.Helper()
	tree := setupInheritanceTree(t)
	// The fixture consortium outlives this test; keep its closures from
	// leaking into other tests' merged reads.
	t.Cleanup(func() { sqlExec(t, `DELETE FROM closures WHERE entry = $1`, fixtureConsortium) })
	insert := func(id string, entry any, start, end, reason string) {
		sqlExec(t, `INSERT INTO closures (id, entry, start_date, end_date, reason) VALUES ($1, $2, $3, $4, $5)`, id, entry, start, end, reason)
	}
	insert(consortiumClosure1, fixtureConsortium, "2025-03-01", "2025-03-05", "C1")
	insert(consortiumClosure2, fixtureConsortium, "2025-07-01", "2025-07-10", "C2")
	insert(institutionClosure3, tree.institution, "2025-01-10", "2025-01-12", "C3")
	insert(institutionClosure4, tree.institution, "2025-05-01", "2025-05-02", "C4")
	insert(branchClosure5, tree.branch, "2025-02-01", "2025-02-03", "C5")
	return tree
}

// closureReasons returns the reasons of an entry's closures in response order,
// checking that each closure names the entry that stores it.
func closureReasons(t *testing.T, entry map[string]any, owners map[string]string) []string {
	t.Helper()
	closures, ok := entry["closures"].([]any)
	if !ok {
		require.NotContains(t, entry, "closures")
		return nil
	}
	reasons := make([]string, 0, len(closures))
	for _, item := range closures {
		closure := item.(map[string]any)
		reason := closure["reason"].(string)
		require.Equal(t, owners[reason], closure["entry"], "closure %s names its owner", reason)
		reasons = append(reasons, reason)
	}
	return reasons
}

func TestClosureInheritance(t *testing.T) {
	tree := setupClosureTree(t)
	owners := map[string]string{
		"C1": fixtureConsortium, "C2": fixtureConsortium,
		"C3": tree.institution.String(), "C4": tree.institution.String(),
		"C5": tree.branch.String(),
	}
	reasons := func(id uuid.UUID, query string) []string {
		t.Helper()
		return closureReasons(t, getEntryJSON(t, entryPath(id)+query, systemHeaders), owners)
	}
	consortium := uuid.MustParse(fixtureConsortium)

	require.Equal(t, []string{"C1", "C2"}, reasons(consortium, ""))
	require.Equal(t, []string{"C3", "C1", "C4", "C2"}, reasons(tree.institution, ""),
		"the institution adds the consortium's closures, sorted by start date")
	require.Equal(t, []string{"C3", "C5", "C1", "C4", "C2"}, reasons(tree.branch, ""),
		"the branch adds its institution's and the consortium's closures")

	require.Equal(t, []string{"C1", "C2"}, reasons(consortium, "?resolve-inherit=false"))
	require.Equal(t, []string{"C3", "C4"}, reasons(tree.institution, "?resolve-inherit=false"), "stored closures are sorted by start date")
	require.Equal(t, []string{"C5"}, reasons(tree.branch, "?resolve-inherit=false"))

	// Every read path returns the same merged closures.
	branch := getEntryJSON(t, entryPath(tree.branch), systemHeaders)
	require.Equal(t, branch["closures"], getEntryJSON(t, "/entries/by-symbol/ISIL:INHERIT-BRANCH", systemHeaders)["closures"])
	cql := url.QueryEscape(fmt.Sprintf(`parent=%s`, tree.institution))
	for _, path := range []string{"/entries?cql=" + cql, "/entries/owned?cql=" + cql} {
		list := getEntryJSON(t, path, map[string]string{"X-Okapi-Tenant": "INHERIT", "X-Okapi-Permissions": `["directory.system.all"]`})
		require.Len(t, list["items"], 1, path)
		require.Equal(t, branch["closures"], list["items"].([]any)[0].(map[string]any)["closures"], path)
	}
	list := getEntryJSON(t, "/entries?resolve-inherit=false&cql="+cql, systemHeaders)
	require.Equal(t, []string{"C5"}, closureReasons(t, list["items"].([]any)[0].(map[string]any), owners))

	// A page holding several entries with shared ancestors merges each one.
	cql = url.QueryEscape(`name="Inherit*"`)
	list = getEntryJSON(t, "/entries?cql="+cql, systemHeaders)
	byName := map[string][]string{}
	for _, item := range list["items"].([]any) {
		entry := item.(map[string]any)
		byName[entry["name"].(string)] = closureReasons(t, entry, owners)
	}
	require.Equal(t, map[string][]string{
		"Inherit institution": {"C3", "C1", "C4", "C2"},
		"Inherit branch":      {"C3", "C5", "C1", "C4", "C2"},
	}, byName)

	// A parent change takes effect on the next read without touching the child.
	sqlExec(t, `DELETE FROM closures WHERE id = $1`, consortiumClosure1)
	require.Equal(t, []string{"C3", "C5", "C4", "C2"}, reasons(tree.branch, ""))
}

func TestClosureInheritanceAcrossTenants(t *testing.T) {
	setupClosureTree(t)
	other := uuid.New()
	sqlExec(t, `INSERT INTO entries (id, name, type, parent, tenant) VALUES ($1, 'Other institution', 'Institution', $2, 'OTHER')`, other, fixtureConsortium)
	owners := map[string]string{"C1": fixtureConsortium, "C2": fixtureConsortium}
	headers := map[string]string{"X-Okapi-Tenant": "OTHER", "X-Okapi-Permissions": `["directory.institution.all"]`}
	require.Equal(t, []string{"C1", "C2"}, closureReasons(t, getEntryJSON(t, entryPath(other), headers), owners),
		"every institution sees the consortium's closures, whatever its tenant")
	require.Nil(t, closureReasons(t, getEntryJSON(t, entryPath(other)+"?resolve-inherit=false", headers), owners))
}

func TestClosureEndpointsIgnoreInheritance(t *testing.T) {
	tree := setupClosureTree(t)
	response, body := jsonReq(t, http.MethodGet, "/closures/"+institutionClosure3, "", consortialHeaders)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	var closure map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &closure))
	require.Equal(t, tree.institution.String(), closure["entry"])

	response, body = jsonReq(t, http.MethodGet, "/closures?limit=1000", "", consortialHeaders)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	var list struct {
		Items []struct {
			ID    string `json:"id"`
			Entry string `json:"entry"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &list))
	stored := map[string]string{}
	for _, item := range list.Items {
		require.NotContains(t, stored, item.ID, "each stored closure is listed once")
		stored[item.ID] = item.Entry
	}
	require.Equal(t, fixtureConsortium, stored[consortiumClosure1])
	require.Equal(t, tree.institution.String(), stored[institutionClosure4])
	require.Equal(t, tree.branch.String(), stored[branchClosure5])
	require.Len(t, stored, 6, "the five tree closures and the fixture closure")
}
