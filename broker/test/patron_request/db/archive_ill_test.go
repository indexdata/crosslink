package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	schedapi "github.com/indexdata/crosslink/broker/scheduler/api"
	sched_db "github.com/indexdata/crosslink/broker/scheduler/db"
	schedoapi "github.com/indexdata/crosslink/broker/scheduler/oapi"
	"github.com/indexdata/crosslink/broker/tenant"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/google/uuid"
	"github.com/indexdata/crosslink/broker/app"
	"github.com/indexdata/crosslink/broker/events"
	"github.com/indexdata/crosslink/broker/ill_db"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	schedservice "github.com/indexdata/crosslink/broker/scheduler/service"
	"github.com/stretchr/testify/require"
)

func transactionArchiveFixture(t *testing.T) (borrowingArchiveFixture, *ill_db.PgIllRepo, ill_db.IllTransactionArchiveCandidate) {
	t.Helper()
	f := createBorrowingArchiveFixture(t)
	pool := prRepo.(*pr_db.PgPrRepo).Pool
	_, err := pool.Exec(appCtx, `DELETE FROM patron_request WHERE id=$1`, f.pr)
	require.NoError(t, err)
	repo := ill_db.CreateIllRepo(pool).(*ill_db.PgIllRepo)
	return f, repo, transactionCandidate(t, repo, f.transaction)
}
func transactionCandidate(t *testing.T, repo *ill_db.PgIllRepo, id string) ill_db.IllTransactionArchiveCandidate {
	t.Helper()
	query, err := ill_db.ParseIllTransactionsCql(fmt.Sprintf(`id == "%s"`, id), 2)
	require.NoError(t, err)
	rows, err := repo.ListIllTransactionArchiveCandidates(appCtx, 100, "", query)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	return rows[0]
}
func TestArchiveIllTransactionBundleAndLendingPreservation(t *testing.T) {
	for _, anonymous := range []bool{false, true} {
		t.Run(fmt.Sprintf("anonymous=%v", anonymous), func(t *testing.T) {
			f, repo, candidate := transactionArchiveFixture(t)
			stored, err := repo.ArchiveIllTransaction(appCtx, candidate, f.owner, time.Now(), anonymous)
			require.NoError(t, err)
			require.True(t, stored)
			var raw []byte
			var owner, method string
			var version int
			require.NoError(t, repo.Pool.QueryRow(appCtx, `SELECT bundle,owner,schema_version,COALESCE(anonymization_method,'') FROM archived_resource WHERE resource_type='ill-transaction' AND resource_id=$1`, f.transaction).Scan(&raw, &owner, &version, &method))
			require.Equal(t, f.owner, owner)
			require.Equal(t, 1, version)
			var bundle map[string]any
			require.NoError(t, json.Unmarshal(raw, &bundle))
			require.Len(t, bundle, 3)
			require.Len(t, bundle["illTransactionEvents"], 1)
			require.Len(t, bundle["locatedSuppliers"], 1)
			require.NotContains(t, string(raw), f.lendingEvent)
			if anonymous {
				require.NotContains(t, string(raw), "Jane")
				require.NotContains(t, string(raw), "987654321")
				require.NotContains(t, string(raw), f.transaction)
				require.Equal(t, "operational-allowlist-v1", method)
			} else {
				require.Contains(t, string(raw), "Jane supplier note")
				require.Contains(t, string(raw), f.transactionEvent)
				entry := bundle["illTransactionEvents"].([]any)[0].(map[string]any)
				require.Contains(t, entry, "patron_request_id")
				require.Nil(t, entry["patron_request_id"])
			}
			var count int
			for _, table := range []string{"ill_transaction", "located_supplier", "event"} {
				field := "ill_transaction_id"
				if table == "ill_transaction" {
					field = "id"
				}
				require.NoError(t, repo.Pool.QueryRow(appCtx, "SELECT count(*) FROM "+table+" WHERE "+field+"=$1", f.transaction).Scan(&count))
				require.Zero(t, count)
			}
			require.NoError(t, repo.Pool.QueryRow(appCtx, `SELECT count(*) FROM patron_request WHERE id=$1`, f.lending).Scan(&count))
			require.Equal(t, 1, count)
			var transactionID pgtype.Text
			require.NoError(t, repo.Pool.QueryRow(appCtx, `SELECT ill_transaction_id FROM event WHERE id=$1`, f.lendingEvent).Scan(&transactionID))
			require.False(t, transactionID.Valid)
			stored, err = repo.ArchiveIllTransaction(appCtx, candidate, f.owner, time.Now(), anonymous)
			require.NoError(t, err)
			require.False(t, stored)
		})
	}
}

