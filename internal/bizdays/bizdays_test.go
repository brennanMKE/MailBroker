package bizdays

import (
	"testing"
	"time"
	_ "time/tzdata" // tests must not depend on the host's zoneinfo
)

func mustLoad(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("LoadLocation(%q): %v", name, err)
	}
	return loc
}

func TestDueAt(t *testing.T) {
	la := mustLoad(t, "America/Los_Angeles")
	tokyo := mustLoad(t, "Asia/Tokyo")
	at := func(loc *time.Location, y int, m time.Month, d, hh, mm int) time.Time {
		return time.Date(y, m, d, hh, mm, 0, 0, loc)
	}
	christmas := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name    string
		cal     Calendar
		arrived time.Time
		days    int
		want    time.Time
		weekday time.Weekday // expected weekday of want, in cal's location
	}{
		{
			name:    "weekday arrival, 1 day",
			cal:     Calendar{Location: la},
			arrived: at(la, 2026, 12, 1, 9, 30), // Tuesday
			days:    1,
			want:    at(la, 2026, 12, 2, 9, 30),
			weekday: time.Wednesday,
		},
		{
			name:    "Friday arrival skips weekend",
			cal:     Calendar{Location: la},
			arrived: at(la, 2026, 12, 4, 16, 0), // Friday
			days:    1,
			want:    at(la, 2026, 12, 7, 16, 0),
			weekday: time.Monday,
		},
		{
			name:    "Friday arrival, 3 days",
			cal:     Calendar{Location: la},
			arrived: at(la, 2026, 12, 4, 16, 0),
			days:    3,
			want:    at(la, 2026, 12, 9, 16, 0),
			weekday: time.Wednesday,
		},
		{
			name:    "Saturday arrival starts Monday midnight",
			cal:     Calendar{Location: la},
			arrived: at(la, 2026, 12, 5, 14, 0), // Saturday
			days:    1,
			want:    at(la, 2026, 12, 8, 0, 0),
			weekday: time.Tuesday,
		},
		{
			name:    "Sunday arrival, 0 days is Monday midnight",
			cal:     Calendar{Location: la},
			arrived: at(la, 2026, 12, 6, 23, 59), // Sunday
			days:    0,
			want:    at(la, 2026, 12, 7, 0, 0),
			weekday: time.Monday,
		},
		{
			name:    "weekday arrival, 0 days is arrival",
			cal:     Calendar{Location: la},
			arrived: at(la, 2026, 12, 1, 9, 30),
			days:    0,
			want:    at(la, 2026, 12, 1, 9, 30),
			weekday: time.Tuesday,
		},
		{
			name:    "negative days treated as 0",
			cal:     Calendar{Location: la},
			arrived: at(la, 2026, 12, 1, 9, 30),
			days:    -2,
			want:    at(la, 2026, 12, 1, 9, 30),
			weekday: time.Tuesday,
		},
		{
			name:    "holiday in the window is skipped",
			cal:     Calendar{Location: la, Holidays: []time.Time{christmas}},
			arrived: at(la, 2026, 12, 24, 11, 0), // Thursday; Friday 25th is a holiday
			days:    1,
			want:    at(la, 2026, 12, 28, 11, 0),
			weekday: time.Monday,
		},
		{
			name:    "arrival on a holiday starts next business day",
			cal:     Calendar{Location: la, Holidays: []time.Time{christmas}},
			arrived: at(la, 2026, 12, 25, 11, 0),
			days:    1,
			want:    at(la, 2026, 12, 29, 0, 0),
			weekday: time.Tuesday,
		},
		{
			name: "consecutive holidays",
			cal: Calendar{Location: la, Holidays: []time.Time{
				time.Date(2026, 12, 31, 0, 0, 0, 0, la),
				time.Date(2027, 1, 1, 0, 0, 0, 0, la),
			}},
			arrived: at(la, 2026, 12, 30, 8, 0), // Wednesday
			days:    1,
			want:    at(la, 2027, 1, 4, 8, 0),
			weekday: time.Monday,
		},
		{
			name:    "DST spring forward keeps wall clock",
			cal:     Calendar{Location: la},
			arrived: at(la, 2026, 3, 6, 10, 0), // Friday PST; DST starts Sun Mar 8
			days:    1,
			want:    at(la, 2026, 3, 9, 10, 0), // Monday PDT
			weekday: time.Monday,
		},
		{
			name:    "DST fall back keeps wall clock",
			cal:     Calendar{Location: la},
			arrived: at(la, 2026, 10, 30, 10, 0), // Friday PDT; DST ends Sun Nov 1
			days:    1,
			want:    at(la, 2026, 11, 2, 10, 0), // Monday PST
			weekday: time.Monday,
		},
		{
			name:    "different time zone: UTC Friday is Saturday in Tokyo",
			cal:     Calendar{Location: tokyo},
			arrived: time.Date(2026, 12, 4, 23, 30, 0, 0, time.UTC), // Sat 08:30 JST
			days:    1,
			want:    at(tokyo, 2026, 12, 8, 0, 0),
			weekday: time.Tuesday,
		},
		{
			name:    "same instant in Los Angeles is still Friday",
			cal:     Calendar{Location: la},
			arrived: time.Date(2026, 12, 4, 23, 30, 0, 0, time.UTC), // Fri 15:30 PST
			days:    1,
			want:    at(la, 2026, 12, 7, 15, 30),
			weekday: time.Monday,
		},
		{
			name:    "nil location means UTC",
			cal:     Calendar{},
			arrived: time.Date(2026, 12, 4, 23, 30, 0, 0, time.UTC),
			days:    1,
			want:    time.Date(2026, 12, 7, 23, 30, 0, 0, time.UTC),
			weekday: time.Monday,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.cal.DueAt(tc.arrived, tc.days)
			if !got.Equal(tc.want) {
				t.Errorf("DueAt(%v, %d) = %v, want %v", tc.arrived, tc.days, got, tc.want)
			}
			if got.Weekday() != tc.weekday {
				t.Errorf("DueAt weekday = %v, want %v", got.Weekday(), tc.weekday)
			}
			if tc.cal.Location != nil && got.Location() != tc.cal.Location {
				t.Errorf("DueAt location = %v, want %v", got.Location(), tc.cal.Location)
			}
		})
	}
}

