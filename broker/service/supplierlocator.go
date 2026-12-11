package service

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"time"

	_ "time/tzdata"

	"github.com/google/uuid"
	"github.com/indexdata/crosslink/broker/adapter"
	"github.com/indexdata/crosslink/broker/catalog"
	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/events"
	"github.com/indexdata/crosslink/broker/ill_db"
	"github.com/indexdata/crosslink/broker/profiles"
	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const COMP = "supplier_locator"
const SUP_PROBLEM = "no-suppliers"
const ROTA_INFO_KEY = "rotaInfo"
const DATE_LAYOUT = "2006-01-02"

const AvailabilityKey = "availability"

// Leading zeros count toward the four integer digits; zero components are invalid.
const lendToBorrowRatioMaxLength = 15

var lendToBorrowRatioPattern = regexp.MustCompile(`^((0{0,3}[1-9]|0{0,2}[1-9][0-9]|0?[1-9][0-9]{2}|[1-9][0-9]{3})(\.[0-9]{1,2})?|0{1,4}\.([1-9][0-9]?|0[1-9])):((0{0,3}[1-9]|0{0,2}[1-9][0-9]|0?[1-9][0-9]{2}|[1-9][0-9]{3})(\.[0-9]{1,2})?|0{1,4}\.([1-9][0-9]?|0[1-9]))$`)

type Availability string

const (
	AvailabilityAvailable   Availability = "available"
	AvailabilityUnavailable Availability = "unavailable"
	AvailabilityUnknown     Availability = "unknown"
	// AvailabilitySuperseded means the checked selection changed; no workflow action is needed.
	AvailabilitySuperseded Availability = "superseded"
)

type SupplierLocator struct {
	eventBus             events.EventBus
	illRepo              ill_db.IllRepo
	dirAdapter           adapter.DirectoryLookupAdapter
	lookupAdapterFactory *LookupAdapterFactory
}

func CreateSupplierLocator(eventBus events.EventBus, illRepo ill_db.IllRepo, dirAdapter adapter.DirectoryLookupAdapter, lookupAdapterFactory *LookupAdapterFactory) SupplierLocator {
	return SupplierLocator{
		eventBus:             eventBus,
		illRepo:              illRepo,
		dirAdapter:           dirAdapter,
		lookupAdapterFactory: lookupAdapterFactory,
	}
}

func (s *SupplierLocator) LocateSuppliers(ctx common.ExtendedContext, event events.Event) {
	ctx = ctx.WithArgs(ctx.LoggerArgs().WithComponent(COMP))
	_, _ = s.eventBus.ProcessTask(ctx, event, events.SignalConsumers, s.locateSuppliers)
}

func (s *SupplierLocator) SelectSupplier(ctx common.ExtendedContext, event events.Event) {
	ctx = ctx.WithArgs(ctx.LoggerArgs().WithComponent(COMP))
	_, _ = s.eventBus.ProcessTask(ctx, event, events.SignalConsumers, s.selectSupplier)
}

func (s *SupplierLocator) CheckAvailability(ctx common.ExtendedContext, event events.Event) {
	ctx = ctx.WithArgs(ctx.LoggerArgs().WithComponent(COMP))
	_, _ = s.eventBus.ProcessTask(ctx, event, events.SignalConsumers, s.checkAvailability)
}

