# Unreleased

- `POST /closures` and `PATCH /closures/{id}` reject closure dates in the past
  with HTTP 400, judged in UTC-12 so that a date that is still today anywhere
  is accepted. A PATCH may resend a stored past date unchanged. Both also reject
  an endDate before the startDate. Bulk import still accepts past closures.
- Directory entries now inherit configuration through the consortium →
  institution → branch hierarchy. Entry GETs return merged values by default;
  pass `resolve-inherit=false` for stored values only. Inheritance boundaries,
  merge units and per-type editability are declared in `api.yaml`
  (`x-inheritance-root`, `x-editable-on`, `x-merge-unit`, `x-off-value`). See
  [configuration inheritance](README.md#configuration-inheritance).
- Behavior changes: `null` now removes a local value so that an inherited one
  applies, and is accepted for every configuration field, including LMS
  `address`/`fromAgency`, catalog sub-objects and ILL lists. Writes of fields an
  entry type may not set return HTTP 400 (for example, `illConfig.loadBalancingPolicy`
  is consortium-only, and branches may set only pickup codes and `isPickupLocation`).
  Imports report these as per-record errors, and import nulls clear legacy values.
  On PATCH and update imports, resubmitting a value the entry already stores is
  accepted.
  Only consortial administrators may change an entry's `parent` or `type`;
  institutional administrators get HTTP 401 (resending the stored values is still
  accepted). A stored empty `lendersOfLastResort` now reads as `[]`
  instead of being omitted.
- Use `defaultLoanPeriod: 0` and `ncipVersion: "default"` to switch these settings
  off locally. Apply migration `025_inheritance_off_values` first; its down migration
  converts them back to null. Deploy the updated broker, which treats both values as
  unset, together with Directory.
- Entry closures are inherited: merged entry reads list the entry's own closures
  together with those of its parent institution and consortium, sorted by
  `startDate`; each closure's `entry` names the entry that stores it. An entry
  cannot decline an inherited closure. `resolve-inherit=false` and the `/closures`
  endpoints return stored closures only, and entry reads now sort stored closures
  by `startDate` instead of by ID. The broker's supplier closure check therefore
  honours consortium and institution closures once its peer cache refreshes.
  The new `x-inherit-lists` annotation (`hide`, the default, or `merge`) selects
  how an inherited array combines with its ancestors' arrays. Entry reads return
  every stored and inherited closure, including past ones. Inherited closures
  carry no time zone: the broker applies them in each supplier's own `timeZone`
  (which is not inherited), or its local time zone when that is unset. Migration
  `029_closures_entry_index` indexes closures by entry.
- The migration export no longer copies the tenant's NCIP and ILL settings onto
  branches; branches inherit them. Branch records exported by earlier versions keep
  overriding inherited values until they are re-imported or cleared with PATCH `null`.
- Address components gain the named types `Department`, `Premise`,
  `PostalCodeOrTown`, `PostBox`, `PostOffice` and `Country`. A component's type
  now determines its meaning and `seq` only orders components; `Country` is a
  free-text name and `CountryCode` an ISO 3166-1 alpha-2 code. Migration
  `032_named_address_components` converts addresses laid out as the earlier
  Directory UI wrote them, where every component is at its UI position (`Other`
  at `seq` 0, 1, 3, 7 or 8, `Thoroughfare` 2, `Locality` 4, `AdministrativeArea`
  5, `PostalCode` 6, `CountryCode` 9): those `Other` components get their named
  types, and a non-empty `CountryCode` that is not a two-letter code becomes
  `Country`. Other addresses, including those imported with the earlier
  migration export, are left unchanged; re-import them with the current export,
  which replaces an entry's addresses. Two-letter `CountryCode` values are
  trimmed and upper-cased in every address. The check is by position alone, so
  an earlier-export address with no country code and only `Other` lines at UI
  positions is also converted. The down migration is best effort: named
  components return to the UI positions even where other components now use
  them, and a `Country` becomes `CountryCode` at `seq` 9, or `Other` when the
  address already has a `CountryCode`. Deploy it before a Directory UI that writes the new types. The
  migration export maps each legacy address line type to the same named type
  and emits `CountryCode` only for country codes (`GB-*` becomes `GB`;
  `generic` is omitted; a blank `countrycode` line stays `CountryCode`). The
  broker sends a `CountryCode` that is a recognized ISO 3166-1 alpha-2 or
  alpha-3 country code, trimmed and upper-cased, as the ISO18626 country,
  reducing a subdivision code such as `GB-ENG` to `GB` and falling back to
  `Country`; other `CountryCode` values, such as `generic` or a placeholder
  like `nil`, are not sent.

- Add configurable Evergreen, Horizon, Polaris and Symphony host profiles, including
  catalog identifier transformations and MARC/OPAC availability and loan-policy
  options. Apply Directory migration `021_catalog_identifier_options` and deploy
  the updated broker before enabling the new profiles. NCIP transport remains HTTP(S).

- Added independent host LMS and catalog profiles for Alma, Sierra, Koha, FOLIO
  and Generic. WMS and Aleph are reserved and report unsupported-profile errors.
- Added Sierra OPAC availability, Koha MARC value/absence predicates, namespace-free
  NCIP, and configurable Sierra bib-ID normalization.
- Migration 009 preserves existing holdings configuration and adds nullable profile
  fields. Entries without profiles retain Generic behavior; no preset values are
  written into directory records.
- LMS `address` and `fromAgency` are optional in directory records so a host vendor
  can be selected without enabling circulation. Both are required to create an
  NCIP adapter. Catalog profiles also require a connection to enable lookup.
- Directory responses now omit unspecified LMS defaults instead of materializing
  them during POST. Omitted query types also remain omitted on POST/PATCH. Broker
  runtime defaults remain unchanged. Existing stored defaults remain overrides;
  clear optional LMS values with PATCH null to inherit a profile's defaults.
- Holdings overrides now merge for the same parser and replace on parser changes.
  Empty absent holdings configurations are omitted from directory responses.

See [host profile documentation](host-profiles.md) for configuration and upgrade details.
