package prservice

import (
	"fmt"
	"strings"
	"time"

	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/events"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/indexdata/crosslink/iso18626"
	"github.com/indexdata/go-utils/utils"
	"github.com/jackc/pgx/v5/pgtype"
)

func loanActionError(ctx common.ExtendedContext, pr pr_db.PatronRequest, err error) actionExecutionResult {
	status, result := logActionErrorAndReturnResult(ctx, err.Error(), err)
	return actionExecutionResult{status: status, result: result, pr: pr}
}

func validateLoanDueDateParam(date *string) error {
	if date != nil && strings.TrimSpace(*date) == "" {
		return fmt.Errorf("supplied dueDate must be a non-empty date or RFC3339 timestamp")
	}
	return nil
}

func supplierLocation(entry dirapi.Entry) (*time.Location, error) {
	if entry.TimeZone == nil || *entry.TimeZone == "" {
		return time.UTC, nil
	}
	return time.LoadLocation(*entry.TimeZone)
}

// Dates entered without a time mean the end of the supplier's calendar day.
func parseLoanDate(value string, entry dirapi.Entry) (*time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	if len(value) == len(time.DateOnly) {
		loc, err := supplierLocation(entry)
		if err != nil {
			return nil, err
		}
		date, err := time.ParseInLocation(time.DateOnly, value, loc)
		if err != nil || date.IsZero() || date.Year() < 1 {
			return nil, fmt.Errorf("invalid dueDate %q", value)
		}
		date = time.Date(date.Year(), date.Month(), date.Day(), 23, 59, 59, 0, loc)
		return &date, nil
	}
	date, err := time.Parse(time.RFC3339, value)
	if err != nil || date.IsZero() || date.Year() < 1 {
		return nil, fmt.Errorf("dueDate must be a valid date or RFC3339 timestamp")
	}
	return &date, nil
}

func defaultLoanDate(entry dirapi.Entry, now time.Time) (*time.Time, error) {
	if entry.IllConfig == nil {
		return nil, nil
	}
	days, err := entry.IllConfig.DefaultLoanPeriod.Get()
	// 0 is the Directory's explicit "off" value; it blocks an inherited period.
	if err != nil || days == 0 {
		return nil, nil
	}
	if days < 0 {
		return nil, fmt.Errorf("defaultLoanPeriod must not be negative")
	}
	loc, err := supplierLocation(entry)
	if err != nil {
		return nil, err
	}
	day := now.In(loc).AddDate(0, 0, int(days))
	date := time.Date(day.Year(), day.Month(), day.Day(), 23, 59, 59, 0, loc)
	if date.Year() > 9999 {
		return nil, fmt.Errorf("defaultLoanPeriod produces an unrepresentable ISO due date")
	}
	return &date, nil
}

// resolveLoanDueDate selects the manual date, then the earliest checkout date,
// then the supplier's default. The source is returned for the shipment audit.
// A nil date means an open-ended loan.
func resolveLoanDueDate(items []pr_db.Item, manualDue *time.Time, entry dirapi.Entry, now time.Time) (*time.Time, string, error) {
	if manualDue != nil {
		return manualDue, "ship.dueDate", nil
	}
	var due *time.Time
	for _, item := range items {
		if item.LmsDueDate.Valid && !item.LmsDueDate.Time.IsZero() && (due == nil || item.LmsDueDate.Time.Before(*due)) {
			date := item.LmsDueDate.Time
			due = &date
		}
	}
	if due != nil {
		return due, "LMS checkout", nil
	}
	due, err := defaultLoanDate(entry, now)
	if err != nil || due == nil {
		return nil, "", err
	}
	return due, "illConfig.defaultLoanPeriod", nil
}

func (a *PatronRequestActionService) supplierLoanEntry(ctx common.ExtendedContext, pr pr_db.PatronRequest) (dirapi.Entry, error) {
	peers, _, err := a.illRepo.GetCachedPeersBySymbols(ctx, []string{pr.SupplierSymbol.String}, a.directoryLookupAdapter)
	if err != nil {
		return dirapi.Entry{}, err
	}
	if len(peers) == 0 {
		return dirapi.Entry{}, fmt.Errorf("supplier directory entry not found")
	}
	return peers[0].CustomData, nil
}

func (a *PatronRequestActionService) recordItemLmsStatus(ctx common.ExtendedContext, item pr_db.Item, status pr_db.LmsStatus, performed bool, due *time.Time) error {
	if performed {
		date := item.LmsDueDate
		if due != nil && !due.IsZero() {
			date = pgtype.Timestamptz{Time: *due, Valid: true}
		}
		if err := a.prRepo.SetItemLmsStatus(ctx, pr_db.SetItemLmsStatusParams{ID: item.ID, LmsStatus: status, LmsDueDate: date}); err != nil {
			return err
		}
	}
	return nil
}

// editSupplierItems runs an item edit and stores pickLocation on the request
// in one transaction, so the items and the pick location cannot disagree.
// A caller that is not changing the pick location passes the current one.
// Any item edit also clears the due date, which shipping recalculates.
func (a *PatronRequestActionService) editSupplierItems(ctx common.ExtendedContext, pr pr_db.PatronRequest, pickLocation pgtype.UUID, edit func(pr_db.PrRepo) error) (pr_db.PatronRequest, error) {
	updated := pr
	err := a.prRepo.WithTxFunc(ctx, func(repo pr_db.PrRepo) error {
		if err := edit(repo); err != nil {
			return err
		}
		if !pr.DueAt.Valid && pr.IllResponse.StatusInfo.DueDate == nil && pr.SupplierPickLocationID == pickLocation {
			return nil
		}
		updated.SupplierPickLocationID = pickLocation
		updated.DueAt = pgtype.Timestamptz{}
		updated.IllResponse.StatusInfo.DueDate = nil
		var err error
		updated, err = repo.UpdatePatronRequest(ctx, pr_db.UpdatePatronRequestParams(updated))
		return err
	})
	if err != nil {
		return pr, err
	}
	return updated, nil
}