func (s *SupplierLocator) locateSuppliers(ctx common.ExtendedContext, event events.Event) (status events.EventStatus, outcome *events.EventResult) {
	illTrans, err := s.illRepo.GetIllTransactionById(ctx, event.IllTransactionID.String)
	if err != nil {
		return events.LogErrorAndReturnResult(ctx, "failed to read ILL transaction", err)
	}
	// Every locate run builds a replacement rota. Retire any existing rota before
	// lookup so all failure paths observe no selected supplier, while a new request
	// simply performs a no-op update.
	if err = s.illRepo.WithTxFunc(ctx, func(repo ill_db.IllRepo) error {
		if _, err := repo.GetIllTransactionByIdForUpdate(ctx, illTrans.ID); err != nil {
			return err
		}
		return repo.SkipLocatedSuppliersByIllTransaction(ctx, illTrans.ID)
	}); err != nil {
		return events.LogErrorAndReturnResult(ctx, "failed to update existing located supplier status", err)
	}
	lookupParams := catalog.LookupParamsFromBibliographicInfo(illTrans.IllTransactionData.BibliographicInfo, illTrans.IllTransactionData.ServiceInfo, illTrans.IllTransactionData.PublicationInfo)
	lookupDetails := &availabilityLookupDetails{BibliographicID: diagnosticText(lookupParams.Identifier), Outcome: "not-started"}
	var policyRota *adapter.RotaInfo
	defer func() {
		lookupDetails.ResultApplied = status == events.EventStatusSuccess
		if outcome == nil {
			outcome = &events.EventResult{}
		}
		if outcome.CustomData == nil {
			outcome.CustomData = map[string]any{}
		}
		outcome.CustomData["holdingsLookup"] = lookupDetails
		if policyRota != nil {
			if lookupDetails.ResultApplied {
				for i := range policyRota.Suppliers {
					if policyRota.Suppliers[i].HoldingsPolicyStatus == "evaluated" {
						policyRota.Suppliers[i].HoldingsPolicyStatus = "applied"
					}
				}
			}
			outcome.CustomData[ROTA_INFO_KEY] = *policyRota
		}
		if outcome.Note == "" {
			outcome.Note = strings.TrimSpace(lookupDetails.discoverySummary() + " " + centralPolicySummary(policyRota))
			if policyRota != nil && status == events.EventStatusError {
				outcome.Note += " Rota update failed; policy decisions were not applied."
			}
		}
	}()

	requester, err := s.illRepo.GetPeerById(ctx, illTrans.RequesterID.String)
	if err != nil {
		return events.LogErrorAndReturnResult(ctx, "failed to read requester peer", err)
	}

	if s.lookupAdapterFactory == nil {
		return events.LogErrorAndReturnResult(ctx, "lookup adapter factory not configured", fmt.Errorf("lookup adapter factory is nil"))
	}

	lookupAdapter, source, configPeer, err := s.lookupAdapterFactory.getAdapterRequester(ctx, requester)
	if lookupAdapter == nil {
		// failed or not configured: report the configuration that was consulted
		source = catalog.ConfigurationSourceGlobal
		if s.lookupAdapterFactory.hasDirectorySource() {
			source = catalog.ConfigurationSourceDirectory
		}
	}
	lookupDetails.setConfigurationSource(source, configPeer)
	if err != nil {
		lookupDetails.Outcome = "adapter-failed"
		return events.LogErrorAndReturnResult(ctx, "failed to get lookup adapter for locating suppliers", err)
	}
	if lookupAdapter == nil {
		lookupDetails.Outcome = "not-configured"
		return events.LogErrorAndReturnResult(ctx, "no lookup adapter available for locating suppliers", fmt.Errorf("no adapter found"))
	}

	policy, err := s.lookupAdapterFactory.loadBalancingPolicy(configPeer)
	if err != nil {
		return events.LogErrorAndReturnResult(ctx, "failed to determine load balancing policy", err)
	}

	metadataUpdateMode := dirapi.None
	if configPeer.CatalogConfig != nil && configPeer.CatalogConfig.MetadataUpdateMode != nil {
		metadataUpdateMode = *configPeer.CatalogConfig.MetadataUpdateMode
	}

	var query string
	lookupStarted := time.Now()
	lookupResult, err := catalog.LookupContext(ctx, lookupAdapter, lookupParams)
	if sourced, ok := lookupResult.(catalog.SourcedLookupResult); ok {
		lookupDetails.setConfigurationSource(sourced.ConfigurationSource(), configPeer)
	}
	lookupDetails.recordLookup(lookupStarted, lookupResult, err)
	if errors.Is(err, catalog.ErrLookupAdapterConfig) {
		// a chained fallback whose configuration failed was reached
		lookupDetails.setConfigurationSource(catalog.ConfigurationSourceDirectory, configPeer)
		lookupDetails.Outcome = "adapter-failed"
		return events.LogErrorAndReturnResult(ctx, "failed to get lookup adapter for locating suppliers", err)
	}
	if lookupResult != nil {
		query = lookupResult.GetQuery() // get the query even if there was an error, for logging purposes
	}
	if err != nil {
		if query != "" {
			return events.LogErrorAndReturnResult(ctx, fmt.Sprintf("failed to perform lookup for query '%s'", query), err)
		} else {
			return events.LogProblemAndReturnResult(ctx, SUP_PROBLEM, fmt.Sprintf("failed to perform lookup: %s", err.Error()), nil)
		}
	}
	if lookupResult == nil {
		return events.LogErrorAndReturnResult(ctx, "failed to perform lookup", fmt.Errorf("empty lookup result"))
	}

	// holdings before metadata, so that transaction is only saved if both holdings and metadata are successfully retrieved and updated
	holdingsResult, err := lookupResult.GetHoldings()
	lookupDetails.recordHoldings(lookupStarted, holdingsResult, err)
	if err != nil {
		return events.LogErrorAndReturnResult(ctx, fmt.Sprintf("failed to get holdings for query '%s'", query), err)
	}

	// only want metadata lookup for non-Crosslink vendors, because Crosslink is dealt with in post of patron requests.
	if metadataUpdateMode != dirapi.None && requester.Vendor != string(dirapi.CrossLink) {
		metadata, err := lookupResult.GetMetadata()
		if err != nil {
			return events.LogErrorAndReturnResult(ctx, "failed to get metadata for locating suppliers", err)
		}
		err = catalog.MetadataRequestUpdate(&illTrans.IllTransactionData.BibliographicInfo, metadata, lookupParams, metadataUpdateMode)
		if err != nil {
			return events.LogErrorAndReturnResult(ctx, "failed to update metadata for locating suppliers", err)
		}
		_, err = s.illRepo.SaveIllTransaction(ctx, ill_db.SaveIllTransactionParams(illTrans))
		if err != nil {
			return events.LogErrorAndReturnResult(ctx, "failed to save updated ILL transaction metadata", err)
		}
		lookupParams = catalog.LookupParamsFromBibliographicInfo(illTrans.IllTransactionData.BibliographicInfo,
			illTrans.IllTransactionData.ServiceInfo, illTrans.IllTransactionData.PublicationInfo)
	}
	var holdingsLog = map[string]any{}
	holdingsLog["lookupQuery"] = query

	// save symbols from holdings results for later use in determining if a supplier is a match for the original holdings results or
	// just a last resort match - this is needed because last resort symbols are added to the holdings results before filtering and
	// sorting but we want to be able to determine which suppliers are matching the original holdings results vs just matching the
	// last resort symbols
	var lookupSymbols []string
	for _, holding := range holdingsResult {
		lookupSymbols = append(lookupSymbols, holding.Symbol)
	}

	// deal with last resort symbols configured for requester or consortium (if any) - these are added as holdings results to
	// be processed like normal holdings, but just use bibliographicInfo.SupplierUniqueRecordId for localIdentifier
	var lenderLastResort []dirapi.SymbolProperties
	if requester.CustomData.IllConfig != nil && requester.CustomData.IllConfig.LendersOfLastResort != nil {
		lenderLastResort = *requester.CustomData.IllConfig.LendersOfLastResort
	} else if configPeer.IllConfig != nil && configPeer.IllConfig.LendersOfLastResort != nil {
		lenderLastResort = *configPeer.IllConfig.LendersOfLastResort
	}
	if lookupParams.Identifier != "" {
		for _, sym := range lenderLastResort {
			var fullSymbol string
			if sym.Authority != "" {
				fullSymbol = sym.Authority + ":" + sym.Symbol
			} else {
				fullSymbol = "ISIL:" + sym.Symbol
			}
			holdingsResult = append(holdingsResult, catalog.Holding{
				Symbol:          fullSymbol,
				LocalIdentifier: lookupParams.Identifier,
			})
		}
	}
	if len(holdingsResult) == 0 {
		return events.LogProblemAndReturnResult(ctx, SUP_PROBLEM, "no holdings located",
			map[string]any{"holdings": holdingsLog, "supplierUniqueRecordId": lookupParams.Identifier})
	}
	holdingsLog["entries"] = holdingsResult

	holdingsSymbols := make([]string, 0, len(holdingsResult))
	holdingsBySymbol := make(map[string][]catalog.Holding, len(holdingsResult))
	for _, holding := range holdingsResult {
		if len(holdingsBySymbol[holding.Symbol]) == 0 {
			holdingsSymbols = append(holdingsSymbols, holding.Symbol)
		}
		holdingsBySymbol[holding.Symbol] = append(holdingsBySymbol[holding.Symbol], holding)
	}
	peers, query, err := s.illRepo.GetCachedPeersBySymbols(ctx, holdingsSymbols, s.dirAdapter)
	var directoryLog = map[string]any{}
	directoryLog["lookupQuery"] = query
	if err != nil {
		directoryLog["error"] = err.Error()
	}
	potentialSuppliers := make([]adapter.Supplier, 0, len(holdingsResult))
	if len(peers) > 0 { //even with lookup error we may have locally cached peers
		var dirEntriesLog = []any{}
		for _, peer := range peers {
			availabilityConfigured, err := supplierAvailabilityConfigured(peer.CustomData)
			if err != nil {
				return events.LogErrorAndReturnResult(ctx, "invalid supplier configuration", err)
			}
			loadBalancingScore, err := getLoadBalancingScore(peer, policy)
			if err != nil {
				return events.LogErrorAndReturnResult(ctx, "failed to calculate supplier load balancing score", err)
			}
			peerSymbols, err := s.illRepo.GetSymbolsByPeerId(ctx, peer.ID)
			if err != nil {
				return events.LogErrorAndReturnResult(ctx, "failed to read symbols", err)
			}
			var symbols = []string{}
			symbolsLog := ""
			sep := ""
			for _, sym := range peerSymbols {
				symbols = append(symbols, sym.SymbolValue)
				symbolsLog += sep + sym.SymbolValue
				sep = ", "
			}
			// In normal case this will be giving empty list because each branch has its own peer entry,
			// but we will keep this check because of flexibility
			branchSymbols, err := s.illRepo.GetExclusiveBranchSymbolsByPeerId(ctx, peer.ID)
			if err != nil {
				return events.LogErrorAndReturnResult(ctx, "failed to read branch symbols", err)
			}
			branchSymbolsLog := ""
			sep = ""
			for _, sym := range branchSymbols {
				symbols = append(symbols, sym.SymbolValue)
				branchSymbolsLog += sep + sym.SymbolValue
				sep = ", "
			}
			dirEntriesLog = append(dirEntriesLog, map[string]any{"id": peer.ID, "name": peer.Name, "symbols": symbolsLog, "branchSymbols": branchSymbolsLog})
			for _, sym := range symbols {
				if holdings, ok := holdingsBySymbol[sym]; ok {
					local := false
					supplierStatus := ill_db.SupplierStateNewPg
					if illTrans.RequesterSymbol.Valid && sym == illTrans.RequesterSymbol.String {
						if requester.BrokerMode == string(common.BrokerModeOpaque) {
							supplierStatus = ill_db.SupplierStateSkippedPg // Skip local supplier
						} else {
							local = true
						}
					}
					for _, holding := range holdings {
						supplier := adapter.Supplier{
							PeerId:              peer.ID,
							CustomData:          peer.CustomData,
							LocalIdentifier:     holding.LocalIdentifier,
							HoldingItemID:       holding.ItemId,
							CallNumber:          holding.CallNumber,
							DeferHoldingsPolicy: availabilityConfigured,
							LoadBalancingScore:  loadBalancingScore,
							Symbol:              sym,
							Local:               local,
							SupplierStatus:      supplierStatus,
							Location:            holding.Location,
							ShelvingLocation:    holding.ShelvingLocation,
							ItemLoanPolicy:      holding.ItemLoanPolicy,
						}
						potentialSuppliers = append(potentialSuppliers, supplier)
					}
				}
			}
		}
		directoryLog["entries"] = dirEntriesLog
	}
	if len(potentialSuppliers) == 0 {
		return events.LogProblemAndReturnResult(ctx, SUP_PROBLEM, "no suppliers located",
			map[string]any{"holdings": holdingsLog, "directory": directoryLog})
	}
	var rotaInfo adapter.RotaInfo
	potentialSuppliers, rotaInfo = s.dirAdapter.FilterAndSort(ctx, potentialSuppliers, requester.CustomData,
		illTrans.IllTransactionData.ServiceInfo, illTrans.IllTransactionData.BillingInfo, policy)
	policyRota = &rotaInfo
	// A located supplier is symbol-level, so keep the best eligible holding for each symbol after sorting.
	potentialSuppliers = firstSupplierPerSymbol(potentialSuppliers)
	if len(potentialSuppliers) == 0 {
		return events.LogProblemAndReturnResult(ctx, SUP_PROBLEM, "no located suppliers match",
			map[string]any{"holdings": holdingsLog, "directory": directoryLog, ROTA_INFO_KEY: rotaInfo})
	}

	// Appending an automatically discovered rota must serialize with manual edits
	// too. Network discovery/ranking above runs outside this short transaction.
	var locatedSuppliers []*ill_db.LocatedSupplier
	err = s.illRepo.WithTxFunc(ctx, func(repo ill_db.IllRepo) error {
		if _, err := repo.GetIllTransactionByIdForUpdate(ctx, illTrans.ID); err != nil {
			return err
		}
		existing, _, err := repo.GetLocatedSuppliersByIllTransaction(ctx, illTrans.ID)
		if err != nil {
			return err
		}
		ordinal, err := freeRotaOrdinal(existing)
		if err != nil {
			return err
		}
		locator := *s
		locator.illRepo = repo
		for pass := 1; pass <= 2; pass++ {
			for _, sup := range potentialSuppliers {
				matchPass := 1
				if !slices.Contains(lookupSymbols, sup.Symbol) {
					matchPass = 2
				}
				if pass != matchPass {
					continue
				}
				// A manual addition made during discovery keeps its priority and identifier.
				// Opaque requester-symbol additions are skipped rather than new.
				if slices.ContainsFunc(existing, func(row ill_db.LocatedSupplier) bool {
					return row.SupplierSymbol == sup.Symbol && (row.SupplierStatus == ill_db.SupplierStateNewPg ||
						(row.SupplierStatus == ill_db.SupplierStateSkippedPg && sup.SupplierStatus == ill_db.SupplierStateSkippedPg))
				}) {
					continue
				}
				added, err := locator.addLocatedSupplier(ctx, illTrans.ID, ordinal, &sup)
				if err != nil {
					return err
				}
				locatedSuppliers = append(locatedSuppliers, added)
				if ordinal == math.MaxInt32 {
					return fmt.Errorf("rota ordinal space exhausted")
				}
				ordinal++
			}
		}
		return nil
	})
	if err != nil {
		return events.LogErrorAndReturnResult(ctx, "failed to save located suppliers", err)
	}

	return events.EventStatusSuccess, &events.EventResult{
		CustomData: map[string]any{"suppliers": locatedSuppliers, "holdings": holdingsLog, "directory": directoryLog, ROTA_INFO_KEY: rotaInfo},
	}
}

