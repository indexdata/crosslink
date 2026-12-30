package prservice

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/indexdata/crosslink/broker/adapter"
	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/events"
	"github.com/indexdata/crosslink/broker/ill_db"
	"github.com/indexdata/crosslink/broker/lms"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Match the supplier symbol on the entry or its immediate parent, as Directory does.
type pickDirectory struct {
	entries []dirapi.Entry
	err     error
	lookups []adapter.DirectoryLookupParams
}

func (d *pickDirectory) Lookup(_ common.ExtendedContext, params adapter.DirectoryLookupParams) ([]adapter.DirectoryEntry, string, error) {
	d.lookups = append(d.lookups, params)
	if d.err != nil {
		return nil, "", d.err
	}
	holds := func(e dirapi.Entry) bool {
		return e.Symbols != nil && slices.ContainsFunc(*e.Symbols, func(s dirapi.Symbol) bool { return s.Authority+":"+s.Symbol == params.Symbols[0] })
	}
	var result []adapter.DirectoryEntry
	for _, e := range d.entries {
		parentHolds := e.Parent != nil && slices.ContainsFunc(d.entries, func(p dirapi.Entry) bool { return *p.Id == *e.Parent && holds(p) })
		if (holds(e) || parentHolds) && slices.Contains(*e.LmsConfig.PickLocationCodes, params.PickLocationCode) {
			result = append(result, adapter.DirectoryEntry{Name: e.Name, CustomData: e})
		}
	}
	return result, "", nil
}

func (d *pickDirectory) FilterAndSort(common.ExtendedContext, []adapter.Supplier, dirapi.Entry, *iso18626.ServiceInfo, *iso18626.BillingInfo, dirapi.LoadBalancingPolicy) ([]adapter.Supplier, adapter.RotaInfo) {
	panic("not used")
}

func pickEntry(name, symbol string, parent *dirapi.Entry, codes ...string) dirapi.Entry {
	id := uuid.New()
	entry := dirapi.Entry{Id: &id, Name: name, LmsConfig: &dirapi.LmsConfig{PickLocationCodes: &codes}}
	if symbol != "" {
		entry.Symbols = pickupSymbols(symbol)
	}
	if parent != nil {
		entry.Parent = parent.Id
	}
	return entry
}

type pickFixture struct {
	inst, branchA, branchB dirapi.Entry
	directory              *pickDirectory
	illRepo                *IllRepoMock
}

func newPickFixture() pickFixture {
	inst := pickEntry("Main library", "SUP1", nil, "MAIN")
	branchA := pickEntry("Branch A", "SUP1-A", &inst, "A1")
	branchB := pickEntry("Branch B", "", &inst, "B1")
	f := pickFixture{inst: inst, branchA: branchA, branchB: branchB, illRepo: new(IllRepoMock)}
	f.directory = &pickDirectory{entries: []dirapi.Entry{inst, branchA, branchB}}
	for _, e := range f.directory.entries {
		f.illRepo.On("GetCachedPeerByDirectoryEntryID", *e.Id, mock.Anything).Return(ill_db.Peer{Name: e.Name, CustomData: e}, "<cached>", nil).Maybe()
	}
	f.illRepo.On("CacheDirectoryEntry", mock.Anything).Return(ill_db.Peer{}, nil).Maybe()
	return f
}

func (f pickFixture) service(repo pr_db.PrRepo) *PatronRequestActionService {
	return &PatronRequestActionService{prRepo: repo, illRepo: f.illRepo, directoryLookupAdapter: f.directory}
}

func pickID(entry dirapi.Entry) pgtype.UUID {
	return pgtype.UUID{Bytes: *entry.Id, Valid: true}
}

func pickLender(symbol string, pickLocation pgtype.UUID) pr_db.PatronRequest {
	return pr_db.PatronRequest{
		ID:                     patronRequestId,
		Side:                   SideLending,
		SupplierSymbol:         getDbText(symbol),
		RequesterSymbol:        getDbText("ISIL:REQ1"),
		SupplierPickLocationID: pickLocation,
	}
}

