package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/indexdata/crosslink/broker/adapter"
	"github.com/indexdata/crosslink/broker/common"
	ill_db "github.com/indexdata/crosslink/broker/ill_db"
	importdb "github.com/indexdata/crosslink/broker/import/db"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	"github.com/indexdata/crosslink/broker/patron_request/proapi"
	prservice "github.com/indexdata/crosslink/broker/patron_request/service"
	sched_db "github.com/indexdata/crosslink/broker/scheduler/db"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecodeImportItemRejectsInvalidEnvelopes(t *testing.T) {
	for _, tt := range []struct{ raw, want string }{
		{`{"data":{}}`, "type is required"},
		{`{"type":"template"}`, "data is required"},
		{`{"type":"template","data":[]}`, "data must be an object"},
		{`{"type":"unknown","data":{}}`, "unknown type: unknown"},
		{`{"type":"template","owner":"ISIL:SYM","data":{},"unexpected":true}`, `json: unknown field "unexpected"`},
		{`{"type":"template","owner":"ISIL:SYM","data":{}} {}`, "multiple JSON values"},
	} {
		_, err := decodeImportItem(json.RawMessage(tt.raw))
		require.EqualError(t, err, tt.want)
	}
}

func TestImportPatronRequestNormalizesCompleteBundle(t *testing.T) {
	repo := &recordingImportRepo{patronResult: importdb.Result{Outcome: importdb.OutcomeImported}}
	validator := &recordingStateValidator{terminal: true}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "peer-requester"}, {ID: "peer-supplier"}}}
	importer := newImporter(repo, cache, nil, validator, fixedClock)

	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		item := bundle["items"].([]any)[0].(map[string]any)
		item["location"] = "Northtown"
		item["shelvingLocation"] = "Audiovisual"
	})
	id, result, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyUpdate, "ISIL:REQ", data)

	require.NoError(t, err)
	assert.Equal(t, "pr-1", *id)
	assert.Equal(t, importdb.OutcomeImported, result.Outcome)
	assert.Equal(t, importdb.ConflictPolicyUpdate, repo.patronPolicy)
	assert.Equal(t, "pr-1", repo.patron.PatronRequest.ID)
	assert.Equal(t, pgtype.Text{}, repo.patron.PatronRequest.Tenant)
	assert.False(t, repo.patron.PatronRequest.RequesterPickupLocationID.Valid)
	assert.Equal(t, prservice.SideBorrowing, repo.patron.PatronRequest.Side)
	assert.Equal(t, pr_db.PatronRequestState("SENT"), repo.patron.PatronRequest.State)
	assert.True(t, repo.patron.PatronRequest.TerminalState)
	assert.Nil(t, repo.patron.PatronRequest.Items)
	assert.Equal(t, fixedTime("2026-08-01T10:00:00Z"), repo.patron.PatronRequest.CreatedAt.Time)
	require.Len(t, repo.patron.Items, 1)
	assert.Equal(t, "lms-1", repo.patron.Items[0].LmsRequestID.String)
	assert.Equal(t, pgText("lms-item-1"), repo.patron.Items[0].LmsItemID)
	assert.Equal(t, pgText("Northtown"), repo.patron.Items[0].Location)
	assert.Equal(t, pgText("Audiovisual"), repo.patron.Items[0].ShelvingLocation)
	require.Len(t, repo.patron.Notifications, 1)
	assert.Equal(t, pr_db.NotificationSent, repo.patron.Notifications[0].Receipt)
	assert.True(t, repo.patron.Notifications[0].AcknowledgedAt.Valid)
	require.NotNil(t, repo.patron.IllTransaction)
	assert.Equal(t, pgText("peer-requester"), repo.patron.IllTransaction.RequesterID)
	require.Len(t, repo.patron.LocatedSuppliers, 1)
	assert.Equal(t, "peer-supplier", repo.patron.LocatedSuppliers[0].SupplierID)
	assert.Equal(t, []string{"ISIL:REQ", "ISIL:SUP"}, cache.symbols)
	assert.Equal(t, "default", validator.model)
	assert.Equal(t, proapi.Loan, validator.serviceType)
}

func TestImportPatronRequestStoresTenant(t *testing.T) {
	repo := &recordingImportRepo{patronResult: importdb.Result{Outcome: importdb.OutcomeImported}}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "peer-requester"}, {ID: "peer-supplier"}}}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{terminal: true}, fixedClock)
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		bundle["patronRequest"].(map[string]any)["tenant"] = "anokacounty"
	})

	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyUpdate, "ISIL:REQ", data)

	require.NoError(t, err)
	assert.Equal(t, pgText("anokacounty"), repo.patron.PatronRequest.Tenant)
}

func TestImportPatronRequestStoresPickupLocation(t *testing.T) {
	repo := &recordingImportRepo{patronResult: importdb.Result{Outcome: importdb.OutcomeImported}}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "peer-requester"}, {ID: "peer-supplier"}}}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{terminal: true}, fixedClock)
	pickupLocation := uuid.MustParse("7aa9fd5b-7291-407c-b344-17af27e20629")
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		bundle["patronRequest"].(map[string]any)["requesterPickupLocationId"] = pickupLocation.String()
	})

	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyUpdate, "ISIL:REQ", data)

	require.NoError(t, err)
	assert.Equal(t, pgtype.UUID{Bytes: pickupLocation, Valid: true}, repo.patron.PatronRequest.RequesterPickupLocationID)
}

func TestImportPatronRequestLocatedSupplierUnfilledReasonAndNote(t *testing.T) {
	repo := &recordingImportRepo{patronResult: importdb.Result{Outcome: importdb.OutcomeImported}}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "peer-requester"}, {ID: "peer-supplier"}}}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{terminal: true}, fixedClock)
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		supplier := bundle["locatedSuppliers"].([]any)[0].(map[string]any)
		supplier["reasonUnfilled"] = "NotOnShelf"
		supplier["note"] = "Searched the shelf"
	})

	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyUpdate, "ISIL:REQ", data)

	require.NoError(t, err)
	require.Len(t, repo.patron.LocatedSuppliers, 1)
	supplier := repo.patron.LocatedSuppliers[0]
	assert.Equal(t, pgText("NotOnShelf"), supplier.ReasonUnfilled)
	assert.Equal(t, pgText("Searched the shelf"), supplier.Note)
}

func TestImportPatronRequestCanonicalDueDate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		date    any
		want    string
		wantErr string
	}{
		{name: "dated", date: "2026-08-15T12:30:00+02:00", want: "2026-08-15T10:30:00Z"},
		{name: "no date"},
		{name: "malformed", date: "not-a-date", wantErr: "parsing time"},
		{name: "zero", date: "0001-01-01T00:00:00Z"},
		{name: "year zero", date: "0000-01-01T00:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &recordingImportRepo{patronResult: importdb.Result{Outcome: importdb.OutcomeImported}}
			cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "peer-requester"}, {ID: "peer-supplier"}}}
			importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)
			data := mutatePatronBundleData(t, func(bundle map[string]any) {
				bundle["patronRequest"].(map[string]any)["illResponse"] = map[string]any{
					"statusInfo": map[string]any{"status": "Loaned", "dueDate": tc.date},
				}
			})
			_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:REQ", data)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Zero(t, repo.patronCalls)
				return
			}
			require.NoError(t, err)
			due := repo.patron.PatronRequest.DueAt
			if tc.want == "" {
				assert.False(t, due.Valid)
			} else {
				require.True(t, due.Valid)
				assert.True(t, fixedTime(tc.want).Equal(due.Time))
			}
		})
	}
}

func TestImportPatronRequestValidatesBeforeCachingPeers(t *testing.T) {
	repo := &recordingImportRepo{}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "only-one"}}}
	validator := &recordingStateValidator{err: errors.New("unsupported state")}
	importer := newImporter(repo, cache, nil, validator, fixedClock)
	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:REQ", validPatronBundleData())
	require.ErrorContains(t, err, "unsupported state")
	assert.Equal(t, 1, cache.calls)
	assert.Zero(t, repo.patronCalls)
}