func TestArchiveIncludesIllEventsWithBothParentFormats(t *testing.T) {
	for _, resourceType := range []string{"ill-transaction", "borrowing-patron-request"} {
		t.Run(resourceType, func(t *testing.T) {
			f := createBorrowingArchiveFixture(t)
			pr := prRepo.(*pr_db.PgPrRepo)
			legacyEventID := uuid.NewString()
			_, err := pr.Pool.Exec(appCtx, `INSERT INTO event
				(id, timestamp, ill_transaction_id, patron_request_id, event_type, event_name, event_status, last_signal)
				SELECT $1, timestamp, ill_transaction_id, $2, event_type, event_name, event_status, last_signal
				FROM event WHERE id=$3`, legacyEventID, events.LegacyPatronRequestParentID, f.transactionEvent)
			require.NoError(t, err)

			resourceID := f.pr
			if resourceType == "ill-transaction" {
				_, err = pr.Pool.Exec(appCtx, `DELETE FROM patron_request WHERE id=$1`, f.pr)
				require.NoError(t, err)
				ill := ill_db.CreateIllRepo(pr.Pool).(*ill_db.PgIllRepo)
				archived, archiveErr := ill.ArchiveIllTransaction(appCtx, transactionCandidate(t, ill, f.transaction), f.owner, time.Now(), false)
				require.NoError(t, archiveErr)
				require.True(t, archived)
				resourceID = f.transaction
			} else {
				result, archiveErr := pr.ArchiveBorrowingRequest(appCtx, archiveFixtureRequest(f), f.owner, time.Now(), false)
				require.NoError(t, archiveErr)
				require.Equal(t, pr_db.ArchiveResultArchived, result)
			}

			var archivedEvents, detachedLegacyEvent bool
			require.NoError(t, pr.Pool.QueryRow(appCtx, `SELECT
				bundle->'illTransactionEvents' @> jsonb_build_array(
					jsonb_build_object('id', $3::text), jsonb_build_object('id', $4::text)),
				EXISTS (SELECT 1 FROM event WHERE id=$4)
				FROM archived_resource WHERE resource_type=$1 AND resource_id=$2`,
				resourceType, resourceID, f.transactionEvent, legacyEventID).Scan(&archivedEvents, &detachedLegacyEvent))
			require.True(t, archivedEvents)
			require.False(t, detachedLegacyEvent)
		})
	}
}

