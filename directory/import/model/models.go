package model

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/indexdata/crosslink/directory/storedconfig"
)

// Leading zeros count toward the four integer digits; zero components are invalid.
const lendToBorrowRatioMaxLength = 15

var lendToBorrowRatioPattern = regexp.MustCompile(`^((0{0,3}[1-9]|0{0,2}[1-9][0-9]|0?[1-9][0-9]{2}|[1-9][0-9]{3})(\.[0-9]{1,2})?|0{1,4}\.([1-9][0-9]?|0[1-9])):((0{0,3}[1-9]|0{0,2}[1-9][0-9]|0?[1-9][0-9]{2}|[1-9][0-9]{3})(\.[0-9]{1,2})?|0{1,4}\.([1-9][0-9]?|0[1-9]))$`)

// addressComponentTypes mirrors AddressComponentType in directory/api.yaml.
var addressComponentTypes = []string{
	"Department", "Premise", "Thoroughfare", "PostalCodeOrTown", "Locality", "AdministrativeArea",
	"PostalCode", "PostBox", "PostOffice", "Country", "CountryCode", "Other",
}

type ConflictPolicy string

const (
	ConflictPolicyFail   ConflictPolicy = "fail"
	ConflictPolicySkip   ConflictPolicy = "skip"
	ConflictPolicyUpdate ConflictPolicy = "update"
)

func ParseConflictPolicy(value string) (ConflictPolicy, error) {
	switch ConflictPolicy(value) {
	case "", ConflictPolicyFail:
		return ConflictPolicyFail, nil
	case ConflictPolicySkip:
		return ConflictPolicySkip, nil
	case ConflictPolicyUpdate:
		return ConflictPolicyUpdate, nil
	default:
		return "", fmt.Errorf("unknown conflict policy: %s", value)
	}
}

type Outcome string

const (
	OutcomeImported Outcome = "imported"
	OutcomeSkipped  Outcome = "skipped"
)

type RepoResult struct {
	Outcome    Outcome
	Diagnostic string
}

type ImportSectionResult struct {
	Imported int32 `json:"imported"`
	Failed   int32 `json:"failed"`
	Skipped  int32 `json:"skipped"`
}

type ImportItemError struct {
	Line  int32   `json:"line"`
	Type  *string `json:"type,omitempty"`
	Key   *string `json:"key,omitempty"`
	Error string  `json:"error"`
}

type ImportResult struct {
	Entries       ImportSectionResult `json:"entries"`
	Tiers         ImportSectionResult `json:"tiers"`
	Networks      ImportSectionResult `json:"networks"`
	Errors        []ImportItemError   `json:"errors"`
	ErrorsOmitted int32               `json:"errorsOmitted"`
}

type SymbolRef struct {
	Authority string `json:"authority"`
	Symbol    string `json:"symbol"`
}

func (s *SymbolRef) NormalizeAndValidate() error {
	s.Authority = strings.ToUpper(strings.TrimSpace(s.Authority))
	s.Symbol = strings.ToUpper(strings.TrimSpace(s.Symbol))
	if s.Authority == "" || s.Symbol == "" {
		return fmt.Errorf("symbol authority and symbol are required")
	}
	return nil
}

func (s SymbolRef) String() string { return s.Authority + ":" + s.Symbol }

type EntryAggregate struct {
	Key  uuid.UUID
	Data EntryData
}

type EntryData struct {
	Name              string            `json:"name"`
	Type              string            `json:"type"`
	Parent            *uuid.UUID        `json:"parent"`
	Description       *string           `json:"description"`
	OrganizationID    *string           `json:"organizationId"`
	ContactName       *string           `json:"contactName"`
	Email             *string           `json:"email"`
	FromEmail         *string           `json:"fromEmail"`
	Tenant            *string           `json:"tenant"`
	Vendor            *string           `json:"vendor"`
	PhoneNumber       *string           `json:"phoneNumber"`
	LMSLocationCode   *string           `json:"lmsLocationCode"`
	LendToBorrowRatio *string           `json:"lendToBorrowRatio"`
	HRID              *string           `json:"hrid"`
	TimeZone          *string           `json:"timeZone"`
	Symbols           []SymbolRef       `json:"symbols"`
	Endpoints         []ServiceEndpoint `json:"endpoints"`
	Addresses         []Address         `json:"addresses"`
	Closures          []Closure         `json:"closures"`
	// These fields hold the raw JSON containers from the import record.
	// The import schema has already validated them.
	CatalogConfig   json.RawMessage `json:"catalogConfig"`
	DiscoveryConfig json.RawMessage `json:"discoveryConfig"`
	HoldingsPolicy  json.RawMessage `json:"holdingsPolicy"`
	ILLConfig       json.RawMessage `json:"illConfig"`
	LMSConfig       json.RawMessage `json:"lmsConfig"`
}

