package db

import (
	"net/url"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/indexdata/crosslink/broker/app"
	"github.com/indexdata/crosslink/broker/events"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// openBrokerMigrationAt keeps historical schemas isolated from the running broker.
func openBrokerMigrationAt(t *testing.T, version uint) (*migrate.Migrate, *pgxpool.Pool) {
	t.Helper()
	schema := "migration_" + uuid.NewString()
	ident := pgx.Identifier{schema}.Sanitize()
	appPool := prRepo.(*pr_db.PgPrRepo).Pool
	_, err := appPool.Exec(appCtx, "CREATE SCHEMA "+ident)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := appPool.Exec(appCtx, "DROP SCHEMA "+ident+" CASCADE")
		require.NoError(t, err)
	})

	connURL, err := url.Parse(app.ConnectionString)
	require.NoError(t, err)
	params := connURL.Query()
	params.Set("search_path", ident)
	connURL.RawQuery = params.Encode()
	m, err := migrate.New(app.MigrationsFolder, connURL.String())
	require.NoError(t, err)
	t.Cleanup(func() {
		sourceErr, dbErr := m.Close()
		require.NoError(t, sourceErr)
		require.NoError(t, dbErr)
	})
	require.NoError(t, m.Migrate(version))
	pool, err := pgxpool.New(appCtx, connURL.String())
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return m, pool
}

