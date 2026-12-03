package db

import (
	"testing"
	"time"

	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	"github.com/stretchr/testify/require"
)

func TestArchiveRequestReportsChangedSelection(t *testing.T) {
	for _, side := range []string{"borrowing", "lending"} {
		for _, change := range []string{"state", "timestamp", "removed"} {
			t.Run(side+"/"+change, func(t *testing.T) {
				f := createLendingArchiveFixture(t)
				repo := prRepo.(*pr_db.PgPrRepo)
				request, owner := archiveFixtureRequest(f.borrowingArchiveFixture), f.owner
				archive := repo.ArchiveBorrowingRequest
				if side == "lending" {
					request, owner, archive = lendingFixtureRequest(f), f.supplierOwner, repo.ArchiveLendingRequest
				}
				var err error
				switch change {
				case "state":
					_, err = repo.Pool.Exec(appCtx, `UPDATE patron_request SET state='NEW' WHERE id=$1`, request.ID)
				case "timestamp":
					_, err = repo.Pool.Exec(appCtx, `UPDATE patron_request SET updated_at=updated_at+interval '1 second' WHERE id=$1`, request.ID)
				case "removed":
					_, err = repo.Pool.Exec(appCtx, `DELETE FROM patron_request WHERE id=$1`, request.ID)
				}
				require.NoError(t, err)
				result, err := archive(appCtx, request, owner, time.Now(), false)
				require.NoError(t, err)
				require.Equal(t, pr_db.ArchiveResultChangedOrBusy, result)
			})
		}
	}
}

func TestArchiveRequestBooleanCompatibility(t *testing.T) {
	for _, side := range []string{"borrowing", "lending"} {
		t.Run(side, func(t *testing.T) {
			f := createLendingArchiveFixture(t)
			repo := prRepo.(*pr_db.PgPrRepo)
			request, owner, eventID := archiveFixtureRequest(f.borrowingArchiveFixture), f.owner, f.borrowerEvent
			query := `SELECT archive_borrowing_request($1,$2,$3,$4,$5,$6)`
			if side == "lending" {
				request, owner, eventID = lendingFixtureRequest(f), f.supplierOwner, f.lendingEvent
				query = `SELECT archive_lending_request($1,$2,$3,$4,$5,$6)`
			}
			_, err := repo.Pool.Exec(appCtx, `UPDATE event SET event_status='PROCESSING' WHERE id=$1`, eventID)
			require.NoError(t, err)
			var archived bool
			require.NoError(t, repo.Pool.QueryRow(appCtx, query, request.ID, owner, string(request.State), request.UpdatedAt.Time, time.Now(), false).Scan(&archived))
			require.False(t, archived)
			_, err = repo.Pool.Exec(appCtx, `UPDATE event SET event_status='SUCCESS' WHERE id=$1`, eventID)
			require.NoError(t, err)
			require.NoError(t, repo.Pool.QueryRow(appCtx, query, request.ID, owner, string(request.State), request.UpdatedAt.Time, time.Now(), false).Scan(&archived))
			require.True(t, archived)
		})
	}
}

func TestArchiveSkipReasonsMigrationRoundTrip(t *testing.T) {
	m, pool := openBrokerMigrationAt(t, 81)
	_, err := pool.Exec(appCtx, `INSERT INTO archived_resource
		(owner,resource_type,resource_id,schema_version,anonymized,bundle)
		VALUES ('owner','lending-patron-request','existing',1,false,'{}');
		INSERT INTO patron_request (id,state,side,requester_symbol,supplier_symbol)
		VALUES ('borrower','CLOSED','borrowing','owner',NULL), ('lender','CLOSED','lending',NULL,'owner');
	`)
	require.NoError(t, err)

	require.NoError(t, m.Steps(-1))
	for _, side := range []string{"borrowing", "lending"} {
		var detailed bool
		require.NoError(t, pool.QueryRow(appCtx, `SELECT to_regprocedure($1) IS NOT NULL`,
			"archive_"+side+"_request_result(text,text,text,timestamp,timestamp,boolean)").Scan(&detailed))
		require.False(t, detailed)
	}

	// The original boolean API still archives requests after rollback.
	for _, tc := range []struct{ id, query string }{
		{"borrower", `SELECT archive_borrowing_request(id,'owner',state,updated_at,now()::timestamp,false) FROM patron_request WHERE id=$1`},
		{"lender", `SELECT archive_lending_request(id,'owner',state,updated_at,now()::timestamp,false) FROM patron_request WHERE id=$1`},
	} {
		var archived bool
		require.NoError(t, pool.QueryRow(appCtx, tc.query, tc.id).Scan(&archived))
		require.True(t, archived)
	}

	require.NoError(t, m.Steps(1))
	var count int
	require.NoError(t, pool.QueryRow(appCtx, `SELECT count(*) FROM archived_resource`).Scan(&count))
	require.Equal(t, 3, count, "round trip must preserve existing archives")
}