func TestImportPatronRequestRejectsBorrowingRequesterOutsideEnvelopeOwner(t *testing.T) {
	repo := &recordingImportRepo{}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "requester-peer"}, {ID: "supplier-peer"}}}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)

	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:OWNER", validPatronBundleData())

	require.ErrorContains(t, err, `borrowing requester symbol "ISIL:REQ" is not owned by envelope owner "ISIL:OWNER"`)
	assert.Zero(t, repo.patronCalls)
}

func TestImportPatronRequestRejectsLendingSupplierOutsideEnvelopeOwner(t *testing.T) {
	repo := &recordingImportRepo{}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		request := bundle["patronRequest"].(map[string]any)
		request["side"] = "lending"
		request["id"] = "local-lending-id"
		request["supplierSymbol"] = "ISIL:SUP"
		delete(bundle, "illTransaction")
		bundle["locatedSuppliers"] = []any{}
	})

	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:OWNER", data)

	require.ErrorContains(t, err, `lending supplier symbol "ISIL:SUP" is not owned by envelope owner "ISIL:OWNER"`)
	assert.Zero(t, repo.patronCalls)
}

func TestImportPatronRequestAcceptsRequesterBranchOwnedByEnvelopeOwner(t *testing.T) {
	repo := &recordingImportRepo{patronResult: importdb.Result{Outcome: importdb.OutcomeImported}}
	cache := &recordingPeerCache{
		peers:         []ill_db.Peer{{ID: "requester-peer"}, {ID: "supplier-peer"}},
		branchSymbols: []ill_db.BranchSymbol{{SymbolValue: "ISIL:REQ", PeerID: "requester-peer"}},
	}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)

	_, result, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:OWNER", validPatronBundleData())

	require.NoError(t, err)
	assert.Equal(t, importdb.OutcomeImported, result.Outcome)
	assert.Equal(t, 1, repo.patronCalls)
}

func TestImportPatronRequestRejectsIncompletePeerResolution(t *testing.T) {
	repo := &recordingImportRepo{}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "only-one"}}}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)
	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:REQ", validPatronBundleData())
	require.ErrorContains(t, err, "expected 2 peers, got 1")
	assert.Zero(t, repo.patronCalls)
}

func TestImportPatronRequestRejectsMissingNeedsAttention(t *testing.T) {
	repo := &recordingImportRepo{patronResult: importdb.Result{Outcome: importdb.OutcomeImported}}
	validator := &recordingStateValidator{}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "peer-requester"}, {ID: "peer-supplier"}}}
	importer := newImporter(repo, cache, nil, validator, fixedClock)
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		delete(bundle["patronRequest"].(map[string]any), "needsAttention")
	})

	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:REQ", data)

	require.ErrorContains(t, err, "needsAttention")
	assert.Zero(t, repo.patronCalls)
}

func TestImportPatronRequestRejectsUnknownProperty(t *testing.T) {
	repo := &recordingImportRepo{patronResult: importdb.Result{Outcome: importdb.OutcomeImported}}
	validator := &recordingStateValidator{}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "peer-requester"}, {ID: "peer-supplier"}}}
	importer := newImporter(repo, cache, nil, validator, fixedClock)
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		bundle["unexpected"] = true
	})

	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:REQ", data)

	require.ErrorContains(t, err, "unexpected")
	assert.Zero(t, repo.patronCalls)
}

func TestImporterPreservesPatronRequestIdentifierOnSchemaError(t *testing.T) {
	repo := &recordingImportRepo{}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		bundle["patronRequest"].(map[string]any)["side"] = "other"
	})
	record := `{"type":"patronRequest","owner":"ISIL:OWNER","data":` + string(data) + `}`

	result, err := importer.Import(testCtx(), importdb.ConflictPolicyFail, strings.NewReader(record))

	require.NoError(t, err)
	require.Len(t, result.Errors, 1)
	require.NotNil(t, result.Errors[0].Identifier)
	assert.Equal(t, "pr-1", *result.Errors[0].Identifier)
}

func TestImportPatronRequestAllowsEmptyCollections(t *testing.T) {
	repo := &recordingImportRepo{patronResult: importdb.Result{Outcome: importdb.OutcomeImported}}
	validator := &recordingStateValidator{}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
	importer := newImporter(repo, cache, nil, validator, fixedClock)
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		bundle["items"] = []any{}
		bundle["notifications"] = []any{}
		bundle["locatedSuppliers"] = []any{}
		delete(bundle, "illTransaction")
	})

	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:REQ", data)

	require.NoError(t, err)
	assert.Empty(t, repo.patron.Items)
	assert.Empty(t, repo.patron.Notifications)
	assert.Empty(t, repo.patron.LocatedSuppliers)
	assert.Equal(t, 1, cache.calls)
}

func TestImportPatronRequestRejectsMultipleSelectedLocatedSuppliers(t *testing.T) {
	repo := &recordingImportRepo{}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		suppliers := bundle["locatedSuppliers"].([]any)
		bundle["locatedSuppliers"] = append(suppliers, map[string]any{
			"id":             "located-2",
			"supplierSymbol": "ISIL:OTHER",
			"ordinal":        2,
			"supplierStatus": "selected",
			"localSupplier":  false,
		})
	})

	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:REQ", data)

	require.ErrorContains(t, err, "only one located supplier may have status selected")
	assert.Equal(t, 1, cache.calls)
	assert.Zero(t, repo.patronCalls)
}

func TestImportPatronRequestRejectsIllTransactionForLendingRequest(t *testing.T) {
	repo := &recordingImportRepo{}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		bundle["patronRequest"].(map[string]any)["side"] = "lending"
	})

	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:OWNER", data)

	require.ErrorContains(t, err, "illTransaction is only allowed for borrowing patron requests")
	assert.Zero(t, repo.patronCalls)
}

func TestImportPatronRequestRejectsMalformedBorrowingSupplierSymbol(t *testing.T) {
	for _, supplierSymbol := range []string{"SUP", ":SUP", "ISIL:"} {
		t.Run(supplierSymbol, func(t *testing.T) {
			repo := &recordingImportRepo{}
			cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "requester-peer"}, {ID: "supplier-peer"}}}
			importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)
			data := mutatePatronBundleData(t, func(bundle map[string]any) {
				bundle["patronRequest"].(map[string]any)["supplierSymbol"] = supplierSymbol
			})

			_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:REQ", data)

			require.ErrorContains(t, err, "invalid patronRequest.supplierSymbol")
			assert.Zero(t, repo.patronCalls)
		})
	}
}

func TestImportPatronRequestTreatsBlankBorrowingSupplierSymbolAsUnsourced(t *testing.T) {
	tests := []struct {
		name           string
		supplierSymbol *string
	}{
		{name: "missing"},
		{name: "empty", supplierSymbol: stringPointer("")},
		{name: "whitespace", supplierSymbol: stringPointer(" \t ")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &recordingImportRepo{patronResult: importdb.Result{Outcome: importdb.OutcomeImported}}
			cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "requester-peer"}, {ID: "supplier-peer"}}}
			importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)
			data := mutatePatronBundleData(t, func(bundle map[string]any) {
				request := bundle["patronRequest"].(map[string]any)
				if tt.supplierSymbol == nil {
					delete(request, "supplierSymbol")
				} else {
					request["supplierSymbol"] = *tt.supplierSymbol
				}
			})

			_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:REQ", data)

			require.NoError(t, err)
			assert.False(t, repo.patron.PatronRequest.SupplierSymbol.Valid)
		})
	}
}

