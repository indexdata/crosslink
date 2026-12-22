package api

import (
	"context"
	"errors"
	"fmt"
	"github.com/indexdata/crosslink/directory/auth"
	"github.com/indexdata/crosslink/directory/db"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/oapi-codegen/runtime/types"
)

// now is the clock closure validation reads; tests replace it.
var now = time.Now

// earliestZone is the westernmost time zone, UTC-12. A date is in the past only
// once it has ended there, so a date that is still today anywhere on Earth is
// accepted whatever the server's or the entry's time zone.
var earliestZone = time.FixedZone("UTC-12", -12*60*60)

// closureToday is today's date in earliestZone, as YYYY-MM-DD.
func closureToday() string {
	return now().In(earliestZone).Format(time.DateOnly)
}

func dateString(d types.Date) string {
	return d.Format(time.DateOnly)
}

// validateClosureDates checks a closure's dates on create. It returns a message
// for the 400 response, or "" when the dates are acceptable. Bulk import does
// not use this: imported records may carry historical closures.
func validateClosureDates(start, end types.Date) string {
	today := closureToday()
	if dateString(start) < today {
		return "startDate must not be in the past"
	}
	if dateString(end) < today {
		return "endDate must not be in the past"
	}
	if dateString(end) < dateString(start) {
		return "endDate must not precede startDate"
	}
	return ""
}

// validateClosureUpdate checks the dates of a PATCH against the stored closure.
// A supplied date may be in the past only if it is the stored value, so an
// ongoing closure can still be edited and a client may send its start date back
// unchanged.
func validateClosureUpdate(reqStart, reqEnd *types.Date, origStart, origEnd pgtype.Timestamp) string {
	if reqStart == nil && reqEnd == nil {
		return ""
	}
	today := closureToday()
	changedToPast := func(req *types.Date, orig pgtype.Timestamp) bool {
		if req == nil || dateString(*req) >= today {
			return false
		}
		stored := PgTimestampToDatePtr(orig)
		return stored == nil || dateString(*stored) != dateString(*req)
	}
	if changedToPast(reqStart, origStart) {
		return "startDate must not be in the past"
	}
	if changedToPast(reqEnd, origEnd) {
		return "endDate must not be in the past"
	}
	start := PgTimestampToDatePtr(updateIfValidDate(reqStart, origStart))
	end := PgTimestampToDatePtr(updateIfValidDate(reqEnd, origEnd))
	if start != nil && end != nil && dateString(*end) < dateString(*start) {
		return "endDate must not precede startDate"
	}
	return ""
}

func (a ApiImpl) AddClosure(ctx context.Context, request AddClosureRequestObject) (AddClosureResponseObject, error) {
	authData := auth.GetAuthData(ctx)

	if !authData.HasRole(auth.ConsortialAdminRole) {
		slog.DebugContext(ctx, "permission denied")
		return AddClosure403JSONResponse{forbidden("Access denied")}, nil
	}

	if msg := validateClosureDates(request.Body.StartDate, request.Body.EndDate); msg != "" {
		return AddClosure400JSONResponse{badRequest(msg)}, nil
	}

	tx, err := a.pool.Begin(ctx)

	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}

	defer func() { _ = tx.Rollback(ctx) }()

	qtx := a.queries.WithTx(tx)

	closureParams := db.CreateClosureParams{
		Entry:     request.Body.Entry,
		StartDate: DatePtrToPgTimestamp(&request.Body.StartDate),
		EndDate:   DatePtrToPgTimestamp(&request.Body.EndDate),
		Reason:    request.Body.Reason,
	}

	insertedClosure, err := qtx.CreateClosure(ctx, closureParams)

	if err != nil {
		return nil, fmt.Errorf("failed to create closure: %w", err)
	}

	var resp Id
	resp.Id = insertedClosure.ID

	err = tx.Commit(ctx)

	if err != nil {
		return nil, fmt.Errorf("failed to commit transaction: %w", err)
	}

	return AddClosure201JSONResponse(resp), nil

}

