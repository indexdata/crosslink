package prservice

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/indexdata/crosslink/broker/adapter"
	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/events"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/jackc/pgx/v5/pgtype"
)

// PickLocationResolver maps an ILS location code to a supplier's Directory entry.
type PickLocationResolver interface {
	LookupPickLocation(ctx common.ExtendedContext, supplierSymbol string, code string) (*dirapi.Entry, error)
}

// LookupPickLocation returns the supplier's first matching Directory entry
// and ensures it is cached as a peer. It returns nil for blank or unmapped codes.
func (a *PatronRequestActionService) LookupPickLocation(ctx common.ExtendedContext, supplierSymbol string, code string) (*dirapi.Entry, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, nil
	}
	if a.directoryLookupAdapter == nil {
		return nil, errors.New("directory lookup adapter not configured")
	}
	entries, _, err := a.directoryLookupAdapter.Lookup(ctx, adapter.DirectoryLookupParams{
		Symbols:          []string{supplierSymbol},
		PickLocationCode: code,
	})
	if err != nil {
		return nil, fmt.Errorf("look up pick location code %q: %w", code, err)
	}
	entries, err = adapter.DeduplicateDirectoryEntries(entries)
	if err != nil {
		return nil, fmt.Errorf("look up pick location code %q: %w", code, err)
	}
	entries = slices.DeleteFunc(entries, func(e adapter.DirectoryEntry) bool { return e.CustomData.Id == nil })
	if len(entries) == 0 {
		return nil, nil
	}
	if len(entries) > 1 {
		ids := make([]string, 0, len(entries))
		for _, e := range entries {
			ids = append(ids, e.CustomData.Id.String())
		}
		ctx.Logger().Warn("using the first of multiple Directory matches for the pick location code",
			"code", code, "supplierSymbol", supplierSymbol, "entryIds", ids)
	}
	entry := entries[0].CustomData
	if _, err := a.illRepo.CacheDirectoryEntry(ctx, entries[0]); err != nil {
		return nil, fmt.Errorf("cache pick location %s: %w", entry.Id, err)
	}
	return &entry, nil
}

func requestHoldingsLocation(request iso18626.Request) (location, shelvingLocation string) {
	if len(request.SupplierInfo) == 0 {
		return "", ""
	}
	return common.ParseSummaryHoldings(request.SupplierInfo[0].SummaryHoldings)
}

func pickLocationID(entry *dirapi.Entry) pgtype.UUID {
	if entry == nil {
		return pgtype.UUID{}
	}
	return pgtype.UUID{Bytes: *entry.Id, Valid: true}
}

// An unmapped code clears the assignment. A failed lookup preserves it.
func (a *PatronRequestActionService) itemPickLocation(ctx common.ExtendedContext, pr pr_db.PatronRequest, location string) pgtype.UUID {
	entry, err := a.LookupPickLocation(ctx, pr.SupplierSymbol.String, location)
	if err != nil {
		ctx.Logger().Warn("keeping the current pick location after lookup failure", "location", location, "error", err)
		return pr.SupplierPickLocationID
	}
	return pickLocationID(entry)
}

// Mappings can be incomplete. Accept unmapped codes and reject only those
// that belong to a different Directory entry.
func (a *PatronRequestActionService) pickLocationAcceptsCode(ctx common.ExtendedContext, pr pr_db.PatronRequest, code string) (bool, error) {
	id := uuid.UUID(pr.SupplierPickLocationID.Bytes)
	peer, _, err := a.illRepo.GetCachedPeerByDirectoryEntryID(ctx, id, a.directoryLookupAdapter)
	if err != nil {
		ctx.Logger().Warn("querying the Directory after a pick location cache read failed", "pickLocationId", id, "error", err)
	} else if lmsConfig := peer.CustomData.LmsConfig; lmsConfig != nil && lmsConfig.PickLocationCodes != nil &&
		slices.Contains(*lmsConfig.PickLocationCodes, code) {
		return true, nil
	}
	// The code may have been added since the last refresh.
	entry, err := a.LookupPickLocation(ctx, pr.SupplierSymbol.String, code)
	if err != nil {
		return false, err
	}
	return entry == nil || *entry.Id == id, nil
}

// Refresh by Directory ID because branches may lack a symbol.
// If the lookup fails, the search view can still use cached data.
func (a *PatronRequestActionService) refreshPickLocation(ctx common.ExtendedContext, pr pr_db.PatronRequest) {
	if !pr.SupplierPickLocationID.Valid {
		return
	}
	id := uuid.UUID(pr.SupplierPickLocationID.Bytes)
	if _, _, err := a.illRepo.GetCachedPeerByDirectoryEntryID(ctx, id, a.directoryLookupAdapter); err != nil {
		ctx.Logger().Warn("using the cached pick location after refresh failure", "pickLocationId", id, "error", err)
	}
}

// Reassignment can proceed without the previous entry's name.
func (a *PatronRequestActionService) pickLocationRef(ctx common.ExtendedContext, id uuid.UUID) events.PickLocationRef {
	ref := events.PickLocationRef{ID: id}
	peer, _, err := a.illRepo.GetCachedPeerByDirectoryEntryID(ctx, id, a.directoryLookupAdapter)
	if err != nil {
		ctx.Logger().Warn("failed to read previous pick location", "pickLocationId", id, "error", err)
		return ref
	}
	ref.Name = peer.CustomData.Name
	return ref
}