func requestWithHoldings(location, shelving string) iso18626.Request {
	return iso18626.Request{
		Header:            iso18626.Header{RequestingAgencyRequestId: "req-1"},
		BibliographicInfo: iso18626.BibliographicInfo{SupplierUniqueRecordId: "rec-1", Title: "title"},
		SupplierInfo:      []iso18626.SupplierInfo{{SummaryHoldings: common.FormatSummaryHoldings(location, shelving)}},
	}
}

func TestLookupPickLocation(t *testing.T) {
	f := newPickFixture()
	service := f.service(nil)

	entry, err := service.LookupPickLocation(appCtx, "ISIL:SUP1", "  B1 ")
	require.NoError(t, err)
	require.NotNil(t, entry)
	assert.Equal(t, *f.branchB.Id, *entry.Id, "a branch without symbols is found")
	assert.Equal(t, []adapter.DirectoryLookupParams{{Symbols: []string{"ISIL:SUP1"}, PickLocationCode: "B1"}}, f.directory.lookups)
	f.illRepo.AssertCalled(t, "CacheDirectoryEntry", mock.MatchedBy(func(e adapter.DirectoryEntry) bool { return *e.CustomData.Id == *f.branchB.Id }))
	f.illRepo.AssertNotCalled(t, "GetCachedPeerByDirectoryEntryID", mock.Anything, mock.Anything)

	entry, err = service.LookupPickLocation(appCtx, "ISIL:SUP1", "b1")
	require.NoError(t, err)
	assert.Nil(t, entry, "codes match with case")

	entry, err = service.LookupPickLocation(appCtx, "ISIL:SUP1-A", "B1")
	require.NoError(t, err)
	assert.Nil(t, entry, "a request addressed to a branch only takes that branch")

	lookups := len(f.directory.lookups)
	entry, err = service.LookupPickLocation(appCtx, "ISIL:SUP1", "  ")
	require.NoError(t, err)
	assert.Nil(t, entry)
	assert.Len(t, f.directory.lookups, lookups, "an empty code is not looked up")

	f.directory.err = errors.New("directory down")
	_, err = service.LookupPickLocation(appCtx, "ISIL:SUP1", "B1")
	assert.ErrorContains(t, err, "directory down")
}

func TestLookupPickLocationTakesFirstOwner(t *testing.T) {
	f := newPickFixture()
	*f.branchB.LmsConfig.PickLocationCodes = append(*f.branchB.LmsConfig.PickLocationCodes, "A1")
	f.directory.entries = []dirapi.Entry{f.inst, f.branchA, f.branchB}

	entry, err := f.service(nil).LookupPickLocation(appCtx, "ISIL:SUP1", "A1")
	require.NoError(t, err)
	require.NotNil(t, entry)
	assert.Equal(t, *f.branchA.Id, *entry.Id)
}

type fakePickLocationResolver struct {
	entry        *dirapi.Entry
	err          error
	symbol, code string
}

func (r *fakePickLocationResolver) LookupPickLocation(_ common.ExtendedContext, supplierSymbol string, code string) (*dirapi.Entry, error) {
	r.symbol, r.code = supplierSymbol, code
	return r.entry, r.err
}