func TestImportPatronRequestRejectsMissingOrBlankSupplierSymbolForLending(t *testing.T) {
	tests := []struct {
		name           string
		supplierSymbol *string
	}{
		{name: "missing"},
		{name: "empty", supplierSymbol: stringPointer("")},
		{name: "whitespace", supplierSymbol: stringPointer(" \t ")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &recordingImportRepo{}
			cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
			importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)
			data := mutatePatronBundleData(t, func(bundle map[string]any) {
				request := bundle["patronRequest"].(map[string]any)
				request["side"] = "lending"
				if tt.supplierSymbol == nil {
					delete(request, "supplierSymbol")
				} else {
					request["supplierSymbol"] = *tt.supplierSymbol
				}
				delete(bundle, "illTransaction")
				bundle["locatedSuppliers"] = []any{}
			})

			_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:SUP", data)

			require.ErrorContains(t, err, "patronRequest.supplierSymbol is required for lending requests")
			assert.Zero(t, repo.patronCalls)
		})
	}
}

func TestImportPatronRequestRejectsPickupLocationForLendingRequest(t *testing.T) {
	repo := &recordingImportRepo{}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		request := bundle["patronRequest"].(map[string]any)
		request["side"] = "lending"
		request["supplierSymbol"] = "ISIL:SUP"
		request["requesterPickupLocationId"] = "7aa9fd5b-7291-407c-b344-17af27e20629"
		delete(bundle, "illTransaction")
		bundle["locatedSuppliers"] = []any{}
	})

	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:SUP", data)

	require.ErrorContains(t, err, "requesterPickupLocationId is only allowed for borrowing patron requests")
	assert.Zero(t, repo.patronCalls)
}

func TestImportPatronRequestRejectsSupplierSymbolDifferentFromISOHeaderForLending(t *testing.T) {
	repo := &recordingImportRepo{}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		request := bundle["patronRequest"].(map[string]any)
		request["side"] = "lending"
		request["supplierSymbol"] = "ISIL:OTHER"
		delete(bundle, "illTransaction")
		bundle["locatedSuppliers"] = []any{}
	})

	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:OTHER", data)

	require.ErrorContains(t, err, "patronRequest.supplierSymbol must match illRequest.header.supplyingAgencyId for lending requests")
	assert.Zero(t, repo.patronCalls)
}

func TestImportPatronRequestRejectsRequesterRequestIDDifferentFromISOHeader(t *testing.T) {
	repo := &recordingImportRepo{}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		request := bundle["patronRequest"].(map[string]any)
		request["illRequest"].(map[string]any)["header"].(map[string]any)["requestingAgencyRequestId"] = "other-request"
	})

	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:REQ", data)

	require.ErrorContains(t, err, "requesterRequestId must match illRequest.header.requestingAgencyRequestId")
	assert.Zero(t, repo.patronCalls)
}

func TestImportPatronRequestRejectsRequesterSymbolMismatches(t *testing.T) {
	tests := []struct {
		name   string
		want   string
		mutate func(map[string]any)
	}{
		{
			name: "patron request differs from ISO header",
			want: "patronRequest.requesterSymbol must match illRequest.header.requestingAgencyId",
			mutate: func(bundle map[string]any) {
				bundle["patronRequest"].(map[string]any)["requesterSymbol"] = "ISIL:OTHER"
			},
		},
		{
			name: "ILL transaction differs from ISO header",
			want: "illTransaction.requesterSymbol must match illRequest.header.requestingAgencyId",
			mutate: func(bundle map[string]any) {
				bundle["illTransaction"].(map[string]any)["requesterSymbol"] = "ISIL:OTHER"
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &recordingImportRepo{}
			cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
			importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)
			data := mutatePatronBundleData(t, tt.mutate)

			_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:REQ", data)

			require.ErrorContains(t, err, tt.want)
			assert.Zero(t, repo.patronCalls)
		})
	}
}

func TestImportPatronRequestRejectsBorrowingIDDifferentFromRequesterRequestID(t *testing.T) {
	repo := &recordingImportRepo{}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		request := bundle["patronRequest"].(map[string]any)
		request["id"] = "other-request"
	})

	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:REQ", data)

	require.ErrorContains(t, err, "borrowing patronRequest.id must match requesterRequestId")
	assert.Zero(t, repo.patronCalls)
}

func TestImportPatronRequestRunsISORequestValidation(t *testing.T) {
	repo := &recordingImportRepo{}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		header := bundle["patronRequest"].(map[string]any)["illRequest"].(map[string]any)["header"].(map[string]any)
		delete(header, "timestamp")
	})

	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:REQ", data)

	require.ErrorContains(t, err, "invalid illRequest")
	require.ErrorContains(t, err, "Timestamp")
	assert.Zero(t, repo.patronCalls)
}

func TestImportPatronRequestAllowsLendingIDDifferentFromRequesterRequestID(t *testing.T) {
	repo := &recordingImportRepo{patronResult: importdb.Result{Outcome: importdb.OutcomeImported}}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		request := bundle["patronRequest"].(map[string]any)
		request["side"] = "lending"
		request["id"] = "local-lending-id"
		request["supplierSymbol"] = "ISIL:SUP"
		delete(bundle, "illTransaction")
		bundle["locatedSuppliers"] = []any{}
	})

	id, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:SUP", data)

	require.NoError(t, err)
	require.NotNil(t, id)
	assert.Equal(t, "local-lending-id", *id)
}

func TestImportPatronRequestRejectsSchemaInvalidFields(t *testing.T) {
	tests := []struct {
		name   string
		path   string
		mutate func(map[string]any)
	}{
		{
			name: "empty patron request id",
			path: "/patronRequest/id",
			mutate: func(bundle map[string]any) {
				bundle["patronRequest"].(map[string]any)["id"] = ""
			},
		},
		{
			name: "invalid side",
			path: "/patronRequest/side",
			mutate: func(bundle map[string]any) {
				bundle["patronRequest"].(map[string]any)["side"] = "other"
			},
		},
		{
			name: "empty item barcode",
			path: "/items/0/barcode",
			mutate: func(bundle map[string]any) {
				bundle["items"].([]any)[0].(map[string]any)["barcode"] = ""
			},
		},
		{
			name: "invalid notification direction",
			path: "/notifications/0/direction",
			mutate: func(bundle map[string]any) {
				bundle["notifications"].([]any)[0].(map[string]any)["direction"] = "other"
			},
		},
		{
			name: "invalid notification receipt",
			path: "/notifications/0/receipt",
			mutate: func(bundle map[string]any) {
				bundle["notifications"].([]any)[0].(map[string]any)["receipt"] = "DELIVERED"
			},
		},
		{
			name: "null ILL transaction data",
			path: "/illTransaction/illTransactionData",
			mutate: func(bundle map[string]any) {
				bundle["illTransaction"].(map[string]any)["illTransactionData"] = nil
			},
		},
		{
			name: "empty located supplier id",
			path: "/locatedSuppliers/0/id",
			mutate: func(bundle map[string]any) {
				bundle["locatedSuppliers"].([]any)[0].(map[string]any)["id"] = ""
			},
		},
		{
			name: "missing located supplier status",
			path: "/locatedSuppliers/0/supplierStatus",
			mutate: func(bundle map[string]any) {
				delete(bundle["locatedSuppliers"].([]any)[0].(map[string]any), "supplierStatus")
			},
		},
		{
			name: "missing items",
			path: "items",
			mutate: func(bundle map[string]any) {
				delete(bundle, "items")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &recordingImportRepo{}
			cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "requester-peer"}, {ID: "supplier-peer"}}}
			importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)
			data := mutatePatronBundleData(t, tt.mutate)

			_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyFail, "ISIL:REQ", data)

			require.ErrorContains(t, err, "validate patron request")
			require.ErrorContains(t, err, tt.path)
			assert.Zero(t, repo.patronCalls)
		})
	}
}