func firstSupplierPerSymbol(suppliers []adapter.Supplier) []adapter.Supplier {
	result := make([]adapter.Supplier, 0, len(suppliers))
	seen := make(map[string]struct{}, len(suppliers))
	for _, supplier := range suppliers {
		if _, ok := seen[supplier.Symbol]; ok {
			continue
		}
		seen[supplier.Symbol] = struct{}{}
		result = append(result, supplier)
	}
	return result
}

func (s *SupplierLocator) addLocatedSupplier(ctx common.ExtendedContext, transId string, ordinal int32, supplier *adapter.Supplier) (*ill_db.LocatedSupplier, error) {
	sup, err := s.illRepo.SaveLocatedSupplier(ctx, ill_db.SaveLocatedSupplierParams{
		ID:               uuid.New().String(),
		IllTransactionID: transId,
		SupplierID:       supplier.PeerId,
		SupplierSymbol:   supplier.Symbol,
		Ordinal:          ordinal,
		SupplierStatus:   supplier.SupplierStatus,
		LocalID: pgtype.Text{
			String: supplier.LocalIdentifier,
			Valid:  true,
		},
		LocalSupplier:          supplier.Local,
		ItemID:                 pgtype.Text{String: supplier.ItemID, Valid: supplier.ItemID != ""},
		CallNumber:             optionalText(supplier.CallNumber),
		HoldingsPolicyResolved: pgtype.Bool{Bool: supplier.CustomData.HoldingsPolicy == nil || !supplier.DeferHoldingsPolicy, Valid: true},
		Location:               optionalText(supplier.Location),
		ShelvingLocation:       optionalText(supplier.ShelvingLocation),
	})
	return &sup, err
}

