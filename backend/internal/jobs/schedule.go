package jobs

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

// scheduleFields names the five fields of a standard cron schedule, in order,
// with the values each accepts.
var scheduleFields = [5]struct{ name, allowed string }{
	{"minute", "0-59"},
	{"hour", "0-23"},
	{"day-of-month", "1-31"},
	{"month", "1-12 or JAN-DEC"},
	{"day-of-week", "0-6 (Sunday = 0) or SUN-SAT"},
}

// ErrInvalidSchedule wraps every reason CheckSchedule rejects a schedule.
var ErrInvalidSchedule = errors.New("invalid cron schedule")

// CheckSchedule normalises and validates a cron schedule. It returns the
// trimmed schedule ("" means no schedule) and, for a non-empty one, the next
// n times it would run after now, in the server's timezone unless the
// schedule sets its own with a TZ= prefix.
//
// The error says which field is wrong where it can, and rejects schedules
// that parse but can never run (31 February), which the scheduler would
// otherwise accept and silently never fire.
func CheckSchedule(spec string, now time.Time, n int) (string, []time.Time, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return "", nil, nil
	}
	sched, err := cron.ParseStandard(spec)
	if err != nil {
		return spec, nil, fmt.Errorf("%w: %s", ErrInvalidSchedule, describeScheduleError(spec, err))
	}
	next := make([]time.Time, 0, n)
	t := now
	for i := 0; i < n; i++ {
		t = sched.Next(t)
		if t.IsZero() {
			break
		}
		next = append(next, t)
	}
	if len(next) == 0 {
		return spec, nil, fmt.Errorf("%w: this schedule never runs (no date matches it, e.g. 31 February)", ErrInvalidSchedule)
	}
	return spec, next, nil
}

// describeScheduleError turns a parser error into one that names the field
// at fault, for plain five-field schedules. Descriptors (@daily) and TZ=
// prefixes keep the parser's own message.
func describeScheduleError(spec string, err error) string {
	if strings.HasPrefix(spec, "@") || strings.HasPrefix(spec, "TZ=") || strings.HasPrefix(spec, "CRON_TZ=") {
		return err.Error()
	}
	fields := strings.Fields(spec)
	if len(fields) != 5 {
		return fmt.Sprintf("expected 5 fields (minute hour day-of-month month day-of-week), found %d", len(fields))
	}
	// Parse each field on its own, with the others wildcarded, to find the
	// one the parser objected to.
	for i, f := range fields {
		probe := []string{"*", "*", "*", "*", "*"}
		probe[i] = f
		if _, ferr := cron.ParseStandard(strings.Join(probe, " ")); ferr != nil {
			fld := scheduleFields[i]
			return fmt.Sprintf("the %s field %q is not valid; use %s, *, a range (1-5), a list (1,3) or a step (*/15)", fld.name, f, fld.allowed)
		}
	}
	return err.Error()
}