func TestImporterAccountsForImportedSkippedAndFailed(t *testing.T) {
	repo := &recordingImportRepo{templateResults: []importdb.Result{{Outcome: importdb.OutcomeImported}, {Outcome: importdb.OutcomeSkipped, Diagnostic: "labels already exist"}}, templateErrors: []error{nil, nil, errors.New("write failed")}}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "only-one"}}}
	importer := newImporter(repo, cache, nil, nil, fixedClock)
	body := ""
	for range 3 {
		body += `{"type":"template","owner":"ISIL:OWNER","data":` + string(validTemplateData()) + `}` + "\n"
	}
	result, err := importer.Import(testCtx(), importdb.ConflictPolicySkip, strings.NewReader(body))
	require.NoError(t, err)
	assert.Equal(t, int32(1), result.Templates.Imported)
	assert.Equal(t, int32(1), result.Templates.Skipped)
	assert.Equal(t, int32(1), result.Templates.Failed)
	require.Len(t, result.Errors, 2)
	assert.Equal(t, int32(2), result.Errors[0].Line)
	assert.Equal(t, "labels already exist", result.Errors[0].Error)
	assert.Equal(t, int32(3), result.Errors[1].Line)
	assert.Equal(t, importdb.ConflictPolicySkip, repo.templatePolicy)
}

func TestImporterCapsFailureDetailsWhilePreservingCounters(t *testing.T) {
	const recordCount = 105
	repo := &recordingImportRepo{templateErrors: make([]error, recordCount)}
	for index := range repo.templateErrors {
		repo.templateErrors[index] = errors.New("write failed")
	}
	importer := newImporter(repo, &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}, nil, nil, fixedClock)
	record := `{"type":"template","owner":"ISIL:OWNER","data":` + string(validTemplateData()) + `}` + "\n"

	result, err := importer.Import(testCtx(), importdb.ConflictPolicyFail, strings.NewReader(strings.Repeat(record, recordCount)))

	require.NoError(t, err)
	assert.Equal(t, int32(recordCount), result.Templates.Failed)
	assert.Len(t, result.Errors, 100)
	assertImportErrorsOmitted(t, result, 5)
}

func TestImporterCapsSkippedDetailsWhilePreservingCounters(t *testing.T) {
	const recordCount = 105
	repo := &recordingImportRepo{templateResults: make([]importdb.Result, recordCount)}
	for index := range repo.templateResults {
		repo.templateResults[index] = importdb.Result{Outcome: importdb.OutcomeSkipped, Diagnostic: "labels already exist"}
	}
	importer := newImporter(repo, &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}, nil, nil, fixedClock)
	record := `{"type":"template","owner":"ISIL:OWNER","data":` + string(validTemplateData()) + `}` + "\n"

	result, err := importer.Import(testCtx(), importdb.ConflictPolicySkip, strings.NewReader(strings.Repeat(record, recordCount)))

	require.NoError(t, err)
	assert.Equal(t, int32(recordCount), result.Templates.Skipped)
	assert.Len(t, result.Errors, 100)
	assertImportErrorsOmitted(t, result, 5)
}

func TestImporterCapsMalformedRecordDetails(t *testing.T) {
	const recordCount = 105
	importer := newImporter(&recordingImportRepo{}, &recordingPeerCache{}, nil, nil, fixedClock)

	result, err := importer.Import(testCtx(), importdb.ConflictPolicyFail, strings.NewReader(strings.Repeat("{bad json}\n", recordCount)))

	require.NoError(t, err)
	assert.Len(t, result.Errors, 100)
	assertImportErrorsOmitted(t, result, 5)
}

func TestImporterCountsBlankLinesInDiagnosticLineNumbers(t *testing.T) {
	importer := newImporter(&recordingImportRepo{}, &recordingPeerCache{}, nil, nil, fixedClock)

	result, err := importer.Import(testCtx(), importdb.ConflictPolicyFail, strings.NewReader("\n{bad json}\n"))

	require.NoError(t, err)
	require.Len(t, result.Errors, 1)
	assert.Equal(t, int32(2), result.Errors[0].Line)
}

func assertImportErrorsOmitted(t *testing.T, result any, want float64) {
	t.Helper()
	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	var response map[string]any
	require.NoError(t, json.Unmarshal(encoded, &response))
	assert.Equal(t, want, response["errorsOmitted"])
}

func TestImportTemplateRejectsInvalidEnums(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		wantErr string
	}{
		{
			name:    "purpose",
			data:    `{"title":"Title","purpose":"sms","body":"Body","contentType":"text","labels":["first"],"audience":"patron"}`,
			wantErr: `"/purpose"`,
		},
		{
			name:    "content type",
			data:    `{"title":"Title","purpose":"email","body":"Body","contentType":"text/plain","labels":["first"],"audience":"patron"}`,
			wantErr: `"/contentType"`,
		},
		{
			name:    "audience",
			data:    `{"title":"Title","purpose":"email","body":"Body","contentType":"text","labels":["first"],"audience":"external"}`,
			wantErr: `"/audience"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &recordingImportRepo{}
			cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
			importer := newImporter(repo, cache, nil, nil, fixedClock)

			_, _, err := importer.importTemplate(testCtx(), importdb.ConflictPolicyFail, "ISIL:OWNER", json.RawMessage(tt.data))

			require.ErrorContains(t, err, tt.wantErr)
			assert.Zero(t, repo.templateCalls)
		})
	}
}

func TestImportTemplateRejectsMissingOrEmptyRequiredValues(t *testing.T) {
	tests := []struct {
		name string
		data string
	}{
		{name: "missing title", data: `{"purpose":"email","body":"Body","contentType":"text","labels":["first"]}`},
		{name: "empty title", data: `{"title":"","purpose":"email","body":"Body","contentType":"text","labels":["first"]}`},
		{name: "missing purpose", data: `{"title":"Title","body":"Body","contentType":"text","labels":["first"]}`},
		{name: "missing body", data: `{"title":"Title","purpose":"email","contentType":"text","labels":["first"]}`},
		{name: "empty body", data: `{"title":"Title","purpose":"email","body":"","contentType":"text","labels":["first"]}`},
		{name: "missing content type", data: `{"title":"Title","purpose":"email","body":"Body","labels":["first"]}`},
		{name: "missing labels", data: `{"title":"Title","purpose":"email","body":"Body","contentType":"text"}`},
		{name: "empty labels", data: `{"title":"Title","purpose":"email","body":"Body","contentType":"text","labels":[]}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &recordingImportRepo{}
			cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
			importer := newImporter(repo, cache, nil, nil, fixedClock)

			_, _, err := importer.importTemplate(testCtx(), importdb.ConflictPolicyFail, "ISIL:OWNER", json.RawMessage(tt.data))

			require.Error(t, err)
			assert.Zero(t, repo.templateCalls)
		})
	}
}

func TestImportTemplateAllowsMissingAudience(t *testing.T) {
	repo := &recordingImportRepo{templateResults: []importdb.Result{{Outcome: importdb.OutcomeImported}}}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
	importer := newImporter(repo, cache, nil, nil, fixedClock)

	_, _, err := importer.importTemplate(
		testCtx(),
		importdb.ConflictPolicyFail,
		"ISIL:OWNER",
		json.RawMessage(`{"title":"Title","purpose":"email","body":"Body","contentType":"text","labels":["first"]}`),
	)

	require.NoError(t, err)
	assert.Equal(t, 1, repo.templateCalls)
	assert.False(t, repo.template.Audience.Valid)
}

func TestImportTemplateRejectsEmptyLabel(t *testing.T) {
	repo := &recordingImportRepo{}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
	importer := newImporter(repo, cache, nil, nil, fixedClock)

	_, _, err := importer.importTemplate(
		testCtx(),
		importdb.ConflictPolicyFail,
		"ISIL:OWNER",
		json.RawMessage(`{"title":"Title","purpose":"email","body":"Body","contentType":"text","labels":[""],"audience":"patron"}`),
	)

	require.ErrorContains(t, err, "labels")
	assert.Zero(t, repo.templateCalls)
}

