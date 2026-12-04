package test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/indexdata/crosslink/directory/db"
	"github.com/stretchr/testify/require"
)

// The broker picks from these lists by position, so a read must not depend on
// the order the rows were sent in.
func TestEntryListsAreReplacedAndReadInContentOrder(t *testing.T) {
	resetDb()
	path := "/entries/by-id/00000000-0000-0000-0000-000000000003"
	symbols := []string{
		`{"authority":"TEST","symbol":"ZED"}`,
		`{"authority":"ISIL","symbol":"ZED"}`,
		`{"authority":"TEST","symbol":"ALPHA"}`,
	}
	endpoints := []string{
		`{"name":"Second","type":"ISO18626","address":"https://b.example.test"}`,
		`{"name":"First","type":"ISO18626","address":"https://a.example.test"}`,
		`{"name":"Other","type":"HTTP","address":"https://c.example.test"}`,
	}
	addresses := []string{
		`{"type":"Shipping","addressComponents":[{"seq":0,"type":"Thoroughfare","value":"2 Second Street"}]}`,
		`{"type":"Shipping","addressComponents":[{"seq":0,"type":"Thoroughfare","value":"1 First Street"}]}`,
		`{"type":"Billing","addressComponents":[]}`,
	}
	list := func(rows []string, order ...int) string {
		picked := make([]string, len(order))
		for i, row := range order {
			picked[i] = rows[row]
		}
		return "[" + strings.Join(picked, ",") + "]"
	}
	patch := func(order ...int) map[string]json.RawMessage {
		body := `{"symbols":` + list(symbols, order...) + `,"endpoints":` + list(endpoints, order...) +
			`,"addresses":` + list(addresses, order...) + `}`
		response, data := jsonReq(t, http.MethodPatch, path, body, standardHeaders)
		require.Equal(t, http.StatusNoContent, response.StatusCode, data)
		response, data = jsonReq(t, http.MethodGet, path, "", standardHeaders)
		require.Equal(t, http.StatusOK, response.StatusCode, data)
		var entry map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(data), &entry))
		return entry
	}

	entry := patch(0, 1, 2)
	require.JSONEq(t, list(symbols, 1, 2, 0), string(entry["symbols"]))
	require.JSONEq(t, list(endpoints, 2, 1, 0), string(entry["endpoints"]))
	require.JSONEq(t, list(addresses, 2, 1, 0), string(entry["addresses"]))

	reordered := patch(2, 1, 0)
	require.Equal(t, entry, reordered)
}

func TestDuplicateSymbolPatchDoesNotWaitForOwnerLock(t *testing.T) {
	resetDb()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	owner := uuid.MustParse("00000000-0000-0000-0000-000000000002")
	targetPath := "/entries/by-id/00000000-0000-0000-0000-000000000003"
	_, beforeTarget := jsonReq(t, http.MethodGet, targetPath, "", standardHeaders)
	tx, err := dbpool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = db.New(tx).EntryByIdForUpdate(ctx, owner)
	require.NoError(t, err)

	// A PATCH that claims this owner's symbol must fail on the symbol alone.
	// If it waited for this entry, it would deadlock once this transaction
	// deleted the symbol.
	request := httptest.NewRequest(http.MethodPatch, "/directory"+targetPath,
		strings.NewReader(`{"symbols":[{"authority":"TEST","symbol":"ANINST"}]}`)).WithContext(ctx)
	request.Header.Set("Content-Type", "application/json")
	for key, value := range standardHeaders {
		request.Header.Set(key, value)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		done <- recorder
	}()
	select {
	case response := <-done:
		require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	case <-time.After(2 * time.Second):
		t.Fatal("duplicate symbol PATCH waited for the owner lock")
	}

	// The legitimate owner can still modify its symbols and commit.
	require.NoError(t, db.New(tx).DeleteAllOwnedSymbols(ctx, owner))
	require.NoError(t, tx.Commit(ctx))
	_, afterTarget := jsonReq(t, http.MethodGet, targetPath, "", standardHeaders)
	require.JSONEq(t, beforeTarget, afterTarget)
	requireDirectorySearch(t, `cql.serverChoice="test:aninst"`)
}