func TestHandleRequestMessageSetsPickLocation(t *testing.T) {
	id := uuid.New()
	for _, tc := range []struct {
		name     string
		resolver *fakePickLocationResolver
		want     pgtype.UUID
	}{
		{name: "mapped", resolver: &fakePickLocationResolver{entry: &dirapi.Entry{Id: &id}}, want: pgtype.UUID{Bytes: id, Valid: true}},
		{name: "unmapped", resolver: &fakePickLocationResolver{}},
		{name: "directory fails", resolver: &fakePickLocationResolver{err: errors.New("directory down")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockPrRepo := new(MockPrRepo)
			mockPrRepo.On("GetLendingRequestBySupplierSymbolAndRequesterReqId", "ISIL:SUP1", "req-id-1").Return(pr_db.PatronRequest{}, pgx.ErrNoRows)
			handler := CreatePatronRequestMessageHandler(mockPrRepo, *new(events.EventRepo), *new(ill_db.IllRepo), new(MockEventBus))
			handler.SetAutoActionRunner(&MockAutoActionRunner{})
			handler.SetPickLocationResolver(tc.resolver)
			request := iso18626.Request{
				ServiceInfo: &iso18626.ServiceInfo{ServiceType: iso18626.TypeServiceTypeLoan},
				Header: iso18626.Header{
					RequestingAgencyId:        iso18626.TypeAgencyId{AgencyIdType: iso18626.TypeSchemeValuePair{Text: "ISIL"}, AgencyIdValue: "REQ1"},
					SupplyingAgencyId:         iso18626.TypeAgencyId{AgencyIdType: iso18626.TypeSchemeValuePair{Text: "ISIL"}, AgencyIdValue: "SUP1"},
					RequestingAgencyRequestId: "req-id-1",
				},
				SupplierInfo: []iso18626.SupplierInfo{{SummaryHoldings: common.FormatSummaryHoldings("A1", "Stacks")}},
			}

			status, resp, _, err := handler.handleRequestMessage(appCtx, request)

			require.NoError(t, err)
			assert.Equal(t, events.EventStatusSuccess, status)
			assert.Equal(t, iso18626.TypeMessageStatusOK, resp.RequestConfirmation.ConfirmationHeader.MessageStatus)
			assert.Equal(t, "ISIL:SUP1", tc.resolver.symbol)
			assert.Equal(t, "A1", tc.resolver.code)
			assert.Equal(t, tc.want, mockPrRepo.savedPr.SupplierPickLocationID)
		})
	}
}

func TestEnsureLenderRequestItemPickLocation(t *testing.T) {
	f := newPickFixture()
	handAdded := pr_db.Item{ID: "hand-added", PrID: patronRequestId, Barcode: "hand-added"}
	for _, tc := range []struct {
		name                       string
		items                      []pr_db.Item
		current                    pgtype.UUID
		noRequestLocation          bool
		lmsLocation, lmsShelving   string
		wantLocation, wantShelving string
		want                       pgtype.UUID
	}{
		{name: "LMS location replaces the request's", lmsLocation: "A1", lmsShelving: "Desk",
			wantLocation: "A1", wantShelving: "Desk", want: pickID(f.branchA)},
		{name: "unmapped LMS location clears the id", current: pickID(f.inst), lmsLocation: "UNKNOWN",
			wantLocation: "UNKNOWN"},
		{name: "LMS location without a shelf takes no shelf from the request", lmsLocation: "A1",
			wantLocation: "A1", want: pickID(f.branchA)},
		{name: "no location from the LMS or the request keeps the id", current: pickID(f.branchA), noRequestLocation: true,
			want: pickID(f.branchA)},
		{name: "empty LMS location falls back to the request's", current: pickID(f.inst),
			wantLocation: "B1", wantShelving: "Stacks", want: pickID(f.branchB)},
		{name: "copy reserved after an item added by hand", items: []pr_db.Item{handAdded}, current: pickID(f.branchA), lmsLocation: "B1",
			wantLocation: "B1", wantShelving: "Stacks", want: pickID(f.branchA)},
		{name: "copy reserved after an item added by hand sets an empty pick location", items: []pr_db.Item{handAdded}, lmsLocation: "B1",
			wantLocation: "B1", wantShelving: "Stacks", want: pickID(f.branchB)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &MockPrRepo{savedItems: slices.Clone(tc.items)}
			lmsAdapter := new(mockLmsAdapter)
			lmsAdapter.On("RequestItem", "req-1", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Return(&lms.RequestedItem{RequestID: "lms-1", Barcode: "reserved", Location: tc.lmsLocation, ShelvingLocation: tc.lmsShelving}, nil)

			request := requestWithHoldings("B1", "Stacks")
			if tc.noRequestLocation {
				request = requestWithHoldings("", "")
			}

			pr, _, err := f.service(repo).ensureLenderRequestItem(appCtx, pickLender("ISIL:SUP1", tc.current), lmsAdapter, request)

			require.NoError(t, err)
			saved := repo.savedItems[len(repo.savedItems)-1]
			assert.Equal(t, "reserved", saved.Barcode)
			assert.Equal(t, tc.wantLocation, saved.Location.String)
			assert.Equal(t, tc.wantShelving, saved.ShelvingLocation.String)
			assert.Equal(t, tc.want, pr.SupplierPickLocationID)
			if tc.want != tc.current {
				assert.Equal(t, tc.want, repo.savedPr.SupplierPickLocationID)
			}
		})
	}
}

