// Package bizdays computes reply deadlines in business days.
//
// A business day is Monday to Friday in a Calendar's time zone, minus the
// Calendar's holidays. The package is pure Go with no project dependencies.
package bizdays

import "time"

// Calendar defines which days count as business days.
type Calendar struct {
	// Location is the time zone business days are counted in. Nil means UTC.
	Location *time.Location
	// Holidays are non-business dates. Only each value's year, month and day
	// (as reported by its own Date method) are used; the time of day and
	// location are ignored, so time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	// marks December 25 as a holiday in any Location.
	Holidays []time.Time
}

type dateKey struct {
	y int
	m time.Month
	d int
}

// cal is a Calendar prepared for repeated lookups.
type cal struct {
	loc      *time.Location
	holidays map[dateKey]bool
}

func (c Calendar) prepare() cal {
	loc := c.Location
	if loc == nil {
		loc = time.UTC
	}
	h := make(map[dateKey]bool, len(c.Holidays))
	for _, t := range c.Holidays {
		y, m, d := t.Date()
		h[dateKey{y, m, d}] = true
	}
	return cal{loc: loc, holidays: h}
}

// isBusinessDay reports whether t's local date (t must already be in c.loc)
// is a business day.
func (c cal) isBusinessDay(t time.Time) bool {
	switch t.Weekday() {
	case time.Saturday, time.Sunday:
		return false
	}
	y, m, d := t.Date()
	return !c.holidays[dateKey{y, m, d}]
}

// nextBusinessDay returns the same wall-clock time on the next business day
// after t (t must already be in c.loc).
func (c cal) nextBusinessDay(t time.Time) time.Time {
	y, m, d := t.Date()
	hh, mm, ss := t.Clock()
	for i := 1; ; i++ {
		n := time.Date(y, m, d+i, hh, mm, ss, t.Nanosecond(), c.loc)
		if c.isBusinessDay(n) {
			return n
		}
	}
}

// startOfNextBusinessDay returns midnight local time of the first business
// day after t's local date.
func (c cal) startOfNextBusinessDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return c.nextBusinessDay(time.Date(y, m, d, 0, 0, 0, 0, c.loc))
}

// DueAt returns the deadline for a message that arrived at arrived and must
// be answered within days business days. The deadline keeps the arrival's
// local wall-clock time. A message that arrives on a non-business day starts
// counting at the next business day's start (midnight local), so with days
// of 0 the deadline is that midnight. Negative days are treated as 0. The
// result is in the Calendar's Location.
func (c Calendar) DueAt(arrived time.Time, days int) time.Time {
	k := c.prepare()
	t := arrived.In(k.loc)
	if !k.isBusinessDay(t) {
		t = k.startOfNextBusinessDay(t)
	}
	for i := 0; i < days; i++ {
		t = k.nextBusinessDay(t)
	}
	return t
}

// OverdueDays returns the number of whole business days by which now is past
// due: the largest n such that due advanced by n business days is not after
// now. It is 0 when now is not after due, and also while less than one whole
// business day has passed.
func (c Calendar) OverdueDays(due, now time.Time) int {
	if !now.After(due) {
		return 0
	}
	k := c.prepare()
	t := due.In(k.loc)
	n := 0
	for {
		t = k.nextBusinessDay(t)
		if t.After(now) {
			return n
		}
		n++
	}
}
