package arcade

import (
	"fmt"
	"slices"
	"strings"
	"time"
	// The IANA database is embedded, so a schedule's zone resolves the same
	// on a minimal host or container image with no /usr/share/zoneinfo.
	_ "time/tzdata"
)

// Recurrence is a calendar rule for the scheduler beyond the legacy "once or
// daily at host-local HH:MM" tasks, which keep their original code path
// untouched (see Task and dispatchDue).
//
// An occurrence is identified by its CIVIL DATE in the rule's zone, never by
// an instant. That single choice is what makes daylight saving boring:
//
//   - Spring forward: a 02:30 that does not exist on the transition day is
//     still that day's occurrence, run at the first instant after the gap
//     (03:00 local when clocks jump from 02:00): once, late, never skipped.
//   - Fall back: 01:30 happens twice. time.Date picks one instant for the
//     date, and the date is the claim, so the repeated hour cannot fire it a
//     second time.
//
// The claimed date is persisted before the run starts, so a restart can
// neither replay nor double it.
type Recurrence struct {
	Every    string `json:"every"`               // daily | weekly | monthly
	Time     string `json:"time"`                // HH:MM or HH:MM:SS, 24h
	Weekdays []int  `json:"weekdays,omitempty"`  // weekly: 0=Sunday..6=Saturday
	MonthDay int    `json:"month_day,omitempty"` // monthly: 1..31; past a short month's end means its last day
	TZ       string `json:"tz,omitempty"`        // IANA zone; empty is the host's local zone
}

const civilLayout = "2006-01-02"

// Validate checks the rule and normalises weekdays (sorted, unique).
func (r *Recurrence) Validate() error {
	if _, err := parseClock(r.Time); err != nil {
		return err
	}
	if _, err := r.location(); err != nil {
		return err
	}
	switch r.Every {
	case "daily":
		r.Weekdays, r.MonthDay = nil, 0
	case "weekly":
		if len(r.Weekdays) == 0 {
			return fmt.Errorf("a weekly schedule needs at least one weekday")
		}
		for _, d := range r.Weekdays {
			if d < 0 || d > 6 {
				return fmt.Errorf("weekdays are 0 (Sunday) to 6 (Saturday)")
			}
		}
		slices.Sort(r.Weekdays)
		r.Weekdays = slices.Compact(r.Weekdays)
		r.MonthDay = 0
	case "monthly":
		if r.MonthDay < 1 || r.MonthDay > 31 {
			return fmt.Errorf("a monthly schedule needs a day of the month between 1 and 31")
		}
		r.Weekdays = nil
	default:
		return fmt.Errorf("a schedule repeats daily, weekly or monthly")
	}
	return nil
}

func (r Recurrence) location() (*time.Location, error) {
	tz := strings.TrimSpace(r.TZ)
	if tz == "" {
		return time.Local, nil
	}
	// LoadLocation also accepts "Local" and "UTC"; anything path-like is
	// refused outright rather than handed to a filesystem lookup.
	if len(tz) > 64 || strings.Contains(tz, "..") || strings.HasPrefix(tz, "/") {
		return nil, fmt.Errorf("%q is not an IANA time zone", tz)
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("%q is not an IANA time zone", tz)
	}
	return loc, nil
}

func (r Recurrence) matches(y int, m time.Month, d int, wd time.Weekday) bool {
	switch r.Every {
	case "daily":
		return true
	case "weekly":
		return slices.Contains(r.Weekdays, int(wd))
	case "monthly":
		last := time.Date(y, m+1, 0, 12, 0, 0, 0, time.UTC).Day()
		return d == min(r.MonthDay, last)
	}
	return false
}