func (s *SupplierLocator) checkAvailability(ctx common.ExtendedContext, event events.Event) (status events.EventStatus, outcome *events.EventResult) {
	suppliers, err := s.illRepo.GetLocatedSuppliersByIllTransactionAndStatus(ctx, ill_db.GetLocatedSuppliersByIllTransactionAndStatusParams{
		IllTransactionID: event.IllTransactionID.String,
		SupplierStatus:   ill_db.SupplierStateSelectedPg,
	})
	if err != nil {
		return events.LogErrorAndReturnResult(ctx, "could not find selected suppliers", err)
	}
	if len(suppliers) == 0 {
		return events.LogProblemAndReturnResult(ctx, SUP_PROBLEM, "no selected suppliers", nil)
	}
	if len(suppliers) > 1 {
		return events.LogProblemAndReturnResult(ctx, SUP_PROBLEM, "multiple selected suppliers", map[string]any{"supplierCount": len(suppliers)})
	}
	sup := suppliers[0]
	lookupDetails := newAvailabilityLookupDetails(sup)
	policyDetails := &availabilityPolicyDetails{Status: "not-evaluated"}
	resultApplied := false
	defer func() {
		lookupDetails.ResultApplied = resultApplied
		if resultApplied && policyDetails.Status == "evaluated" {
			policyDetails.Status = "applied"
		}
		if outcome == nil {
			outcome = &events.EventResult{}
		}
		if outcome.CustomData == nil {
			outcome.CustomData = map[string]any{}
		}
		if outcome.CustomData[ill_db.AvailabilityTokenKey] == lookupDetails.AttemptToken {
			lookupDetails.AttemptToken = ""
		}
		outcome.CustomData["availabilityLookup"] = lookupDetails
		outcome.CustomData["holdingsPolicy"] = policyDetails
		if outcome.Note == "" {
			outcome.Note = strings.TrimSpace(lookupDetails.summary() + " " + policyDetails.summary())
			if outcome.CustomData[AvailabilityKey] == string(AvailabilitySuperseded) {
				outcome.Note += " Result superseded; policy decision was not applied."
			} else if policyDetails.Status == "evaluated" && !resultApplied {
				outcome.Note += " Policy decision was not applied because the result could not be saved."
			}
		}
	}()
	token := uuid.NewString()
	lookupDetails.AttemptToken = token
	sup, current, err := s.beginAvailability(ctx, sup, token)
	if err != nil {
		return events.LogErrorAndReturnResult(ctx, "could not start availability attempt", err)
	}
	if !current {
		return supersededAvailabilityResult()
	}
	var selectedItem *catalog.Holding
	var policyResolved *pgtype.Bool
	var skip bool
	var skipPolicyOnLookupFailure bool
	// Revalidate every outcome, including lookup errors and unconfigured lookups,
	// before the workflow can act on it, including a policy bypass after lookup failure.
	defer func() {
		if status != events.EventStatusSuccess && !skipPolicyOnLookupFailure {
			selectedItem, policyResolved, skip = nil, nil, false
		}
		current, err := s.updateAvailabilitySupplier(ctx, sup, token, selectedItem, policyResolved, skip)
		if err != nil {
			status, outcome = events.LogErrorAndReturnResult(ctx, "could not commit availability result", err)
		} else if !current {
			status, outcome = supersededAvailabilityResult()
		} else {
			resultApplied = status == events.EventStatusSuccess || skipPolicyOnLookupFailure
			if skipPolicyOnLookupFailure {
				policyDetails.Status = "skipped-lookup-failure"
			}
			if outcome == nil {
				outcome = &events.EventResult{}
			}
			if outcome.CustomData == nil {
				outcome.CustomData = map[string]any{}
			}
			outcome.CustomData[ill_db.AvailabilityTokenKey] = token
			state := ill_db.SupplierStateSelectedPg.String
			if skip {
				state = ill_db.SupplierStateSkippedPg.String
			}
			outcome.CustomData[ill_db.AvailabilitySupplierStateKey] = state
		}
	}()
	eventData := map[string]any{
		AvailabilityKey: string(AvailabilityUnknown),
		"localSupplier": sup.LocalSupplier,
	}
	result := &events.EventResult{CustomData: eventData}
	peer, err := s.illRepo.GetPeerById(ctx, sup.SupplierID)
	if err != nil {
		lookupDetails.Outcome = "peer-lookup-failed"
		return events.LogErrorAndReturnResult(ctx, "could not get peer", err)
	}
	lookupDetails.configure(peer.CustomData)
	configured, configErr := supplierAvailabilityConfigured(peer.CustomData)
	if configured || configErr != nil {
		// Clear on a locked, freshly read row, even if the initial snapshot had
		// no item: another completed check may have selected one in the meantime.
		// Revoke readiness too if configuration gained an endpoint since the claim.
		current, err := s.updateAvailabilitySupplier(ctx, sup, token, &catalog.Holding{}, &pgtype.Bool{Valid: true}, false)
		if err != nil {
			return events.LogErrorAndReturnResult(ctx, "could not clear selected item", err)
		}
		if !current {
			return supersededAvailabilityResult()
		}
		sup.ItemID = pgtype.Text{}
		sup.CallNumber = pgtype.Text{}
		sup.Location = pgtype.Text{}
		sup.ShelvingLocation = pgtype.Text{}
	}
	if configErr != nil {
		lookupDetails.Outcome = "invalid-configuration"
		return events.LogErrorAndReturnResult(ctx, "invalid supplier configuration", configErr)
	}
	deferred := configured && peer.CustomData.HoldingsPolicy != nil
	if peer.CustomData.HoldingsPolicy == nil {
		policyDetails.Status = "not-configured"
	} else if deferred {
		policyDetails.Status = "pending"
	} else {
		policyDetails.Status = "applied-at-discovery"
	}
	if !deferred {
		// No policy needs no evaluation. A central policy must already have
		// succeeded at discovery; legacy/manual unresolved selections need relocalization.
		if err := sup.ValidateHoldingsPolicy(peer.CustomData); err != nil && peer.CustomData.HoldingsPolicy != nil {
			policyDetails.Status = "requires-discovery"
			eventData["holdingsPolicyUnresolved"] = true
			return events.LogErrorAndReturnExistingResult(ctx, "holdings policy requires supplier discovery", err, result)
		}
		current, err := s.updateAvailabilitySupplier(ctx, sup, token, nil, &pgtype.Bool{Bool: true, Valid: true}, false)
		if err != nil {
			return events.LogErrorAndReturnResult(ctx, "could not restore policy readiness", err)
		}
		if !current {
			return supersededAvailabilityResult()
		}
	}

	if deferred {
		// Keep policy unresolved until a lookup result or failure is committed.
		eventData["holdingsPolicyUnresolved"] = true
	}
	lookupFailure := func(message string, err error) (events.EventStatus, *events.EventResult) {
		if deferred {
			// A failed lookup cannot evaluate policy. Allow fulfillment without an
			// item, but only after the attempt-guarded readiness update commits.
			skipPolicyOnLookupFailure = true
			policyResolved = &pgtype.Bool{Bool: true, Valid: true}
			eventData["holdingsPolicyUnresolved"] = false
		}
		return events.LogErrorAndReturnExistingResult(ctx, message, err, result)
	}
	aa, err := s.lookupAdapterFactory.GetAdapterSupplier(ctx, peer)
	if err != nil {
		lookupDetails.Outcome = "adapter-failed"
		return lookupFailure("could not create availability adapter", err)
	}
	if aa == nil {
		if deferred {
			lookupDetails.Outcome = "adapter-missing"
			return lookupFailure("missing configured availability adapter", fmt.Errorf("configured availability adapter is unavailable"))
		}
		ctx.Logger().Debug("skipping availability check for supplier without availability config", "supplierSymbol", sup.SupplierSymbol)
		lookupDetails.Outcome = "not-configured"
		return events.EventStatusSuccess, result
	}

	illTrans, err := s.illRepo.GetIllTransactionById(ctx, event.IllTransactionID.String)
	if err != nil {
		lookupDetails.Outcome = "transaction-read-failed"
		return events.LogErrorAndReturnResult(ctx, "failed to read ILL transaction", err)
	}
	lookupParams := catalog.LookupParamsFromBibliographicInfo(illTrans.IllTransactionData.BibliographicInfo, illTrans.IllTransactionData.ServiceInfo, illTrans.IllTransactionData.PublicationInfo)
	lookupParams.Identifier = sup.LocalID.String
	lookupStarted := time.Now()
	lookupResult, err := aa.Lookup(lookupParams)
	lookupDetails.recordLookup(lookupStarted, lookupResult, err)
	if err != nil {
		return lookupFailure("failed to perform availability lookup", err)
	}
	if lookupResult == nil {
		return lookupFailure("failed to perform availability lookup", fmt.Errorf("empty lookup result"))
	}
	holdingsResults, err := lookupResult.GetHoldings()
	lookupDetails.recordHoldings(lookupStarted, holdingsResults, err)
	if err != nil {
		return lookupFailure("failed to get holdings for availability lookup", err)
	}
	if deferred {
		selected := policyDetails.evaluate(peer.CustomData, holdingsResults)
		if selected == nil {
			holdingsResults = nil
		} else {
			sup.ItemID = optionalText(selected.ItemID)
			sup.CallNumber = optionalText(selected.CallNumber)
			sup.Location = optionalText(selected.Location)
			sup.ShelvingLocation = optionalText(selected.ShelvingLocation)
		}
		selectedItem = &catalog.Holding{ItemId: sup.ItemID.String, CallNumber: sup.CallNumber.String,
			Location: sup.Location.String, ShelvingLocation: sup.ShelvingLocation.String}
		policyResolved = &pgtype.Bool{Bool: selected != nil, Valid: true}
		eventData["holdingsPolicyUnresolved"] = false
	}
	if len(holdingsResults) == 0 {
		ctx.Logger().Debug("availability lookup returned no results for supplier, skipping", "supplierSymbol", sup.SupplierSymbol)
		eventData[AvailabilityKey] = string(AvailabilityUnavailable)
		skip = true
	} else {
		ctx.Logger().Debug("availability lookup returned results for supplier, not skipping", "supplierSymbol", sup.SupplierSymbol)
		eventData[AvailabilityKey] = string(AvailabilityAvailable)
	}
	return events.EventStatusSuccess, result
}

