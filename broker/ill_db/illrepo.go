package ill_db

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/indexdata/crosslink/broker/adapter"
	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/repo"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

type IllRepo interface {
	SaveAvailabilityAttempt(ctx common.ExtendedContext, params SaveAvailabilityAttemptParams) error
	GetAvailabilityAttempt(ctx common.ExtendedContext, transactionID string) (AvailabilityAttempt, error)
	DeleteAvailabilityAttempt(ctx common.ExtendedContext, transactionID string) error
	SaveRotaAudit(ctx common.ExtendedContext, transactionID string, name, user string, data map[string]any) error
	RotaRequestClosed(ctx common.ExtendedContext, transactionID string) (bool, error)
	RotaRequestCancelled(ctx common.ExtendedContext, transactionID, brokerSymbol string) (bool, error)
	repo.Transactional[IllRepo]
	SaveIllTransaction(ctx common.ExtendedContext, params SaveIllTransactionParams) (IllTransaction, error)
	GetIllTransactionByRequesterRequestId(ctx common.ExtendedContext, requesterRequestID pgtype.Text) (IllTransaction, error)
	GetIllTransactionByRequesterRequestIdForUpdate(ctx common.ExtendedContext, requesterRequestID pgtype.Text) (IllTransaction, error)
	GetIllTransactionById(ctx common.ExtendedContext, id string) (IllTransaction, error)
	GetIllTransactionByIdForUpdate(ctx common.ExtendedContext, id string) (IllTransaction, error)
	ListIllTransactions(ctx common.ExtendedContext, params ListIllTransactionsParams, cql *string, symbols []string) ([]IllTransaction, int64, error)
	DeleteIllTransaction(ctx common.ExtendedContext, id string) error
	SavePeer(ctx common.ExtendedContext, params SavePeerParams) (Peer, error)
	GetPeerById(ctx common.ExtendedContext, id string) (Peer, error)
	GetRequesterByIllTransactionId(ctx common.ExtendedContext, illTransactionId string) (Peer, error)
	GetPeerBySymbol(ctx common.ExtendedContext, symbol string) (Peer, error)
	ListPeers(ctx common.ExtendedContext, params ListPeersParams, cql *string) ([]Peer, int64, error)
	DeletePeer(ctx common.ExtendedContext, id string) error
	SaveLocatedSupplier(ctx common.ExtendedContext, params SaveLocatedSupplierParams) (LocatedSupplier, error)
	SkipLocatedSuppliersByIllTransaction(ctx common.ExtendedContext, id string) error
	SkipLocatedSuppliersByIllTransactionAndStatus(ctx common.ExtendedContext, id string, status pgtype.Text) error
	GetLocatedSuppliersByIllTransactionAndStatus(ctx common.ExtendedContext, params GetLocatedSuppliersByIllTransactionAndStatusParams) ([]LocatedSupplier, error)
	GetLocatedSuppliersByIllTransaction(ctx common.ExtendedContext, id string) ([]LocatedSupplier, int64, error)
	GetLocatedSuppliersByIllTransactionForUpdate(ctx common.ExtendedContext, id string) ([]LocatedSupplier, error)
	GetLocatedSuppliersWithPeerByIllTransaction(ctx common.ExtendedContext, id string) ([]GetLocatedSuppliersWithPeerByIllTransactionRow, int64, error)
	GetLocatedSupplierByIllTransactionAndSupplierForUpdate(ctx common.ExtendedContext, params GetLocatedSupplierByIllTransactionAndSupplierForUpdateParams) (LocatedSupplier, error)
	GetLocatedSupplierByIdForUpdate(ctx common.ExtendedContext, id string) (LocatedSupplier, error)
	GetLocatedSupplierByIllTransactionAndSymbol(ctx common.ExtendedContext, id, symbol string) (LocatedSupplier, error)
	GetLocatedSupplierByIllTransactionAndSymbolForUpdate(ctx common.ExtendedContext, id, symbol string) (LocatedSupplier, error)
	GetSelectedSupplierForIllTransaction(ctx common.ExtendedContext, illTransId string) (LocatedSupplier, error)
	GetLocatedSupplierByPeerId(ctx common.ExtendedContext, peerId string) ([]LocatedSupplier, error)
	GetIllTransactionByRequesterId(ctx common.ExtendedContext, peerId pgtype.Text) ([]IllTransaction, error)
	GetCachedPeerByDirectoryEntryID(ctx common.ExtendedContext, id uuid.UUID, directoryAdapter adapter.DirectoryLookupAdapter) (Peer, string, error)
	CacheDirectoryEntry(ctx common.ExtendedContext, entry adapter.DirectoryEntry) (Peer, error)
	GetCachedPeersBySymbols(ctx common.ExtendedContext, symbols []string, directoryAdapter adapter.DirectoryLookupAdapter) ([]Peer, string, error)
	SaveSymbol(ctx common.ExtendedContext, params SaveSymbolParams) (Symbol, error)
	DeleteSymbolByPeerId(ctx common.ExtendedContext, peerId string) error
	GetSymbolsByPeerId(ctx common.ExtendedContext, peerId string) ([]Symbol, error)
	SaveBranchSymbol(ctx common.ExtendedContext, params SaveBranchSymbolParams) (BranchSymbol, error)
	GetBranchSymbolsByPeerId(ctx common.ExtendedContext, peerId string) ([]BranchSymbol, error)
	GetExclusiveBranchSymbolsByPeerId(ctx common.ExtendedContext, peerId string) ([]BranchSymbol, error)
	DeleteBranchSymbolByPeerId(ctx common.ExtendedContext, peerId string) error
}

