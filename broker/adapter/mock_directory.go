package adapter

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/indexdata/crosslink/broker/common"
	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/indexdata/crosslink/iso18626"
)

var MOCK_PEER_URL = common.GetEnvWithDeprecated("MOCK_PEER_URL", "MOCK_CLIENT_URL", "http://localhost:19083/iso18626")

type MockDirectoryLookupAdapter struct {
}

func (m *MockDirectoryLookupAdapter) Lookup(ctx common.ExtendedContext, params DirectoryLookupParams) ([]DirectoryEntry, string, error) {
	institutionSymbol := strings.TrimSpace(os.Getenv("MOCK_PICKUP_INSTITUTION_SYMBOL"))
	if institutionSymbol == "" {
		institutionSymbol = "ISIL:MOCK"
	}
	institutionID := uuid.NewSHA1(uuid.NameSpaceURL, []byte("crosslink/mock/institution/"+institutionSymbol))
	institutionEntry := func() DirectoryEntry {
		authority, symbol := common.SplitSymbolLenient(institutionSymbol)
		return DirectoryEntry{
			Name:    "Mock institution " + institutionSymbol,
			Symbols: []string{institutionSymbol}, URL: MOCK_PEER_URL,
			Vendor: dirapi.Unknown, BrokerMode: DEFAULT_BROKER_MODE,
			CustomData: dirapi.Entry{Id: &institutionID, Name: "Mock institution " + institutionSymbol,
				Symbols: &[]dirapi.Symbol{{Authority: authority, Symbol: symbol}}},
		}
	}
	if params.EntryID != "" {
		id, err := uuid.Parse(params.EntryID)
		if err != nil {
			return nil, "", fmt.Errorf("invalid directory entry ID: %w", err)
		}
		if id == institutionID {
			return []DirectoryEntry{institutionEntry()}, "/by-id/" + id.String(), nil
		}
		// Synthetic pickup locations belong to the configured mock institution.
		pickupCode := id.String()
		name := "Mock pickup location " + pickupCode
		return []DirectoryEntry{{
			Name:       name,
			URL:        MOCK_PEER_URL,
			Vendor:     dirapi.Unknown,
			BrokerMode: DEFAULT_BROKER_MODE,
			CustomData: dirapi.Entry{
				Id:        &id,
				Parent:    &institutionID,
				Name:      name,
				LmsConfig: &dirapi.LmsConfig{RequesterPickupLocation: &pickupCode},
				Addresses: &[]dirapi.Address{{
					Type:              "Shipping",
					AddressComponents: &[]dirapi.AddressComponent{{Type: "Thoroughfare", Value: "1 Mock Library Street"}},
				}},
			},
		}}, "/by-id/" + pickupCode, nil
	}
	if params.Tenant != "" {
		if params.Tenant == "tenanterror" {
			return []DirectoryEntry{}, "", errors.New("there is an error")
		}
		if params.Tenant == "tenantnotfound" {
			return []DirectoryEntry{}, "", nil
		}
		if params.Tenant == "tenantmultiple" {
			return []DirectoryEntry{{
				Symbols:    []string{"ISIL:D1", "ISIL:D2"},
				URL:        MOCK_PEER_URL,
				Vendor:     dirapi.Unknown,
				BrokerMode: DEFAULT_BROKER_MODE,
			}, {
				Symbols:    []string{"ISIL:D3", "ISIL:D4"},
				URL:        MOCK_PEER_URL,
				Vendor:     dirapi.Unknown,
				BrokerMode: DEFAULT_BROKER_MODE,
			}}, "tenant lookup", nil
		}
		return []DirectoryEntry{{
			Symbols:    []string{"ISIL:" + strings.ToUpper(params.Tenant)},
			URL:        MOCK_PEER_URL,
			Vendor:     dirapi.Unknown,
			BrokerMode: DEFAULT_BROKER_MODE,
		}}, "tenant lookup", nil
	}
	if len(params.Symbols) == 0 {
		return []DirectoryEntry{}, "", errors.New("no symbols provided")
	}
	if params.PickLocationCode != "" {
		// Mock entries have no pick location codes.
		return []DirectoryEntry{}, "pick location lookup", nil
	}
	if strings.Contains(params.Symbols[0], "error") {
		return []DirectoryEntry{}, "", errors.New("there is an error")
	}
	if strings.Contains(params.Symbols[0], "d-not-found") {
		return []DirectoryEntry{}, strings.Join(params.Symbols, ","), nil
	}
	if strings.Contains(params.Symbols[0], "ISIL:NOCHANGE") {
		return []DirectoryEntry{{
			Symbols:    []string{"ISIL:NOCHANGE"},
			URL:        MOCK_PEER_URL,
			Vendor:     dirapi.Unknown,
			BrokerMode: DEFAULT_BROKER_MODE,
		}}, strings.Join(params.Symbols, ","), nil
	}

	var dirs []DirectoryEntry
	for _, value := range params.Symbols {
		if value == institutionSymbol {
			dirs = append(dirs, institutionEntry())
			continue
		}
		dirs = append(dirs, DirectoryEntry{
			Symbols:    []string{value},
			URL:        MOCK_PEER_URL,
			Vendor:     dirapi.Unknown,
			BrokerMode: DEFAULT_BROKER_MODE,
		})
	}
	return dirs, strings.Join(params.Symbols, ","), nil
}

func (m *MockDirectoryLookupAdapter) FilterAndSort(ctx common.ExtendedContext, entries []Supplier, requesterData dirapi.Entry, serviceInfo *iso18626.ServiceInfo, billingInfo *iso18626.BillingInfo, policy dirapi.LoadBalancingPolicy) ([]Supplier, RotaInfo) {
	var rotaInfo RotaInfo
	rotaInfo.LoadBalancingPolicy = policy
	rotaInfo.Request.Type = "mock"
	rotaInfo.Suppliers = make([]SupplierMatch, 0, len(entries))
	filtered := make([]Supplier, 0, len(entries))
	for _, sup := range entries {
		match, reason := EvaluateHoldingsPolicyWithReason(&sup)
		if match {
			filtered = append(filtered, sup)
		}
		supMatch := SupplierMatch{
			Symbol:             sup.Symbol,
			Location:           sup.Location,
			ShelvingLocation:   sup.ShelvingLocation,
			ItemLoanPolicy:     sup.ItemLoanPolicy,
			LocationPreference: sup.LocationPreference,
			ShelvingPreference: sup.ShelvingPreference,
			Local:              sup.Local,
			LoadBalancingScore: sup.LoadBalancingScore,
			Match:              match,
		}
		supMatch.recordHoldingsPolicy(sup, match, reason)
		rotaInfo.Suppliers = append(rotaInfo.Suppliers, supMatch)
	}

	slices.SortFunc(filtered, func(a, b Supplier) int {
		if a.Local && !b.Local {
			return -1
		} else if !a.Local && b.Local {
			return 1
		}
		return compareLoadBalancingScores(a.LoadBalancingScore, b.LoadBalancingScore, policy)
	})
	slices.SortFunc(rotaInfo.Suppliers, func(a, b SupplierMatch) int {
		if a.Match && !b.Match {
			return -1
		} else if !a.Match && b.Match {
			return 1
		}
		return CompareSuppliers(a, b, policy)
	})
	return filtered, rotaInfo
}