// at is the instant of the occurrence on a civil date.
//
// For a wall time inside a spring-forward gap, time.Date picks an instant on
// one side of the gap or the other - which side is not specified and differs
// by zone (02:30 New York becomes 01:30 standard time, before the gap; 02:15
// Lord Howe becomes 02:45, after it). The occurrence is moved to the first
// instant whose wall clock has reached the requested time instead - 03:00
// when the clocks jump from 02:00 - which is what cron does with a skipped
// hour. The walk starts well before the gap so either answer converges.
func (r Recurrence) at(y int, m time.Month, d int, loc *time.Location) time.Time {
	secs, _ := parseClock(r.Time)
	h, mi, s := secs/3600, (secs%3600)/60, secs%60
	t := time.Date(y, m, d, h, mi, s, 0, loc)
	if th, tm, ts := t.Clock(); th == h && tm == mi && ts == s {
		return t
	}
	want := time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Add(time.Duration(secs) * time.Second)
	probe := t.Add(-3 * time.Hour).Truncate(time.Minute)
	for i := 0; i < 30*60; i++ {
		probe = probe.Add(time.Minute)
		ly, lm, ld := probe.In(loc).Date()
		lh, lmi, ls := probe.In(loc).Clock()
		wall := time.Date(ly, lm, ld, lh, lmi, ls, 0, time.UTC)
		if !wall.Before(want) {
			return probe
		}
	}
	return t
}

// searchDays bounds the calendar walk: a monthly rule recurs within 31 days
// and a weekly one within 7, so a year is generous.
const searchDays = 400

// Latest is the most recent occurrence at or before now: its civil date and
// instant. ok is false for an invalid rule.
func (r Recurrence) Latest(now time.Time) (date string, at time.Time, ok bool) {
	loc, err := r.location()
	if err != nil {
		return "", time.Time{}, false
	}
	local := now.In(loc)
	y, m, d := local.Date()
	for i := 0; i <= searchDays; i++ {
		// Noon is a safe anchor for calendar arithmetic: no zone has a
		// transition there, so AddDate cannot slip a day.
		day := time.Date(y, m, d-i, 12, 0, 0, 0, loc)
		dy, dm, dd := day.Date()
		if !r.matches(dy, dm, dd, day.Weekday()) {
			continue
		}
		inst := r.at(dy, dm, dd, loc)
		if !inst.After(now) {
			return day.Format(civilLayout), inst, true
		}
	}
	return "", time.Time{}, false
}

// Next is the first occurrence strictly after now whose date is also after
// the last claimed one.
func (r Recurrence) Next(now time.Time, claimed string) (date string, at time.Time, ok bool) {
	loc, err := r.location()
	if err != nil {
		return "", time.Time{}, false
	}
	local := now.In(loc)
	y, m, d := local.Date()
	for i := 0; i <= searchDays; i++ {
		day := time.Date(y, m, d+i, 12, 0, 0, 0, loc)
		dy, dm, dd := day.Date()
		if !r.matches(dy, dm, dd, day.Weekday()) {
			continue
		}
		key := day.Format(civilLayout)
		inst := r.at(dy, dm, dd, loc)
		if inst.After(now) && key > claimed {
			return key, inst, true
		}
	}
	return "", time.Time{}, false
}

// Due reports the occurrence to run now, if one is owed: the latest
// occurrence whose date is after the last claimed date. A panel that was down
// across an occurrence runs it once when it comes back - never more than
// once, however many were missed.
func (r Recurrence) Due(now time.Time, claimed string) (string, bool) {
	date, _, ok := r.Latest(now)
	if !ok || date <= claimed {
		return "", false
	}
	return date, true
}

// Describe is the human label the UI and audit log use.
func (r Recurrence) Describe() string {
	clock := r.Time
	zone := r.TZ
	if zone == "" {
		zone = "host time"
	}
	switch r.Every {
	case "weekly":
		names := []string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"}
		var days []string
		for _, d := range r.Weekdays {
			if d >= 0 && d < 7 {
				days = append(days, names[d])
			}
		}
		return fmt.Sprintf("weekly on %s at %s (%s)", strings.Join(days, ", "), clock, zone)
	case "monthly":
		return fmt.Sprintf("monthly on day %d at %s (%s)", r.MonthDay, clock, zone)
	}
	return fmt.Sprintf("daily at %s (%s)", clock, zone)
}