type PgIllRepo struct {
	repo.PgBaseRepo[IllRepo]
	queries Queries
}

// delegate transaction handling to Base
func (r *PgIllRepo) WithTxFunc(ctx common.ExtendedContext, fn func(IllRepo) error) error {
	return r.PgBaseRepo.WithTxFunc(ctx, r, fn)
}

func CreateIllRepo(dbPool *pgxpool.Pool) IllRepo {
	illRepo := new(PgIllRepo)
	illRepo.Pool = dbPool
	return illRepo
}

// DerivedRepo
func (r *PgIllRepo) CreateWithPgBaseRepo(base *repo.PgBaseRepo[IllRepo]) IllRepo {
	eventRepo := new(PgIllRepo)
	eventRepo.PgBaseRepo = *base
	return eventRepo
}

func (r *PgIllRepo) SaveIllTransaction(ctx common.ExtendedContext, params SaveIllTransactionParams) (IllTransaction, error) {
	row, err := r.queries.SaveIllTransaction(ctx, r.GetConnOrTx(), params)
	return row.IllTransaction, err
}

func (r *PgIllRepo) GetIllTransactionByRequesterRequestId(ctx common.ExtendedContext, requesterRequestID pgtype.Text) (IllTransaction, error) {
	row, err := r.queries.GetIllTransactionByRequesterRequestId(ctx, r.GetConnOrTx(), requesterRequestID)
	return row.IllTransaction, err
}

func (r *PgIllRepo) GetIllTransactionByRequesterRequestIdForUpdate(ctx common.ExtendedContext, requesterRequestID pgtype.Text) (IllTransaction, error) {
	row, err := r.queries.GetIllTransactionByRequesterRequestIdForUpdate(ctx, r.GetConnOrTx(), requesterRequestID)
	return row.IllTransaction, err
}

func (r *PgIllRepo) GetIllTransactionById(ctx common.ExtendedContext, id string) (IllTransaction, error) {
	row, err := r.queries.GetIllTransactionById(ctx, r.GetConnOrTx(), id)
	return row.IllTransaction, err
}

func (r *PgIllRepo) GetIllTransactionByIdForUpdate(ctx common.ExtendedContext, id string) (IllTransaction, error) {
	row, err := r.queries.GetIllTransactionByIdForUpdate(ctx, r.GetConnOrTx(), id)
	return row.IllTransaction, err
}

func (r *PgIllRepo) ListIllTransactions(ctx common.ExtendedContext, params ListIllTransactionsParams, cql *string, symbols []string) ([]IllTransaction, int64, error) {
	rows, err := r.queries.ListIllTransactionsCql(ctx, r.GetConnOrTx(), params, cql, symbols)
	var transactions []IllTransaction
	var fullCount int64
	if err == nil {
		if len(rows) > 0 {
			fullCount = rows[0].FullCount
			for _, r := range rows {
				fullCount = r.FullCount
				transactions = append(transactions, r.IllTransaction)
			}
		} else {
			params.Limit = 1
			params.Offset = 0
			rows, err = r.queries.ListIllTransactionsCql(ctx, r.GetConnOrTx(), params, cql, symbols)
			if err == nil && len(rows) > 0 {
				fullCount = rows[0].FullCount
			}
		}
	}
	return transactions, fullCount, err
}

func (r *PgIllRepo) DeleteIllTransaction(ctx common.ExtendedContext, id string) error {
	return r.queries.DeleteIllTransaction(ctx, r.GetConnOrTx(), id)
}