func TestArchiveIllTransactionEligibility(t *testing.T) {
	for _, condition := range []string{"borrowing", "owner", "age", "changed", "lending active", "transaction task", "lending task", "availability", "locked event"} {
		t.Run(condition, func(t *testing.T) {
			f, repo, candidate := transactionArchiveFixture(t)
			owner, cutoff := f.owner, time.Now()
			switch condition {
			case "borrowing":
				_, err := repo.Pool.Exec(appCtx, `INSERT INTO patron_request (id,state,side,requester_symbol,requester_req_id) SELECT $1,'CLOSED','borrowing',requester_symbol,requester_request_id FROM ill_transaction WHERE id=$2`, f.pr, f.transaction)
				require.NoError(t, err)
			case "owner":
				owner = "ISIL:WRONG"
			case "age":
				cutoff = f.updatedAt.Add(-time.Second)
			case "changed":
				_, err := repo.Pool.Exec(appCtx, `UPDATE ill_transaction SET last_supplier_status='LoanCompleted' WHERE id=$1`, f.transaction)
				require.NoError(t, err)
			case "lending active":
				_, err := repo.Pool.Exec(appCtx, `UPDATE patron_request SET terminal_state=false WHERE id=$1`, f.lending)
				require.NoError(t, err)
			case "transaction task", "lending task":
				id := f.transactionEvent
				if condition == "lending task" {
					id = f.lendingEvent
				}
				_, err := repo.Pool.Exec(appCtx, `UPDATE event SET event_status='PROCESSING' WHERE id=$1`, id)
				require.NoError(t, err)
			case "availability":
				_, err := repo.Pool.Exec(appCtx, `INSERT INTO availability_attempt (ill_transaction_id,token,located_supplier_id) SELECT $1::varchar,'pending',id FROM located_supplier WHERE ill_transaction_id=$1 LIMIT 1`, f.transaction)
				require.NoError(t, err)
			case "locked event":
				tx, err := repo.Pool.Begin(appCtx)
				require.NoError(t, err)
				defer func() { _ = tx.Rollback(appCtx) }()
				_, err = tx.Exec(appCtx, `SELECT 1 FROM event WHERE id=$1 FOR UPDATE`, f.transactionEvent)
				require.NoError(t, err)
			}
			stored, err := repo.ArchiveIllTransaction(appCtx, candidate, owner, cutoff, false)
			require.NoError(t, err)
			require.False(t, stored)
			var count int
			require.NoError(t, repo.Pool.QueryRow(appCtx, `SELECT count(*) FROM archived_resource WHERE resource_id=$1`, f.transaction).Scan(&count))
			require.Zero(t, count)
		})
	}
}

func TestArchiveIllTransactionSkipsPendingSignals(t *testing.T) {
	for _, scope := range []string{"transaction", "lending", "related lending"} {
		for _, signal := range []events.Signal{events.SignalNoticeCreated, events.SignalTaskComplete} {
			t.Run(scope+"/"+string(signal), func(t *testing.T) {
				f, repo, candidate := transactionArchiveFixture(t)
				eventID := f.transactionEvent
				if scope != "transaction" {
					eventID = f.lendingEvent
				}
				if scope == "related lending" {
					_, err := repo.Pool.Exec(appCtx, `UPDATE event SET ill_transaction_id=NULL WHERE id=$1`, eventID)
					require.NoError(t, err)
				}
				_, err := repo.Pool.Exec(appCtx, `UPDATE event SET last_signal=$2 WHERE id=$1`, eventID, signal)
				require.NoError(t, err)
				stored, err := repo.ArchiveIllTransaction(appCtx, candidate, f.owner, time.Now(), false)
				require.NoError(t, err)
				require.False(t, stored, "a completed event with a pending signal still blocks archival")

				claimed, err := eventRepo.ClaimEventForSignal(appCtx, eventID, signal)
				require.NoError(t, err)
				require.Empty(t, claimed.LastSignal)
				stored, err = repo.ArchiveIllTransaction(appCtx, candidate, f.owner, time.Now(), false)
				require.NoError(t, err)
				require.True(t, stored, "claiming clears the signal without tracking handler completion")
			})
		}
	}
}

