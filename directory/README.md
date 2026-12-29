# Directory service

## OpenAPI specification

The bundled specification defined in [api.yaml](api.yaml) is available at
`GET /directory/openapi.yaml` (`application/yaml`) and
`GET /directory/openapi.json` (`application/json`). No Directory role is required.

```sh
curl http://localhost:8086/directory/openapi.yaml
curl http://localhost:8086/directory/openapi.json
```

Both endpoints return the complete specification, including references and
extensions. YAML comments and source formatting are not preserved. The path
selects the representation; query parameters and the `Accept` header do not change
it.

## Catalog coverage year filtering

Set `catalogConfig.queryConfig.year` to `dc.date = {term}` for CQL or
`@attr 1=30 {term}` for PQF to enable publication year filtering. There is no
default: an omitted or empty template disables filtering. When enabled, the
year is the first run of exactly four ASCII digits in the ISO18626
`publicationInfo.publicationDate`, so catalog-style dates such as `[2004]`,
`c2004`, `2004.` or `2004-2006` search for `2004`. An absent date, or one
without a four-digit year such as `[199-?]`, leaves queries unchanged. The year
clause is ANDed with each identifier, ISBN, ISSN, or title lookup, never
searched by itself.

For the GVI `marc21plus1` service, the server filters individual MARC 924
holdings. CrossLink does not additionally interpret holdings date ranges.
The template can also be used with other catalogs supporting coverage queries.

## Local database

Start a temporary PostgreSQL server and create the Directory database:

```
docker run --name crosslink-directory-postgres --rm -d \
  -e POSTGRES_PASSWORD=directory -p 54322:5432 postgres
until docker exec crosslink-directory-postgres pg_isready -U postgres; do sleep 1; done
PGPASSWORD=directory psql -p 54322 -U postgres -h localhost \
  -c 'create database directory;'
```

Run the service with a matching connection string. Database migrations are
applied automatically during startup:

```
DATABASE_URL=postgresql://postgres:directory@localhost:54322/directory make run
```

## Import

`POST /directory/import` loads complete directory entries, tiers, and networks
from a newline-delimited JSON (NDJSON) stream. It requires the
`directory.consortium.all` permission. Like the [broker import API](../broker/import/README.md),
it processes each record in its own transaction and supports `fail`, `skip`,
and `update` conflict policies.

The [`export-crosslink-directory.sql`](../migration/export-crosslink-directory.sql)
script exports a mod-rs tenant's directory as NDJSON accepted by this endpoint.
It sets `illConfig.isPickupLocation` for entries with the legacy `pickup` tag,
independently of their LMS location code or NCIP/ISO18626 configuration.
Untagged entries are not designated as pickup locations.
The script maps each entry's `policy.ill.InstitutionalLoanToBorrowRatio` custom
text property to `lendToBorrowRatio`, preserving the ratio string. Missing
properties export as null. Invalid ratios or multiple matching properties stop
the export before NDJSON output; the error identifies the affected entries.