func (r *PgIllRepo) GetPeerById(ctx common.ExtendedContext, id string) (Peer, error) {
	row, err := r.queries.GetPeerById(ctx, r.GetConnOrTx(), id)
	return row.Peer, err
}

func (r *PgIllRepo) GetRequesterByIllTransactionId(ctx common.ExtendedContext, illTransactionId string) (Peer, error) {
	row, err := r.queries.GetRequesterByIllTransactionId(ctx, r.GetConnOrTx(), illTransactionId)
	return row.Peer, err
}

func (r *PgIllRepo) GetPeerBySymbol(ctx common.ExtendedContext, symbol string) (Peer, error) {
	row, err := r.queries.GetPeerBySymbol(ctx, r.GetConnOrTx(), symbol)
	return row.Peer, err
}

func (r *PgIllRepo) ListPeers(ctx common.ExtendedContext, params ListPeersParams, cql *string) ([]Peer, int64, error) {
	rows, err := r.queries.ListPeersCql(ctx, r.GetConnOrTx(), params, cql)
	var peers []Peer
	var fullCount int64
	if err == nil {
		for _, r := range rows {
			fullCount = r.FullCount
			peers = append(peers, r.Peer)
		}
	}
	return peers, fullCount, err
}

func (r *PgIllRepo) GetLocatedSuppliersByIllTransactionAndStatus(ctx common.ExtendedContext, params GetLocatedSuppliersByIllTransactionAndStatusParams) ([]LocatedSupplier, error) {
	rows, err := r.queries.GetLocatedSuppliersByIllTransactionAndStatus(ctx, r.GetConnOrTx(), params)
	var suppliers []LocatedSupplier
	if err == nil {
		for _, r := range rows {
			suppliers = append(suppliers, r.LocatedSupplier)
		}
	}
	return suppliers, err
}

func (r *PgIllRepo) SavePeer(ctx common.ExtendedContext, params SavePeerParams) (Peer, error) {
	row, err := r.queries.SavePeer(ctx, r.GetConnOrTx(), params)
	return row.Peer, err
}

func (r *PgIllRepo) DeletePeer(ctx common.ExtendedContext, id string) error {
	return r.queries.DeletePeer(ctx, r.GetConnOrTx(), id)
}

func (r *PgIllRepo) SaveLocatedSupplier(ctx common.ExtendedContext, params SaveLocatedSupplierParams) (LocatedSupplier, error) {
	row, err := r.queries.SaveLocatedSupplier(ctx, r.GetConnOrTx(), params)
	return row.LocatedSupplier, err
}

func (r *PgIllRepo) SkipLocatedSuppliersByIllTransaction(ctx common.ExtendedContext, id string) error {
	return r.queries.UpdateLocatedSuppliersStatusByIllTransaction(ctx, r.GetConnOrTx(), UpdateLocatedSuppliersStatusByIllTransactionParams{
		IllTransactionID: id,
		SupplierStatus:   SupplierStateSkippedPg,
	})
}

func (r *PgIllRepo) SkipLocatedSuppliersByIllTransactionAndStatus(ctx common.ExtendedContext, id string, status pgtype.Text) error {
	return r.queries.UpdateLocatedSuppliersStatusByIllTransactionAndCurrentStatus(ctx, r.GetConnOrTx(), UpdateLocatedSuppliersStatusByIllTransactionAndCurrentStatusParams{
		NewStatus:        SupplierStateSkippedPg,
		IllTransactionID: id,
		CurrentStatus:    status,
	})
}

func (r *PgIllRepo) GetLocatedSupplierByIllTransactionAndSupplierForUpdate(ctx common.ExtendedContext, params GetLocatedSupplierByIllTransactionAndSupplierForUpdateParams) (LocatedSupplier, error) {
	row, err := r.queries.GetLocatedSupplierByIllTransactionAndSupplierForUpdate(ctx, r.GetConnOrTx(), params)
	return row.LocatedSupplier, err
}

func (r *PgIllRepo) GetLocatedSupplierByIdForUpdate(ctx common.ExtendedContext, id string) (LocatedSupplier, error) {
	row, err := r.queries.GetLocatedSupplierByIdForUpdate(ctx, r.GetConnOrTx(), id)
	return row.LocatedSupplier, err
}

func (r *PgIllRepo) GetLocatedSupplierByIllTransactionAndSymbol(ctx common.ExtendedContext, illTransId, symbol string) (LocatedSupplier, error) {
	row, err := r.queries.GetLocatedSupplierByIllTransactionAndSymbol(ctx, r.GetConnOrTx(), GetLocatedSupplierByIllTransactionAndSymbolParams{
		IllTransactionID: illTransId,
		SupplierSymbol:   symbol,
	})
	return row.LocatedSupplier, err
}

