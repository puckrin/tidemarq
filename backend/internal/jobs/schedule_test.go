package jobs_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tidemarq/tidemarq/internal/jobs"
)

func TestCheckSchedule(t *testing.T) {
	now := time.Date(2026, 12, 14, 18, 30, 0, 0, time.UTC)

	valid := []struct {
		spec, want string
		first      time.Time
	}{
		{"0 2 * * *", "0 2 * * *", time.Date(2026, 12, 15, 2, 0, 0, 0, time.UTC)},
		{"  0 2 * * *  ", "0 2 * * *", time.Date(2026, 12, 15, 2, 0, 0, 0, time.UTC)},
		{"*/5 * * * *", "*/5 * * * *", time.Date(2026, 12, 14, 18, 35, 0, 0, time.UTC)},
		{"@daily", "@daily", time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)},
	}
	for _, tc := range valid {
		got, next, err := jobs.CheckSchedule(tc.spec, now, 3)
		if err != nil {
			t.Errorf("%q: unexpected error %v", tc.spec, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%q: schedule = %q, want %q", tc.spec, got, tc.want)
		}
		if len(next) != 3 || !next[0].Equal(tc.first) {
			t.Errorf("%q: next = %v, want 3 runs starting %v", tc.spec, next, tc.first)
		}
	}

	for _, blank := range []string{"", "   ", "\t"} {
		got, next, err := jobs.CheckSchedule(blank, now, 3)
		if err != nil || got != "" || next != nil {
			t.Errorf("%q: got (%q, %v, %v), want blank schedule with no error", blank, got, next, err)
		}
	}

	invalid := []struct{ spec, wantInMsg string }{
		{"0 2 * *", "expected 5 fields"},
		{"banana", "found 1"},
		{"0 2 * * * *", "found 6"},
		{"60 2 * * *", `minute field "60"`},
		{"0 25 * * *", `hour field "25"`},
		{"0 2 32 * *", `day-of-month field "32"`},
		{"0 2 * 13 *", `month field "13"`},
		{"0 2 * * 8", `day-of-week field "8"`},
		{"0 2 31 2 *", "never runs"},
		{"@sometimes", "unrecognized descriptor"},
		{"TZ=Nowhere/Bad 0 2 * * *", "Nowhere/Bad"},
	}
	for _, tc := range invalid {
		_, _, err := jobs.CheckSchedule(tc.spec, now, 3)
		if !errors.Is(err, jobs.ErrInvalidSchedule) {
			t.Errorf("%q: err = %v, want ErrInvalidSchedule", tc.spec, err)
			continue
		}
		if !strings.Contains(err.Error(), tc.wantInMsg) {
			t.Errorf("%q: err = %q, want it to mention %q", tc.spec, err, tc.wantInMsg)
		}
	}
}

func TestService_CronScheduleIsTrimmedAndBlankMeansNone(t *testing.T) {
	svc, src, dst := newTestService(t)
	ctx := context.Background()

	j, err := svc.Create(ctx, jobs.CreateParams{
		Name: "trimmed", SourcePath: src, DestinationPath: dst,
		Mode: "one-way-backup", CronSchedule: "  0 2 * * *  ",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if j.CronSchedule != "0 2 * * *" {
		t.Errorf("CronSchedule = %q, want trimmed", j.CronSchedule)
	}

	j, err = svc.Update(ctx, j.ID, jobs.UpdateParams{
		Name: "trimmed", SourcePath: src, DestinationPath: dst,
		Mode: "one-way-backup", CronSchedule: "   ",
	})
	if err != nil {
		t.Fatalf("Update with whitespace-only schedule: %v", err)
	}
	if j.CronSchedule != "" {
		t.Errorf("CronSchedule = %q, want blank", j.CronSchedule)
	}
}

func TestService_RejectsScheduleThatNeverRuns(t *testing.T) {
	svc, src, dst := newTestService(t)
	_, err := svc.Create(context.Background(), jobs.CreateParams{
		Name: "feb31", SourcePath: src, DestinationPath: dst,
		Mode: "one-way-backup", CronSchedule: "0 2 31 2 *",
	})
	if !errors.Is(err, jobs.ErrInvalidSchedule) {
		t.Errorf("err = %v, want ErrInvalidSchedule", err)
	}
}
