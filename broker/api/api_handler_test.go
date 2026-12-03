package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/indexdata/crosslink/broker/ill_db"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
)

func TestLocatedSupplierSelectedItemResponse(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/located_suppliers", nil)
	for _, id := range []pgtype.Text{{}, {String: "selected-copy", Valid: true}} {
		row := ill_db.GetLocatedSuppliersWithPeerByIllTransactionRow{LocatedSupplier: ill_db.LocatedSupplier{LocalID: pgtype.Text{String: "bib", Valid: true}, ItemID: id}}
		response := toApiLocatedSupplier(req, row)
		assert.Equal(t, "bib", *response.LocalID)
		if id.Valid {
			assert.Equal(t, id.String, *response.ItemID)
		} else {
			assert.Nil(t, response.ItemID)
		}
	}
}

func TestLocatedSupplierPolicyReadinessResponse(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/located_suppliers", nil)
	for _, ready := range []pgtype.Bool{{}, {Valid: true}, {Valid: true, Bool: true}} {
		row := ill_db.GetLocatedSuppliersWithPeerByIllTransactionRow{LocatedSupplier: ill_db.LocatedSupplier{HoldingsPolicyResolved: ready}}
		response := toApiLocatedSupplier(req, row)
		if ready.Valid {
			if assert.NotNil(t, response.HoldingsPolicyResolved) {
				assert.Equal(t, ready.Bool, *response.HoldingsPolicyResolved)
			}
		} else {
			assert.Nil(t, response.HoldingsPolicyResolved)
		}
	}
}
