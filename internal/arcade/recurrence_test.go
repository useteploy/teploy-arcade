package arcade

import (
	"testing"
	"time"
)

// simulate drives the scheduler's decision (Due, then claim) on a 20-second
// tick - the loop's real cadence - across a window, and returns every instant
// a run would have started.
func simulate(t *testing.T, r Recurrence, claimed string, from, to time.Time) []time.Time {
	return simulateStep(t, r, claimed, from, to, 20*time.Second)
}

func simulateStep(t *testing.T, r Recurrence, claimed string, from, to time.Time, step time.Duration) []time.Time {
	t.Helper()
	var fired []time.Time
	for now := from; now.Before(to); now = now.Add(step) {
		if d, ok := r.Due(now, claimed); ok {
			fired = append(fired, now)
			claimed = d
		}
	}
	return fired
}

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// 2026-03-08 02:00 America/New_York does not exist (clocks jump to 03:00). A
// daily 02:30 must still run that day - once, at the first real instant after
// the gap (03:00 EDT) - and on the days either side at 02:30 local.
func TestRecurrenceSpringForwardNeitherSkipsNorDoubles(t *testing.T) {
	ny := mustZone(t, "America/New_York")
	r := Recurrence{Every: "daily", Time: "02:30", TZ: "America/New_York"}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 3, 7, 0, 0, 0, 0, ny)
	to := time.Date(2026, 3, 10, 0, 0, 0, 0, ny)
	claimed, _, _ := r.Latest(from)
	fired := simulate(t, r, claimed, from, to)
	if len(fired) != 3 {
		t.Fatalf("expected 3 runs over 3 days, got %d: %v", len(fired), fired)
	}
	days := map[int]bool{}
	for _, f := range fired {
		days[f.In(ny).Day()] = true
	}
	if !days[7] || !days[8] || !days[9] {
		t.Fatalf("a day was skipped: %v", fired)
	}
	gapDay := fired[1].In(ny)
	// The scheduler ticks every 20s, so it starts within a tick of 03:00 EDT,
	// the first instant after the gap - never in the hour before it.
	if gapDay.Day() != 8 || gapDay.Hour() != 3 || gapDay.Minute() != 0 {
		t.Fatalf("the nonexistent 02:30 should run at 03:00 EDT, ran at %v", gapDay)
	}
}

// 2026-11-01 01:00-02:00 America/New_York happens twice. A daily 01:30 must
// run once that day, not once per pass through the hour.
func TestRecurrenceFallBackRunsTheRepeatedHourOnce(t *testing.T) {
	ny := mustZone(t, "America/New_York")
	r := Recurrence{Every: "daily", Time: "01:30", TZ: "America/New_York"}
	from := time.Date(2026, 10, 31, 12, 0, 0, 0, ny)
	to := time.Date(2026, 11, 2, 12, 0, 0, 0, ny)
	claimed, _, _ := r.Latest(from)
	fired := simulate(t, r, claimed, from, to)
	if len(fired) != 2 {
		t.Fatalf("expected one run on each of Nov 1 and Nov 2, got %v", fired)
	}
	// Also from a state already claimed for Nov 1 in the FIRST 01:30, the
	// second 01:30 (an hour later in absolute time) owes nothing.
	first := time.Date(2026, 11, 1, 1, 30, 0, 0, ny) // Go picks one instant for the date
	second := first.Add(time.Hour)
	if second.In(ny).Hour() != 1 || second.In(ny).Minute() != 30 {
		t.Skip("zone data lacks the 2026 transition")
	}
	if _, ok := r.Due(second.Add(time.Minute), "2026-11-01"); ok {
		t.Fatal("the repeated 01:30 fired a second run")
	}
}

func TestRecurrenceAcrossZonesWithoutDST(t *testing.T) {
	// Europe/London springs forward at 01:00 on 2026-03-29.
	ldn := mustZone(t, "Europe/London")
	r := Recurrence{Every: "daily", Time: "01:15", TZ: "Europe/London"}
	from := time.Date(2026, 3, 28, 12, 0, 0, 0, ldn)
	to := time.Date(2026, 3, 31, 12, 0, 0, 0, ldn)
	claimed, _, _ := r.Latest(from)
	if got := simulate(t, r, claimed, from, to); len(got) != 3 {
		t.Fatalf("London: %v", got)
	}
	// UTC has no transitions; the zone actually governs the instant.
	u := Recurrence{Every: "daily", Time: "03:00", TZ: "UTC"}
	_, at, _ := u.Next(time.Date(2026, 6, 1, 2, 0, 0, 0, time.UTC), "")
	if !at.Equal(time.Date(2026, 6, 1, 3, 0, 0, 0, time.UTC)) {
		t.Fatalf("UTC next = %v", at)
	}
	tokyo := Recurrence{Every: "daily", Time: "03:00", TZ: "Asia/Tokyo"}
	_, at, _ = tokyo.Next(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), "")
	if !at.Equal(time.Date(2026, 6, 1, 18, 0, 0, 0, time.UTC)) {
		t.Fatalf("Tokyo 03:00 should be 18:00 UTC the day before, got %v", at.UTC())
	}
}