func TestImportTemplateRejectsInvalidRendering(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		wantErr string
	}{
		{
			name:    "pullslip must be html",
			data:    `{"title":"Pull slip","purpose":"pullslip","body":"{{.ReqId}}","contentType":"text","labels":["pullslip-pdf"]}`,
			wantErr: "HTML",
		},
		{
			name:    "unknown placeholder",
			data:    `{"title":"Notification","purpose":"email","body":"{{.Unsupported}}","contentType":"text","labels":["received-notification"]}`,
			wantErr: "Unsupported",
		},
		{
			name:    "batch template with patron request placeholder",
			data:    `{"title":"Batch","purpose":"email","body":"{{.ReqId}}","contentType":"text","labels":["pullslip-email"]}`,
			wantErr: "ReqId",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &recordingImportRepo{}
			cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
			importer := newImporter(repo, cache, nil, nil, fixedClock)

			_, _, err := importer.importTemplate(testCtx(), importdb.ConflictPolicyFail, "ISIL:OWNER", json.RawMessage(tt.data))

			require.ErrorContains(t, err, tt.wantErr)
			assert.Zero(t, repo.templateCalls)
		})
	}
}

func TestImporterAcceptsRecordAtSizeLimit(t *testing.T) {
	repo := &recordingImportRepo{}
	importer := newImporter(repo, &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}, nil, nil, fixedClock)
	importer.maxRecordBytes = 256
	prefix := `{"type":"template","owner":"ISIL:OWNER","data":{"title":"Title","purpose":"email","body":"`
	suffix := `","contentType":"text","labels":["first"],"audience":"patron"}}`
	record := prefix + strings.Repeat("x", 256-len(prefix)-len(suffix)) + suffix

	result, err := importer.Import(testCtx(), importdb.ConflictPolicyFail, strings.NewReader(record+"\n"))

	require.NoError(t, err)
	assert.Equal(t, int32(1), result.Templates.Imported)
}

func TestImporterRejectsRecordOverSizeLimit(t *testing.T) {
	repo := &recordingImportRepo{}
	importer := newImporter(repo, &recordingPeerCache{}, nil, nil, fixedClock)
	importer.maxRecordBytes = 128

	_, err := importer.Import(testCtx(), importdb.ConflictPolicyFail, strings.NewReader(strings.Repeat("x", 129)+"\n"))

	assert.ErrorIs(t, err, ErrImportRecordTooLarge)
	assert.Zero(t, repo.patronCalls)
	assert.Zero(t, repo.templateCalls)
}

// stubPrefixResolver resolves request ID prefixes from a map. A symbol it does
// not know fails as a Directory outage would.
type stubPrefixResolver map[string]string

func (r stubPrefixResolver) LookupRequestIdPrefix(_ common.ExtendedContext, symbol string) (string, error) {
	prefix, ok := r[symbol]
	if !ok {
		return "", errors.New("directory down")
	}
	return prefix, nil
}

// patronRequestRecord is an NDJSON patron-request record of requester ISIL:REQ
// whose request IDs are id.
func patronRequestRecord(t *testing.T, owner, id, side string) string {
	t.Helper()
	return requesterRecord(t, owner, "REQ", id, side)
}

// requesterRecord is an NDJSON patron-request record of requester ISIL:requester
// whose request IDs are id.
func requesterRecord(t *testing.T, owner, requester, id, side string) string {
	t.Helper()
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		request := bundle["patronRequest"].(map[string]any)
		request["id"], request["requesterRequestId"], request["side"] = id, id, side
		request["requesterSymbol"] = "ISIL:" + requester
		header := request["illRequest"].(map[string]any)["header"].(map[string]any)
		header["requestingAgencyRequestId"] = id
		header["requestingAgencyId"].(map[string]any)["agencyIdValue"] = requester
		bundle["illTransaction"].(map[string]any)["requesterRequestID"] = id
		bundle["illTransaction"].(map[string]any)["requesterSymbol"] = "ISIL:" + requester
		if side == "lending" {
			request["supplierSymbol"] = "ISIL:SUP"
			delete(bundle, "illTransaction")
			bundle["locatedSuppliers"] = []any{}
		}
	})
	return `{"type":"patronRequest","owner":"` + owner + `","data":` + string(data) + "}\n"
}

// reservingImporter imports for owners whose branches are ISIL:REQ and
// ISIL:REQ2, with request ID prefixes ABC and US:A-B-C.
func reservingImporter(repo *recordingImportRepo) Importer {
	cache := &recordingPeerCache{
		peers: []ill_db.Peer{{ID: "requester-peer"}, {ID: "supplier-peer"}},
		branchSymbols: []ill_db.BranchSymbol{
			{SymbolValue: "ISIL:REQ", PeerID: "requester-peer"},
			{SymbolValue: "ISIL:REQ2", PeerID: "requester-peer"},
		},
	}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)
	importer.prefixResolver = stubPrefixResolver{"ISIL:REQ": "abc", "ISIL:REQ2": "US:A-B-C"}
	return importer
}

func TestImporterReservesHridsBeforeImporting(t *testing.T) {
	repo := &recordingImportRepo{patronResult: importdb.Result{Outcome: importdb.OutcomeImported}}
	importer := reservingImporter(repo)
	body := patronRequestRecord(t, "ISIL:REQ", "ABC-41", "borrowing") +
		"\n{bad json}\n" +
		patronRequestRecord(t, "ISIL:OWNER", "abc-99", "borrowing") +
		patronRequestRecord(t, "ISIL:REQ", "ABC-50", "borrowing") +
		requesterRecord(t, "ISIL:REQ", "REQ2", "us:a-b-c-7", "borrowing") +
		patronRequestRecord(t, "ISIL:REQ", "OTHER-500", "borrowing") +
		patronRequestRecord(t, "ISIL:REQ", "ABC-"+strings.Repeat("9", 16), "borrowing") +
		patronRequestRecord(t, "ISIL:SUP", "ABC-600", "lending") +
		patronRequestRecord(t, "ISIL:REQ", "0b8ae4f3-2c1c-4c4e-9d9b-"+strings.Repeat("7", 12), "borrowing") +
		`{"type":"template","owner":"ISIL:REQ","data":` + string(validTemplateData()) + "}\n"

	result, err := importer.Import(testCtx(), importdb.ConflictPolicyFail, strings.NewReader(body))

	require.NoError(t, err)
	require.Equal(t, []map[string]int64{{"ABC": 99, "US:A-B-C": 7}}, repo.reservations,
		"the highest number per requester prefix is reserved; other prefixes, long numbers, lending, UUID and malformed records are not")
	assert.Equal(t, []int{0}, repo.reservedBeforePatronCalls, "reservation precedes every record import")
	assert.Equal(t, int32(8), result.PatronRequests.Imported, "unreserved IDs still import")
	assert.Equal(t, int32(1), result.Templates.Imported)
	require.Len(t, result.Errors, 1)
	assert.Equal(t, int32(3), result.Errors[0].Line, "spooling keeps line numbers")
}

func TestSplitHrid(t *testing.T) {
	for _, tc := range []struct {
		id, prefix string
		want       int64
		ok         bool
	}{
		{id: "ABC-41", prefix: "ABC", want: 41, ok: true},
		{id: "abc-41", prefix: "ABC", want: 41, ok: true},
		{id: "US-RS1-1001", prefix: "US-RS1", want: 1001, ok: true},
		{id: "US:A-B-C-7", prefix: "US:A-B-C", want: 7, ok: true},
		{id: "A--5", prefix: "A-", want: 5, ok: true},
		{id: "ABC-" + strings.Repeat("9", 15), prefix: "ABC", want: 999999999999999, ok: true},
		{id: "ABC-" + strings.Repeat("9", 16)},
		{id: "ABC-" + strings.Repeat("9", 25)},
		{id: "ABC-4A"},
		{id: "ABC-"},
		{id: "ABC"},
		{id: "-41"},
	} {
		prefix, used, ok := splitHrid(tc.id)
		assert.Equal(t, tc.ok, ok, tc.id)
		assert.Equal(t, tc.prefix, prefix, tc.id)
		assert.Equal(t, tc.want, used, tc.id)
	}
}

// eofProbe reads from Reader and runs atEOF once when it is exhausted.
type eofProbe struct {
	io.Reader
	atEOF func()
}