func supersededAvailabilityResult() (events.EventStatus, *events.EventResult) {
	return events.EventStatusSuccess, &events.EventResult{CustomData: map[string]any{AvailabilityKey: string(AvailabilitySuperseded)}}
}

// updateAvailabilitySupplier follows the transaction-then-supplier lock order of
// rota selection. Lookup I/O must stay outside this short transaction. A false
// result means the original selection disappeared or its lookup identity changed.
func (s *SupplierLocator) updateAvailabilitySupplier(ctx common.ExtendedContext, expected ill_db.LocatedSupplier, token string, item *catalog.Holding, resolved *pgtype.Bool, skip bool) (bool, error) {
	current := false
	err := s.illRepo.WithTxFunc(ctx, func(repo ill_db.IllRepo) error {
		supplier, matches, err := lockAvailabilitySupplier(ctx, repo, expected, token)
		if err != nil || !matches {
			return err
		}
		current = true
		changed := false
		if item != nil {
			itemID := optionalText(item.ItemId)
			callNumber := optionalText(item.CallNumber)
			location := optionalText(item.Location)
			shelvingLocation := optionalText(item.ShelvingLocation)
			if supplier.ItemID != itemID || supplier.CallNumber != callNumber ||
				supplier.Location != location || supplier.ShelvingLocation != shelvingLocation {
				supplier.ItemID, supplier.CallNumber = itemID, callNumber
				supplier.Location, supplier.ShelvingLocation = location, shelvingLocation
				changed = true
			}
		}
		if resolved != nil && supplier.HoldingsPolicyResolved != *resolved {
			supplier.HoldingsPolicyResolved = *resolved
			changed = true
		}
		if skip {
			supplier.SupplierStatus = ill_db.SupplierStateSkippedPg
			changed = true
		}
		if changed {
			if _, err := repo.SaveLocatedSupplier(ctx, ill_db.SaveLocatedSupplierParams(supplier)); err != nil {
				return fmt.Errorf("save availability supplier: %w", err)
			}
		}
		return nil
	})
	return current, err
}