func TestExpiredConfirmationTasksUnblockIllTransactionArchiving(t *testing.T) {
	f, repo, candidate := transactionArchiveFixture(t)
	saveConfirmation := func(name events.EventName, status events.EventStatus, signal events.Signal) string {
		t.Helper()
		id := uuid.NewString()
		_, err := eventRepo.SaveEvent(appCtx, events.SaveEventParams{
			ID: id, IllTransactionID: pgtype.Text{String: f.transaction, Valid: true},
			EventType: events.EventTypeTask, EventName: name, EventStatus: status, LastSignal: string(signal),
			// Expiry must use the database's creation time rather than this audit timestamp.
			Timestamp: pgtype.Timestamp{Time: time.Now().Add(-time.Hour), Valid: true},
		})
		require.NoError(t, err)
		return id
	}

	expiredIDs := []string{
		saveConfirmation(events.EventNameConfirmRequesterMsg, events.EventStatusNew, events.SignalTaskCreated),
		saveConfirmation(events.EventNameConfirmSupplierMsg, events.EventStatusProcessing, events.SignalTaskBegin),
	}
	liveID := saveConfirmation(events.EventNameConfirmSupplierMsg, events.EventStatusNew, events.SignalTaskCreated)

	stored, err := repo.ArchiveIllTransaction(appCtx, candidate, f.owner, time.Now(), false)
	require.NoError(t, err)
	require.False(t, stored)
	tag, err := repo.Pool.Exec(appCtx, "UPDATE message_confirmation_expiry SET expires_at = clock_timestamp() - interval '1 second' WHERE event_id = ANY($1)", expiredIDs)
	require.NoError(t, err)
	require.EqualValues(t, len(expiredIDs), tag.RowsAffected())

	// Startup recovers durable rows on any replica, even if it never hosted
	// the waiter and never received the task creation notification.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus := events.NewPostgresEventBus(eventRepo, app.ConnectionString)
	require.NoError(t, app.StartEventBus(ctx, bus))
	for _, id := range expiredIDs {
		require.Eventually(t, func() bool {
			event, err := eventRepo.GetEvent(appCtx, id)
			return err == nil && event.EventStatus == events.EventStatusError
		}, 5*time.Second, 10*time.Millisecond)
		event, err := eventRepo.GetEvent(appCtx, id)
		require.NoError(t, err)
		require.Empty(t, event.LastSignal)
		require.NotNil(t, event.ResultData.EventError)
		require.Equal(t, "ISO 18626 confirmation expired", event.ResultData.EventError.Message)
	}

	live, err := eventRepo.GetEvent(appCtx, liveID)
	require.NoError(t, err)
	require.Equal(t, events.EventStatusNew, live.EventStatus)
	require.Equal(t, string(events.SignalTaskCreated), live.LastSignal)
	stored, err = repo.ArchiveIllTransaction(appCtx, candidate, f.owner, time.Now(), false)
	require.NoError(t, err)
	require.False(t, stored, "the fresh confirmation still blocks archiving")

	_, err = eventRepo.UpdateEventLifecycle(appCtx, events.UpdateEventLifecycleParams{ID: liveID, EventStatus: events.EventStatusSuccess})
	require.NoError(t, err)
	var tracked int
	require.NoError(t, repo.Pool.QueryRow(appCtx, "SELECT count(*) FROM message_confirmation_expiry WHERE event_id = ANY($1)", append(expiredIDs, liveID)).Scan(&tracked))
	require.Zero(t, tracked)
	stored, err = repo.ArchiveIllTransaction(appCtx, candidate, f.owner, time.Now(), false)
	require.NoError(t, err)
	require.True(t, stored, "expired confirmations are terminal and have no pending signals")
}

func TestArchiveIllTransactionIgnoresRotaAuditSignals(t *testing.T) {
	for _, name := range []events.EventName{events.EventNameSupplierAdded, events.EventNameSupplierMoved} {
		t.Run(string(name), func(t *testing.T) {
			f, repo, candidate := transactionArchiveFixture(t)
			require.NoError(t, repo.WithTxFunc(appCtx, func(txRepo ill_db.IllRepo) error {
				return txRepo.SaveRotaAudit(appCtx, f.transaction, string(name), "staff", nil)
			}))
			// A consumer notice still blocks archival alongside observer-only audits.
			_, err := repo.Pool.Exec(appCtx, `UPDATE event SET event_type='NOTICE',event_name=$2,last_signal=$3 WHERE id=$1`,
				f.transactionEvent, events.EventNameRequesterMsgReceived, events.SignalNoticeCreated)
			require.NoError(t, err)
			stored, err := repo.ArchiveIllTransaction(appCtx, candidate, f.owner, time.Now(), false)
			require.NoError(t, err)
			require.False(t, stored)
			_, err = eventRepo.ClaimEventForSignal(appCtx, f.transactionEvent, events.SignalNoticeCreated)
			require.NoError(t, err)
			stored, err = repo.ArchiveIllTransaction(appCtx, candidate, f.owner, time.Now(), false)
			require.NoError(t, err)
			require.True(t, stored)
			var signal string
			require.NoError(t, repo.Pool.QueryRow(appCtx, `SELECT audit->>'last_signal'
				FROM archived_resource, jsonb_array_elements(bundle->'illTransactionEvents') AS audit
				WHERE resource_id=$1 AND audit->>'event_name'=$2`, f.transaction, name).Scan(&signal))
			require.Equal(t, string(events.SignalNoticeCreated), signal, "the unchanged audit is included in the archive")
		})
	}
}

