package admin

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/brennanMKE/mailbroker/internal/store"
	mbsync "github.com/brennanMKE/mailbroker/internal/sync"
)

// postForm sends a url-encoded form with the remembered CSRF token, like the
// settings page's forms.
// needsReplyThread stores a member's message to the account owner, so the
// thread needs a reply with a one-business-day deadline.
func needsReplyThread(t *testing.T, st *store.Store, arrived time.Time) (threadID, groupID int64) {
	t.Helper()
	ctx := context.Background()
	acct, err := st.CreateAccount(ctx, "me@example.com")
	if err != nil {
		t.Fatal(err)
	}
	g, err := st.CreateGroup(ctx, store.Group{Name: "Boat", StartDate: "2026-09-01", DeadlineBusinessDays: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddMember(ctx, g.ID, store.MemberDomain, "boat.example"); err != nil {
		t.Fatal(err)
	}
	th, err := st.UpsertThread(ctx, acct.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddThreadToGroup(ctx, th, g.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertMessage(ctx, store.Message{
		AccountID: acct.ID, SourceID: "m1", ThreadID: th, From: "ann@boat.example", To: "me@example.com",
		Subject: "Hull", InternalDate: arrived, Labels: []string{"INBOX"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := mbsync.RecomputeStatus(ctx, st, []int64{th}); err != nil {
		t.Fatal(err)
	}
	return th, g.ID
}

func dueAt(t *testing.T, st *store.Store, threadID, groupID int64) time.Time {
	t.Helper()
	ts, err := st.GetThreadStatus(context.Background(), threadID, groupID)
	if err != nil {
		t.Fatal(err)
	}
	if ts.Status != store.StatusNeedsReply || ts.DueAt == nil {
		t.Fatalf("thread status = %s, due %v; want needs_reply with a due time", ts.Status, ts.DueAt)
	}
	return *ts.DueAt
}

func TestSettingsWritesRequireOrigin(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	wantStatus(t, "settings page", b.get("/admin/settings"), http.StatusOK)
	for _, p := range []string{"/admin/settings/timezone", "/admin/settings/holidays", "/admin/settings/holidays/remove"} {
		body := url.Values{"timezone": {"Asia/Tokyo"}, "date": {"2026-12-25"}, "csrf": {b.csrf}}.Encode()
		r := b.do("POST", p, []byte(body), map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": "http://evil.example"})
		wantStatus(t, "cross-origin POST "+p, r, http.StatusForbidden)
	}
	if tz, _ := e.store.TimeZone(context.Background()); tz != "" {
		t.Fatalf("time zone changed to %q by a cross-origin request", tz)
	}
}

func TestSettingsWritesRequireCSRF(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	b.get("/admin/settings")
	for _, tc := range []struct {
		path string
		form url.Values
	}{
		{"/admin/settings/timezone", url.Values{"timezone": {"Asia/Tokyo"}}},
		{"/admin/settings/holidays", url.Values{"date": {"2026-12-25"}}},
		{"/admin/settings/holidays/remove", url.Values{"date": {"2026-12-25"}}},
	} {
		tc.form.Set("csrf", "wrong")
		wantStatus(t, tc.path+" with wrong CSRF", b.postForm(tc.path, tc.form), http.StatusForbidden)
	}
	if tz, _ := e.store.TimeZone(context.Background()); tz != "" {
		t.Fatalf("time zone changed to %q without CSRF", tz)
	}
	if hs, _ := e.store.ListHolidays(context.Background()); len(hs) != 0 {
		t.Fatalf("holidays changed without CSRF: %+v", hs)
	}
}

func TestSettingsPageShowsSystemZoneByDefault(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	r := b.get("/admin/settings")
	wantStatus(t, "settings page", r, http.StatusOK)
	sys := systemZone()
	if !validZoneName(sys) {
		t.Fatalf("systemZone() = %q, not an IANA name", sys)
	}
	body := string(r.body)
	for _, want := range []string{`name="timezone" value="` + sys + `"`, "this Mac's own zone (" + sys + ")",
		`action="/admin/settings/holidays"`, `name="csrf"`, `href="/admin/settings" class="active"`} {
		if !strings.Contains(body, want) {
			t.Errorf("settings page lacks %q", want)
		}
	}
	if regexp.MustCompile(`<script>|style="`).MatchString(body) {
		t.Error("settings page has an inline script or style")
	}
}

func TestSettingsTimeZone(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	ctx := context.Background()
	b.get("/admin/settings")

	for _, bad := range []string{"", "Local", "Mars/Olympus", "../etc"} {
		r := b.postForm("/admin/settings/timezone", url.Values{"timezone": {bad}})
		wantStatus(t, "bad zone "+bad, r, http.StatusBadRequest)
		if !strings.Contains(string(r.body), "Unknown time zone") {
			t.Errorf("bad zone %q: no error shown", bad)
		}
	}
	if tz, _ := e.store.TimeZone(ctx); tz != "" {
		t.Fatalf("a bad zone was stored: %q", tz)
	}

	wantRedirect(t, "set zone", b.postForm("/admin/settings/timezone", url.Values{"timezone": {" Asia/Tokyo "}}),
		"/admin/settings?done=timezone")
	if tz, _ := e.store.TimeZone(ctx); tz != "Asia/Tokyo" {
		t.Fatalf("stored zone = %q, want Asia/Tokyo", tz)
	}
	cal, err := mbsync.StatusCalendar(ctx, e.store)
	if err != nil || cal.Location.String() != "Asia/Tokyo" {
		t.Fatalf("StatusCalendar = %v, %v; want Asia/Tokyo", cal.Location, err)
	}
	page := string(b.get("/admin/settings?done=timezone").body)
	if !strings.Contains(page, `value="Asia/Tokyo"`) || !strings.Contains(page, "Time zone saved") ||
		strings.Contains(page, "data-tz-default") || !strings.Contains(page, `action="/admin/settings/timezone/reset"`) {
		t.Fatalf("settings page after save: %s", page)
	}
	if entries, _ := e.store.ListAudit(ctx, 0, 10); len(entries) == 0 || entries[0].Action != "settings.timezone" ||
		!strings.Contains(entries[0].Args, "Asia/Tokyo") {
		t.Fatalf("audit = %+v, want settings.timezone first", entries)
	}
}

func TestSettingsTimeZoneReset(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	ctx := context.Background()
	if err := e.store.SetTimeZone(ctx, "Asia/Tokyo"); err != nil {
		t.Fatal(err)
	}
	b.get("/admin/settings")
	wantStatus(t, "reset without CSRF",
		b.postForm("/admin/settings/timezone/reset", url.Values{"csrf": {"wrong"}}), http.StatusForbidden)
	wantRedirect(t, "reset zone", b.postForm("/admin/settings/timezone/reset", url.Values{}),
		"/admin/settings?done=tzreset")
	if tz, _ := e.store.TimeZone(ctx); tz != "" {
		t.Fatalf("stored zone after reset = %q, want none", tz)
	}
	page := string(b.get("/admin/settings?done=tzreset").body)
	for _, want := range []string{"data-tz-default", "Time zone reset", `value="` + systemZone() + `"`} {
		if !strings.Contains(page, want) {
			t.Errorf("settings page after reset lacks %q", want)
		}
	}
	if strings.Contains(page, `action="/admin/settings/timezone/reset"`) {
		t.Error("reset button shown while no zone is saved")
	}
	if entries, _ := e.store.ListAudit(ctx, 0, 1); len(entries) == 0 || entries[0].Action != "settings.timezone.reset" {
		t.Fatalf("audit = %+v, want settings.timezone.reset first", entries)
	}
}

func TestSettingsHolidays(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	ctx := context.Background()
	b.get("/admin/settings")

	for _, bad := range []string{"", "2026-13-01", "12/25/2026", "2026-12-25T00:00"} {
		r := b.postForm("/admin/settings/holidays", url.Values{"date": {bad}})
		wantStatus(t, "bad date "+bad, r, http.StatusBadRequest)
	}

	wantRedirect(t, "add", b.postForm("/admin/settings/holidays", url.Values{"date": {"2026-12-25"}, "label": {"  Christmas <Day>  "}}),
		"/admin/settings?done=added")
	wantRedirect(t, "add unlabelled", b.postForm("/admin/settings/holidays", url.Values{"date": {"2026-01-01"}}),
		"/admin/settings?done=added")
	long := strings.Repeat("é", 200)
	wantRedirect(t, "relabel", b.postForm("/admin/settings/holidays", url.Values{"date": {"2026-01-01"}, "label": {long}}),
		"/admin/settings?done=added")

	hs, err := e.store.ListHolidays(ctx)
	if err != nil || len(hs) != 2 || hs[0].Date != "2026-01-01" || len([]rune(hs[0].Label)) != maxHolidayLabel ||
		hs[1] != (store.Holiday{Date: "2026-12-25", Label: "Christmas <Day>"}) {
		t.Fatalf("holidays = %+v, %v", hs, err)
	}
	page := string(b.get("/admin/settings").body)
	for _, want := range []string{"2026-12-25", "Friday", "Christmas &lt;Day&gt;", `name="date" value="2026-12-25"`} {
		if !strings.Contains(page, want) {
			t.Errorf("settings page lacks %q", want)
		}
	}

	// The calendar from settings has the holiday on its own date, whatever the zone.
	if err := e.store.SetTimeZone(ctx, "Pacific/Kiritimati"); err != nil {
		t.Fatal(err)
	}
	cal, err := mbsync.StatusCalendar(ctx, e.store)
	if err != nil {
		t.Fatal(err)
	}
	var dates []string
	for _, h := range cal.Holidays {
		dates = append(dates, h.Format(time.DateOnly))
	}
	if strings.Join(dates, ",") != "2026-01-01,2026-12-25" {
		t.Fatalf("calendar holidays = %v", dates)
	}

	wantRedirect(t, "remove", b.postForm("/admin/settings/holidays/remove", url.Values{"date": {"2026-12-25"}}),
		"/admin/settings?done=removed")
	wantStatus(t, "remove again", b.postForm("/admin/settings/holidays/remove", url.Values{"date": {"2026-12-25"}}),
		http.StatusNotFound)
	if hs, _ := e.store.ListHolidays(ctx); len(hs) != 1 || hs[0].Date != "2026-01-01" {
		t.Fatalf("holidays after remove = %+v", hs)
	}
	if page := string(b.get("/admin/settings?done=removed").body); !strings.Contains(page, "Holiday removed") ||
		strings.Contains(page, "2026-12-25") {
		t.Fatalf("settings page after remove: %s", page)
	}
}

// Changing the time zone or holidays recomputes existing thread deadlines.
func TestSettingsChangesRecomputeStatus(t *testing.T) {
	e := newEnv(t)
	b := e.open()
	ctx := context.Background()
	if err := e.store.SetTimeZone(ctx, "America/Los_Angeles"); err != nil {
		t.Fatal(err)
	}
	la, _ := time.LoadLocation("America/Los_Angeles")
	tokyo, _ := time.LoadLocation("Asia/Tokyo")
	// Thursday 10:00 in Los Angeles, which is already Friday 03:00 in Tokyo.
	arrived := time.Date(2026, 12, 24, 10, 0, 0, 0, la)
	th, g := needsReplyThread(t, e.store, arrived)
	if got, want := dueAt(t, e.store, th, g), time.Date(2026, 12, 25, 10, 0, 0, 0, la); !got.Equal(want) {
		t.Fatalf("initial due = %v, want %v", got, want)
	}
	b.get("/admin/settings")

	// Christmas becomes a holiday: due moves to Monday.
	wantRedirect(t, "add holiday", b.postForm("/admin/settings/holidays", url.Values{"date": {"2026-12-25"}}),
		"/admin/settings?done=added")
	if got, want := dueAt(t, e.store, th, g), time.Date(2026, 12, 28, 10, 0, 0, 0, la); !got.Equal(want) {
		t.Fatalf("due after holiday = %v, want %v", got, want)
	}

	// In Tokyo it arrived on the holiday, so counting starts Monday 00:00 there.
	wantRedirect(t, "set zone", b.postForm("/admin/settings/timezone", url.Values{"timezone": {"Asia/Tokyo"}}),
		"/admin/settings?done=timezone")
	if got, want := dueAt(t, e.store, th, g), time.Date(2026, 12, 29, 0, 0, 0, 0, tokyo); !got.Equal(want) {
		t.Fatalf("due after zone change = %v, want %v", got, want)
	}

	// Removing the holiday: Friday 03:00 Tokyo plus one business day.
	wantRedirect(t, "remove holiday", b.postForm("/admin/settings/holidays/remove", url.Values{"date": {"2026-12-25"}}),
		"/admin/settings?done=removed")
	if got, want := dueAt(t, e.store, th, g), time.Date(2026, 12, 28, 3, 0, 0, 0, tokyo); !got.Equal(want) {
		t.Fatalf("due after removing holiday = %v, want %v", got, want)
	}
}

func TestZoneNames(t *testing.T) {
	names := zoneNames()
	has := map[string]bool{}
	for _, n := range names {
		has[n] = true
	}
	if !has["UTC"] {
		t.Fatal("zone suggestions lack UTC")
	}
	// Where the system has a zoneinfo database, real zones are suggested.
	if len(names) > 1 && !has["America/New_York"] {
		t.Fatalf("zone suggestions lack America/New_York: %d names", len(names))
	}
	for _, n := range names {
		if strings.HasPrefix(n, "posix/") || strings.HasPrefix(n, "right/") || strings.HasPrefix(n, "Etc/") {
			t.Fatalf("zone suggestions include %q", n)
		}
	}
}