// optionalText stores an empty string as NULL.
func optionalText(value string) pgtype.Text {
	return pgtype.Text{String: value, Valid: value != ""}
}

func supplierAvailabilityConfigured(entry dirapi.Entry) (bool, error) {
	effective, err := profiles.Resolve(entry)
	if err != nil {
		return false, err
	}
	cfg := effective.Catalog
	return cfg != nil && (cfg.Sru != nil || cfg.Zoom != nil), nil
}

func (s *SupplierLocator) selectSupplier(ctx common.ExtendedContext, event events.Event) (events.EventStatus, *events.EventResult) {
	// Refresh outside the lock, then re-read the current rota inside the transaction.
	suppliers, err := s.illRepo.GetLocatedSuppliersByIllTransactionAndStatus(ctx, ill_db.GetLocatedSuppliersByIllTransactionAndStatusParams{IllTransactionID: event.IllTransactionID.String, SupplierStatus: ill_db.SupplierStateNewPg})
	if err != nil {
		return events.LogErrorAndReturnResult(ctx, "could not read supplier rota", err)
	}
	supplierSymbols := make([]string, 0, len(suppliers))
	for _, supplier := range suppliers {
		supplierSymbols = append(supplierSymbols, supplier.SupplierSymbol)
	}
	_, _, _ = s.illRepo.GetCachedPeersBySymbols(ctx, supplierSymbols, s.dirAdapter)

	var status events.EventStatus
	var result *events.EventResult
	err = s.illRepo.WithTxFunc(ctx, func(repo ill_db.IllRepo) error {
		if _, err := repo.GetIllTransactionByIdForUpdate(ctx, event.IllTransactionID.String); err != nil {
			return err
		}
		current, err := ill_db.AvailabilityCurrent(ctx, repo, event.IllTransactionID.String, event.EventData.CustomData)
		if err != nil {
			return err
		}
		if !current {
			status, result = supersededAvailabilityResult()
			return nil
		}
		locator := *s
		locator.illRepo = repo
		status, result = locator.selectSupplierLocked(ctx, event)
		if status == events.EventStatusError {
			return errors.New("supplier selection failed")
		}
		if status == events.EventStatusSuccess {
			return repo.DeleteAvailabilityAttempt(ctx, event.IllTransactionID.String)
		}
		// Exhaustion still needs a requester notification. Retain the attempt
		// until a new check or successful selection supersedes that notification.
		if token, tagged := event.EventData.CustomData[ill_db.AvailabilityTokenKey]; tagged {
			if result.CustomData == nil {
				result.CustomData = map[string]any{}
			}
			result.CustomData[ill_db.AvailabilityTokenKey] = token
			result.CustomData[ill_db.AvailabilitySupplierStateKey] = ill_db.SupplierStateSkippedPg.String
		}
		return nil
	})
	if err != nil {
		return events.LogErrorAndReturnResult(ctx, "could not commit supplier selection", err)
	}
	return status, result
}