The export also populates the selected local owner's `illConfig.cancellationReasons`,
`unfilledReasons`, and `loanConditions` from the mod-rs reference-data vocabularies
`cancellationReasons`, `cannotSupplyReasons`, and `loanConditions`, respectively.
Values become codes and labels become default descriptions. Unfilled reasons and
loan conditions use the value when the label is null, empty, or whitespace-only.
Missing or empty vocabularies are omitted, leaving the lists unset on import.
See the [directory field mappings](../migration/export-crosslink-directory-field-mapping.md#ill-configuration)
for ordering and ownership details.

The optional `lendToBorrowRatio` field expresses desired loans:borrows (for
example, `50:2`). Each component must be positive, with one to four integer
digits and at most two decimal places (`0.01` through `9999.99`). Leading zeros
count toward the four integer digits; the whole string is at most 15 characters.
These limits apply to entry creation, updates, and imports. Existing ratios
outside these limits must be corrected before applying migration 016; the
migration validates existing entries without changing their ratios.

The optional `illConfig.loadBalancingPolicy` accepts `deficit` or `proportional`.
The broker reads this setting from the entry identified by `CONSORTIUM_SYMBOL`,
which must name the Consortium entry. Only the consortium may set the policy, and
it is never inherited. An omitted or null policy, missing `illConfig`, or an unset
consortium symbol uses `proportional`.
Requester settings do not select the policy. PATCH omission preserves the current
value; explicit null clears it. Imports also accept this optional field.

With a lender's desired loans:borrows ratio, `deficit` scores
`actualBorrows * (desiredLoans / desiredBorrows) - actualLoans` and prioritizes
higher scores. `proportional` scores
`(actualLoans / max(actualBorrows, 1)) / (desiredLoans / desiredBorrows)` and
prioritizes lower scores. Other rota priorities still take precedence.

Before adding migrations, check current `main` for the next available version.
Directory startup and integration test setup stop if migration initialization or
application fails. The load-balancing migrations follow
`014_catalog_query_year`: ratio in 015, ratio bounds in 016, and policy in 017.
These numbers apply to databases following the mainline history. Persistent
preview databases that already applied the earlier branch numbering need schema
and migration-history reconciliation before upgrading; disposable test databases
can be recreated.

### Request format and sample data

Each record has `type`, `key`, and `data` fields. Put one complete JSON object
on each physical line, without an enclosing array. Blank lines are ignored.

| Type | Key | Data |
| --- | --- | --- |
| `entry` | Entry UUID | Complete entry fields, owned collections, and configurations |
| `tier` | Consortium UUID and tier `name` | `level`, `type`, `cost`, and entry UUIDs |
| `network` | Consortium UUID and network `name` | `reciprocal` and entry UUIDs with individual `priority` values |

Symbol authorities and values are trimmed and uppercased. Entry UUIDs are the
stable import identity; symbols are metadata. Referenced entries must already
exist or have been imported by an earlier successful record: put consortiums
before institutions, institutions before branches, and members before tiers
and networks. The same applies to references in `illConfig.lendersOfLastResort`.
An entry UUID cannot appear twice in a tier or network's membership list.

Save the following as `directory.ndjson`. This example assumes an empty
directory; only one consortium entry is allowed. For an existing directory,
use its consortium UUID and choose the appropriate conflict policy.

```ndjson
{"type":"entry","key":"00000000-0000-0000-0000-000000000001","data":{"name":"Example consortium","type":"Consortium","parent":null,"description":null,"organizationId":null,"contactName":null,"email":null,"fromEmail":null,"tenant":null,"phoneNumber":null,"lmsLocationCode":null,"hrid":null,"timeZone":null,"symbols":[{"authority":"ISIL","symbol":"EXAMPLE-CON"}],"addresses":[],"closures":[],"lmsConfig":null,"catalogConfig":null,"illConfig":null,"holdingsPolicy":null}}
{"type":"entry","key":"00000000-0000-0000-0000-000000000002","data":{"name":"Example library","type":"Institution","parent":"00000000-0000-0000-0000-000000000001","description":null,"organizationId":null,"contactName":null,"email":null,"fromEmail":null,"tenant":null,"phoneNumber":null,"lmsLocationCode":null,"hrid":null,"timeZone":null,"symbols":[{"authority":"ISIL","symbol":"EXAMPLE-LIB"}],"addresses":[],"closures":[],"lmsConfig":null,"catalogConfig":null,"illConfig":null,"holdingsPolicy":null}}
{"type":"tier","key":{"consortium":"00000000-0000-0000-0000-000000000001","name":"Standard loan"},"data":{"level":"standard","type":"loan","cost":0,"entries":["00000000-0000-0000-0000-000000000002"]}}
{"type":"network","key":{"consortium":"00000000-0000-0000-0000-000000000001","name":"Main network"},"data":{"reciprocal":true,"entries":[{"entry":"00000000-0000-0000-0000-000000000002","priority":1}]}}
```

Entry imports require every field shown, including explicit `null` values for
absent optional values or configurations and empty arrays for empty collections.
Non-null configuration objects also have required fields. Unknown fields are
rejected; see the `ImportEntryRecord`, `ImportTierRecord`, and
`ImportNetworkRecord` schemas in [api.yaml](api.yaml) for the complete contract.
Entry database IDs are supplied by the import key; this allows mod-rs UUIDs to be preserved.

Complete imports include raw host settings: `lmsConfig.vendor`,
`ncipNamespaceEnabled`, `bibIdNormalization`, `catalogConfig.profile`, MARC
availability predicates, and OPAC parser options. These fields are required in
their respective non-null configuration objects; use `null` to inherit defaults.
Explicit `false` and empty arrays are preserved. Imports replace stored
configuration, so include all overrides when restoring an entry. A `null`
clears a stored value; a non-null value in a field the record's entry type may not
set fails that record unless it equals the value already stored (see [configuration inheritance](#configuration-inheritance)). Configure at
most one SRU/ZOOM endpoint and at most one holdings parser. The deprecated OPAC
`allCirculations` field is optional and accepted for compatibility, but ignored:
OPAC parsing always returns all available circulation candidates.

`lmsConfig.ncipVersion` selects `"1.0"` or `"2.02"` (profile default: `"1.0"` for Horizon, Polaris and Symphony, otherwise `"2.02"`). `"default"` selects the profile default without inheriting a value.
It is optional in import records for compatibility with older exports; omission
or `null` clears the stored version override during full replacement. For REST
PATCH, omission preserves it and `null` clears it. See
[NCIP version selection](host-profiles.md#ncip-version-selection).

`lmsConfig.requestItemRequestScopeType` accepts `auto`, `Item`, `Title`, or
`Bibliographic Item`. Generic defaults to `auto`: an ISO18626 item identifier in
`supplierInfo.bibliographicRecordId` selects Item scope; otherwise
`bibliographicInfo.supplierUniqueRecordId` selects Bibliographic Item scope.
Named vendor profiles keep their previous scope defaults. Explicit library
settings override the profile.

### Import with curl

For the local service started above:

```sh
curl --fail-with-body \
  -X POST \
  -H 'Content-Type: application/x-ndjson' \
  -H 'X-Okapi-Permissions: ["directory.consortium.all"]' \
  --data-binary @directory.ndjson \
  'http://localhost:8086/directory/import?conflictPolicy=fail'
```

Use `--data-binary` to preserve line boundaries. The permissions header above
is for direct local access. When accessing the service through a gateway, use
that deployment's authentication and tenant headers with an account granted
`directory.consortium.all`.

### Conflict policies

Set `conflictPolicy` in the URL to `fail`, `skip`, or `update`. All three policies
create a resource when its key does not exist. For an existing key:

| Policy | Behavior |
| --- | --- |
| `fail` (default) | Leaves the resource unchanged, increments `failed`, and adds an error detail. Continues with later records. |
| `skip` | Leaves the resource unchanged, increments `skipped`, and adds a diagnostic to `errors`. |
| `update` | Replaces the resource's data, preserves its root database ID, and increments `imported`. |

An entry matches by its key UUID; a tier or network matches by the resolved
consortium UUID and exact name. For example, reimporting the sample with `skip`
leaves all four resources unchanged. With `update`, changing the network's
priority to `5` replaces that library's priority with `5`.

Updates synchronize complete aggregates, rather than patching individual fields.
For entries, submitted symbols, addresses, closures, and configurations
replace the existing values; closure IDs can change. An empty collection
removes its existing contents, and a `null` configuration removes that
configuration. Entry imports do not change tier or network memberships; import
the corresponding tier or network to replace its full membership list.
For example, updating a network with `"entries":[]` removes all its memberships.
Validation still applies under every policy, and a failed record leaves that
record's existing data unchanged.

With `conflictPolicy=update`, omitting `lmsConfig.pickLocationCodes` clears the
entry's [pick location codes](#pick-location-codes), including codes entered
through the API. The import processes records in order. To transfer a code,
remove it from its current owner before assigning it to the new owner. To swap
codes, release both codes before assigning either to its new owner.

### Response and limits

A completed stream returns HTTP 200 even if some records failed or were skipped.
The initial sample import returns:

```json
{
  "entries": {"imported": 2, "failed": 0, "skipped": 0},
  "tiers": {"imported": 1, "failed": 0, "skipped": 0},
  "networks": {"imported": 1, "failed": 0, "skipped": 0},
  "errors": [],
  "errorsOmitted": 0
}
```

Always inspect the counters and `errors`, even when curl succeeds. Error details
include `line`, `error`, and, when available, `type` and `key`. Here, `line` is the
one-based **nonblank record number**, not the physical line number. At most 1,000
error or skip details are retained; `errorsOmitted` counts additional details.

| Status | Meaning |
| --- | --- |
| `400` | Missing body, unsupported conflict policy, or incorrect content type |
| `403` | Missing consortial-admin permission |
| `413` | Request exceeds 1 GiB or a record exceeds 1 MiB |
| `500` | Import stream could not be read |

Record-level errors do not stop later records. Fatal stream errors stop the
import, but records already committed remain committed, including when the
response is HTTP 413 or 500.

## Build and test

The SQLC and OpenAPI generator versions are pinned as Go tools in `go.mod`.
Generate the database and API sources with:

```
make generate
```

Generated Go sources are build artifacts and are not stored in the repository.
The standard build, test, lint, and run targets generate them automatically:

```
make all
make check
make lint
make run
```

Run `make generate` before invoking `go build` or `go test` directly.

## Environment variables

| Name                      | Description                                                                    | Default value                                               |
|---------------------------|--------------------------------------------------------------------------------|-------------------------------------------------------------|
| `HOST`                    | Address on which the HTTP server listens                                       | `localhost`                                                 |
| `HTTP_PORT`               | Port on which the HTTP server listens                                          | `8086`                                                      |
| `DATABASE_URL`            | PostgreSQL connection string used by the service and database migrations       | `postgresql://postgres:directory@localhost:54322/directory` |
| `LOG_LEVEL`               | Log level: `debug`, `info`, `warn`, or `error`                                 | `info`                                                      |
| `LOG_FORMAT`              | Log output format; set to `json` for structured JSON logs                      | `text`                                                      |

## Host integration profiles

See [Host LMS and catalog profiles](host-profiles.md) for `lmsConfig.vendor`,
`catalogConfig.profile`, precedence, parser overrides, diagnostics and migration.

## Directory entry symbols and addresses

Symbols and addresses have no IDs in the API. A symbol is
identified by its authority and symbol, and that pair is unique across the
directory. A PATCH that includes `symbols` or `addresses` replaces
the whole list, and `null` or `[]` empties it. A symbol that is listed twice or
held by another entry returns HTTP 400 and rolls back the entire PATCH.

Reads keep each list in a stable order where practical, but the order is not
part of the API.

Application writes lock the owner entry before modifying its symbols. Direct
SQL maintenance must follow the same order; the search trigger alone cannot
prevent deadlocks caused by acquiring these locks in the opposite order.

## ISO18626 peer

An entry's ISO18626 peer is `illConfig.iso18626Url` with `illConfig.iso18626Vendor`.
The API schema still lists the entry's `endpoints` and top-level `vendor`, marked
deprecated, because other Directory implementations serve them and the broker
falls back to them. This Directory does not store either. A create or PATCH that
sets one returns HTTP 400, and imports do not accept them.

## Directory entry searches

`cql.serverChoice` searches a combined document containing the entry's name,
description, organization ID, email, phone number, and all its own symbols
(both `authority:symbol` and bare symbol values). It uses PostgreSQL full-text
search with the fixed `simple` configuration: case is normalized without English
stemming or stop-word removal. NULL fields contribute no text. Parent and child
entry data are not included.

| CQL example | Behavior |
| --- | --- |
| `cql.serverChoice="central library"` | Both words, potentially in different fields |
| `cql.serverChoice all "central library"` | Both words |
| `cql.serverChoice any "central library"` | Either word |
| `cql.serverChoice adj "central library"` | Adjacent words in order |
| `cql.serverChoice="centr*"` | Word-prefix matching |

This index is available on both `/entries` and `/entries/owned`; existing access
restrictions, counts, pagination, and result ordering apply. Results are not
ranked by relevance. Email addresses, phone numbers, and symbols follow
PostgreSQL tokenization rather than arbitrary substring matching. Use dedicated
field indexes such as `symbol` for exact identifier comparisons.

A stored search vector and GIN index are maintained transactionally by database
triggers when entry fields or symbols change, including imports. Migration 018
backfills existing entries. SQLC expands wildcard selections into explicit column
lists, so adding the search column preserves the result shape expected by
pre-018 binaries. Existing binaries can continue serving against the upgraded
schema after the migration completes.

Migration 018 runs as one transaction: it adds the search column, creates the
symbols ownership index before backfill, installs the search triggers, backfills
all entries, and builds the GIN index. The initial schema change takes an
exclusive lock on `entries` that is held until the transaction completes,
blocking entry reads and writes throughout the backfill and index builds. The
regular symbols index build also blocks symbol writes until commit. Migration
duration depends on data volume and active transactions; requests may time out
while waiting. Concurrent transactions that acquire locks in the opposite order
can also deadlock with the migration.

Plan a maintenance window for this upgrade. Stop all Directory instances and
import jobs, pause other database writers, and allow active transactions to
finish before starting one upgraded instance to apply migrations. Once migration
018 succeeds and that instance is ready, restore the remaining instances and
resume traffic and imports. A rolling update alone does not enforce this
sequence. If migration fails, inspect the error and migration version/dirty state
before retrying; a failed transaction rolls back its schema changes, but the
migration runner may leave the version marked dirty and prevent startup.

The `name` and `description` CQL indexes match case insensitively by default,
using PostgreSQL `lower()` on both the stored value and the search term. For
example, `name="central library"` matches `Central Library`, and
`description="*LIBRARY*"` matches descriptions containing `library` in any case.
This also applies to `==`, `exact`, and `<>` comparisons. Existing wildcard and
escaping rules apply; no CQL relation modifier is required. Other indexes and
result ordering retain their existing behavior. This does not add full-text
search or accent normalization.

The `pickLocationCode` index searches an entry's own codes. Matching is
case-sensitive. Use `==` for a whole code or `=` to allow the wildcards `*` and
`?`. For a literal match, escape each `*`, `?`, `^`, `"` and `\` with a
backslash. Sorting by this index is unsupported.

This query finds the institution or branch that supplies items from `STACKS`
within `ISIL:EXAMPLE-LIB`.

```text
(symbol="ISIL:EXAMPLE-LIB" or parentSymbol="ISIL:EXAMPLE-LIB") and pickLocationCode=="STACKS"
```

### Permissions and Roles

Rather than rely on Okapi 'required' permissions that block requests at the API path level, Directory uses role-based authorization to decide which operations a request may perform. Directory trusts the `X-Okapi-Permissions` and `X-Okapi-Tenant` headers and does not authenticate callers itself. A trusted gateway must authenticate callers and ensure these headers reflect their granted permissions and tenant, rather than accepting caller-supplied values. Direct access to Directory must be restricted to trusted clients.

The role is determined by reading the X-Okapi-Permissions header, and assigning a role based on the permissions present. These permissions are surfaced in the module descriptor as Okapi desired permissions.

The permissions and roles are as follows:
| Role Name           | Permission Name           | Description |
|---------------------|---------------------------|-------------|
| Public User         | directory.public.all      | This is the public facing role, that lets all non-sensitive fields be viewed, but not edited. |
| System User         | directory.system.all      | This role is primarily granted to system processes. It allows all fields (even sensitive ones) to be viewed. |
| Institutional Admin | directory.institution.all | This role is for the administrator of a single institution. It grants viewing (including sensitive) and editing of entries for a given tenant, except an entry's `parent` and `type`. |
| Consortial Admin    | directory.consortium.all  | This role is for the administrator of the consortium. It allows viewing and editing of all entries for the consortial record, as well as those for consortium's institutions. |

### Configuration inheritance

Entries form a fixed hierarchy: one Consortium, Institutions under it, and
Branches under institutions. An entry's `illConfig`, `lmsConfig`, `catalogConfig`,
`holdingsPolicy` and `discoveryConfig` fields that it does not store itself are
filled in on read from the nearest ancestor that stores them. Nothing is copied
into child records, so a parent change applies to its descendants on their next
read. The policy is declared in [api.yaml](api.yaml) with these extensions on
`EntryProperties` and the configuration schemas:

- `x-inheritance-root`: the highest ancestor type consulted (`Consortium`,
  `Institution`, or `none` for a field that never inherits).
- `x-editable-on`: the entry types that may store a value.
- `x-merge-unit`: fields that are always taken from the same entry.
- `x-off-value`: a stored value meaning "off"; it blocks inheritance and is
  omitted from merged reads.
- `x-inherit-lists`: how an array combines with its ancestors' arrays. `hide`
  (the default) takes the nearest stored array, so a stored `[]` blocks
  inheritance. `merge` lists the items of every entry up to the inheritance root,
  ancestors first, dropping exact duplicates; `[]` and `null` add nothing, and an
  entry cannot decline an inherited item. `merge` cannot be combined with
  `x-merge-unit` or `x-off-value`, or used on protected fields.

A field without its own annotation uses its container's. Directory compiles the
annotations at startup and stops if they are invalid.

| Field | Inherits up to | Editable on |
|---|---|---|
| `catalogConfig` | Institution | Consortium, Institution |
| `lmsConfig` | Institution | Institution |
| `lmsConfig.requesterPickupLocation`, `supplierPickupLocation`, `pickLocationCodes` | never | Institution, Branch |
| `illConfig` | Consortium | Consortium, Institution |
| `illConfig.iso18626Url`, `iso18626Vendor` | Institution | Consortium, Institution |
| `illConfig.requestIdPrefix` | Institution | Consortium, Institution |
| `illConfig.isPickupLocation` | never | Institution, Branch |
| `illConfig.loadBalancingPolicy` | never | Consortium |
| `holdingsPolicy` | Institution | Institution |
| `discoveryConfig` | Consortium | Consortium |
| `closures` (merged) | Consortium | — (managed through `/closures`) |

So institutions inherit the consortium's ILL policy (except its ISO18626 peer,
pickup flag and load-balancing policy), and branches inherit their institution's
ILL, LMS, catalog and holdings settings. Every institution and branch takes
`discoveryConfig` from the consortium, the only entry that may store it.
Consortium catalog settings are not inherited; the broker uses them only
through `CONSORTIUM_SYMBOL`.

Reads: every entry GET (by ID, by symbol, `/entries`, `/entries/owned`) returns
merged values by default. Pass `resolve-inherit=false` for the entry's stored
values only; use that view to edit an entry or to write values back. Merged reads
take the entries and their ancestors from one database snapshot. CQL filters
match stored values.

Merge units are taken whole from the nearest entry that stores any of their fields:
the NCIP connection (`lmsConfig.address`, `fromAgency`, `fromAgencyAuthentication`,
`toAgency`, `vendor`, `ncipVersion`, `ncipNamespaceEnabled`), the ISO18626 peer
(`iso18626Url`, `iso18626Vendor`), the catalog endpoint (`sru`, `zoom`), and the
whole `holdingsPolicy`. Other fields, including whole `queryConfig`,
`holdingsFormat` and `metadataFormat` objects, resolve on their own. Arrays are
replaced unless they declare `x-inherit-lists: merge`; no configuration array
does yet.

Closures: an entry's `closures` are merged with those of its parent institution
and consortium, then sorted by `startDate` (then `endDate` and ID). Each closure's
`entry` names the entry that stores it. For example, a consortium with closures
C1 and C2, an institution with C3 and C4 and a branch with C5 read as
`[C1, C2]`, `[C1, C2, C3, C4]` and `[C1, C2, C3, C4, C5]`, in date order.
`resolve-inherit=false` returns only the entry's own closures, and the
`/closures` endpoints are unaffected by inheritance.

Closures are calendar dates without a time zone, and an inherited closure does
not carry the time zone of the entry that stores it. The broker applies each
closure from the start of `startDate` to the end of `endDate` in the reading
entry's own `timeZone`, or in the broker's local time zone when that is unset.
`timeZone` itself is not inherited, so a branch without one uses the broker's
time zone even for closures inherited from its institution. Do not import a merged
read: inherited closures would be copied into the entry.

Closures are never filtered or paged in entry reads: every closure the entry
and its ancestors store is returned, including closures that have already
ended, so each consortium closure appears on every institution and branch in
a merged list. Delete closures that are no longer needed to keep entry
responses small. Only `closures` supports inheritance among the entry's own
lists; annotating another entry list stops Directory at startup.

Writes: create stores the supplied configuration; PATCH omission preserves a stored
value. Imports replace the local configuration, so omitted optional fields remove
their stored overrides. On PATCH and import, `null` removes a local value so that an
inherited value applies, and a non-null value stores a local override. A value
in a field the entry type may not set is rejected with HTTP 400 naming the field
(for example `lmsConfig.address is not editable on Branch`), and the request
changes nothing. Resubmitting the value already stored is accepted. `null` is
always accepted, so values stored before these rules (such as branch NCIP
settings from earlier migration exports) can be cleared; until then they keep
overriding inherited values. A container `null`, such as `"lmsConfig": null`,
removes the entry's whole local configuration. Changing an entry's type keeps its
stored values. Clearing `lmsConfig.address` or `fromAgency` stores the empty
string, which reads treat as unset.

Because null now means "inherit", these values switch a setting off locally:
`defaultLoanPeriod: 0` (omitted from merged reads), `ncipVersion: "default"`
(the profile default; omitted from merged reads), `minimumCost: 0`,
`maxRequestsPerPatron: 0`, `duplicateCheckWindowHours: 0`, `false` for booleans,
and `[]` for lists. An institution can replace an inherited
`defaultCopyrightType` but cannot decline one. Apply migration
`025_inheritance_off_values` before deploying; its down migration converts these
values back to null.

Set `illConfig.autoAcceptRetry` on the requesting institution or
`illConfig.autoAcceptCancellation` on the supplying institution to enable the
corresponding broker automation when the workflow supports it. Institutions
inherit consortium values and branches inherit through their institution.
An explicit `false` overrides an inherited `true`. Both settings default to
`false` when unset throughout the hierarchy.

Protected values: `fromAgencyAuthentication` is never inherited from an entry with
a different tenant. A protected value is shown only to callers who may see
sensitive fields on both the entry that stores it and the entry being read.
Others get `***` in its place, even when it is an empty string. An unset value
stays unset, so they can tell whether there is one. A write that sets a protected
field to `***` is rejected. Only consortial administrators may change an entry's
parent or type.

The broker serves Directory entries from its peer cache, so a parent change
reaches ILL processing after the cache refreshes. Host-profile defaults still
apply beneath the merged values and are never stored in Directory.

### Pickup locations

Set `illConfig.isPickupLocation` to `true` to offer an institution or branch in the request form's pickup-location selector. The flag and the LMS pickup codes are never inherited; an unset flag means the entry is not offered. This flag is independent of `lmsConfig.requesterPickupLocation`: manual workflows can offer locations without an LMS code. Migration 012 enables the flag for existing entries whose requester pickup code is non-null (including empty strings), preserving other ILL settings. Other entries remain unselected unless explicitly enabled. Imports can set the flag in `illConfig`.

The broker accepts the requesting institution's UUID or a descendant's UUID. An explicit selection supplies that entry's shipping address and, when needed, its LMS pickup code. Omitting the selection retains existing defaults. LMS operations that consume a pickup code still require one for explicit selections.

Filter Directory entries with CQL `isPickupLocation=true` or `isPickupLocation=false`. Missing flags (including entries without ILL configuration) match `false`. The former `requesterPickupLocation` CQL filter is no longer supported.

### Pick location codes

On each institution or branch, set `lmsConfig.pickLocationCodes` to the ILS
location codes for items it supplies, such as `["MAIN", "STACKS"]`. The list is
local to the entry. Use `lmsConfig.supplierPickupLocation` for the single
pickup code sent in NCIP messages.

Directory trims surrounding whitespace and matches codes case-sensitively.
Each code can belong to one entry within an institution. Other institutions may
reuse it. If a POST or PATCH claims a code that another entry already holds,
Directory returns HTTP 400 and names the code and its owner. The same check
applies when a branch moves to a new institution or gets its first parent.

In a PATCH, omit `pickLocationCodes` to keep the current list. An array replaces
the list, and either `[]` or `null` clears all codes. To look up a code's owner,
see [Directory entry searches](#directory-entry-searches).

### Request ID prefix

`illConfig.requestIdPrefix` is the optional prefix for request IDs the broker
generates for this requester, in the form `PREFIX-N` with the prefix uppercased.
It may contain at most 16 characters: ASCII letters, digits, `:`, and `-`. The
ISIL character `/` is not allowed, because request IDs are used as URL path
segments. When it is unset or empty, the
broker uses the value part of the requester symbol (`DK-123` for `ISIL:DK-123`).
Branches inherit their institution's prefix; a consortium prefix is not
inherited. Create, read, PATCH, and NDJSON import support this field. PATCH
omission preserves the value and `null` removes the local value, so a branch
inherits again. An empty string stores "use the symbol" and blocks inheritance.
A change reaches the broker when its cached peer data is next refreshed.

### Requester source

`illConfig.requesterSource` is `Patron` or `Staff`; unset means `Patron`. In
`Staff` mode the request form treats the logged-in staff member as the requester,
so a requesting user is optional, and the broker adds a delivery email to
outgoing requests that carry none. The broker takes the first nonblank `email`
from the selected pickup location, then its parent entries up to the requesting
institution, then the requesting institution itself. Staff mode is intended for
requesters with NCIP patron lookup disabled. The field inherits like the rest of
`illConfig`: institutions inherit the consortium value and branches their
institution's. Create, read, PATCH, and NDJSON import support it; PATCH `null`
removes the local value.

### ILL configuration lists and reference defaults

`illConfig.defaultCopyrightType` is the default copyright type to use for copy
requests. It accepts a single object with required string fields `code` and
`defaultDesc`, for example `{"code":"US-CCG","defaultDesc":"CCG (US)"}`.
Create, read, PATCH, and NDJSON import support this field. PATCH omission
preserves the value; an object replaces it and `null` clears it. Unset values
are omitted from entry reads. Import replaces the entire ILL configuration, so
an omitted or null default leaves it unset. Custom codes are accepted independently
of `availableCopyrightTypes`. Its `x-default-data` mapping matches that list's
reference mapping and does not automatically set a default. Directory stores
this setting; the broker does not yet apply it to copy requests.

`illConfig.availableCopyrightTypes`, `illConfig.unfilledReasons`,
`illConfig.cancellationReasons`, and `illConfig.loanConditions` accept ordered
arrays of objects with required string fields `code` and `defaultDesc`. Custom
codes from previous systems are supported and preserved without normalization.
For example, inside an existing complete NDJSON entry record's `data.illConfig`:

```json
{
  "unfilledReasons": [{"code": "LegacyNotHeld", "defaultDesc": "Not held locally"}],
  "cancellationReasons": [{"code": "LegacyDuplicate", "defaultDesc": "Duplicate request"}],
  "loanConditions": [{"code": "LegacySupervised", "defaultDesc": "Supervised use only"}]
}
```

Include the other required ILL configuration fields from `ImportIllConfig` in
[api.yaml](api.yaml). The three arrays shown above are optional for
compatibility with older imports. Import replaces configuration: omitted or `null`
lists become unset so that an inherited list applies, and `[]` stores an empty
list that blocks inheritance. Create and PATCH also accept the lists; PATCH omission
preserves existing values, `[]` stores an empty list, and `null` removes the local
list so that an inherited list applies. Entry reads return lists in their original order.

The OpenAPI array properties `availableCopyrightTypes`, `unfilledReasons`,
`cancellationReasons`, and `loanConditions` each carry an `x-default-data` object
mapping codes to reference descriptions. Other processes can read these mappings
from the source or served OpenAPI specification. Directory does not apply them automatically,
and they do not restrict configured codes. All four lists support storage and
create/read/PATCH operations. `availableCopyrightTypes` is excluded from NDJSON
imports. Imports replace the entire ILL configuration, leaving copyright types
unset; configure them through the API after an import.

Legacy exports must be converted to the existing Directory NDJSON format; no
source-system converter is included.

### NCIP bibliographic scope name

`lmsConfig.bibItemScopeName` overrides the bibliographic scope name used by
`requestItemRequestScopeType: auto` when no item ID is supplied. The broker's
code default is `Bibliographic Item`; Sierra and FOLIO profiles use `Title`.
The setting supports creation, GET, PATCH, and import. Omission preserves a
stored override during PATCH; `null` clears it to resume profile inheritance.
See [automatic NCIP request scope](host-profiles.md#automatic-ncip-request-scope).