func TestNullableEventParentsMigrationRoundTrip(t *testing.T) {
	const (
		legacyIllID = events.LegacyIllTransactionParentID
		legacyPrID  = events.LegacyPatronRequestParentID
	)
	m, pool := openBrokerMigrationAt(t, 83)
	_, err := pool.Exec(appCtx, `
		INSERT INTO ill_transaction (id,timestamp,ill_transaction_data) VALUES ('transaction',now(),'{}');
		INSERT INTO patron_request (id,state,side) VALUES ('request','NEW','borrowing');
	`)
	require.NoError(t, err)
	fixtures := []struct{ id, name, illID, prID string }{
		{"ill", "request-received", "transaction", legacyPrID},
		{"pr", "invoke-action", legacyIllID, "request"},
		{"scheduler", "invoke-batch-action", legacyIllID, legacyPrID},
		{"linked", "send-notification", "transaction", "request"},
	}
	for _, f := range fixtures {
		_, err = pool.Exec(appCtx, `INSERT INTO event
			(id,ill_transaction_id,patron_request_id,event_type,event_name,event_status,event_data,result_data,last_signal)
			VALUES ($1,$2,$3,'TASK',$4,'NEW','{"note":"keep"}','{}','task_created')`, f.id, f.illID, f.prID, f.name)
		require.NoError(t, err)
	}
	_, err = pool.Exec(appCtx, `INSERT INTO archived_resource
		(owner,resource_type,resource_id,schema_version,anonymized,bundle)
		SELECT 'owner','borrowing-patron-request','archived',1,false,jsonb_build_object(
			'patronRequestEvents',jsonb_build_array(to_jsonb(p)),
			'illTransactionEvents',jsonb_build_array(to_jsonb(i)),
			'metadata',jsonb_build_object('patron_request_id',i.patron_request_id))
		FROM event p,event i WHERE p.id='pr' AND i.id='ill';
		INSERT INTO archived_resource
		(owner,resource_type,resource_id,schema_version,anonymized,bundle)
		VALUES ('owner','lending-patron-request','anonymous',1,true,
			'{"patronRequestEvents":[{"event_status":"SUCCESS"}]}');
		INSERT INTO archived_ill_transactions (ill_transaction,events,located_suppliers)
		SELECT '{"id":"older"}',jsonb_build_array(to_jsonb(e), to_jsonb(e) - 'patron_request_id'),'[]'
		FROM event e WHERE e.id='ill';
	`)
	require.NoError(t, err)

	eventRepo := app.CreateEventRepo(pool)
	checkLegacyEvents := func(t *testing.T) {
		t.Helper()
		for _, f := range fixtures {
			entry, err := eventRepo.GetEvent(appCtx, f.id)
			require.NoError(t, err)
			require.Equal(t, pgtype.Text{String: f.illID, Valid: true}, entry.IllTransactionID, f.id)
			require.Equal(t, pgtype.Text{String: f.prID, Valid: true}, entry.PatronRequestID, f.id)
			require.Equal(t, "keep", entry.EventData.Note)
			require.Equal(t, "task_created", entry.LastSignal)
		}
	}
	readArchives := func(t *testing.T) string {
		t.Helper()
		var snapshot string
		require.NoError(t, pool.QueryRow(appCtx, `SELECT jsonb_build_array(
			(SELECT jsonb_agg(to_jsonb(r) ORDER BY resource_type, resource_id)
			 FROM archived_resource r),
			(SELECT jsonb_agg(to_jsonb(a) ORDER BY ill_transaction->>'id')
			 FROM archived_ill_transactions a)
		)::text`).Scan(&snapshot))
		return snapshot
	}
	checkSchema := func(t *testing.T, nullable bool) {
		t.Helper()
		var count, nullableColumns int
		var prDefault pgtype.Text
		require.NoError(t, pool.QueryRow(appCtx, `SELECT
			(SELECT count(*) FROM ill_transaction WHERE id=$1)
			+ (SELECT count(*) FROM patron_request WHERE id=$2)`, legacyIllID, legacyPrID).Scan(&count))
		require.Equal(t, 2, count)
		require.NoError(t, pool.QueryRow(appCtx, `SELECT count(*) FILTER (WHERE is_nullable='YES'),
			max(column_default) FILTER (WHERE column_name='patron_request_id')
			FROM information_schema.columns WHERE table_schema=current_schema()
				AND table_name='event' AND column_name IN ('ill_transaction_id','patron_request_id')`).
			Scan(&nullableColumns, &prDefault))
		if nullable {
			require.Equal(t, 2, nullableColumns)
		} else {
			require.Zero(t, nullableColumns)
		}
		require.Equal(t, !nullable, prDefault.Valid)
	}
	checkDeleteProtection := func(t *testing.T) {
		t.Helper()
		_, err := pool.Exec(appCtx, `DELETE FROM ill_transaction WHERE id=$1`, legacyIllID)
		require.ErrorContains(t, err, "synthetic parent")
		_, err = pool.Exec(appCtx, `DELETE FROM patron_request WHERE id=$1`, legacyPrID)
		require.ErrorContains(t, err, "synthetic parent")
	}

	wantArchives := readArchives(t)
	require.NoError(t, m.Steps(1))
	checkSchema(t, true)
	checkDeleteProtection(t)
	checkLegacyEvents(t)
	require.Equal(t, wantArchives, readArchives(t))

	older, err := eventRepo.GetEvent(appCtx, "scheduler")
	require.NoError(t, err)
	newer, err := eventRepo.SaveEvent(appCtx, events.SaveEventParams{
		ID: "newer", Timestamp: pgtype.Timestamp{Time: older.Timestamp.Time.Add(time.Second), Valid: true},
		EventType: older.EventType, EventName: older.EventName, EventStatus: older.EventStatus,
	})
	require.NoError(t, err)
	require.False(t, newer.IllTransactionID.Valid)
	require.False(t, newer.PatronRequestID.Valid)
	conflict, err := eventRepo.GetOlderIncompleteEvent(appCtx, newer)
	require.NoError(t, err)
	require.Equal(t, older.ID, conflict.ID)

	// Exercise rollback with snapshots that contain explicit null parents.
	_, err = pool.Exec(appCtx, `
		INSERT INTO archived_resource (owner,resource_type,resource_id,schema_version,anonymized,bundle)
		SELECT 'owner','ill-transaction','newer',1,false,jsonb_build_object(
			'illTransactionEvents',jsonb_build_array(to_jsonb(e)))
		FROM event e WHERE e.id='newer';
		INSERT INTO archived_ill_transactions (ill_transaction,events,located_suppliers)
		SELECT '{"id":"newer"}',jsonb_build_array(to_jsonb(e)),'[]'
		FROM event e WHERE e.id='newer';
	`)
	require.NoError(t, err)
	wantArchives = readArchives(t)

	require.NoError(t, m.Steps(-1))
	checkSchema(t, false)
	checkDeleteProtection(t)
	checkLegacyEvents(t)
	require.Equal(t, wantArchives, readArchives(t))
	rolledBack, err := eventRepo.GetEvent(appCtx, newer.ID)
	require.NoError(t, err)
	require.Equal(t, older.IllTransactionID, rolledBack.IllTransactionID)
	require.Equal(t, older.PatronRequestID, rolledBack.PatronRequestID)

	require.NoError(t, m.Steps(1))
	checkSchema(t, true)
	checkLegacyEvents(t)
	reupgraded, err := eventRepo.GetEvent(appCtx, newer.ID)
	require.NoError(t, err)
	require.Equal(t, rolledBack, reupgraded)
	require.Equal(t, wantArchives, readArchives(t))
}