func (s *SupplierLocator) selectSupplierLocked(ctx common.ExtendedContext, event events.Event) (events.EventStatus, *events.EventResult) {
	err := s.illRepo.SkipLocatedSuppliersByIllTransactionAndStatus(ctx, event.IllTransactionID.String, ill_db.SupplierStateSelectedPg)
	if err != nil {
		return events.LogErrorAndReturnResult(ctx, "could not update previous selected supplier", err)
	}
	suppliers, err := s.illRepo.GetLocatedSuppliersByIllTransactionAndStatus(ctx, ill_db.GetLocatedSuppliersByIllTransactionAndStatusParams{
		IllTransactionID: event.IllTransactionID.String,
		SupplierStatus:   ill_db.SupplierStateNewPg,
	})
	if err != nil {
		return events.LogErrorAndReturnResult(ctx, "could not find located suppliers", err)
	}
	if len(suppliers) == 0 {
		return events.LogProblemAndReturnResult(ctx, SUP_PROBLEM, "no suppliers with new status", nil)
	}
	eventData := map[string]any{}
	locSup, skippedSuppliers, err := s.getNextSupplier(ctx, suppliers)
	if len(skippedSuppliers) > 0 {
		eventData["skippedSuppliers"] = skippedSuppliers
	}
	if err != nil {
		return events.LogErrorAndReturnExistingResult(ctx, "could not find supplier peer", err, &events.EventResult{CustomData: eventData})
	}
	if locSup.ID == "" {
		return events.LogProblemAndReturnResult(ctx, SUP_PROBLEM, "no suppliers with new status", eventData)
	}
	locSup.SupplierStatus = ill_db.SupplierStateSelectedPg
	locSup, err = s.illRepo.SaveLocatedSupplier(ctx, ill_db.SaveLocatedSupplierParams(locSup))
	if err != nil {
		return events.LogErrorAndReturnResult(ctx, "failed to update located supplier status", err)
	}
	eventData["supplierId"] = locSup.SupplierID
	eventData["supplierSymbol"] = locSup.SupplierSymbol
	return events.EventStatusSuccess, &events.EventResult{CustomData: eventData}
}

func (s *SupplierLocator) getNextSupplier(ctx common.ExtendedContext, suppliers []ill_db.LocatedSupplier) (ill_db.LocatedSupplier, []SkippedSupplier, error) {
	skippedSuppliers := []SkippedSupplier{}
	for _, sup := range suppliers {
		if sup.ID != "" {
			// The caller holds the ILL lock, but protocol handlers lock only the
			// supplier. Re-read under that lock before either selecting or skipping
			// so full-row saves preserve the latest protocol fields.
			var err error
			sup, err = s.illRepo.GetLocatedSupplierByIdForUpdate(ctx, sup.ID)
			if err != nil {
				return ill_db.LocatedSupplier{}, skippedSuppliers, fmt.Errorf("lock supplier candidate: %w", err)
			}
			if sup.SupplierStatus != ill_db.SupplierStateNewPg {
				continue
			}
			peer, err := s.illRepo.GetPeerById(ctx, sup.SupplierID)
			if err != nil {
				return ill_db.LocatedSupplier{}, skippedSuppliers, err
			}
			if peer.CustomData.Closures != nil {
				timezoneLoc := time.Now().Location()
				timeZone := peer.CustomData.TimeZone
				if timeZone != nil && *timeZone != "" {
					timezoneLoc, err = time.LoadLocation(*timeZone)
					if err != nil {
						return ill_db.LocatedSupplier{}, skippedSuppliers, err
					}
				}
				currentTime := time.Now().In(timezoneLoc)
				skipSup := false
				for _, closure := range *peer.CustomData.Closures {
					if closure.StartDate.IsZero() || closure.EndDate.IsZero() {
						continue
					}
					{
						startDate, err := getDateWithTimezone(closure.StartDate.Format(time.DateOnly), timezoneLoc, false)
						if err != nil {
							ctx.Logger().Error("failed to parse closure start date", "error", err)
							skipSup = true
							continue
						}
						endDate, err := getDateWithTimezone(closure.EndDate.Format(time.DateOnly), timezoneLoc, true)
						if err != nil {
							ctx.Logger().Error("failed to parse closure end date", "error", err)
							skipSup = true
							continue
						}
						if startDate.Before(currentTime) && endDate.After(currentTime) {
							skipSup = true
						}
					}
				}
				if skipSup {
					sup.SupplierStatus = ill_db.SupplierStateSkippedPg
					_, err = s.illRepo.SaveLocatedSupplier(ctx, ill_db.SaveLocatedSupplierParams(sup))
					if err != nil {
						return ill_db.LocatedSupplier{}, skippedSuppliers, err
					}
					skippedSuppliers = append(skippedSuppliers, SkippedSupplier{
						Symbol: sup.SupplierSymbol,
						Reason: fmt.Sprintf("closed on %s", time.Now().Format("2006-01-02")),
					})
					continue
				}
			}
			return sup, skippedSuppliers, nil
		}
	}
	return ill_db.LocatedSupplier{}, skippedSuppliers, nil
}

func getDateWithTimezone(date string, loc *time.Location, endOfDay bool) (time.Time, error) {
	t, err := time.Parse(DATE_LAYOUT, date)
	if err != nil {
		return time.Time{}, err
	}
	if endOfDay {
		t = t.Add(24 * time.Hour)
	}
	year, month, day := t.Year(), t.Month(), t.Day()
	returnDate := time.Date(year, month, day,
		0, 0, 0, 0, // Hour, Minute, Second, Nanosecond (set to midnight)
		loc,
	)
	if endOfDay {
		returnDate = returnDate.Add(-time.Nanosecond)
	}
	return returnDate, nil
}

