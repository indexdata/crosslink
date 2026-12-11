package test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/indexdata/cql-go/cqlbuilder"
	"github.com/stretchr/testify/require"
)

func postPickEntry(t *testing.T, name, entryType string, parent *uuid.UUID, codes ...string) (int, string) {
	t.Helper()
	entry := map[string]any{"name": name, "type": entryType, "lmsConfig": map[string]any{"pickLocationCodes": codes}}
	if parent != nil {
		entry["parent"] = parent
	}
	body, err := json.Marshal(entry)
	require.NoError(t, err)
	response, data := jsonReq(t, http.MethodPost, "/entries", string(body), consortialHeaders)
	return response.StatusCode, data
}

func createPickEntry(t *testing.T, name, entryType string, parent *uuid.UUID, codes ...string) uuid.UUID {
	t.Helper()
	status, data := postPickEntry(t, name, entryType, parent, codes...)
	require.Equal(t, http.StatusCreated, status, data)
	var created struct{ Id uuid.UUID }
	require.NoError(t, json.Unmarshal([]byte(data), &created))
	return created.Id
}

func patchPickEntry(t *testing.T, id uuid.UUID, body string) (int, string) {
	t.Helper()
	response, data := jsonReq(t, http.MethodPatch, entryPath(id), body, consortialHeaders)
	return response.StatusCode, data
}

func pickCodeClash(code, name string, holder uuid.UUID) string {
	return fmt.Sprintf("pick location code %q is already listed by entry %q (%s)", code, name, holder)
}

func TestPickLocationCodesAreLocal(t *testing.T) {
	tree := setupInheritanceTree(t)
	patchEntry(t, entryPath(tree.institution), `{"lmsConfig":{"pickLocationCodes":[" MAIN ","STACKS"]}}`)
	branchLms := func() map[string]any {
		return getEntryJSON(t, entryPath(tree.branch), systemHeaders)["lmsConfig"].(map[string]any)
	}
	require.Equal(t, []any{"MAIN", "STACKS"}, getEntryJSON(t, entryPath(tree.institution), systemHeaders)["lmsConfig"].(map[string]any)["pickLocationCodes"])
	require.Equal(t, "https://ncip.example", branchLms()["address"], "the branch inherits other LMS settings")
	require.NotContains(t, branchLms(), "pickLocationCodes")

	patchEntry(t, entryPath(tree.branch), `{"lmsConfig":{"pickLocationCodes":["BR"]}}`)
	require.Equal(t, []any{"BR"}, branchLms()["pickLocationCodes"])
}

func TestPickLocationCodesUniqueInInstitution(t *testing.T) {
	tree := setupInheritanceTree(t)
	const institutionName, branchName = "Inherit institution", "Inherit branch"
	patchEntry(t, entryPath(tree.institution), `{"lmsConfig":{"pickLocationCodes":["MAIN"]}}`)
	patchEntry(t, entryPath(tree.branch), `{"lmsConfig":{"pickLocationCodes":["BR"]}}`)

	for _, tc := range []struct{ name, code, message string }{
		{"held by the institution", "MAIN", pickCodeClash("MAIN", institutionName, tree.institution)},
		{"held by a sibling, after trimming", " BR ", pickCodeClash("BR", branchName, tree.branch)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := postPickEntry(t, "Sibling", "Branch", &tree.institution, "NEW", tc.code)
			require.Equal(t, http.StatusBadRequest, status)
			require.JSONEq(t, errorJSON(tc.message), body)
		})
	}
	status, body := patchPickEntry(t, tree.institution, `{"lmsConfig":{"pickLocationCodes":["MAIN","BR"]}}`)
	require.Equal(t, http.StatusBadRequest, status, "a branch holds the code")
	require.JSONEq(t, errorJSON(pickCodeClash("BR", branchName, tree.branch)), body)

	// The current owner can save MAIN again. A sibling can claim main.
	patchEntry(t, entryPath(tree.institution), `{"lmsConfig":{"pickLocationCodes":["MAIN"]}}`)
	createPickEntry(t, "Lower case", "Branch", &tree.institution, "main")

	consortium := uuid.MustParse(fixtureConsortium)
	other := createPickEntry(t, "Other institution", "Institution", &consortium, "MAIN")
	otherBranch := createPickEntry(t, "Other branch", "Branch", &other, "BR")
	move := fmt.Sprintf(`{"parent":%q}`, tree.institution)
	status, body = patchPickEntry(t, otherBranch, move)
	require.Equal(t, http.StatusBadRequest, status)
	require.JSONEq(t, errorJSON(pickCodeClash("BR", branchName, tree.branch)), body)
	patchEntry(t, entryPath(tree.branch), `{"lmsConfig":{"pickLocationCodes":null}}`)
	patchEntry(t, entryPath(otherBranch), move)
}