func (r *PgIllRepo) GetLocatedSupplierByIllTransactionAndSymbolForUpdate(ctx common.ExtendedContext, illTransId, symbol string) (LocatedSupplier, error) {
	row, err := r.queries.GetLocatedSupplierByIllTransactionAndSymbolForUpdate(ctx, r.GetConnOrTx(), GetLocatedSupplierByIllTransactionAndSymbolForUpdateParams{
		IllTransactionID: illTransId,
		SupplierSymbol:   symbol,
	})
	return row.LocatedSupplier, err
}

// GetLocatedSuppliersByIllTransactionForUpdate locks supplier rows until the
// enclosing transaction ends. Call it through a transaction-backed repository.
func (r *PgIllRepo) GetLocatedSuppliersByIllTransactionForUpdate(ctx common.ExtendedContext, id string) ([]LocatedSupplier, error) {
	return r.queries.GetLocatedSuppliersByIllTransactionForUpdate(ctx, r.GetConnOrTx(), id)
}

func (r *PgIllRepo) GetLocatedSuppliersByIllTransaction(ctx common.ExtendedContext, id string) ([]LocatedSupplier, int64, error) {
	rows, err := r.queries.GetLocatedSuppliersByIllTransaction(ctx, r.GetConnOrTx(), id)
	var suppliers []LocatedSupplier
	var fullCount int64
	if err == nil {
		for _, r := range rows {
			fullCount = r.FullCount
			suppliers = append(suppliers, r.LocatedSupplier)
		}
	}
	return suppliers, fullCount, err
}

func (r *PgIllRepo) GetLocatedSuppliersWithPeerByIllTransaction(ctx common.ExtendedContext, id string) ([]GetLocatedSuppliersWithPeerByIllTransactionRow, int64, error) {
	rows, err := r.queries.GetLocatedSuppliersWithPeerByIllTransaction(ctx, r.GetConnOrTx(), id)
	var fullCount int64
	if len(rows) > 0 {
		fullCount = rows[0].FullCount
	}
	return rows, fullCount, err
}

func (r *PgIllRepo) GetSelectedSupplierForIllTransaction(ctx common.ExtendedContext, illTransId string) (LocatedSupplier, error) {
	selSup, err := r.GetLocatedSuppliersByIllTransactionAndStatus(ctx, GetLocatedSuppliersByIllTransactionAndStatusParams{
		IllTransactionID: illTransId,
		SupplierStatus:   SupplierStateSelectedPg,
	})
	if err != nil {
		return LocatedSupplier{}, err
	}
	return getSelectedSupplierForIllTransactionForCommon(selSup, illTransId)
}

func (r *PgIllRepo) SaveSymbol(ctx common.ExtendedContext, params SaveSymbolParams) (Symbol, error) {
	sym, err := r.queries.SaveSymbol(ctx, r.GetConnOrTx(), params)
	return sym.Symbol, err
}

func (r *PgIllRepo) SaveBranchSymbol(ctx common.ExtendedContext, params SaveBranchSymbolParams) (BranchSymbol, error) {
	sym, err := r.queries.SaveBranchSymbol(ctx, r.GetConnOrTx(), params)
	return sym.BranchSymbol, err
}

func (r *PgIllRepo) GetSymbolsByPeerId(ctx common.ExtendedContext, peerId string) ([]Symbol, error) {
	rows, err := r.queries.GetSymbolsByPeerId(ctx, r.GetConnOrTx(), peerId)
	var symbols []Symbol
	if err == nil {
		for _, r := range rows {
			symbols = append(symbols, r.Symbol)
		}
	}
	return symbols, err
}

func (r *PgIllRepo) GetBranchSymbolsByPeerId(ctx common.ExtendedContext, peerId string) ([]BranchSymbol, error) {
	rows, err := r.queries.GetBranchSymbolsByPeerId(ctx, r.GetConnOrTx(), peerId)
	var symbols []BranchSymbol
	if err == nil {
		for _, r := range rows {
			symbols = append(symbols, r.BranchSymbol)
		}
	}
	return symbols, err
}

func (r *PgIllRepo) DeleteSymbolByPeerId(ctx common.ExtendedContext, peerId string) error {
	return r.queries.DeleteSymbolByPeerId(ctx, r.GetConnOrTx(), peerId)
}