func (p *eofProbe) Read(b []byte) (int, error) {
	n, err := p.Reader.Read(b)
	if errors.Is(err, io.EOF) && p.atEOF != nil {
		p.atEOF()
		p.atEOF = nil
	}
	return n, err
}

func TestImporterLooksUpOwnersAfterReadingBody(t *testing.T) {
	repo := &recordingImportRepo{patronResult: importdb.Result{Outcome: importdb.OutcomeImported}}
	importer := reservingImporter(repo)
	cache := importer.peerCache.(*recordingPeerCache)
	callsWhileReading := -1
	body := patronRequestRecord(t, "ISIL:REQ", "ABC-41", "borrowing") +
		patronRequestRecord(t, "ISIL:REQ", "ABC-42", "borrowing")
	input := &eofProbe{Reader: strings.NewReader(body), atEOF: func() { callsWhileReading = cache.calls }}

	_, err := importer.Import(testCtx(), importdb.ConflictPolicyFail, input)

	require.NoError(t, err)
	assert.Zero(t, callsWhileReading, "reading the body makes no lookups")
	assert.Equal(t, []map[string]int64{{"ABC": 42}}, repo.reservations)
}

func TestImporterImportsNothingWhenRequesterLookupFails(t *testing.T) {
	repo := &recordingImportRepo{}
	importer := reservingImporter(repo)
	importer.prefixResolver = stubPrefixResolver{}

	_, err := importer.Import(testCtx(), importdb.ConflictPolicyFail, strings.NewReader(patronRequestRecord(t, "ISIL:REQ", "ABC-41", "borrowing")))

	assert.ErrorContains(t, err, "directory down", "a guessed prefix could leave the real prefix's IDs unreserved")
	assert.Empty(t, repo.reservations)
	assert.Zero(t, repo.patronCalls)
}

func TestRequesterPrefixIgnoresMalformedSymbol(t *testing.T) {
	importer := reservingImporter(&recordingImportRepo{})
	importer.prefixResolver = stubPrefixResolver{}

	prefix, err := importer.requesterPrefix(testCtx(), map[string]string{}, "MALFORMED")

	require.NoError(t, err, "a malformed symbol is not looked up")
	assert.Empty(t, prefix)
}

func TestImporterReportsUnknownOwnerWithoutAbortingReservation(t *testing.T) {
	repo := &recordingImportRepo{patronResult: importdb.Result{Outcome: importdb.OutcomeImported}}
	importer := reservingImporter(repo)
	importer.peerCache.(*recordingPeerCache).unknown = map[string]bool{"ISIL:MISSING": true}
	body := patronRequestRecord(t, "ISIL:MISSING", "ABC-90", "borrowing") +
		patronRequestRecord(t, "ISIL:REQ", "ABC-41", "borrowing")

	result, err := importer.Import(testCtx(), importdb.ConflictPolicyFail, strings.NewReader(body))

	require.NoError(t, err)
	assert.Equal(t, []map[string]int64{{"ABC": 41}}, repo.reservations, "an unknown owner reserves nothing")
	assert.Equal(t, 1, repo.patronCalls)
	require.Len(t, result.Errors, 1)
	assert.Equal(t, int32(1), result.Errors[0].Line)
	assert.Contains(t, result.Errors[0].Error, "directory entry not found")
}

func TestImporterDoesNotReserveForeignRequesters(t *testing.T) {
	repo := &recordingImportRepo{}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{}, fixedClock)
	importer.prefixResolver = stubPrefixResolver{"ISIL:REQ": "ABC"}

	_, err := importer.Import(testCtx(), importdb.ConflictPolicyFail, strings.NewReader(patronRequestRecord(t, "ISIL:OTHER", "ABC-41", "borrowing")))

	require.NoError(t, err)
	assert.Empty(t, repo.reservations, "a requester outside the envelope owner reserves nothing")
}

func TestImporterDoesNotReserveWithoutHrids(t *testing.T) {
	repo := &recordingImportRepo{}
	importer := newImporter(repo, &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}, nil, nil, fixedClock)

	_, err := importer.Import(testCtx(), importdb.ConflictPolicyFail, strings.NewReader(`{"type":"template","owner":"ISIL:OWNER","data":`+string(validTemplateData())+"}\n"))

	require.NoError(t, err)
	assert.Empty(t, repo.reservations)
	assert.Equal(t, 1, repo.templateCalls)
}

func TestImporterRequiresPrefixResolverForHrids(t *testing.T) {
	repo := &recordingImportRepo{}
	importer := reservingImporter(repo)
	importer.prefixResolver = nil

	_, err := importer.Import(testCtx(), importdb.ConflictPolicyFail, strings.NewReader(patronRequestRecord(t, "ISIL:REQ", "ABC-41", "borrowing")))

	assert.ErrorContains(t, err, "request ID prefix resolver is required")
	assert.Zero(t, repo.patronCalls)
}

func TestImporterImportsNothingWhenStreamFails(t *testing.T) {
	repo := &recordingImportRepo{}
	importer := reservingImporter(repo)
	record := patronRequestRecord(t, "ISIL:REQ", "ABC-41", "borrowing")
	importer.maxRecordBytes = len(record) + 16

	_, err := importer.Import(testCtx(), importdb.ConflictPolicyFail, strings.NewReader(record+strings.Repeat("x", len(record)+17)+"\n"))

	assert.ErrorIs(t, err, ErrImportRecordTooLarge)
	assert.Empty(t, repo.reservations)
	assert.Zero(t, repo.patronCalls)
}

func TestImporterImportsNothingWhenReservationFails(t *testing.T) {
	repo := &recordingImportRepo{reserveErr: errors.New("db down")}
	importer := reservingImporter(repo)

	_, err := importer.Import(testCtx(), importdb.ConflictPolicyFail, strings.NewReader(patronRequestRecord(t, "ISIL:REQ", "ABC-41", "borrowing")))

	assert.ErrorContains(t, err, "db down")
	assert.Zero(t, repo.patronCalls)
}

func TestImporterImportsNothingWhenOwnerLookupFails(t *testing.T) {
	repo := &recordingImportRepo{}
	importer := newImporter(repo, &recordingPeerCache{err: errors.New("directory down")}, nil, &recordingStateValidator{}, fixedClock)
	importer.prefixResolver = stubPrefixResolver{"ISIL:REQ": "ABC"}

	_, err := importer.Import(testCtx(), importdb.ConflictPolicyFail, strings.NewReader(patronRequestRecord(t, "ISIL:REQ", "ABC-41", "borrowing")))

	assert.ErrorContains(t, err, "directory down")
	assert.Empty(t, repo.reservations)
	assert.Zero(t, repo.patronCalls)
}

func TestImporterLimitsReservedPrefixes(t *testing.T) {
	repo := &recordingImportRepo{}
	importer := reservingImporter(repo)
	importer.maxHridPrefixes = 2
	body := patronRequestRecord(t, "ISIL:REQ", "ABC-1", "borrowing") +
		requesterRecord(t, "ISIL:REQ", "REQ2", "US:A-B-C-1", "borrowing") +
		patronRequestRecord(t, "ISIL:REQ", "ABC-2", "borrowing")

	_, err := importer.Import(testCtx(), importdb.ConflictPolicyFail, strings.NewReader(body))
	require.NoError(t, err, "a known requester does not count again")

	importer.prefixResolver = stubPrefixResolver{"ISIL:REQ": "ABC", "ISIL:REQ2": "US:A-B-C", "ISIL:REQ3": "XYZ"}
	_, err = importer.Import(testCtx(), importdb.ConflictPolicyFail, strings.NewReader(body+requesterRecord(t, "ISIL:REQ3", "REQ3", "XYZ-1", "borrowing")))
	assert.ErrorIs(t, err, ErrTooManyImportHridPrefixes)
}

