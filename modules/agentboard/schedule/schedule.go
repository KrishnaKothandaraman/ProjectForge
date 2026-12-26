// Package schedule computes when a scheduled task runs, and says it in words.
package schedule

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

// star is the bit that the library sets for a field of "*".
const star = 1 << 63

// Schedule is a cron expression in a time zone.
type Schedule struct {
	expression string
	spec       *cron.SpecSchedule
	zone       *time.Location
	// last adds the last day of the month to days. The library does not know it,
	// so it gets every day that can be the last.
	last bool
	days uint64
}

// Parse reads the five fields of a cron expression. The day field also accepts L,
// the last day of the month.
func Parse(expression, zone string) (*Schedule, error) {
	location, err := time.LoadLocation(zone)
	if err != nil || zone == "" || zone == "Local" {
		return nil, fmt.Errorf("unknown time zone %q; use a name such as Europe/Berlin", zone)
	}
	fields := strings.Fields(expression)
	if len(fields) != 5 || strings.ContainsAny(expression, "=@") {
		return nil, errors.New("a cron expression has five fields: minute, hour, day of the month, month and weekday")
	}
	s := &Schedule{expression: strings.Join(fields, " "), zone: location}
	days := strings.Split(fields[2], ",")
	others := slices.DeleteFunc(slices.Clone(days), func(day string) bool { return strings.EqualFold(day, "L") })
	s.last = len(others) < len(days)
	if s.last {
		if fields[4] != "*" && fields[4] != "?" {
			return nil, errors.New("L, the last day of the month, cannot be combined with a weekday")
		}
		fields[2] = strings.Join(append(others, "28-31"), ",")
	}
	parsed, err := cron.ParseStandard(strings.Join(fields, " "))
	if err != nil {
		return nil, fmt.Errorf("invalid cron expression: %w", err)
	}
	s.spec = parsed.(*cron.SpecSchedule)
	s.days = s.spec.Dom
	if s.last {
		s.days = 0
		if len(others) > 0 {
			fields[2] = strings.Join(others, ",")
			parsed, err := cron.ParseStandard(strings.Join(fields, " "))
			if err != nil {
				return nil, fmt.Errorf("invalid cron expression: %w", err)
			}
			s.days = parsed.(*cron.SpecSchedule).Dom
		}
	}
	if s.Next(time.Now()).IsZero() {
		return nil, errors.New("this date never comes")
	}
	return s, nil
}

// next is the library's, without the days that only might have been the last.
func (s *Schedule) next(t time.Time) time.Time {
	for {
		t = s.spec.Next(t)
		if t.IsZero() || !s.last || s.days&(1<<t.Day()) != 0 || t.AddDate(0, 0, 1).Day() == 1 {
			return t
		}
	}
}

// Next returns the first time after t, or zero if there is none within five years.
//
// Clock changes: a time that the clock skips runs right after the change, and one
// that it repeats runs the first time only. Schedules for every hour go by the
// time that really passes, so they run in each repeated hour.
func (s *Schedule) Next(t time.Time) time.Time {
	t = t.In(s.zone)
	if s.spec.Hour&star != 0 {
		s.spec.Location = s.zone
		return s.next(t)
	}
	// The library would skip or repeat the task. It gets the time on the clock as
	// if it were UTC, which has no changes.
	s.spec.Location = time.UTC
	clock := time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.UTC)
	for {
		if clock = s.next(clock); clock.IsZero() {
			return clock
		}
		if found := s.at(clock); found.After(t) {
			return found
		}
	}
}

// at returns when the clock in the zone first shows a time, or when it skips it.
func (s *Schedule) at(clock time.Time) time.Time {
	t := time.Date(clock.Year(), clock.Month(), clock.Day(), clock.Hour(), clock.Minute(), clock.Second(), 0, s.zone)
	start, end := t.ZoneBounds()
	shown := time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.UTC)
	switch {
	case shown.Before(clock):
		return end.In(s.zone) // Skipped, and t is before the change.
	case shown.After(clock):
		return start.In(s.zone) // Skipped, and t is after the change.
	case !start.IsZero():
		// The same time before the change, if the clock then still showed it.
		_, after := t.Zone()
		_, before := start.Add(-time.Second).Zone()
		if earlier := t.Add(time.Duration(after-before) * time.Second); earlier.Before(start) {
			return earlier
		}
	}
	return t
}