func TestRecurrenceWeeklyAndMonthly(t *testing.T) {
	loc := mustZone(t, "America/Los_Angeles")
	// Weekly on Sunday and Wednesday; also exercises the 2026-03-08 gap,
	// which is a Sunday in the US.
	w := Recurrence{Every: "weekly", Time: "02:30", Weekdays: []int{3, 0, 0}, TZ: "America/Los_Angeles"}
	if err := w.Validate(); err != nil || len(w.Weekdays) != 2 {
		t.Fatalf("weekday normalisation: %v %v", err, w.Weekdays)
	}
	from := time.Date(2026, 3, 1, 12, 0, 0, 0, loc) // Sunday afternoon
	to := time.Date(2026, 3, 15, 12, 0, 0, 0, loc)
	claimed, _, _ := w.Latest(from)
	fired := simulate(t, w, claimed, from, to)
	// Wed 4, Sun 8 (the DST gap: 03:00 PDT), Wed 11, Sun 15.
	if len(fired) != 4 {
		t.Fatalf("weekly fired %v", fired)
	}
	for _, f := range fired {
		wd := f.In(loc).Weekday()
		if wd != time.Sunday && wd != time.Wednesday {
			t.Fatalf("fired on %v", wd)
		}
	}

	// Monthly on the 31st runs on the last day of shorter months, once.
	m := Recurrence{Every: "monthly", Time: "04:00", MonthDay: 31, TZ: "UTC"}
	from = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	to = time.Date(2028, 3, 2, 0, 0, 0, 0, time.UTC)
	claimed, _, _ = m.Latest(from)
	fired = simulateStep(t, m, claimed, from, to, 5*time.Minute)
	if len(fired) != 14 {
		t.Fatalf("monthly over 14 months fired %d times: %v", len(fired), fired)
	}
	want := map[string]bool{"2027-02-28": true, "2027-04-30": true, "2028-02-29": true, "2027-01-31": true}
	got := map[string]bool{}
	for _, f := range fired {
		got[f.UTC().Format(civilLayout)] = true
	}
	for d := range want {
		if !got[d] {
			t.Fatalf("monthly missed %s: %v", d, fired)
		}
	}
}

// A panel that was down across occurrences runs the latest one once when it
// returns, never a burst; a newly created schedule owes nothing for the past.
func TestRecurrenceCatchUpIsOnceAndCreationOwesNothing(t *testing.T) {
	r := Recurrence{Every: "daily", Time: "03:00", TZ: "UTC"}
	created := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	claimed, _, _ := r.Latest(created)
	if _, ok := r.Due(created, claimed); ok {
		t.Fatal("a schedule created after today's time fired at once")
	}
	// Down from May 2 to May 9 10:00: exactly one catch-up run.
	back := time.Date(2026, 5, 9, 10, 0, 0, 0, time.UTC)
	fired := simulate(t, r, "2026-05-01", back, back.Add(10*time.Minute))
	if len(fired) != 1 {
		t.Fatalf("catch-up fired %d times", len(fired))
	}
	_, next, _ := r.Next(back, "2026-05-09")
	if !next.Equal(time.Date(2026, 5, 10, 3, 0, 0, 0, time.UTC)) {
		t.Fatalf("next after catch-up = %v", next)
	}
}

func TestRecurrenceValidation(t *testing.T) {
	for name, r := range map[string]Recurrence{
		"no kind":       {Time: "03:00"},
		"bad clock":     {Every: "daily", Time: "25:00"},
		"weekly empty":  {Every: "weekly", Time: "03:00"},
		"weekday 7":     {Every: "weekly", Time: "03:00", Weekdays: []int{7}},
		"month day 0":   {Every: "monthly", Time: "03:00"},
		"month day 32":  {Every: "monthly", Time: "03:00", MonthDay: 32},
		"unknown zone":  {Every: "daily", Time: "03:00", TZ: "Mars/Olympus"},
		"path-like tz":  {Every: "daily", Time: "03:00", TZ: "../../etc/passwd"},
		"absolute path": {Every: "daily", Time: "03:00", TZ: "/etc/localtime"},
	} {
		if err := r.Validate(); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

// time.Date does not promise which side of a gap it lands on. For
// America/New_York it answers before the gap; for Australia/Lord_Howe (a
// 30-minute shift, 02:00 -> 02:30 on 2027-10-03) it answers AFTER it, and
// walking forward from there ran a daily 02:15 at 02:46 instead of at the
// first instant after the gap, 02:30.
func TestRecurrenceGapIsFirstInstantAfterItWhicheverWayTimeDateLands(t *testing.T) {
	cases := []struct {
		zone, clock string
		day         time.Time // a gap day, as a civil date
		wantH       int
		wantM       int
	}{
		{"Australia/Lord_Howe", "02:15", time.Date(2027, 10, 3, 0, 0, 0, 0, time.UTC), 2, 30},
		{"America/New_York", "02:30", time.Date(2026, 3, 8, 0, 0, 0, 0, time.UTC), 3, 0},
		{"America/Los_Angeles", "02:30:30", time.Date(2027, 3, 14, 0, 0, 0, 0, time.UTC), 3, 0},
	}
	for _, c := range cases {
		loc := mustZone(t, c.zone)
		r := Recurrence{Every: "daily", Time: c.clock, TZ: c.zone}
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		got := r.at(c.day.Year(), c.day.Month(), c.day.Day(), loc).In(loc)
		if got.Day() != c.day.Day() || got.Hour() != c.wantH || got.Minute() != c.wantM || got.Second() != 0 {
			t.Errorf("%s %s on its gap day ran at %v, want %02d:%02d", c.zone, c.clock, got, c.wantH, c.wantM)
		}
		// The instant just before it is still before the requested wall time.
		before := got.Add(-time.Second).In(loc)
		if bh, bm, _ := before.Clock(); bh*60+bm >= c.wantH*60+c.wantM && before.Day() == got.Day() {
			t.Errorf("%s: %v is not the first instant after the gap", c.zone, got)
		}
	}
}