func (r *PgIllRepo) DeleteBranchSymbolByPeerId(ctx common.ExtendedContext, peerId string) error {
	return r.queries.DeleteBranchSymbolsByPeerId(ctx, r.GetConnOrTx(), peerId)
}

func (r *PgIllRepo) GetIllTransactionByRequesterId(ctx common.ExtendedContext, peerId pgtype.Text) ([]IllTransaction, error) {
	rows, err := r.queries.GetIllTransactionByRequesterId(ctx, r.GetConnOrTx(), peerId)
	var trans []IllTransaction
	if err == nil {
		for _, r := range rows {
			trans = append(trans, r.IllTransaction)
		}
	}
	return trans, err
}

func (r *PgIllRepo) GetLocatedSupplierByPeerId(ctx common.ExtendedContext, peerId string) ([]LocatedSupplier, error) {
	rows, err := r.queries.GetLocatedSupplierByPeerId(ctx, r.GetConnOrTx(), peerId)
	var suppliers []LocatedSupplier
	if err == nil {
		for _, r := range rows {
			suppliers = append(suppliers, r.LocatedSupplier)
		}
	}
	return suppliers, err
}

func getSelectedSupplierForIllTransactionForCommon(selSup []LocatedSupplier, illTransId string) (LocatedSupplier, error) {
	if len(selSup) == 1 {
		return selSup[0], nil
	} else if len(selSup) == 0 {
		return LocatedSupplier{}, fmt.Errorf("did not find selected supplier for ILL transaction '%s': %w", illTransId, pgx.ErrNoRows)
	} else {
		return LocatedSupplier{}, fmt.Errorf("too many selected suppliers found for ILL transaction '%s': %w", illTransId, pgx.ErrTooManyRows)
	}
}

// ErrDirectoryEntryNotFound means a successful directory lookup found no matching entry.
var ErrDirectoryEntryNotFound = errors.New("directory entry not found")

// GetCachedPeerByDirectoryEntryID shares the peer cache and refresh policy with symbol lookups.
// Directory UUIDs are stored in CustomData; they are distinct from local peer IDs.
func (r *PgIllRepo) GetCachedPeerByDirectoryEntryID(ctx common.ExtendedContext, id uuid.UUID, directoryAdapter adapter.DirectoryLookupAdapter) (Peer, string, error) {
	row, err := r.queries.GetPeerByDirectoryEntryId(ctx, r.GetConnOrTx(), id.String())
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Peer{}, "<cached>", err
	}
	found := err == nil
	peer := row.Peer
	if found && !peerNeedsRefresh(peer) {
		return peer, "<cached>", nil
	}
	entries, query, err := directoryAdapter.Lookup(ctx, adapter.DirectoryLookupParams{EntryID: id.String()})
	if err != nil {
		return Peer{}, query, err
	}
	var matches []adapter.DirectoryEntry
	for _, entry := range entries {
		if entry.CustomData.Id != nil && *entry.CustomData.Id == id {
			matches = append(matches, entry)
		}
	}
	if len(entries) == 0 {
		return Peer{}, query, fmt.Errorf("directory entry %s: %w", id, ErrDirectoryEntryNotFound)
	}
	matches, err = adapter.DeduplicateDirectoryEntries(matches)
	if err != nil {
		return Peer{}, query, err
	}
	if len(matches) != 1 {
		return Peer{}, query, fmt.Errorf("directory entry %s: expected one entry, found %d", id, len(matches))
	}
	peer, err = r.storeDirectoryEntry(ctx, peer, found, matches[0])
	return peer, query, err
}

// CacheDirectoryEntry caches a Directory entry the caller has already fetched,
// without asking the Directory again. Like GetCachedPeerByDirectoryEntryID, it
// returns a cached peer unchanged unless that peer is due for a refresh.
func (r *PgIllRepo) CacheDirectoryEntry(ctx common.ExtendedContext, entry adapter.DirectoryEntry) (Peer, error) {
	if entry.CustomData.Id == nil {
		return Peer{}, errors.New("directory entry has no id")
	}
	row, err := r.queries.GetPeerByDirectoryEntryId(ctx, r.GetConnOrTx(), entry.CustomData.Id.String())
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Peer{}, err
	}
	found := err == nil
	if found && !peerNeedsRefresh(row.Peer) {
		return row.Peer, nil
	}
	return r.storeDirectoryEntry(ctx, row.Peer, found, entry)
}