func TestAttachSelectedLenderItemPickLocation(t *testing.T) {
	f := newPickFixture()
	request := requestWithHoldings("B1", "Stacks")
	request.SupplierInfo[0].BibliographicRecordId = &iso18626.BibliographicRecordId{BibliographicRecordIdentifier: "copy-1"}
	for _, tc := range []struct {
		name    string
		current pgtype.UUID
		want    pgtype.UUID
	}{
		{name: "sets the id when the request has none", want: pickID(f.branchB)},
		{name: "keeps an existing id", current: pickID(f.branchA), want: pickID(f.branchA)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := new(MockPrRepo)

			pr, err := f.service(repo).attachSelectedLenderItem(appCtx, pickLender("ISIL:SUP1", tc.current), request, "copy-1", nil)

			require.NoError(t, err)
			require.Len(t, repo.savedItems, 1)
			assert.Equal(t, "B1", repo.savedItems[0].Location.String)
			assert.Equal(t, "Stacks", repo.savedItems[0].ShelvingLocation.String)
			assert.Equal(t, tc.want, pr.SupplierPickLocationID)
		})
	}
}

func TestAddItemPickLocation(t *testing.T) {
	f := newPickFixture()
	existing := pr_db.Item{ID: "existing", PrID: patronRequestId, Barcode: "existing"}
	for _, tc := range []struct {
		name       string
		symbol     string
		items      []pr_db.Item
		current    pgtype.UUID
		location   string
		want       pgtype.UUID
		wantChange *events.PickLocationChange
		wantError  string
	}{
		{name: "first item sets a first pick location", location: "A1", want: pickID(f.branchA)},
		{name: "first item replaces another pick location", current: pickID(f.branchA), location: "B1", want: pickID(f.branchB),
			wantChange: &events.PickLocationChange{
				Previous: events.PickLocationRef{ID: *f.branchA.Id, Name: "Branch A"},
				New:      events.PickLocationRef{ID: *f.branchB.Id, Name: "Branch B"},
			}},
		{name: "first item from the same entry", current: pickID(f.branchA), location: "A1", want: pickID(f.branchA)},
		{name: "first item without a location", current: pickID(f.branchA), want: pickID(f.branchA)},
		{name: "first item with an unmapped location", current: pickID(f.branchA), location: "UNKNOWN", want: pickID(f.branchA)},
		{name: "first item from a sibling of the addressed branch", symbol: "ISIL:SUP1-A", current: pickID(f.branchA), location: "B1", want: pickID(f.branchA)},
		{name: "later item from another entry", items: []pr_db.Item{existing}, current: pickID(f.branchA), location: "B1",
			wantError: `item location "B1" belongs to a different entry than pick location ` + f.branchA.Id.String()},
		{name: "later item with an unmapped location", items: []pr_db.Item{existing}, current: pickID(f.branchA), location: "UNKNOWN", want: pickID(f.branchA)},
		{name: "later item without a location", items: []pr_db.Item{existing}, current: pickID(f.branchA), want: pickID(f.branchA)},
		{name: "later item from the pick location", items: []pr_db.Item{existing}, current: pickID(f.branchA), location: "A1", want: pickID(f.branchA)},
		{name: "later item sets an empty pick location", items: []pr_db.Item{existing}, location: "B1", want: pickID(f.branchB)},
		{name: "later item with an unmapped location leaves the pick location empty", items: []pr_db.Item{existing}, location: "UNKNOWN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &MockPrRepo{savedItems: slices.Clone(tc.items)}
			symbol := tc.symbol
			if symbol == "" {
				symbol = "ISIL:SUP1"
			}

			result := f.service(repo).addItemLenderRequest(appCtx, pickLender(symbol, tc.current), actionParams{
				Barcode: "new", Location: " " + tc.location + " ", ShelvingLocation: " Stacks ",
			})

			if tc.wantError != "" {
				assert.Equal(t, events.EventStatusError, result.status)
				assert.Equal(t, tc.wantError, result.result.EventError.Message)
				assert.Len(t, repo.savedItems, len(tc.items))
				return
			}
			require.Equal(t, events.EventStatusSuccess, result.status)
			saved := repo.savedItems[len(repo.savedItems)-1]
			assert.Equal(t, "new", saved.Barcode)
			assert.Equal(t, tc.location, saved.Location.String)
			assert.Equal(t, "Stacks", saved.ShelvingLocation.String)
			assert.Equal(t, tc.want, result.pr.SupplierPickLocationID)
			if tc.want != tc.current {
				assert.Equal(t, tc.want, repo.savedPr.SupplierPickLocationID)
			}
			assert.Equal(t, tc.wantChange, result.result.ActionResult.PickLocationChange)
		})
	}
}

