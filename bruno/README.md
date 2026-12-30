# Bruno

This directory files for running tests with Bruno.

## Patron Request API E2E test

The provided Bruno API test includes an end-to-end execution of a happy path exchange between the requester (borrower) and supplier (lender).

To execute it:

1. In the current directory, start the broker service along with its dependencies (Postgres) and mock Directory, ISO18626 and NCIP services:

```
docker compose up
```

2. Launch Bruno and open the `crosslink` collection located in this directory.

3. In Bruno, load the `LocalDev` environment.

4. Run all steps in the Bruno runner in the `PR Happy Flow` folder. All HTTP response codes and validations should be green.

The happy path also checks that the shared-index `bibRecordId` is returned on
both sides and transmitted as an ISO18626 bibliographic record ID with code
`ReShare`, separately from the local supplier identifiers.

The loan scenarios generate a supplier pull slip before shipping; this queues `pullslip-printed` and moves the supplier to `SEARCHING`. The state checks poll for up to five seconds because PDF generation returns before that action completes. Polls retain the request tenant and the collection's Basic credentials, with HTTP calls bounded by the remaining deadline.

Run the helper regression tests with `node --test crosslink/scripts/wait-for-state.test.js` from this directory.

The local stack has no SMTP service. Notification actions therefore record
`PROBLEM` with outcome `failure` and set `needsAttention`, while their configured
`continueOn` policy lets fulfillment continue without a transition. The collection
checks the notification problem and its details separately from successful
fulfillment actions.

The happy path ships with a past due date, receives the item, schedules a supplier overdue batch scoped to that request, requests renewal, and accepts it with a future date before completing checkout/check-in and return. It checks `OVERDUE`, `RENEWAL_PENDING`, `RENEWED`, and due dates on both sides through the actual scheduler and background action path. The regression batch runs every second, is disabled after the overdue checks, and is deleted after the event assertions. Dates are calculated relative to the run time.

The separate `Open-ended loan` folder ships without a date and completes receipt and return, checking that neither side has a due date. This requires the local mock's undated checkout responses and absent `defaultLoanPeriod`.

`Renewal rejection and open-ended acceptance` ships with a future due date,
requests renewal from `RECEIVED`, and accepts it without a date. It then
requests another renewal from `RENEWED` and rejects it. Both sides enter
`RENEWAL_REJECTED`, retain the open-ended loan, and offer no renewal. A direct
staff call to `overdue` is rejected and leaves both sides unchanged. The normal
return workflow still completes. Go integration tests cover scheduled overdue
processing after rejection of a dated loan, which enables renewal again. The
happy path retains overdue renewal acceptance coverage.

`Recall` prints a pull slip, checks `SEARCHING`, ships and receives an
loan with a past due date, schedules an overdue batch, requests and accepts renewal, recalls it with a due date, verifies
`RECALLED` and the deadline on both sides, then completes return and checks
both requests are `COMPLETED`.

Run all scenarios exactly as CI does:

```sh
cd crosslink
npx --yes @usebruno/cli@3.5.2 run --env LocalDev --env-var userPassword=dummy
```

## Condition rejection regression

The `PR Condition rejection` folder creates a Loan with two suppliers and detects
which supplier is selected first. It adds a condition, rejects it on the borrowing
side, and accepts cancellation on the lending side. It verifies that the requester
continues with the other supplier and that a distinct lending request exists there.
The handoff check polls until the requester reaches `WILL_SUPPLY` with that supplier.
It then repeats condition rejection and cancellation with that second supplier,
verifying that the exhausted rota leaves the requester terminal `UNFILLED`.
Both rounds check requester `CANCEL_PENDING`, supplier `CANCEL_REQUESTED`, and
supplier terminal `CANCELLED` states.

Run it with the same stack and environment:

```sh
cd crosslink
npx --yes @usebruno/cli@3.5.2 run "PR Condition rejection" --env LocalDev --env-var userPassword="dummy"
```

The existing CI collection run includes this folder automatically. Both environments
provide `secondSupplierSymbol` and `OkapiTenantSup2` for RS2. The scenario uses
separate request variables from the happy flow. Continuation must succeed before
this scenario can verify exhaustion.

## Requester cancellation regression

The `PR Requester cancellation` folder creates a Loan with one supplier and invokes
requester `cancel-request` with a note containing `#CancellationReason: InvalidUser#`.
It checks borrowing `CANCEL_PENDING` and lending `CANCEL_REQUESTED`, and verifies
that the supplier's received note is exactly `Please cancel. Ref: 123#`: the reason
marker is removed while surrounding text is preserved. The supplier then accepts
cancellation without a note, and both requests must reach terminal `CANCELLED`.

The scenario checks that the patron-request JSON API returns
`cancellationReason: "InvalidUser"` on both sides while cancellation is pending
and after acceptance, proving the reason survives acceptance without a note.
The Go API regression `TestRequesterCancellationReasonPersistsThroughSupplierAcceptance`
also checks stored-reason persistence and API retrieval. External vendor
serialization cleanup and malformed-marker cases remain outside this scenario.

Run it with the same stack and environment:

```sh
cd crosslink
npx --yes @usebruno/cli@3.5.2 run "PR Requester cancellation" --env LocalDev --env-var userPassword=dummy
```

The scenario uses dedicated request variables and is included automatically in the
existing CI collection run.

## Reservoir (incomplete)

This is similar to the E2E test with the twist that it uses holdings SRU lookup.

The docker compose file `docker-compose-reservoir.yml` assumes reservoir in `../../reservoir`, ie `crosslink` and `reservoir` side by side.

Start with:

```
docker compose -f docker-compose-reservoir.yml up
```

Load at least one MARC for reservoir with the `isxn` matcher with:

```
cd reservoir
./load-records.sh
```

Start Bruno and load the `LocalDev` environment.

Select the `Reservoir` folder in Bruno. Only the first parts of the Happy flow is currently in this holder. This
is merely to test that SRU lookup is operational.

## Catalog prefill

`PR Prefill` exercises metadata retrieval with and without a caller-selected
service type, missing records, and missing lookup parameters. It uses the standard
local stack's shared mock catalog and creates no patron requests.

```sh
cd crosslink
npx --yes @usebruno/cli@3.5.2 run "PR Prefill" --env LocalDev --env-var userPassword=dummy
```