// bits lists the values of a field.
func bits(field uint64) []int {
	var values []int
	for i := range 60 {
		if field&(1<<i) != 0 {
			values = append(values, i)
		}
	}
	return values
}

func list(items []string) string {
	if len(items) < 2 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

func words(values []int, word func(int) string) string {
	var items []string
	for _, v := range values {
		items = append(items, word(v))
	}
	return list(items)
}

// step returns n if values are all multiples of n below end, at least two.
func step(values []int, end int) int {
	if len(values) < 2 || values[0] != 0 || end%values[1] != 0 || len(values) != end/values[1] {
		return 0
	}
	for i, v := range values {
		if v != i*values[1] {
			return 0
		}
	}
	return values[1]
}

// Words says when the schedule runs, such as "Every month on day 1 at 09:00".
func (s *Schedule) Words() string {
	minutes, hours := bits(s.spec.Minute), bits(s.spec.Hour)
	everyDay := !s.last && s.spec.Dom&star != 0
	everyWeekday := s.spec.Dow&star != 0
	everyMonth := len(bits(s.spec.Month)) == 12
	everyHour := len(hours) == 24

	var clock string
	often := true // clock says how often, not at what time.
	switch every, everyHours := step(minutes, 60), step(hours, 24); {
	case every == 1 && everyHour:
		clock = "Every minute"
	case every > 0 && everyHour:
		clock = fmt.Sprintf("Every %d minutes", every)
	case len(minutes) == 1 && (everyHour || everyHours > 0):
		clock = "Every hour"
		if !everyHour {
			clock = fmt.Sprintf("Every %d hours", everyHours)
		}
		if minutes[0] != 0 {
			clock += fmt.Sprintf(" at minute %d", minutes[0])
		}
	case len(minutes)*len(hours) <= 6:
		var times []string
		for _, hour := range hours {
			for _, minute := range minutes {
				times = append(times, fmt.Sprintf("%02d:%02d", hour, minute))
			}
		}
		clock, often = "at "+list(times), false
	default:
		return "At the times of the cron expression " + s.expression
	}

	weekdays := bits(s.spec.Dow)
	weekday := words(weekdays, func(d int) string { return time.Weekday(d).String() })
	switch {
	case slices.Equal(weekdays, []int{1, 2, 3, 4, 5}):
		weekday = "weekday"
	case len(weekdays) == 7:
		weekday = "day"
	}
	months := words(bits(s.spec.Month), func(m int) string { return time.Month(m).String() })
	var days []string
	if numbers := bits(s.days &^ star); len(numbers) > 0 {
		name := "day "
		if len(numbers) > 1 {
			name = "days "
		}
		days = append(days, name+words(numbers, strconv.Itoa))
	}
	if s.last {
		days = append(days, "the last day")
	}
	day := list(days)

	var date string
	switch {
	case everyDay && everyWeekday:
		date = "every day"
		if often {
			date = ""
		}
	case everyDay:
		date = "every " + weekday
	case everyWeekday && everyMonth:
		date = "every month on " + day
	case everyWeekday:
		date = "every year on " + day + " of " + months
	case s.spec.Dow&star == 0 && s.spec.Dom&star == 0:
		date = "on " + day + " of the month and every " + weekday
	}
	if !everyMonth && (everyDay || !everyWeekday) {
		date = strings.TrimSpace(date + " in " + months)
	}
	if often {
		if date != "" {
			clock += ", " + date
		}
		return clock
	}
	return strings.ToUpper(date[:1]) + date[1:] + " " + clock
}

// LocalZone returns the name of this machine's time zone.
func LocalZone() string {
	name := os.Getenv("TZ")
	if name == "" {
		target, _ := os.Readlink("/etc/localtime")
		_, name, _ = strings.Cut(target, "zoneinfo/")
	}
	if _, err := time.LoadLocation(name); err != nil || name == "" {
		return "UTC"
	}
	return name
}