func TestImporterForwardsPolicyToBatchAction(t *testing.T) {
	repo := &recordingImportRepo{batchResult: importdb.Result{Outcome: importdb.OutcomeImported}}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "only-one"}}}
	importer := newImporter(repo, cache, nil, nil, fixedClock)
	_, _, err := importer.importBatchAction(testCtx(), importdb.ConflictPolicyUpdate, "ISIL:OWNER", validBatchActionData())
	require.NoError(t, err)
	assert.Equal(t, importdb.ConflictPolicyUpdate, repo.batchPolicy)
	assert.Equal(t, "ISIL:OWNER", repo.batch.Owner)
	assert.Equal(t, pgText("Daily aging"), repo.batch.Title)
}

func TestImportBatchActionCreatesInactiveTask(t *testing.T) {
	repo := &recordingImportRepo{batchResult: importdb.Result{Outcome: importdb.OutcomeImported}}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
	importer := newImporter(repo, cache, nil, nil, fixedClock)

	_, _, err := importer.importBatchAction(testCtx(), importdb.ConflictPolicyFail, "ISIL:OWNER", validBatchActionData())

	require.NoError(t, err)
	assert.Equal(t, sched_db.ScheduledTaskStatusStopped, repo.batch.Status)
	assert.Equal(t, "FREQ=DAILY;BYHOUR=6;BYMINUTE=0", repo.batch.Schedule)
	assert.True(t, repo.batch.RunAt.Valid)
}

func TestImportArchiveValidatesAndPersistsParameters(t *testing.T) {
	for _, action := range []struct{ name, query string }{
		{"archive-lending-requests", "terminal_state=true"},
		{"archive-ill-transactions", "last_supplier_status==LoanCompleted"},
	} {
		for _, tc := range []struct {
			name   string
			params map[string]any
			valid  bool
		}{
			{"valid", map[string]any{"interval": "720h", "anonymize": true}, true},
			{"missing interval", map[string]any{"anonymize": false}, false},
		} {
			t.Run(action.name+"/"+tc.name, func(t *testing.T) {
				repo := &recordingImportRepo{batchResult: importdb.Result{Outcome: importdb.OutcomeImported}}
				cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "supplier-peer"}}}
				importer := newImporter(repo, cache, nil, nil, fixedClock)
				data, err := json.Marshal(map[string]any{
					"actionName": action.name, "title": "Archive closed lending requests",
					"schedule": "FREQ=DAILY;BYHOUR=3", "batchQuery": action.query, "actionParams": tc.params,
				})
				require.NoError(t, err)
				_, _, err = importer.importBatchAction(testCtx(), importdb.ConflictPolicyFail, "ISIL:SUPPLIER", data)
				if !tc.valid {
					require.Error(t, err)
					require.Zero(t, repo.batchCalls)
					return
				}
				require.NoError(t, err)
				require.Equal(t, "ISIL:SUPPLIER", repo.batch.Owner)
				require.Equal(t, action.name, repo.batch.ActionData.BatchActionData.ActionName)
				require.Equal(t, tc.params, repo.batch.ActionData.CustomData)
				require.Equal(t, sched_db.ScheduledTaskStatusStopped, repo.batch.Status)
			})
		}
	}
}