func TestArchiveIllTransactionConcurrentAndRollback(t *testing.T) {
	f, repo, candidate := transactionArchiveFixture(t)
	// Force a deletion failure after inserting the archive and detaching events.
	_, err := repo.Pool.Exec(appCtx, `CREATE FUNCTION test_ill_archive_failure() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'forced failure'; END; $$;
    CREATE TRIGGER test_ill_archive_failure BEFORE DELETE ON ill_transaction FOR EACH ROW EXECUTE FUNCTION test_ill_archive_failure();`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = repo.Pool.Exec(appCtx, `DROP TRIGGER IF EXISTS test_ill_archive_failure ON ill_transaction; DROP FUNCTION IF EXISTS test_ill_archive_failure();`)
	})
	_, err = repo.ArchiveIllTransaction(appCtx, candidate, f.owner, time.Now(), false)
	require.Error(t, err)
	var count int
	var transactionID string
	require.NoError(t, repo.Pool.QueryRow(appCtx, `SELECT count(*) FROM archived_resource WHERE resource_id=$1`, f.transaction).Scan(&count))
	require.Zero(t, count)
	require.NoError(t, repo.Pool.QueryRow(appCtx, `SELECT ill_transaction_id FROM event WHERE id=$1`, f.lendingEvent).Scan(&transactionID))
	require.Equal(t, f.transaction, transactionID)
	_, err = repo.Pool.Exec(appCtx, `DROP TRIGGER test_ill_archive_failure ON ill_transaction`)
	require.NoError(t, err)
	var wg sync.WaitGroup
	results := make(chan bool, 2)
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stored, err := repo.ArchiveIllTransaction(appCtx, candidate, f.owner, time.Now(), false)
			results <- stored
			errs <- err
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	successes := 0
	for result := range results {
		if result {
			successes++
		}
	}
	for err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, 1, successes)
}
func TestArchiveIllTransactionConcurrentBorrowingInsert(t *testing.T) {
	f, repo, candidate := transactionArchiveFixture(t)
	tx, err := repo.Pool.Begin(appCtx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(appCtx) }()
	// The trigger retains a parent lock until the new borrowing PR commits.
	_, err = tx.Exec(appCtx, `INSERT INTO patron_request (id,state,side,requester_symbol,requester_req_id) SELECT $1,'NEW','borrowing',requester_symbol,requester_request_id FROM ill_transaction WHERE id=$2`, f.pr, f.transaction)
	require.NoError(t, err)
	stored, err := repo.ArchiveIllTransaction(appCtx, candidate, f.owner, time.Now(), false)
	require.NoError(t, err)
	require.False(t, stored)
	require.NoError(t, tx.Commit(appCtx))
	stored, err = repo.ArchiveIllTransaction(appCtx, candidate, f.owner, time.Now(), false)
	require.NoError(t, err)
	require.False(t, stored)
}
func TestArchiveIllTransactionBatchOwnerScope(t *testing.T) {
	f, repo, _ := transactionArchiveFixture(t)
	_, err := repo.Pool.Exec(appCtx, `UPDATE ill_transaction SET last_supplier_status='LoanCompleted' WHERE id=$1`, f.transaction)
	require.NoError(t, err)
	svc := schedservice.NewBatchActionService(nil, nil, nil, nil).WithIllTransactionArchiveRepo(repo)
	event := events.Event{EventData: events.EventData{CommonEventData: events.CommonEventData{BatchActionData: &events.BatchActionData{ActionName: "archive-ill-transactions", Owner: uuid.NewString(), Selector: "last_supplier_status==LoanCompleted"}}, CustomData: map[string]any{"interval": "24h"}}}
	status, result := svc.ArchiveIllTransactions(appCtx, event)
	require.Equal(t, events.EventStatusSuccess, status)
	require.Contains(t, result.Note, "archived 0 ILL")
	event.EventData.BatchActionData.Owner = f.owner
	status, result = svc.ArchiveIllTransactions(appCtx, event)
	require.Equal(t, events.EventStatusSuccess, status)
	require.Contains(t, result.Note, "archived 1 ILL")
}

