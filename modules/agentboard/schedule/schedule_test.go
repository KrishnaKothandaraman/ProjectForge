package schedule

import (
	"strings"
	"testing"
	"time"
)

const layout = "2006-01-02 15:04 -0700"

func TestNext(t *testing.T) {
	for _, test := range []struct {
		name, cron, zone, after string
		want                    []string
	}{
		{"daily", "0 9 * * *", "UTC", "2026-12-26 09:00 +0000", []string{"2026-12-27 09:00 +0000", "2026-12-28 09:00 +0000"}},
		{"31st", "0 9 31 * *", "UTC", "2027-01-31 09:00 +0000", []string{"2027-03-31 09:00 +0000", "2027-05-31 09:00 +0000"}},
		{"last day", "0 9 L * *", "UTC", "2027-12-31 09:00 +0000", []string{"2028-01-31 09:00 +0000", "2028-02-29 09:00 +0000", "2028-03-31 09:00 +0000", "2028-04-30 09:00 +0000"}},
		{"first and last", "0 9 1,l * *", "UTC", "2027-02-01 09:00 +0000", []string{"2027-02-28 09:00 +0000", "2027-03-01 09:00 +0000"}},
		{"28th and last", "0 9 28,L * *", "UTC", "2027-01-01 09:00 +0000", []string{"2027-01-28 09:00 +0000", "2027-01-31 09:00 +0000", "2027-02-28 09:00 +0000", "2027-03-28 09:00 +0000"}},
		{"leap day", "0 9 29 2 *", "UTC", "2026-12-26 09:00 +0000", []string{"2028-02-29 09:00 +0000", "2032-02-29 09:00 +0000"}},
		// The clock in Berlin goes from 02:00 to 03:00, and later from 03:00 to 02:00.
		{"skipped", "30 2 * * *", "Europe/Berlin", "2027-03-27 12:00 +0100", []string{"2027-03-28 03:00 +0200", "2027-03-29 02:30 +0200"}},
		{"skipped, with one at the change", "0 2,3 * * *", "Europe/Berlin", "2027-03-27 12:00 +0100", []string{"2027-03-28 03:00 +0200", "2027-03-29 02:00 +0200"}},
		{"same time all year", "0 9 * * *", "Europe/Berlin", "2027-03-27 09:00 +0100", []string{"2027-03-28 09:00 +0200", "2027-03-29 09:00 +0200"}},
		{"repeated", "30 2 * * *", "Europe/Berlin", "2027-10-30 12:00 +0200", []string{"2027-10-31 02:30 +0200", "2027-11-01 02:30 +0100"}},
		{"asked in the repeated hour", "30 2 * * *", "Europe/Berlin", "2027-10-31 02:10 +0100", []string{"2027-11-01 02:30 +0100"}},
		{"at the change", "0 3 * * *", "Europe/Berlin", "2027-10-30 12:00 +0200", []string{"2027-10-31 03:00 +0100"}},
		{"hourly over the skipped hour", "0 * * * *", "Europe/Berlin", "2027-03-28 01:00 +0100", []string{"2027-03-28 03:00 +0200", "2027-03-28 04:00 +0200"}},
		{"hourly over the repeated hour", "0 * * * *", "Europe/Berlin", "2027-10-31 01:00 +0200", []string{"2027-10-31 02:00 +0200", "2027-10-31 02:00 +0100", "2027-10-31 03:00 +0100"}},
		// In New York the clock goes from 02:00 to 03:00 and from 02:00 to 01:00.
		{"skipped west of UTC", "30 2 * * *", "America/New_York", "2027-03-13 12:00 -0500", []string{"2027-03-14 03:00 -0400", "2027-03-15 02:30 -0400"}},
		{"repeated west of UTC", "30 1 * * *", "America/New_York", "2027-11-06 12:00 -0400", []string{"2027-11-07 01:30 -0400", "2027-11-08 01:30 -0500"}},
		// In Beirut midnight does not exist on that day.
		{"skipped midnight", "0 0 * * *", "Asia/Beirut", "2027-03-27 12:00 +0200", []string{"2027-03-28 01:00 +0300", "2027-03-29 00:00 +0300"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, err := Parse(test.cron, test.zone)
			if err != nil {
				t.Fatal(err)
			}
			at, err := time.Parse(layout, test.after)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range test.want {
				at = s.Next(at)
				if got := at.Format(layout); got != want {
					t.Fatalf("got %s, want %s", got, want)
				}
			}
		})
	}
}

func TestWords(t *testing.T) {
	for cron, want := range map[string]string{
		"0 9 * * *":        "Every day at 09:00",
		"0 9,17 * * *":     "Every day at 09:00 and 17:00",
		"30 8 * * 1-5":     "Every weekday at 08:30",
		"0 9 * * 1":        "Every Monday at 09:00",
		"0 9 * * mon,thu":  "Every Monday and Thursday at 09:00",
		"0 9 1 * *":        "Every month on day 1 at 09:00",
		"0 9 1,15 * *":     "Every month on days 1 and 15 at 09:00",
		"0 9 L * *":        "Every month on the last day at 09:00",
		"0 9 1,L * *":      "Every month on day 1 and the last day at 09:00",
		"0 9 1 1 *":        "Every year on day 1 of January at 09:00",
		"0 9 1 1,4,7,10 *": "Every year on day 1 of January, April, July and October at 09:00",
		"0 9 * 12 *":       "Every day in December at 09:00",
		"0 9 * 12 1":       "Every Monday in December at 09:00",
		"0 9 1 * 1":        "On day 1 of the month and every Monday at 09:00",
		"* * * * *":        "Every minute",
		"*/15 * * * *":     "Every 15 minutes",
		"0 * * * *":        "Every hour",
		"5 * * * 1-5":      "Every hour at minute 5, every weekday",
		"0 */6 * * *":      "Every 6 hours",
		"0 * * 12 *":       "Every hour, in December",
		"*/7 9-17 * * *":   "At the times of the cron expression */7 9-17 * * *",
	} {
		s, err := Parse(cron, "UTC")
		if err != nil {
			t.Fatal(cron, err)
		}
		if got := s.Words(); got != want {
			t.Errorf("%s: got %q, want %q", cron, got, want)
		}
	}
}

func TestParseErrors(t *testing.T) {
	for _, test := range []struct{ cron, zone, want string }{
		{"0 9 * *", "UTC", "five fields"},
		{"@daily", "UTC", "five fields"},
		{"TZ=UTC 9 * * *", "UTC", "five fields"},
		{"60 9 * * *", "UTC", "above maximum"},
		{"0 9 32,L * *", "UTC", "above maximum"},
		{"0 9 L * 1", "UTC", "weekday"},
		{"0 9 30 2 *", "UTC", "never comes"},
		{"0 9 * * *", "", "time zone"},
		{"0 9 * * *", "Mars/Base", "time zone"},
	} {
		if _, err := Parse(test.cron, test.zone); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%q %q: got %v, want %q", test.cron, test.zone, err, test.want)
		}
	}
}

func TestLocalZone(t *testing.T) {
	t.Setenv("TZ", "Europe/Berlin")
	if got := LocalZone(); got != "Europe/Berlin" {
		t.Error(got)
	}
	t.Setenv("TZ", "nowhere")
	if got := LocalZone(); got != "UTC" {
		t.Error(got)
	}
	t.Setenv("TZ", "")
	if _, err := time.LoadLocation(LocalZone()); err != nil {
		t.Error(err)
	}
}