func TestImportBatchActionRejectsMissingOrEmptyRequiredValues(t *testing.T) {
	tests := []struct {
		name string
		data string
	}{
		{name: "missing title", data: `{"actionName":"request-aging","batchQuery":"state==NEW","schedule":"FREQ=DAILY"}`},
		{name: "empty title", data: `{"actionName":"request-aging","batchQuery":"state==NEW","schedule":"FREQ=DAILY","title":""}`},
		{name: "missing action name", data: `{"batchQuery":"state==NEW","schedule":"FREQ=DAILY","title":"Daily aging"}`},
		{name: "missing batch query", data: `{"actionName":"request-aging","schedule":"FREQ=DAILY","title":"Daily aging"}`},
		{name: "empty batch query", data: `{"actionName":"request-aging","batchQuery":"","schedule":"FREQ=DAILY","title":"Daily aging"}`},
		{name: "missing schedule", data: `{"actionName":"request-aging","batchQuery":"state==NEW","title":"Daily aging"}`},
		{name: "empty schedule", data: `{"actionName":"request-aging","batchQuery":"state==NEW","schedule":"","title":"Daily aging"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &recordingImportRepo{}
			cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
			importer := newImporter(repo, cache, nil, nil, fixedClock)

			_, _, err := importer.importBatchAction(testCtx(), importdb.ConflictPolicyFail, "ISIL:OWNER", json.RawMessage(tt.data))

			require.Error(t, err)
			assert.Zero(t, repo.batchCalls)
		})
	}
}

func TestImportBatchActionRejectsInvalidActionName(t *testing.T) {
	repo := &recordingImportRepo{}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
	importer := newImporter(repo, cache, nil, nil, fixedClock)

	_, _, err := importer.importBatchAction(
		testCtx(),
		importdb.ConflictPolicyFail,
		"ISIL:OWNER",
		json.RawMessage(`{"actionName":"unknown","batchQuery":"state==NEW","schedule":"FREQ=DAILY","title":"Daily aging"}`),
	)

	require.Error(t, err)
	assert.Zero(t, repo.batchCalls)
}

func TestImportBatchActionRejectsInvalidSchedule(t *testing.T) {
	repo := &recordingImportRepo{}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "owner-peer"}}}
	importer := newImporter(repo, cache, nil, nil, fixedClock)

	_, _, err := importer.importBatchAction(
		testCtx(),
		importdb.ConflictPolicyFail,
		"ISIL:OWNER",
		json.RawMessage(`{"actionName":"request-aging","batchQuery":"state==NEW","schedule":"not-a-rule","title":"Daily aging"}`),
	)

	require.Error(t, err)
	assert.Zero(t, repo.batchCalls)
}

type recordingImportRepo struct {
	reservations              []map[string]int64
	reservedBeforePatronCalls []int
	reserveErr                error
	patron                    importdb.PatronRequestBundle
	patronPolicy              importdb.ConflictPolicy
	patronResult              importdb.Result
	patronErr                 error
	patronCalls               int
	template                  pr_db.SaveTemplateParams
	templatePolicy            importdb.ConflictPolicy
	templateResults           []importdb.Result
	templateErrors            []error
	templateCalls             int
	batch                     sched_db.SaveScheduledTaskParams
	batchPolicy               importdb.ConflictPolicy
	batchResult               importdb.Result
	batchErr                  error
	batchCalls                int
}

func (r *recordingImportRepo) WithTxFunc(_ common.ExtendedContext, fn func(importdb.ImportRepo) error) error {
	return fn(r)
}

func (r *recordingImportRepo) ImportPatronRequest(_ common.ExtendedContext, bundle importdb.PatronRequestBundle, policy importdb.ConflictPolicy) (importdb.Result, error) {
	r.patron, r.patronPolicy, r.patronCalls = bundle, policy, r.patronCalls+1
	return r.patronResult, r.patronErr
}
func (r *recordingImportRepo) ImportTemplate(_ common.ExtendedContext, params pr_db.SaveTemplateParams, policy importdb.ConflictPolicy) (importdb.Result, error) {
	r.template, r.templatePolicy, r.templateCalls = params, policy, r.templateCalls+1
	index := r.templateCalls - 1
	var result importdb.Result
	if index < len(r.templateResults) {
		result = r.templateResults[index]
	} else {
		result = importdb.Result{Outcome: importdb.OutcomeImported}
	}
	if index < len(r.templateErrors) {
		return result, r.templateErrors[index]
	}
	return result, nil
}
func (r *recordingImportRepo) ReserveHrids(_ common.ExtendedContext, reservations map[string]int64) error {
	r.reservations = append(r.reservations, reservations)
	r.reservedBeforePatronCalls = append(r.reservedBeforePatronCalls, r.patronCalls)
	return r.reserveErr
}
func (r *recordingImportRepo) ImportBatchAction(_ common.ExtendedContext, params sched_db.SaveScheduledTaskParams, policy importdb.ConflictPolicy) (importdb.Result, error) {
	r.batch, r.batchPolicy, r.batchCalls = params, policy, r.batchCalls+1
	return r.batchResult, r.batchErr
}

type recordingStateValidator struct {
	model       string
	serviceType proapi.StateModelServiceType
	side        pr_db.PatronRequestSide
	state       pr_db.PatronRequestState
	terminal    bool
	err         error
}

func (v *recordingStateValidator) ValidateImportState(model string, request iso18626.Request, side pr_db.PatronRequestSide, state pr_db.PatronRequestState) (bool, error) {
	v.model, v.serviceType, v.side, v.state = model, proapi.StateModelServiceType(request.ServiceInfo.ServiceType), side, state
	return v.terminal, v.err
}

type recordingPeerCache struct {
	symbols       []string
	peers         []ill_db.Peer
	branchSymbols []ill_db.BranchSymbol
	err           error
	calls         int
	// unknown lists symbols Directory has no entry for.
	unknown map[string]bool
}

func (c *recordingPeerCache) GetCachedPeersBySymbols(_ common.ExtendedContext, symbols []string, _ adapter.DirectoryLookupAdapter) ([]ill_db.Peer, string, error) {
	c.calls++
	c.symbols = append([]string(nil), symbols...)
	for _, symbol := range symbols {
		if c.unknown[symbol] {
			return nil, "test", fmt.Errorf("empty directory response for symbols %v: %w", symbols, ill_db.ErrDirectoryEntryNotFound)
		}
	}
	return c.peers, "test", c.err
}

func (c *recordingPeerCache) GetBranchSymbolsByPeerId(_ common.ExtendedContext, _ string) ([]ill_db.BranchSymbol, error) {
	return c.branchSymbols, c.err
}

func testCtx() common.ExtendedContext {
	return common.CreateExtCtxWithArgs(context.Background(), &common.LoggerArgs{})
}
func fixedClock() time.Time              { return time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC) }
func fixedTime(value string) time.Time   { parsed, _ := time.Parse(time.RFC3339, value); return parsed }
func pgText(value string) pgtype.Text    { return pgtype.Text{String: value, Valid: true} }
func stringPointer(value string) *string { return &value }

func validPatronBundleData() json.RawMessage {
	return json.RawMessage(`{
      "patronRequest":{"id":"pr-1","createdAt":"2026-08-01T10:00:00Z","updatedAt":"2026-08-02T10:00:00Z","illRequest":{"header":{"requestingAgencyId":{"agencyIdType":{"#text":"ISIL"},"agencyIdValue":"REQ"},"supplyingAgencyId":{"agencyIdType":{"#text":"ISIL"},"agencyIdValue":"SUP"},"timestamp":"2026-08-01T10:00:00Z","requestingAgencyRequestId":"pr-1"},"bibliographicInfo":{"title":"Test title"},"serviceInfo":{"serviceType":"Loan"}},"state":"SENT","side":"borrowing","requesterSymbol":"ISIL:REQ","requesterRequestId":"pr-1","needsAttention":false,"stateModel":"default"},
      "items":[{"id":"item-1","barcode":"barcode-1","lmsRequestId":"lms-1","lmsItemId":"lms-item-1","createdAt":"2026-08-01T10:01:00Z"}],
      "notifications":[{"id":"note-1","fromSymbol":"ISIL:REQ","toSymbol":"ISIL:SUP","direction":"sent","kind":"note","cost":1.25,"receipt":"SENT","createdAt":"2026-08-01T10:02:00Z","acknowledgedAt":"2026-08-01T10:03:00Z"}],
      "illTransaction":{"id":"ill-1","timestamp":"2026-08-01T10:00:00Z","requesterSymbol":"ISIL:REQ","requesterRequestID":"pr-1","supplierSymbol":"ISIL:SUP","illTransactionData":{"bibliographicInfo":{}}},
      "locatedSuppliers":[{"id":"located-1","supplierSymbol":"ISIL:SUP","ordinal":1,"supplierStatus":"selected","localSupplier":false}]
    }`)
}

func mutatePatronBundleData(t *testing.T, mutate func(map[string]any)) json.RawMessage {
	t.Helper()
	var bundle map[string]any
	require.NoError(t, json.Unmarshal(validPatronBundleData(), &bundle))
	mutate(bundle)
	data, err := json.Marshal(bundle)
	require.NoError(t, err)
	return data
}

func validTemplateData() json.RawMessage {
	return json.RawMessage(`{"title":"Title","purpose":"email","body":"Body","contentType":"text","labels":["first"],"audience":"patron"}`)
}
func validBatchActionData() json.RawMessage {
	return json.RawMessage(`{"actionName":"request-aging","batchQuery":"state==NEW","schedule":"FREQ=DAILY;BYHOUR=6;BYMINUTE=0","title":"Daily aging"}`)
}

func TestImportLocatedSupplierSelectedItem(t *testing.T) {
	repo := &recordingImportRepo{patronResult: importdb.Result{Outcome: importdb.OutcomeImported}}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "peer-requester"}, {ID: "peer-supplier"}}}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{terminal: true}, fixedClock)
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		supplier := bundle["locatedSuppliers"].([]any)[0].(map[string]any)
		supplier["localID"] = "bib-1"
		supplier["itemID"] = "copy-2"
		supplier["holdingsPolicyResolved"] = true
	})
	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyUpdate, "ISIL:REQ", data)
	require.NoError(t, err)
	require.Len(t, repo.patron.LocatedSuppliers, 1)
	assert.Equal(t, pgText("bib-1"), repo.patron.LocatedSuppliers[0].LocalID)
	assert.Equal(t, pgText("copy-2"), repo.patron.LocatedSuppliers[0].ItemID)
	assert.Equal(t, pgtype.Bool{Valid: true, Bool: true}, repo.patron.LocatedSuppliers[0].HoldingsPolicyResolved)
}

func TestImportNotificationCode(t *testing.T) {
	repo := &recordingImportRepo{patronResult: importdb.Result{Outcome: importdb.OutcomeImported}}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "peer-requester"}, {ID: "peer-supplier"}}}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{terminal: true}, fixedClock)
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		notification := bundle["notifications"].([]any)[0].(map[string]any)
		notification["kind"] = "cancellation_reason"
		notification["code"] = "LocalCode"
		notification["codeDescription"] = "Library-defined reason"
	})

	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyUpdate, "ISIL:REQ", data)

	require.NoError(t, err)
	require.Len(t, repo.patron.Notifications, 1)
	n := repo.patron.Notifications[0]
	assert.Equal(t, pr_db.NotificationKindCancellationReason, n.Kind)
	assert.Equal(t, pgText("LocalCode"), n.Code)
	assert.Equal(t, pgText("Library-defined reason"), n.CodeDescription)
}

func TestImportNotificationRejectsLegacyCondition(t *testing.T) {
	repo := &recordingImportRepo{patronResult: importdb.Result{Outcome: importdb.OutcomeImported}}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "peer-requester"}, {ID: "peer-supplier"}}}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{terminal: true}, fixedClock)
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		notification := bundle["notifications"].([]any)[0].(map[string]any)
		notification["kind"] = "condition"
		notification["condition"] = "NoReproduction"
	})

	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyUpdate, "ISIL:REQ", data)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "condition")
}

func TestImportPatronRequestRejectsBibRecordID(t *testing.T) {
	repo := &recordingImportRepo{patronResult: importdb.Result{Outcome: importdb.OutcomeImported}}
	cache := &recordingPeerCache{peers: []ill_db.Peer{{ID: "peer-requester"}, {ID: "peer-supplier"}}}
	importer := newImporter(repo, cache, nil, &recordingStateValidator{terminal: true}, fixedClock)
	data := mutatePatronBundleData(t, func(bundle map[string]any) {
		bundle["patronRequest"].(map[string]any)["bibRecordId"] = "shared-record"
	})
	_, _, err := importer.importPatronRequest(testCtx(), importdb.ConflictPolicyUpdate, "ISIL:REQ", data)
	require.ErrorContains(t, err, "bibRecordId")
	assert.Empty(t, repo.patron.PatronRequest.ID)
}
