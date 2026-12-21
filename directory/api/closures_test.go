package api

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/oapi-codegen/runtime/types"
)

func date(s string) types.Date {
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		panic(err)
	}
	return types.Date{Time: t}
}

func ts(s string) pgtype.Timestamp {
	return pgtype.Timestamp{Time: date(s).Time, Valid: true}
}

func datePtr(s string) *types.Date {
	d := date(s)
	return &d
}

// setNow fixes the clock for one test.
func setNow(t *testing.T, at string) {
	t.Helper()
	fixed, err := time.Parse(time.RFC3339, at)
	if err != nil {
		t.Fatal(err)
	}
	orig := now
	now = func() time.Time { return fixed }
	t.Cleanup(func() { now = orig })
}

func TestClosureTodayIsLenient(t *testing.T) {
	// 2026-12-21 05:00 UTC is still 2026-12-20 in UTC-12.
	setNow(t, "2026-12-21T05:00:00Z")
	if got := closureToday(); got != "2026-12-20" {
		t.Fatalf("closureToday() = %s, want 2026-12-20", got)
	}
	// From 12:00 UTC it is the same day everywhere.
	setNow(t, "2026-12-21T12:00:00Z")
	if got := closureToday(); got != "2026-12-21" {
		t.Fatalf("closureToday() = %s, want 2026-12-21", got)
	}
}

func TestValidateClosureDates(t *testing.T) {
	setNow(t, "2026-12-21T12:00:00Z")
	cases := []struct {
		name, start, end string
		ok               bool
	}{
		{"today", "2026-12-21", "2026-12-21", true},
		{"future", "2026-12-22", "2027-01-05", true},
		{"start yesterday", "2026-12-20", "2026-12-25", false},
		{"both past", "2026-12-01", "2026-12-20", false},
		{"reversed", "2026-12-25", "2026-12-22", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			msg := validateClosureDates(date(c.start), date(c.end))
			if (msg == "") != c.ok {
				t.Fatalf("validateClosureDates(%s, %s) = %q, want ok=%v", c.start, c.end, msg, c.ok)
			}
		})
	}
}

func TestValidateClosureDatesYesterdayInUTCMinus12(t *testing.T) {
	// It is 2026-12-21 in UTC but still 2026-12-20 in UTC-12: the 20th is not past yet.
	setNow(t, "2026-12-21T05:00:00Z")
	if msg := validateClosureDates(date("2026-12-20"), date("2026-12-22")); msg != "" {
		t.Fatalf("got %q, want accepted", msg)
	}
	if msg := validateClosureDates(date("2026-12-19"), date("2026-12-22")); msg == "" {
		t.Fatal("2026-12-19 accepted, want rejected")
	}
}

func TestValidateClosureUpdate(t *testing.T) {
	setNow(t, "2026-12-21T12:00:00Z")
	origStart, origEnd := ts("2026-12-01"), ts("2026-12-31")
	cases := []struct {
		name       string
		start, end *types.Date
		ok         bool
	}{
		{"no dates", nil, nil, true},
		{"extend end", nil, datePtr("2027-01-10"), true},
		{"resend stored past start", datePtr("2026-12-01"), datePtr("2027-01-10"), true},
		{"new past start", datePtr("2026-12-02"), nil, false},
		{"new past end", nil, datePtr("2026-12-20"), false},
		{"end before stored start", datePtr("2027-02-01"), nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			msg := validateClosureUpdate(c.start, c.end, origStart, origEnd)
			if (msg == "") != c.ok {
				t.Fatalf("got %q, want ok=%v", msg, c.ok)
			}
		})
	}
}