func TestArchiveIllTransactionManualRun(t *testing.T) {
	f, repo, _ := transactionArchiveFixture(t)
	_, err := repo.Pool.Exec(appCtx, `UPDATE ill_transaction SET last_supplier_status='LoanCompleted' WHERE id=$1`, f.transaction)
	require.NoError(t, err)
	schedRepo := sched_db.CreateSchedRepo(repo.Pool)
	id := uuid.NewString()
	task, err := schedRepo.SaveScheduledTask(appCtx, sched_db.SaveScheduledTaskParams{
		ID: id, EventName: events.EventNameInvokeBatchAction, Owner: f.owner, Title: pgtype.Text{String: "Manual transaction archive", Valid: true},
		Schedule: "FREQ=DAILY", Status: sched_db.ScheduledTaskStatusStopped,
		CreatedAt:  pgtype.Timestamptz{Time: time.Now(), Valid: true},
		ActionData: events.EventData{CommonEventData: events.CommonEventData{BatchActionData: &events.BatchActionData{ActionName: "archive-ill-transactions", Owner: f.owner, Selector: "last_supplier_status==LoanCompleted", TaskId: id}}, CustomData: map[string]any{"interval": "24h"}},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = repo.Pool.Exec(appCtx, `DELETE FROM event WHERE event_data->'batchActionData'->>'taskId'=$1`, id)
		_, _ = repo.Pool.Exec(appCtx, `DELETE FROM scheduled_task WHERE id=$1`, id)
	})
	h := schedapi.NewSchedulerApiHandler(10, schedRepo, eventRepo, tenant.NewResolver().WithIllRepo(repo), nil)
	rr := httptest.NewRecorder()
	h.PostBatchActionsIdRun(rr, httptest.NewRequest(http.MethodPost, "/batch_actions/"+id+"/run", nil), id, schedoapi.PostBatchActionsIdRunParams{})
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	require.Eventually(t, func() bool {
		list, err := eventRepo.GetBatchActionEvents(appCtx, id)
		return err == nil && len(list) == 1 && list[0].EventStatus == events.EventStatusSuccess
	}, 5*time.Second, 10*time.Millisecond)
	saved, err := schedRepo.GetScheduledTaskById(appCtx, id, nil)
	require.NoError(t, err)
	require.Equal(t, task.Status, saved.Status)
	require.Equal(t, task.Schedule, saved.Schedule)
	require.Equal(t, task.RunAt, saved.RunAt)
	var count int
	require.NoError(t, repo.Pool.QueryRow(appCtx, `SELECT count(*) FROM archived_resource WHERE resource_type='ill-transaction' AND resource_id=$1`, f.transaction).Scan(&count))
	require.Equal(t, 1, count)
}