func isoLoanDate(date pgtype.Timestamptz) *utils.XSDDateTime {
	if !date.Valid {
		return nil
	}
	return &utils.XSDDateTime{Time: date.Time}
}

// Loan updates refresh message info and status without discarding shipment and return details.
// The caller updates the canonical date before refreshing the message.
func setLoanMessage(sam iso18626.SupplyingAgencyMessage, pr *pr_db.PatronRequest) {
	pr.IllResponse.MessageInfo = sam.MessageInfo
	pr.IllResponse.StatusInfo.Status = sam.StatusInfo.Status
	pr.IllResponse.StatusInfo.LastChange = sam.StatusInfo.LastChange
	pr.IllResponse.StatusInfo.DueDate = isoLoanDate(pr.DueAt)
}

func (a *PatronRequestActionService) recallLenderRequest(ctx common.ExtendedContext, eventID string, pr pr_db.PatronRequest, params actionParams) actionExecutionResult {
	if err := validateLoanDueDateParam(params.DueDate); err != nil {
		return loanActionError(ctx, pr, err)
	}
	due := pr.DueAt
	if params.DueDate != nil {
		entry, err := a.supplierLoanEntry(ctx, pr)
		if err != nil {
			return loanActionError(ctx, pr, err)
		}
		date, err := parseLoanDate(*params.DueDate, entry)
		if err != nil {
			return loanActionError(ctx, pr, err)
		}
		due = pgtype.Timestamptz{Time: *date, Valid: true}
	}
	status, result, err := a.messageSender.sendSupplyingAgencyMessage(ctx, eventID, pr,
		iso18626.MessageInfo{ReasonForMessage: iso18626.TypeReasonForMessageStatusChange, Note: params.Note},
		iso18626.StatusInfo{Status: iso18626.TypeStatusRecalled, DueDate: isoLoanDate(due)}, nil)
	execution := actionResultFromIllSend(ctx, status, result, err, pr)
	if execution.status == events.EventStatusSuccess {
		execution.pr.DueAt = due
		setLoanMessage(*result.OutgoingMessage.SupplyingAgencyMessage, &execution.pr)
	}
	return execution
}

func (a *PatronRequestActionService) overdueLenderRequest(ctx common.ExtendedContext, eventID string, pr pr_db.PatronRequest) actionExecutionResult {
	// The action dispatcher enforces availability using the request's state model.
	if pr.Side != SideLending ||
		(pr.DueAt.Valid && !pr.DueAt.Time.Before(time.Now())) ||
		(pr.IllRequest.ServiceInfo != nil && pr.IllRequest.ServiceInfo.ServiceType == iso18626.TypeServiceTypeCopy) {
		return loanActionError(ctx, pr, fmt.Errorf("loan is not eligible for overdue"))
	}
	status, result, err := a.messageSender.sendSupplyingAgencyMessage(ctx, eventID, pr,
		iso18626.MessageInfo{ReasonForMessage: iso18626.TypeReasonForMessageStatusChange},
		iso18626.StatusInfo{Status: iso18626.TypeStatusOverdue, DueDate: isoLoanDate(pr.DueAt)}, nil)
	execution := actionResultFromIllSend(ctx, status, result, err, pr)
	if execution.status == events.EventStatusSuccess {
		setLoanMessage(*result.OutgoingMessage.SupplyingAgencyMessage, &execution.pr)
	}
	return execution
}

func (a *PatronRequestActionService) renewalLenderRequest(ctx common.ExtendedContext, eventID string, pr pr_db.PatronRequest, params actionParams, accept bool) actionExecutionResult {
	if accept {
		if err := validateLoanDueDateParam(params.DueDate); err != nil {
			return loanActionError(ctx, pr, err)
		}
	}
	answer, status := iso18626.TypeYesNoN, iso18626.TypeStatusLoaned
	if !accept {
		// Declining a renewal preserves the supplier's current loan status.
		status = pr.IllResponse.StatusInfo.Status
	}
	due := pr.DueAt
	if accept {
		due = pgtype.Timestamptz{}
		if params.DueDate != nil {
			entry, err := a.supplierLoanEntry(ctx, pr)
			if err != nil {
				return loanActionError(ctx, pr, err)
			}
			date, err := parseLoanDate(*params.DueDate, entry)
			if err != nil {
				return loanActionError(ctx, pr, err)
			}
			if date == nil || !date.After(time.Now()) {
				return loanActionError(ctx, pr, fmt.Errorf("supplied renewal dueDate must be in the future"))
			}
			due = pgtype.Timestamptz{Time: *date, Valid: true}
		}
		answer, status = iso18626.TypeYesNoY, iso18626.TypeStatusLoaned
	}
	sendStatus, result, err := a.messageSender.sendSupplyingAgencyMessage(ctx, eventID, pr,
		iso18626.MessageInfo{ReasonForMessage: iso18626.TypeReasonForMessageRenewResponse, AnswerYesNo: &answer, Note: params.Note},
		iso18626.StatusInfo{Status: status, DueDate: isoLoanDate(due)}, nil)
	execution := actionResultFromIllSend(ctx, sendStatus, result, err, pr)
	if execution.status == events.EventStatusSuccess {
		if accept {
			execution.pr.DueAt = due
		}
		setLoanMessage(*result.OutgoingMessage.SupplyingAgencyMessage, &execution.pr)
	}
	return execution
}
