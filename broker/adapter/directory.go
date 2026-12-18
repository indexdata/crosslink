package adapter

import (
	"fmt"
	"reflect"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/indexdata/crosslink/broker/common"
	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/indexdata/crosslink/iso18626"
)

var DEFAULT_BROKER_MODE common.BrokerMode

type DirectoryLookupAdapter interface {
	Lookup(ctx common.ExtendedContext, params DirectoryLookupParams) ([]DirectoryEntry, string, error)
	FilterAndSort(ctx common.ExtendedContext, entries []Supplier, requesterData dirapi.Entry, serviceInfo *iso18626.ServiceInfo, billingInfo *iso18626.BillingInfo, policy dirapi.LoadBalancingPolicy) ([]Supplier, RotaInfo)
}

type DirectoryLookupParams struct {
	Symbols []string
	Tenant  string
	EntryID string
	// PickLocationCode restricts a symbol lookup to entries with this exact code.
	// Matching branches are included even if they have no symbols of their own.
	PickLocationCode string
}

type DirectoryEntry struct {
	Symbols       []string
	BranchSymbols []string
	Name          string
	URL           string
	Vendor        dirapi.EntryVendor
	BrokerMode    common.BrokerMode
	CustomData    dirapi.Entry
}

// DeduplicateDirectoryEntries collapses identical replica responses with the same
// Directory UUID, preserving first-seen order. Conflicting responses for a UUID
// are rejected. Entries without a UUID remain distinct.
func DeduplicateDirectoryEntries(entries []DirectoryEntry) ([]DirectoryEntry, error) {
	seen := make(map[uuid.UUID]DirectoryEntry)
	var result []DirectoryEntry
	for _, entry := range entries {
		if id := entry.CustomData.Id; id != nil {
			if previous, ok := seen[*id]; ok {
				if !reflect.DeepEqual(previous, entry) {
					return nil, fmt.Errorf("directory entry %s: conflicting responses from directory replicas", id)
				}
				continue
			}
			seen[*id] = entry
		}
		result = append(result, entry)
	}
	return result, nil
}

type SupplierOrdering interface {
	GetSymbol() string
	GetPriority() int
	GetCost() float64
	GetLocationPreference() int
	GetShelvingPreference() int
	GetLoadBalancingScore() float64
	IsLocal() bool
}

type Supplier struct {
	// HoldingItemID is raw catalog data; ItemID is populated only by policy selection.
	HoldingItemID string
	CallNumber    string
	ItemID        string
	// DeferHoldingsPolicy postpones selection until supplier availability lookup.
	DeferHoldingsPolicy bool
	LocalIdentifier     string
	PeerId              string
	CustomData          dirapi.Entry
	Symbol              string
	Priority            int
	Cost                float64
	Local               bool
	LoadBalancingScore  float64
	SupplierStatus      pgtype.Text
	Location            string
	ShelvingLocation    string
	ItemLoanPolicy      string
	LocationPreference  int
	ShelvingPreference  int
}

func (s Supplier) GetSymbol() string              { return s.Symbol }
func (s Supplier) GetPriority() int               { return s.Priority }
func (s Supplier) GetCost() float64               { return s.Cost }
func (s Supplier) GetLocationPreference() int     { return s.LocationPreference }
func (s Supplier) GetShelvingPreference() int     { return s.ShelvingPreference }
func (s Supplier) IsLocal() bool                  { return s.Local }
func (s Supplier) GetLoadBalancingScore() float64 { return s.LoadBalancingScore }

type Network struct {
	Name       string `json:"name"`
	Priority   int    `json:"priority"`
	Reciprocal *bool  `json:"reciprocal,omitempty"`
}

type Tier struct {
	Name  string  `json:"name"`
	Cost  float64 `json:"cost"`
	Level string  `json:"level"`
	Type  string  `json:"type"`
}

type Request struct {
	Level string `json:"level"`
	Type  string `json:"type"`
	Cost  string `json:"cost"`
}

type Requester struct {
	Networks []string `json:"networks"`
}

type NetworkMatch struct {
	Name     string `json:"name"`
	Priority int    `json:"priority"`
	Match    bool   `json:"match"`
}

type TierMatch struct {
	Name  string `json:"name"`
	Level string `json:"level"`
	Type  string `json:"type"`
	Cost  string `json:"cost"`
	Match bool   `json:"match"`
}

type SupplierMatch struct {
	ItemID                 string         `json:"itemId,omitempty"`
	HoldingsPolicyStatus   string         `json:"holdingsPolicyStatus"`
	HoldingsPolicyEligible *bool          `json:"holdingsPolicyEligible,omitempty"`
	HoldingsPolicyReason   string         `json:"holdingsPolicyReason,omitempty"`
	Match                  bool           `json:"match"`
	Networks               []NetworkMatch `json:"networks"`
	Tiers                  []TierMatch    `json:"tiers"`
	Symbol                 string         `json:"symbol"`
	Priority               int            `json:"priority"`
	Cost                   string         `json:"cost"`
	Local                  bool           `json:"local"`
	LoadBalancingScore     float64        `json:"loadBalancingScore"`
	Location               string         `json:"location,omitempty"`
	ShelvingLocation       string         `json:"shelvingLocation,omitempty"`
	ItemLoanPolicy         string         `json:"itemLoanPolicy,omitempty"`
	LocationPreference     int            `json:"locationPreference"`
	ShelvingPreference     int            `json:"shelvingPreference"`
}

func (m *SupplierMatch) recordHoldingsPolicy(supplier Supplier, eligible bool, reason string) {
	m.ItemID = supplier.HoldingItemID
	switch {
	case supplier.CustomData.HoldingsPolicy == nil:
		m.HoldingsPolicyStatus = "not-configured"
	case supplier.DeferHoldingsPolicy:
		m.HoldingsPolicyStatus = "deferred"
	default:
		m.HoldingsPolicyStatus = "evaluated"
		m.HoldingsPolicyEligible = new(eligible)
		m.HoldingsPolicyReason = reason
	}
}

func (s SupplierMatch) GetSymbol() string { return s.Symbol }
func (s SupplierMatch) GetPriority() int  { return s.Priority }
func (s SupplierMatch) GetCost() float64 {
	f, _ := strconv.ParseFloat(s.Cost, 64)
	return f
}
func (s SupplierMatch) IsLocal() bool                  { return s.Local }
func (s SupplierMatch) GetLoadBalancingScore() float64 { return s.LoadBalancingScore }
func (s SupplierMatch) GetLocationPreference() int     { return s.LocationPreference }
func (s SupplierMatch) GetShelvingPreference() int     { return s.ShelvingPreference }

type RotaInfo struct {
	LoadBalancingPolicy dirapi.LoadBalancingPolicy `json:"loadBalancingPolicy"`
	Request             Request                    `json:"request"`
	Requester           Requester                  `json:"requester"`
	Suppliers           []SupplierMatch            `json:"suppliers"`
}