// storeDirectoryEntry creates a peer for the entry or, when found is set, refreshes peer from it.
func (r *PgIllRepo) storeDirectoryEntry(ctx common.ExtendedContext, peer Peer, found bool, entry adapter.DirectoryEntry) (Peer, error) {
	if !found {
		return r.createNewPeer(ctx, entry)
	}
	// The entry was looked up without its child entries, so retain the cached branch relationships.
	branches, err := r.GetBranchSymbolsByPeerId(ctx, peer.ID)
	if err != nil {
		return Peer{}, err
	}
	for _, branch := range branches {
		entry.BranchSymbols = append(entry.BranchSymbols, branch.SymbolValue)
	}
	err = r.WithTxFunc(ctx, func(txRepo IllRepo) error {
		peer, err = txRepo.(*PgIllRepo).updateExistingPeer(ctx, peer, entry)
		return err
	})
	return peer, err
}

func peerNeedsRefresh(peer Peer) bool {
	return peer.RefreshPolicy == RefreshPolicyTransaction && time.Now().UTC().After(peer.RefreshTime.Time.Add(PeerRefreshInterval))
}

func (r *PgIllRepo) GetCachedPeersBySymbols(ctx common.ExtendedContext, lookupSymbols []string, directoryAdapter adapter.DirectoryLookupAdapter) ([]Peer, string, error) {
	symbolToPeer, symbolsToFetch := r.mapSymbolsAndFilterStale(ctx, lookupSymbols)
	if len(symbolsToFetch) == 0 {
		return getSliceFromMapInOrder(symbolToPeer, lookupSymbols), "<cached>", nil
	}
	dirEntries, query, err := directoryAdapter.Lookup(ctx, adapter.DirectoryLookupParams{
		Symbols: symbolsToFetch,
	})
	if err != nil {
		ctx.Logger().Warn("failed to lookup directory, non-cached symbols will be ignored", "symbols", symbolsToFetch, "error", err)
		return getSliceFromMapInOrder(symbolToPeer, lookupSymbols), query, err
	}
	if len(dirEntries) == 0 {
		ctx.Logger().Warn("empty directory response, non-cached symbols will be ignored", "symbols", symbolsToFetch)
		return getSliceFromMapInOrder(symbolToPeer, lookupSymbols), query, fmt.Errorf("empty directory response for symbols %v: %w", symbolsToFetch, ErrDirectoryEntryNotFound)
	}
	// directory lookup might return additional entries (e.g branches) or entries with new, duplicate or missing symbols
	// we iterate over all entries to eagerly refresh local data but ensure that the result list depends on the lookupSymbols
	for _, dirEntry := range dirEntries {
		if len(dirEntry.Symbols) == 0 {
			continue
		}
		var peer Peer
		for _, sym := range dirEntry.Symbols {
			peer, err = r.GetPeerBySymbol(ctx, sym)
			if err == nil || !errors.Is(err, pgx.ErrNoRows) {
				break
			}
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return getSliceFromMapInOrder(symbolToPeer, lookupSymbols), query, fmt.Errorf("read peer for symbols %v: %w", dirEntry.Symbols, err)
		}
		// Prefer the UUID identity even if a legacy symbol peer was found. A
		// direct-ID lookup may have cached the directory entry independently.
		if dirEntry.CustomData.Id != nil {
			row, lookupErr := r.queries.GetPeerByDirectoryEntryId(ctx, r.GetConnOrTx(), dirEntry.CustomData.Id.String())
			if lookupErr == nil {
				peer, err = row.Peer, nil
			} else if !errors.Is(lookupErr, pgx.ErrNoRows) {
				return getSliceFromMapInOrder(symbolToPeer, lookupSymbols), query, fmt.Errorf("read directory peer %s: %w", dirEntry.CustomData.Id, lookupErr)
			}
		}
		if err == nil {
			peer, err = r.refreshExistingPeer(ctx, peer, dirEntry)
		} else {
			peer, err = r.createNewPeer(ctx, dirEntry)
		}
		if err != nil {
			return getSliceFromMapInOrder(symbolToPeer, lookupSymbols), query, fmt.Errorf("cache peer for symbols %v: %w", dirEntry.Symbols, err)
		}
		// see if the peer was in the refresh list, if so add it to the result
		for _, sym := range dirEntry.Symbols {
			if slices.Contains(symbolsToFetch, sym) {
				symbolToPeer[sym] = peer
				break
			}
		}
	}
	return getSliceFromMapInOrder(symbolToPeer, lookupSymbols), query, nil
}