func TestManualBatchRunQueueRollback(t *testing.T) {
	pool := prRepo.(*pr_db.PgPrRepo).Pool
	repo := sched_db.CreateSchedRepo(pool)
	id := uuid.NewString()
	task := sched_db.ScheduledTask{ActionData: events.EventData{CommonEventData: events.CommonEventData{BatchActionData: &events.BatchActionData{TaskId: id, ActionName: "archive-ill-transactions"}}}}
	rollback := errors.New("force queue rollback")
	err := repo.WithTxFunc(appCtx, func(txRepo sched_db.SchedRepo) error {
		if err := txRepo.QueueBatchActionRun(appCtx, task); err != nil {
			return err
		}
		active, err := txRepo.HasActiveBatchActionEvents(appCtx, id)
		if err != nil {
			return err
		}
		require.True(t, active)
		var signal string
		err = txRepo.(*sched_db.PgSchedRepo).GetConnOrTx().QueryRow(appCtx, `SELECT last_signal FROM event WHERE event_data->'batchActionData'->>'taskId'=$1`, id).Scan(&signal)
		if err != nil {
			return err
		}
		require.Equal(t, string(events.SignalTaskCreated), signal)
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	list, err := eventRepo.GetBatchActionEvents(appCtx, id)
	require.NoError(t, err)
	require.Empty(t, list)
}

func TestArchiveIllTransactionBlocksConcurrentRequestLink(t *testing.T) {
	f, repo, candidate := transactionArchiveFixture(t)
	archiveTx, err := repo.Pool.Begin(appCtx)
	require.NoError(t, err)
	defer func() { _ = archiveTx.Rollback(appCtx) }()
	var archived bool
	require.NoError(t, archiveTx.QueryRow(appCtx, `SELECT archive_ill_transaction($1,$2,$3,$4,false)`, candidate.ID, f.owner, candidate.Version, time.Now()).Scan(&archived))
	require.True(t, archived)
	inserter, err := repo.Pool.Acquire(appCtx)
	require.NoError(t, err)
	defer inserter.Release()
	pid := inserter.Conn().PgConn().PID()
	var requestID string
	// The transaction is still visible to other sessions until archive commit.
	require.NoError(t, inserter.QueryRow(appCtx, `SELECT requester_request_id FROM ill_transaction WHERE id=$1`, f.transaction).Scan(&requestID))
	result := make(chan error, 1)
	go func() {
		_, err := inserter.Exec(appCtx, `INSERT INTO patron_request (id,state,side,requester_symbol,requester_req_id) VALUES ($1,'NEW','borrowing',$2,$3)`, f.pr, f.owner, requestID)
		result <- err
	}()
	require.Eventually(t, func() bool {
		var blocked bool
		err := repo.Pool.QueryRow(appCtx, `SELECT wait_event_type='Lock' FROM pg_stat_activity WHERE pid=$1`, pid).Scan(&blocked)
		return err == nil && blocked
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, archiveTx.Commit(appCtx))
	select {
	case err := <-result:
		var pgerr *pgconn.PgError
		require.ErrorAs(t, err, &pgerr)
		require.Equal(t, "40001", pgerr.Code)
	case <-time.After(5 * time.Second):
		t.Fatal("request insertion did not finish after archive commit")
	}
}

func TestArchiveIllTransactionMigrationRoundTrip(t *testing.T) {
	m, pool := openBrokerMigrationAt(t, 79)
	_, err := pool.Exec(appCtx, `INSERT INTO archived_ill_transactions (ill_transaction,events,located_suppliers)
		VALUES ('{"id":"older"}','[]','[]')`)
	require.NoError(t, err)

	require.NoError(t, m.Steps(-1))
	var legacy bool
	require.NoError(t, pool.QueryRow(appCtx, `SELECT to_regprocedure('archive_ill_transaction_by_date_and_status(timestamptz,text[])') IS NOT NULL`).Scan(&legacy))
	require.True(t, legacy)
	require.NoError(t, m.Steps(1))
	require.NoError(t, pool.QueryRow(appCtx, `SELECT to_regprocedure('archive_ill_transaction_by_date_and_status(timestamptz,text[])') IS NOT NULL`).Scan(&legacy))
	require.False(t, legacy)
	var count int
	require.NoError(t, pool.QueryRow(appCtx, `SELECT count(*) FROM archived_ill_transactions WHERE ill_transaction->>'id'='older'`).Scan(&count))
	require.Equal(t, 1, count)
}