func TestDueAtDSTElapsed(t *testing.T) {
	la := mustLoad(t, "America/Los_Angeles")
	c := Calendar{Location: la}
	arrived := time.Date(2026, 3, 6, 10, 0, 0, 0, la)
	if got := c.DueAt(arrived, 1).Sub(arrived); got != 71*time.Hour {
		t.Errorf("spring forward elapsed = %v, want 71h", got)
	}
	arrived = time.Date(2026, 10, 30, 10, 0, 0, 0, la)
	if got := c.DueAt(arrived, 1).Sub(arrived); got != 73*time.Hour {
		t.Errorf("fall back elapsed = %v, want 73h", got)
	}
}

func TestOverdueDays(t *testing.T) {
	la := mustLoad(t, "America/Los_Angeles")
	at := func(y int, m time.Month, d, hh, mm int) time.Time {
		return time.Date(y, m, d, hh, mm, 0, 0, la)
	}
	christmas := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	plain := Calendar{Location: la}
	holidays := Calendar{Location: la, Holidays: []time.Time{christmas}}

	tests := []struct {
		name string
		cal  Calendar
		due  time.Time
		now  time.Time
		want int
	}{
		{"before due", plain, at(2026, 12, 2, 10, 0), at(2026, 12, 1, 10, 0), 0},
		{"exactly due", plain, at(2026, 12, 2, 10, 0), at(2026, 12, 2, 10, 0), 0},
		{"past due, under a day", plain, at(2026, 12, 2, 10, 0), at(2026, 12, 3, 9, 59), 0},
		{"one whole day", plain, at(2026, 12, 2, 10, 0), at(2026, 12, 3, 10, 0), 1},
		{"two days and a bit", plain, at(2026, 12, 2, 10, 0), at(2026, 12, 4, 17, 0), 2},
		{"Friday due, weekend not counted", plain, at(2026, 12, 4, 10, 0), at(2026, 12, 6, 23, 0), 0},
		{"Friday due, Monday same time", plain, at(2026, 12, 4, 10, 0), at(2026, 12, 7, 10, 0), 1},
		{"Friday due, next Friday", plain, at(2026, 12, 4, 10, 0), at(2026, 12, 11, 10, 0), 5},
		{"holiday not counted", holidays, at(2026, 12, 24, 10, 0), at(2026, 12, 28, 10, 0), 1},
		{"no holiday counts Friday", plain, at(2026, 12, 24, 10, 0), at(2026, 12, 28, 10, 0), 2},
		{"across DST spring forward", plain, at(2026, 3, 6, 10, 0), at(2026, 3, 9, 10, 0), 1},
		{"across DST fall back", plain, at(2026, 10, 30, 10, 0), at(2026, 11, 2, 10, 0), 1},
		{"now in another zone", plain, at(2026, 12, 2, 10, 0), time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC), 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cal.OverdueDays(tc.due, tc.now); got != tc.want {
				t.Errorf("OverdueDays(%v, %v) = %d, want %d", tc.due, tc.now, got, tc.want)
			}
		})
	}
}

func TestDueAtThenOverdue(t *testing.T) {
	la := mustLoad(t, "America/Los_Angeles")
	c := Calendar{Location: la}
	arrived := time.Date(2026, 12, 4, 16, 0, 0, 0, la) // Friday
	due := c.DueAt(arrived, 1)                         // Monday 16:00
	if got := c.OverdueDays(due, due.Add(-time.Minute)); got != 0 {
		t.Errorf("before due: got %d, want 0", got)
	}
	if got := c.OverdueDays(due, time.Date(2026, 12, 9, 16, 0, 0, 0, la)); got != 2 {
		t.Errorf("Wednesday: got %d, want 2", got)
	}
}
