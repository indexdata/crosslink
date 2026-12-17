package catalog

import "errors"

// ErrMissingLookupParameters identifies a lookup that cannot be performed
// because none of the parameters supported by its query builder are present.
var ErrMissingLookupParameters = errors.New("missing lookup parameters")

// ErrHoldingsParse identifies a holdings-parser failure for a catalog record.
// Connection, search and retrieval errors do not use it.
var ErrHoldingsParse = errors.New("holdings parsing failed")

// ErrLookupAdapterConfig identifies a lookup adapter that could not be created
// from its configuration. A chained fallback reports it only when reached.
var ErrLookupAdapterConfig = errors.New("lookup adapter configuration failed")

type missingLookupParametersError struct {
	message string
}

func (e *missingLookupParametersError) Error() string {
	return e.message
}

func (e *missingLookupParametersError) Unwrap() error {
	return ErrMissingLookupParameters
}

func newMissingLookupParametersError(message string) error {
	return &missingLookupParametersError{message: message}
}

type LookupAdapter interface {
	Lookup(params LookupParams) (LookupResult, error)
}

type LookupResult interface {
	// HasRecord reports whether a catalog record was returned, even without metadata or holdings.
	HasRecord() bool
	GetQuery() string
	GetHoldings() ([]Holding, error)
	GetMetadata() (Metadata, error)
}

type LookupParams struct {
	Identifier  string
	Isbn        string
	Issn        string
	Title       string
	ServiceType string
	// Year is the four-digit publication year (YYYY) or empty. Configured year
	// queries skip the year clause when no year can be extracted.
	Year string
}

type Holding struct {
	Symbol           string
	LocalIdentifier  string
	Location         string
	ShelvingLocation string
	ItemLoanPolicy   string
	CallNumber       string
	ItemId           string
}

type HoldingsParser interface {
	Parse(record []byte, params LookupParams) ([]Holding, error)
}

type LookupQueryBuilder interface {
	// Build should return the query strategy
	Build(params LookupParams) (cql []string, pqf []string, err error)
}

type MetadataParser interface {
	Parse(record []byte) (Metadata, error)
}

type Metadata struct {
	Publisher          string
	PublicationDate    string
	PlaceOfPublication string
	PublicationType    string
	Identifier         string
	Title              string
	Subtitle           string
	Author             string
	Edition            string
	Isbn               string
	Issn               string
}