func TestPickLocationCodesOutsideInstitution(t *testing.T) {
	tree := setupInheritanceTree(t)
	patchEntry(t, entryPath(tree.institution), `{"lmsConfig":{"pickLocationCodes":["MAIN"]}}`)
	loose := createPickEntry(t, "Loose branch", "Branch", nil, "MAIN")
	createPickEntry(t, "Second loose branch", "Branch", nil, "MAIN")
	status, body := patchPickEntry(t, loose, fmt.Sprintf(`{"parent":%q}`, tree.institution))
	require.Equal(t, http.StatusBadRequest, status, "the check runs when the branch gets a parent")
	require.JSONEq(t, errorJSON(pickCodeClash("MAIN", "Inherit institution", tree.institution)), body)

	// After promotion, the consortium and a member institution can both retain MAIN.
	resetImportState(t)
	promoted := createPickEntry(t, "Promoted", "Institution", nil, "MAIN")
	member := createPickEntry(t, "Member", "Institution", nil, "MAIN")
	patchEntry(t, entryPath(promoted), `{"type":"Consortium"}`)
	patchEntry(t, entryPath(member), fmt.Sprintf(`{"parent":%q}`, promoted))
	patchEntry(t, entryPath(promoted), `{"lmsConfig":{"pickLocationCodes":["MAIN"]}}`)
}

func TestEntryCQLPickLocationCode(t *testing.T) {
	tree := setupInheritanceTree(t)
	patchEntry(t, entryPath(tree.institution), `{"lmsConfig":{"pickLocationCodes":["MAIN"]}}`)
	patchEntry(t, entryPath(tree.branch), `{"lmsConfig":{"pickLocationCodes":["BR","A*\"\\B"]}}`)
	wild := createPickEntry(t, "Wild", "Branch", &tree.institution, "AxB")
	consortium := uuid.MustParse(fixtureConsortium)
	createPickEntry(t, "Other institution", "Institution", &consortium, "MAIN", "BR")

	lookup := func(relation, term string) string {
		return fmt.Sprintf(`(symbol="ISIL:INHERIT-INST" or parentSymbol="ISIL:INHERIT-INST") and pickLocationCode%s"%s"`, relation, term)
	}
	for _, relation := range []string{"=", "=="} {
		literal := func(code string) string {
			return lookup(relation, cqlbuilder.EscapeMaskingChars(cqlbuilder.EscapeSpecialChars(code)))
		}
		requireDirectorySearch(t, literal("MAIN"), tree.institution)
		requireDirectorySearch(t, literal("BR"), tree.branch)
		requireDirectorySearch(t, literal("br"))
		requireDirectorySearch(t, literal("B"))
		requireDirectorySearch(t, literal(`A*"\B`), tree.branch)
		requireDirectorySearch(t, literal("A*"))
	}
	requireDirectorySearch(t, lookup("=", "A*"), tree.branch, wild)
	requireDirectorySearch(t, lookup("=", "A?B"), wild)
}

func TestImportPickLocationCodes(t *testing.T) {
	resetImportState(t)
	institutionKey := symbolObject("ISIL", "PICK-INST")
	branchRecord := func(symbol, name string, codes ...string) map[string]any {
		record := entryImportRecord(symbolObject("ISIL", symbol), name, institutionKey, "Branch")
		lms := importLmsConfig()
		lms["address"], lms["fromAgency"], lms["fromAgencyAuthentication"] = nil, nil, nil
		if codes != nil {
			lms["pickLocationCodes"] = codes
		}
		record["data"].(map[string]any)["lmsConfig"] = lms
		return record
	}
	storedCodes := func(symbol string) any {
		id := importEntryUUID(symbolObject("ISIL", symbol))
		return getEntryJSON(t, entryPath(id)+"?resolve-inherit=false", systemHeaders)["lmsConfig"].(map[string]any)["pickLocationCodes"]
	}
	// Older import files omit pickLocationCodes.
	_, result := importRequest(t, []any{
		institutionImportRecord(institutionKey, "Pick institution"),
		branchRecord("PICK-A", "Branch A", " A ", "a"),
		branchRecord("PICK-B", "Branch B", "B"),
	}, "fail", standardHeaders)
	require.Empty(t, result.Errors)
	require.Equal(t, int32(3), result.Entries.Imported)
	require.Equal(t, []any{"A", "a"}, storedCodes("PICK-A"))

	_, result = importRequest(t, []any{branchRecord("PICK-B", "Branch B", "B", "A")}, "update", standardHeaders)
	require.Len(t, result.Errors, 1)
	require.Equal(t, pickCodeClash("A", "Branch A", importEntryUUID(symbolObject("ISIL", "PICK-A"))), result.Errors[0].Error)
	require.Equal(t, []any{"B"}, storedCodes("PICK-B"), "a failed record changes nothing")

	// Omitting the field on update releases A for the next record.
	_, result = importRequest(t, []any{
		branchRecord("PICK-A", "Branch A"),
		branchRecord("PICK-B", "Branch B", "B", "A"),
	}, "update", standardHeaders)
	require.Empty(t, result.Errors)
	require.Nil(t, storedCodes("PICK-A"))
	require.Equal(t, []any{"B", "A"}, storedCodes("PICK-B"))
}