// refreshExistingPeer respects the peer's refresh policy while adding discovered
// associations. It retries against the UUID winner if a direct-ID cache fill
// committed after the caller's UUID recheck.
func (r *PgIllRepo) refreshExistingPeer(ctx common.ExtendedContext, peer Peer, dirEntry adapter.DirectoryEntry) (Peer, error) {
	update := func(target Peer) (Peer, error) {
		var updated Peer
		err := r.WithTxFunc(ctx, func(txRepo IllRepo) error {
			if !peerNeedsRefresh(target) {
				// A UUID lookup may select a never-refresh or still-fresh peer.
				// Attach discovered symbols without replacing metadata or removing
				// existing associations, including when retrying a UUID conflict.
				updated = target
				return txRepo.(*PgIllRepo).addPeerAssociations(ctx, target.ID, dirEntry)
			}
			var err error
			updated, err = txRepo.(*PgIllRepo).updateExistingPeer(ctx, target, dirEntry)
			return err
		})
		if err != nil {
			return Peer{}, err
		}
		return updated, nil
	}
	updated, err := update(peer)
	var pgErr *pgconn.PgError
	if dirEntry.CustomData.Id == nil || !errors.As(err, &pgErr) ||
		pgErr.Code != "23505" || pgErr.ConstraintName != "peer_directory_entry_id_idx" {
		return updated, err
	}
	// The failed transaction has rolled back. Read the committed winner in a
	// fresh statement, then retry once with its counters and local identity.
	winner, lookupErr := r.queries.GetPeerByDirectoryEntryId(ctx, r.GetConnOrTx(), dirEntry.CustomData.Id.String())
	if lookupErr != nil {
		return Peer{}, fmt.Errorf("resolve directory peer after cache conflict: %w", errors.Join(err, lookupErr))
	}
	return update(winner.Peer)
}

func (r *PgIllRepo) addPeerAssociations(ctx common.ExtendedContext, peerID string, dirEntry adapter.DirectoryEntry) error {
	for _, symbol := range dirEntry.Symbols {
		if _, err := r.SaveSymbol(ctx, SaveSymbolParams{SymbolValue: symbol, PeerID: peerID}); err != nil {
			return fmt.Errorf("associate symbol %s with peer %s: %w", symbol, peerID, err)
		}
	}
	for _, symbol := range dirEntry.BranchSymbols {
		if _, err := r.SaveBranchSymbol(ctx, SaveBranchSymbolParams{SymbolValue: symbol, PeerID: peerID}); err != nil {
			return fmt.Errorf("associate branch symbol %s with peer %s: %w", symbol, peerID, err)
		}
	}
	return nil
}

func (r *PgIllRepo) createNewPeer(ctx common.ExtendedContext, dirEntry adapter.DirectoryEntry) (Peer, error) {
	var peer Peer
	var err error
	err = r.WithTxFunc(ctx, func(illRepo IllRepo) error {
		if dirEntry.CustomData.Id != nil {
			txRepo := illRepo.(*PgIllRepo)
			row, createErr := txRepo.queries.CreateDirectoryPeer(ctx, txRepo.GetConnOrTx(), CreateDirectoryPeerParams{
				ID: uuid.NewString(), Name: dirEntry.Name, Url: dirEntry.URL,
				RefreshPolicy: RefreshPolicyTransaction, RefreshTime: GetPgNow(),
				Vendor: string(dirEntry.Vendor), BrokerMode: string(dirEntry.BrokerMode), CustomData: dirEntry.CustomData,
			})
			if errors.Is(createErr, pgx.ErrNoRows) {
				// The conflicting insert has committed. A new statement sees that winner,
				// including when it was created by a concurrent symbol lookup.
				existing, lookupErr := txRepo.queries.GetPeerByDirectoryEntryId(ctx, txRepo.GetConnOrTx(), dirEntry.CustomData.Id.String())
				peer, err = existing.Peer, lookupErr
			} else {
				peer, err = row.Peer, createErr
			}
		} else {
			peer, err = illRepo.SavePeer(ctx, SavePeerParams{
				ID:            uuid.New().String(),
				Url:           dirEntry.URL,
				Name:          dirEntry.Name,
				RefreshPolicy: RefreshPolicyTransaction,
				RefreshTime:   GetPgNow(),
				Vendor:        string(dirEntry.Vendor),
				CustomData:    dirEntry.CustomData,
				BrokerMode:    string(dirEntry.BrokerMode),
			})
		}

		if err != nil {
			ctx.Logger().Warn("could not save peer", "peerId", peer.ID, "symbols", dirEntry.Symbols, "error", err)
			return err
		}
		for _, sym := range dirEntry.Symbols {
			_, err = illRepo.SaveSymbol(ctx, SaveSymbolParams{
				SymbolValue: sym,
				PeerID:      peer.ID,
			})
			if err != nil {
				ctx.Logger().Warn("could not save symbol for peer", "peerId", peer.ID, "symbol", sym, "error", err)
				break
			}
		}
		for _, sym := range dirEntry.BranchSymbols {
			_, err = illRepo.SaveBranchSymbol(ctx, SaveBranchSymbolParams{
				SymbolValue: sym,
				PeerID:      peer.ID,
			})
			if err != nil {
				ctx.Logger().Warn("could not save branch symbol for peer", "peerId", peer.ID, "symbol", sym, "error", err)
				break
			}
		}
		return err
	})
	return peer, err
}