// getLoadBalancingScore interprets lendToBorrowRatio as desired loans:borrows.
// Calculate exactly before conversion to avoid rounding intermediate values.
// The bounded ratio and int32 counters keep scores within float64 range.
func getLoadBalancingScore(peer ill_db.Peer, policy dirapi.LoadBalancingPolicy) (float64, error) {
	if !policy.Valid() {
		return 0, fmt.Errorf("invalid loadBalancingPolicy %q", policy)
	}
	desiredLoans := big.NewRat(1, 1)
	desiredBorrows := big.NewRat(1, 1)
	if peer.CustomData.LendToBorrowRatio != nil {
		ratio := *peer.CustomData.LendToBorrowRatio
		if len(ratio) > lendToBorrowRatioMaxLength {
			return 0, fmt.Errorf("peer %s has lendToBorrowRatio exceeding %d characters", peer.ID, lendToBorrowRatioMaxLength)
		}
		if !lendToBorrowRatioPattern.MatchString(ratio) {
			return 0, fmt.Errorf("peer %s has invalid lendToBorrowRatio %q", peer.ID, ratio)
		}
		parts := strings.Split(ratio, ":")
		if _, ok := desiredLoans.SetString(parts[0]); !ok {
			return 0, fmt.Errorf("peer %s has invalid lendToBorrowRatio %q", peer.ID, ratio)
		}
		if _, ok := desiredBorrows.SetString(parts[1]); !ok {
			return 0, fmt.Errorf("peer %s has invalid lendToBorrowRatio %q", peer.ID, ratio)
		}
	}
	targetLending := new(big.Rat).Quo(desiredLoans, desiredBorrows)
	if policy == dirapi.LoadBalancingPolicyProportional {
		borrows := max(int64(peer.BorrowsCount), 1)
		actualRatio := big.NewRat(int64(peer.LoansCount), borrows)
		score, _ := new(big.Rat).Quo(actualRatio, targetLending).Float64()
		return score, nil
	}
	targetLending.Mul(targetLending, big.NewRat(int64(peer.BorrowsCount), 1))
	score := targetLending.Sub(targetLending, big.NewRat(int64(peer.LoansCount), 1))
	loadBalancingScore, _ := score.Float64()
	return loadBalancingScore, nil
}

type SkippedSupplier struct {
	Symbol string `json:"symbol"`
	Reason string `json:"reason"`
}

// beginAvailability atomically replaces the previous attempt. Readiness is revoked
// for configured or invalid lookups. Without an endpoint, preserve discovery
// evidence in the database so overlapping checks and interrupted attempts cannot
// destroy a central-policy decision that availability cannot reevaluate.
func (s *SupplierLocator) beginAvailability(ctx common.ExtendedContext, expected ill_db.LocatedSupplier, token string) (ill_db.LocatedSupplier, bool, error) {
	var snapshot ill_db.LocatedSupplier
	current := false
	err := s.illRepo.WithTxFunc(ctx, func(repo ill_db.IllRepo) error {
		supplier, matches, err := lockAvailabilitySupplier(ctx, repo, expected, "")
		if err != nil || !matches {
			return err
		}
		snapshot = supplier
		if err := repo.SaveAvailabilityAttempt(ctx, ill_db.SaveAvailabilityAttemptParams{IllTransactionID: supplier.IllTransactionID, Token: token, LocatedSupplierID: supplier.ID}); err != nil {
			return fmt.Errorf("save availability attempt: %w", err)
		}
		// This is a database-only read under the selection lock. Missing or
		// invalid configuration must fail closed, just like a configured lookup.
		peer, peerErr := repo.GetPeerById(ctx, supplier.SupplierID)
		configured, configErr := supplierAvailabilityConfigured(peer.CustomData)
		if peerErr != nil || configErr != nil || configured {
			supplier.HoldingsPolicyResolved = pgtype.Bool{Valid: true}
			if _, err := repo.SaveLocatedSupplier(ctx, ill_db.SaveLocatedSupplierParams(supplier)); err != nil {
				return fmt.Errorf("mark policy pending: %w", err)
			}
		}
		current = true
		return nil
	})
	return snapshot, current, err
}

// Lock in transaction-then-supplier order. An empty token is only used to start
// an attempt; all later writes must prove they still own the current attempt.
func lockAvailabilitySupplier(ctx common.ExtendedContext, repo ill_db.IllRepo, expected ill_db.LocatedSupplier, token string) (ill_db.LocatedSupplier, bool, error) {
	if _, err := repo.GetIllTransactionByIdForUpdate(ctx, expected.IllTransactionID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ill_db.LocatedSupplier{}, false, nil
		}
		return ill_db.LocatedSupplier{}, false, fmt.Errorf("lock availability transaction: %w", err)
	}
	if token != "" {
		attempt, err := repo.GetAvailabilityAttempt(ctx, expected.IllTransactionID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ill_db.LocatedSupplier{}, false, nil
		}
		if err != nil {
			return ill_db.LocatedSupplier{}, false, fmt.Errorf("read availability attempt: %w", err)
		}
		if attempt.Token != token || attempt.LocatedSupplierID != expected.ID {
			return ill_db.LocatedSupplier{}, false, nil
		}
	}
	supplier, err := repo.GetLocatedSupplierByIdForUpdate(ctx, expected.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ill_db.LocatedSupplier{}, false, nil
	}
	if err != nil {
		return ill_db.LocatedSupplier{}, false, fmt.Errorf("lock availability supplier: %w", err)
	}
	matches := supplier.IllTransactionID == expected.IllTransactionID && supplier.SupplierStatus == ill_db.SupplierStateSelectedPg && supplier.SupplierID == expected.SupplierID && supplier.SupplierSymbol == expected.SupplierSymbol && supplier.LocalID == expected.LocalID && supplier.LocalSupplier == expected.LocalSupplier
	return supplier, matches, nil
}
