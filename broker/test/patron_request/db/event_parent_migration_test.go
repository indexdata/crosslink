package db

import (
	"net/url"
	"os"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/indexdata/crosslink/broker/app"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
		legacyIllID = "00000000-0000-0000-0000-000000000001"
		legacyPrID  = "00000000-0000-0000-0000-000000000002"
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

	// An unexpected dependent row must stop the migration before it can cascade.
	_, err = pool.Exec(appCtx, `INSERT INTO imported_patron_request (id) VALUES ($1)`, legacyPrID)
	require.NoError(t, err)
	up, err := os.ReadFile("../../../migrations/084_nullable_event_parents.up.sql")
	require.NoError(t, err)
	_, err = pool.Exec(appCtx, string(up))
	require.ErrorContains(t, err, "unexpected non-event reference")
	var ref string
	require.NoError(t, pool.QueryRow(appCtx, `DELETE FROM imported_patron_request WHERE id=$1 RETURNING id`, legacyPrID).Scan(&ref))
	require.Equal(t, legacyPrID, ref)

	eventRepo := app.CreateEventRepo(pool)
	checkLiveParents := func(t *testing.T, nullable bool) {
		t.Helper()
		for _, f := range fixtures {
			wantIll := pgtype.Text{String: f.illID, Valid: true}
			wantPr := pgtype.Text{String: f.prID, Valid: true}
			if nullable && f.illID == legacyIllID {
				wantIll = pgtype.Text{}
			}
			if nullable && f.prID == legacyPrID {
				wantPr = pgtype.Text{}
			}
			entry, err := eventRepo.GetEvent(appCtx, f.id)
			require.NoError(t, err)
			require.Equal(t, wantIll, entry.IllTransactionID, f.id)
			require.Equal(t, wantPr, entry.PatronRequestID, f.id)
			require.Equal(t, "keep", entry.EventData.Note)
			require.Equal(t, "task_created", entry.LastSignal)
		}
	}
	checkArchiveParents := func(t *testing.T, wantIll, wantPr pgtype.Text) {
		t.Helper()
		var ill, pr, metadata pgtype.Text
		require.NoError(t, pool.QueryRow(appCtx, `SELECT
			bundle#>>'{patronRequestEvents,0,ill_transaction_id}',
			bundle#>>'{illTransactionEvents,0,patron_request_id}',
			bundle#>>'{metadata,patron_request_id}'
			FROM archived_resource WHERE resource_id='archived'`).Scan(&ill, &pr, &metadata))
		require.Equal(t, wantIll, ill)
		require.Equal(t, wantPr, pr)
		require.Equal(t, legacyPrID, metadata.String)
		var omitted, unchanged bool
		require.NoError(t, pool.QueryRow(appCtx, `SELECT events#>>'{0,patron_request_id}',
			NOT ((events->1) ? 'patron_request_id')
			FROM archived_ill_transactions WHERE ill_transaction->>'id'='older'`).Scan(&pr, &omitted))
		require.Equal(t, wantPr, pr)
		require.True(t, omitted)
		require.NoError(t, pool.QueryRow(appCtx, `SELECT
			bundle = '{"patronRequestEvents":[{"event_status":"SUCCESS"}]}'::jsonb
			FROM archived_resource WHERE resource_id='anonymous'`).Scan(&unchanged))
		require.True(t, unchanged)
	}
	checkSchema := func(t *testing.T, parentCount int, nullable, defaultPr bool) {
		t.Helper()
		var count, nullableColumns int
		var prDefault pgtype.Text
		require.NoError(t, pool.QueryRow(appCtx, `SELECT
			(SELECT count(*) FROM ill_transaction WHERE id=$1)
			+ (SELECT count(*) FROM patron_request WHERE id=$2)`, legacyIllID, legacyPrID).Scan(&count))
		require.Equal(t, parentCount, count)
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
		require.Equal(t, defaultPr, prDefault.Valid)
	}

	require.NoError(t, m.Steps(1))
	checkSchema(t, 0, true, false)
	checkLiveParents(t, true)
	checkArchiveParents(t, pgtype.Text{}, pgtype.Text{})

	for _, attempt := range []struct{ id, insert string }{
		{legacyIllID, `INSERT INTO ill_transaction (id,timestamp,ill_transaction_data) VALUES ($1,now(),'{}')`},
		{legacyPrID, `INSERT INTO patron_request (id,state,side) VALUES ($1,'NEW','borrowing')`},
	} {
		_, err := pool.Exec(appCtx, attempt.insert, attempt.id)
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr, "former parent ID %s must stay reserved for rollback", attempt.id)
		require.Equal(t, "23514", pgErr.Code)
	}

	require.NoError(t, m.Steps(-1))
	checkSchema(t, 2, false, true)
	checkLiveParents(t, false)
	checkArchiveParents(t, pgtype.Text{String: legacyIllID, Valid: true}, pgtype.Text{String: legacyPrID, Valid: true})
	for _, statement := range []string{
		"DELETE FROM ill_transaction WHERE id='" + legacyIllID + "'",
		"DELETE FROM patron_request WHERE id='" + legacyPrID + "'",
	} {
		_, err := pool.Exec(appCtx, statement)
		require.ErrorContains(t, err, "synthetic parent")
	}
	require.NoError(t, m.Steps(1))
	checkLiveParents(t, true)
	checkArchiveParents(t, pgtype.Text{}, pgtype.Text{})
}