func (r *PgIllRepo) updateExistingPeer(ctx common.ExtendedContext, peer Peer, dirEntry adapter.DirectoryEntry) (Peer, error) {
	peer.Url = dirEntry.URL
	peer.CustomData = dirEntry.CustomData
	peer.Name = dirEntry.Name
	peer.Vendor = string(dirEntry.Vendor)
	peer.BrokerMode = string(dirEntry.BrokerMode)
	peer.RefreshTime = GetPgNow()
	peer, err := r.SavePeer(ctx, SavePeerParams(peer))
	if err != nil {
		ctx.Logger().Warn("could not update peer", "peerId", peer.ID, "symbols", dirEntry.Symbols, "error", err)
		return peer, err
	}
	err = r.DeleteSymbolByPeerId(ctx, peer.ID)
	if err != nil {
		ctx.Logger().Warn("could not delete peer symbols", "peerId", peer.ID, "symbols", dirEntry.Symbols, "error", err)
		return peer, err
	}
	for _, s := range dirEntry.Symbols {
		_, err = r.SaveSymbol(ctx, SaveSymbolParams{
			SymbolValue: s,
			PeerID:      peer.ID,
		})
		if err != nil {
			ctx.Logger().Warn("could not save peer symbol", "peerId", peer.ID, "symbol", s, "error", err)
			return peer, err
		}
	}
	err = r.DeleteBranchSymbolByPeerId(ctx, peer.ID)
	if err != nil {
		ctx.Logger().Warn("could not delete peer branch symbols", "peerId", peer.ID, "symbols", dirEntry.BranchSymbols, "error", err)
		return peer, err
	}
	for _, s := range dirEntry.BranchSymbols {
		_, err = r.SaveBranchSymbol(ctx, SaveBranchSymbolParams{
			SymbolValue: s,
			PeerID:      peer.ID,
		})
		if err != nil {
			ctx.Logger().Warn("could not save peer branch symbol", "peerId", peer.ID, "symbol", s, "error", err)
			return peer, err
		}
	}
	return peer, nil
}

func (r *PgIllRepo) mapSymbolsAndFilterStale(ctx common.ExtendedContext, symbols []string) (map[string]Peer, []string) {
	var symbolsToFetch []string
	symbolToPeer := make(map[string]Peer)
	for _, sym := range symbols {
		peer, err := r.GetPeerBySymbol(ctx, sym)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				symbolsToFetch = append(symbolsToFetch, sym)
			} else {
				ctx.Logger().Error("failed to read peer", "symbol", sym, "error", err)
			}
		} else {
			if peerNeedsRefresh(peer) {
				symbolsToFetch = append(symbolsToFetch, sym)
			} else {
				symbolToPeer[sym] = peer
			}
		}
	}
	return symbolToPeer, symbolsToFetch
}

func (r *PgIllRepo) GetExclusiveBranchSymbolsByPeerId(ctx common.ExtendedContext, peerId string) ([]BranchSymbol, error) {
	rows, err := r.queries.GetExclusiveBranchSymbolsByPeerId(ctx, r.GetConnOrTx(), peerId)
	var symbols []BranchSymbol
	if err == nil {
		for _, r := range rows {
			symbols = append(symbols, r.BranchSymbol)
		}
	}
	return symbols, err
}

func getSliceFromMapInOrder(symbolToPeer map[string]Peer, symbols []string) []Peer {
	peers := make([]Peer, 0, len(symbolToPeer))
	// first add peers that match the original symbols
	for _, sym := range symbols {
		if peer, ok := symbolToPeer[sym]; ok {
			peers = append(peers, peer)
			// remove to avoid duplicate lookup (holding) symbols
			delete(symbolToPeer, sym)
		}
	}
	return peers
}

func GetPgNow() pgtype.Timestamp {
	return pgtype.Timestamp{
		Time:  time.Now().UTC(),
		Valid: true,
	}
}