func (a ApiImpl) GetClosure(ctx context.Context, request GetClosureRequestObject) (GetClosureResponseObject, error) {

	authData := auth.GetAuthData(ctx)
	validRoles := []auth.DirectoryRole{auth.ConsortialAdminRole, auth.InstitutionalAdminRole, auth.SystemUserRole}

	if !authData.HasRoleFromList(validRoles) {
		slog.DebugContext(ctx, "permission denied")
		return GetClosure403JSONResponse{forbidden("Access denied")}, nil
	}

	closure, err := a.queries.GetClosureById(ctx, request.Id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return GetClosure404JSONResponse{notFound("Closure not found")}, nil
		} else {
			return nil, fmt.Errorf("failed to get closure id=%v: %w", request.Id, err)
		}
	}

	return GetClosure200JSONResponse(closureFromRow(closure)), nil
}

func (a ApiImpl) GetClosures(ctx context.Context, request GetClosuresRequestObject) (GetClosuresResponseObject, error) {
	authData := auth.GetAuthData(ctx)
	validRoles := []auth.DirectoryRole{auth.ConsortialAdminRole, auth.InstitutionalAdminRole, auth.SystemUserRole}

	if !authData.HasRoleFromList(validRoles) {
		slog.DebugContext(ctx, "permission denied")
		return GetClosures403JSONResponse{forbidden("Access denied")}, nil
	}

	params := db.ListClosuresParams{
		Limit:  derefOrDefault(request.Params.Limit, 1000),
		Offset: derefOrDefault(request.Params.Offset, 0),
	}

	rows, err := a.queries.ListClosures(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("failed to list closures: %w", err)
	}

	closures := make([]Closure, 0, len(rows))

	for _, row := range rows {
		closures = append(closures, closureFromRow(row))
	}

	resp := ClosuresResponse{
		Items: closures,
		About: About{
			Count: int64(len(closures)),
		},
	}

	return GetClosures200JSONResponse(resp), nil

}

func (a ApiImpl) DeleteClosure(ctx context.Context, request DeleteClosureRequestObject) (DeleteClosureResponseObject, error) {
	authData := auth.GetAuthData(ctx)

	if !authData.HasRole(auth.ConsortialAdminRole) {
		slog.DebugContext(ctx, "permission denied")
		return DeleteClosure403JSONResponse{forbidden("Access denied")}, nil
	}

	err := a.queries.DeleteClosureById(ctx, request.Id)
	if err != nil {
		return nil, fmt.Errorf("failed to delete Closure id=%v: %w", request.Id, err)
	}
	return DeleteClosure204Response{}, nil

}

func (a ApiImpl) UpdateClosure(ctx context.Context, request UpdateClosureRequestObject) (UpdateClosureResponseObject, error) {
	authData := auth.GetAuthData(ctx)

	if !authData.HasRole(auth.ConsortialAdminRole) {
		slog.DebugContext(ctx, "permission denied")
		return UpdateClosure403JSONResponse{forbidden("Access denied")}, nil
	}

	tx, err := a.pool.Begin(ctx)

	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}

	defer func() { _ = tx.Rollback(ctx) }()
	qtx := a.queries.WithTx(tx)

	orig, err := qtx.GetClosureByIdForUpdate(ctx, request.Id)
	if errors.Is(err, pgx.ErrNoRows) {
		return UpdateClosure404JSONResponse{notFound("Closure not found")}, nil
	} else if err != nil {
		return nil, fmt.Errorf("failed to get closure for update id=%v: %w", request.Id, err)
	}

	if msg := validateClosureUpdate(request.Body.StartDate, request.Body.EndDate, orig.StartDate, orig.EndDate); msg != "" {
		return UpdateClosure400JSONResponse{badRequest(msg)}, nil
	}

	err = qtx.UpdateClosure(ctx, db.UpdateClosureParams{
		ID:        request.Id,
		StartDate: updateIfValidDate(request.Body.StartDate, orig.StartDate),
		EndDate:   updateIfValidDate(request.Body.EndDate, orig.EndDate),
		Reason:    derefOrDefault(request.Body.Reason, orig.Reason),
	})

	if err != nil {
		return nil, fmt.Errorf("failed to update closure id=%v: %w", request.Id, err)
	}

	err = tx.Commit(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to commit transaction: %w", err)
	}

	return UpdateClosure204Response{}, nil
}

// closureFromRow converts a stored closure to its API representation. The
// closures table requires both dates.
func closureFromRow(row db.Closure) Closure {
	return Closure{
		Id:        &row.ID,
		StartDate: *PgTimestampToDatePtr(row.StartDate),
		EndDate:   *PgTimestampToDatePtr(row.EndDate),
		Reason:    row.Reason,
		Entry:     row.Entry,
	}
}