// LendersOfLastResort returns the lender entry IDs from illConfig. A missing
// or null list yields nil. An explicit empty list yields a non-nil empty slice.
// Parsing the IDs here enforces the UUID format the schema validator skips.
func (d EntryData) LendersOfLastResort() ([]uuid.UUID, error) {
	if len(d.ILLConfig) == 0 {
		return nil, nil
	}
	var config struct {
		LendersOfLastResort []uuid.UUID `json:"lendersOfLastResort"`
	}
	if err := json.Unmarshal(d.ILLConfig, &config); err != nil {
		return nil, fmt.Errorf("invalid illConfig.lendersOfLastResort: %w", err)
	}
	return config.LendersOfLastResort, nil
}

// Containers returns the record's configuration containers by their API names.
func (d EntryData) Containers() map[string]json.RawMessage {
	return map[string]json.RawMessage{
		storedconfig.CatalogConfig:   d.CatalogConfig,
		storedconfig.DiscoveryConfig: d.DiscoveryConfig,
		storedconfig.HoldingsPolicy:  d.HoldingsPolicy,
		storedconfig.IllConfig:       d.ILLConfig,
		storedconfig.LmsConfig:       d.LMSConfig,
	}
}

type ServiceEndpoint struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Address string `json:"address"`
}

type Address struct {
	Type       string             `json:"type"`
	Components []AddressComponent `json:"addressComponents"`
}

type AddressComponent struct {
	Seq   int32  `json:"seq"`
	Type  string `json:"type"`
	Value string `json:"value"`
}

type Closure struct {
	StartDate string `json:"startDate"`
	EndDate   string `json:"endDate"`
	Reason    string `json:"reason"`
}

func (a *EntryAggregate) NormalizeAndValidate() error {
	if a.Key == uuid.Nil {
		return fmt.Errorf("entry key must be a valid UUID")
	}
	if strings.TrimSpace(a.Data.Name) == "" {
		return fmt.Errorf("entry name is required")
	}
	if !oneOf(a.Data.Type, "Institution", "Consortium", "Branch") {
		return fmt.Errorf("invalid entry type: %s", a.Data.Type)
	}
	if a.Data.Vendor != nil && !oneOf(*a.Data.Vendor, "Alma", "ReShare", "CrossLink", "ILLiad", "Unknown") {
		return fmt.Errorf("invalid entry vendor: %s", *a.Data.Vendor)
	}
	if a.Data.LendToBorrowRatio != nil && (len(*a.Data.LendToBorrowRatio) > lendToBorrowRatioMaxLength || !lendToBorrowRatioPattern.MatchString(*a.Data.LendToBorrowRatio)) {
		return fmt.Errorf("invalid lendToBorrowRatio: must contain two positive unsigned decimals separated by a colon, each with at most four integer digits and two decimal places")
	}
	if a.Data.Parent != nil {
		if *a.Data.Parent == uuid.Nil {
			return fmt.Errorf("parent must be a valid UUID")
		}
	}
	seen := make(map[SymbolRef]struct{}, len(a.Data.Symbols))
	for index := range a.Data.Symbols {
		if err := a.Data.Symbols[index].NormalizeAndValidate(); err != nil {
			return fmt.Errorf("symbol %d: %w", index+1, err)
		}
		value := a.Data.Symbols[index]
		if _, exists := seen[value]; exists {
			return fmt.Errorf("duplicate entry symbol %s", value.String())
		}
		seen[value] = struct{}{}
	}
	for _, address := range a.Data.Addresses {
		if !oneOf(address.Type, "Default", "Shipping", "Billing", "Other") {
			return fmt.Errorf("invalid address type: %s", address.Type)
		}
		for _, component := range address.Components {
			if !oneOf(component.Type, addressComponentTypes...) {
				return fmt.Errorf("invalid address component type: %s", component.Type)
			}
		}
	}
	for index, closure := range a.Data.Closures {
		start, err := time.Parse(time.DateOnly, closure.StartDate)
		if err != nil {
			return fmt.Errorf("closure %d has invalid startDate", index+1)
		}
		end, err := time.Parse(time.DateOnly, closure.EndDate)
		if err != nil {
			return fmt.Errorf("closure %d has invalid endDate", index+1)
		}
		if end.Before(start) {
			return fmt.Errorf("closure %d endDate must not precede startDate", index+1)
		}
	}
	lenders, err := a.Data.LendersOfLastResort()
	if err != nil {
		return err
	}
	for index, lender := range lenders {
		if lender == uuid.Nil {
			return fmt.Errorf("lender of last resort %d must be a valid UUID", index+1)
		}
	}
	for name, container := range a.Data.Containers() {
		normalized, err := storedconfig.Normalize(name, container)
		if err != nil {
			return err
		}
		if err := storedconfig.Check(name, normalized); err != nil {
			return err
		}
	}
	return nil
}