func TestAddItemAcceptsCodeMissingFromCache(t *testing.T) {
	f := newPickFixture()
	*f.directory.entries[1].LmsConfig.PickLocationCodes = []string{"A1", "A2"}
	stale := f.branchA
	stale.LmsConfig = &dirapi.LmsConfig{PickLocationCodes: &[]string{"A1"}}
	f.illRepo = new(IllRepoMock)
	f.illRepo.On("GetCachedPeerByDirectoryEntryID", *f.branchA.Id, mock.Anything).Return(ill_db.Peer{CustomData: stale}, "<cached>", nil)
	f.illRepo.On("CacheDirectoryEntry", mock.Anything).Return(ill_db.Peer{}, nil)
	repo := &MockPrRepo{savedItems: []pr_db.Item{{ID: "existing", PrID: patronRequestId, Barcode: "existing"}}}

	result := f.service(repo).addItemLenderRequest(appCtx, pickLender("ISIL:SUP1", pickID(f.branchA)), actionParams{Barcode: "new", Location: "A2"})

	require.Equal(t, events.EventStatusSuccess, result.status)
	assert.Len(t, repo.savedItems, 2)
	assert.Equal(t, pickID(f.branchA), result.pr.SupplierPickLocationID)
	assert.Len(t, f.directory.lookups, 1)
}

func TestAddItemFailsWhenDirectoryFails(t *testing.T) {
	f := newPickFixture()
	f.directory.err = errors.New("directory down")
	repo := new(MockPrRepo)

	result := f.service(repo).addItemLenderRequest(appCtx, pickLender("ISIL:SUP1", pickID(f.branchA)), actionParams{Barcode: "new", Location: "B1"})

	assert.Equal(t, events.EventStatusError, result.status)
	assert.Empty(t, repo.savedItems)
}

func TestRemoveLastItemKeepsPickLocation(t *testing.T) {
	f := newPickFixture()
	item := pr_db.Item{ID: "only", PrID: patronRequestId, Barcode: "only"}
	repo := &MockPrRepo{savedItems: []pr_db.Item{item}}
	pr := pickLender("ISIL:SUP1", pickID(f.branchA))
	// A due date makes the removal update the request.
	pr.DueAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}

	result := f.service(repo).removeItemLenderRequest(appCtx, pr, actionParams{Barcode: "only"}, &lms.LmsAdapterManual{})

	require.Equal(t, events.EventStatusSuccess, result.status)
	assert.Empty(t, repo.savedItems)
	assert.False(t, repo.savedPr.DueAt.Valid)
	assert.Equal(t, pickID(f.branchA), repo.savedPr.SupplierPickLocationID)
}