type TierKey struct {
	Consortium uuid.UUID `json:"consortium"`
	Name       string    `json:"name"`
}

type TierData struct {
	Level   string      `json:"level"`
	Type    string      `json:"type"`
	Cost    float64     `json:"cost"`
	Entries []uuid.UUID `json:"entries"`
}

type TierAggregate struct {
	Key  TierKey
	Data TierData
}

func (a *TierAggregate) NormalizeAndValidate() error {
	if a.Key.Consortium == uuid.Nil {
		return fmt.Errorf("tier consortium must be a valid UUID")
	}
	if strings.TrimSpace(a.Key.Name) == "" {
		return fmt.Errorf("tier name is required")
	}
	if !oneOf(a.Data.Level, "express", "normal", "rush", "secondarymail", "standard", "urgent") {
		return fmt.Errorf("invalid tier level: %s", a.Data.Level)
	}
	if !oneOf(a.Data.Type, "loan", "copy") {
		return fmt.Errorf("invalid tier type: %s", a.Data.Type)
	}
	return normalizeUniqueUUIDs(a.Data.Entries, "tier")
}

type NetworkKey struct {
	Consortium uuid.UUID `json:"consortium"`
	Name       string    `json:"name"`
}

type NetworkAssignment struct {
	Entry    uuid.UUID `json:"entry"`
	Priority int32     `json:"priority"`
}

type NetworkData struct {
	Reciprocal *bool               `json:"reciprocal"`
	Entries    []NetworkAssignment `json:"entries"`
}

type NetworkAggregate struct {
	Key  NetworkKey
	Data NetworkData
}

func (a *NetworkAggregate) NormalizeAndValidate() error {
	if a.Key.Consortium == uuid.Nil {
		return fmt.Errorf("network consortium must be a valid UUID")
	}
	if strings.TrimSpace(a.Key.Name) == "" {
		return fmt.Errorf("network name is required")
	}
	seen := make(map[uuid.UUID]struct{}, len(a.Data.Entries))
	for index := range a.Data.Entries {
		key := a.Data.Entries[index].Entry
		if key == uuid.Nil {
			return fmt.Errorf("network entry %d must be a valid UUID", index+1)
		}
		if _, exists := seen[key]; exists {
			return fmt.Errorf("duplicate network entry %s", key)
		}
		seen[key] = struct{}{}
	}
	return nil
}

func normalizeUniqueUUIDs(refs []uuid.UUID, resource string) error {
	seen := make(map[uuid.UUID]struct{}, len(refs))
	for index, key := range refs {
		if key == uuid.Nil {
			return fmt.Errorf("%s entry %d must be a valid UUID", resource, index+1)
		}
		if _, exists := seen[key]; exists {
			return fmt.Errorf("duplicate %s entry %s", resource, key)
		}
		seen[key] = struct{}{}
	}
	return nil
}

func oneOf(value string, valid ...string) bool {
	for _, candidate := range valid {
		if value == candidate {
			return true
		}
	}
	return false
}
