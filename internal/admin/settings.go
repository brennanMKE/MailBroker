package admin

// Settings page: the time zone and holidays that business-day deadlines are
// counted in. The calendar built from these settings is sync.StatusCalendar;
// every change recomputes thread status with sync.RecomputeAllStatus.

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	gosync "sync"
	"time"
	"unicode"

	"github.com/brennanMKE/mailbroker/internal/store"
	"github.com/brennanMKE/mailbroker/internal/sync"
)

func init() {
	registerRoutes(func(a *Admin, rt *Router) {
		rt.Page("GET "+Prefix+"/settings", a.settingsPage)
		rt.Action("POST "+Prefix+"/settings/timezone", a.setTimeZone)
		rt.Action("POST "+Prefix+"/settings/timezone/reset", a.resetTimeZone)
		rt.Action("POST "+Prefix+"/settings/holidays", a.addHoliday)
		rt.Action("POST "+Prefix+"/settings/holidays/remove", a.removeHoliday)
	})
	registerNav(NavItem{Label: "Settings", Path: Prefix + "/settings", Order: 50})
}

const maxHolidayLabel = 80

type settingsData struct {
	TimeZone     string // the effective zone's IANA name
	SystemZone   string // the server's own zone, used while none is set
	UsingDefault bool   // no zone is stored yet
	Zones        []string
	Holidays     []holidayRow
}

type holidayRow struct {
	Date    string
	Weekday string
	Label   string
}

// settingsNotices are the flash messages a redirect after a change can show.
var settingsNotices = map[string]string{
	"timezone": "Time zone saved. Thread deadlines were recomputed.",
	"tzreset":  "Time zone reset to this Mac's own. Thread deadlines were recomputed.",
	"added":    "Holiday saved. Thread deadlines were recomputed.",
	"removed":  "Holiday removed. Thread deadlines were recomputed.",
}

func (a *Admin) settingsPage(w http.ResponseWriter, r *http.Request) {
	a.renderSettings(w, r, http.StatusOK, View{Flash: settingsNotices[r.URL.Query().Get("done")]})
}

func (a *Admin) renderSettings(w http.ResponseWriter, r *http.Request, status int, v View) {
	ctx := r.Context()
	name, err := a.store.TimeZone(ctx)
	if err != nil {
		writeServerError(w, "read time zone", err)
		return
	}
	hs, err := a.store.ListHolidays(ctx)
	if err != nil {
		writeServerError(w, "list holidays", err)
		return
	}
	d := settingsData{TimeZone: name, SystemZone: systemZone(), UsingDefault: name == "", Zones: zoneNames()}
	if d.UsingDefault {
		d.TimeZone = d.SystemZone
	}
	for _, h := range hs {
		row := holidayRow{Date: h.Date, Label: h.Label}
		if t, err := time.Parse(time.DateOnly, h.Date); err == nil {
			row.Weekday = t.Weekday().String()
		}
		d.Holidays = append(d.Holidays, row)
	}
	v.Title = "Settings"
	v.Data = d
	a.render(w, r, status, "settings.html", v)
}

func (a *Admin) setTimeZone(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PostFormValue("timezone"))
	if !validZoneName(name) {
		a.renderSettings(w, r, http.StatusBadRequest, View{Error: "Unknown time zone. Use an IANA name such as America/New_York."})
		return
	}
	if err := a.store.SetTimeZone(r.Context(), name); err != nil {
		writeServerError(w, "set time zone", err)
		return
	}
	a.settingsChanged(w, r, "settings.timezone", map[string]string{"timezone": name}, "timezone")
}

// resetTimeZone removes the saved time zone, so the server's own zone is
// used again, and follows it if the Mac's zone changes later.
func (a *Admin) resetTimeZone(w http.ResponseWriter, r *http.Request) {
	if err := a.store.ClearTimeZone(r.Context()); err != nil {
		writeServerError(w, "clear time zone", err)
		return
	}
	a.settingsChanged(w, r, "settings.timezone.reset", map[string]string{"system": systemZone()}, "tzreset")
}

func (a *Admin) addHoliday(w http.ResponseWriter, r *http.Request) {
	date := strings.TrimSpace(r.PostFormValue("date"))
	label := holidayLabel(r.PostFormValue("label"))
	if _, err := time.Parse(time.DateOnly, date); err != nil {
		a.renderSettings(w, r, http.StatusBadRequest, View{Error: "Enter the holiday as a date (YYYY-MM-DD)."})
		return
	}
	if err := a.store.AddHoliday(r.Context(), store.Holiday{Date: date, Label: label}); err != nil {
		writeServerError(w, "add holiday", err)
		return
	}
	a.settingsChanged(w, r, "settings.holiday.add", map[string]string{"date": date, "label": label}, "added")
}

func (a *Admin) removeHoliday(w http.ResponseWriter, r *http.Request) {
	date := strings.TrimSpace(r.PostFormValue("date"))
	err := a.store.RemoveHoliday(r.Context(), date)
	if errors.Is(err, store.ErrNotFound) {
		a.renderSettings(w, r, http.StatusNotFound, View{Error: "That holiday isn't in the list."})
		return
	}
	if err != nil {
		writeServerError(w, "remove holiday", err)
		return
	}
	a.settingsChanged(w, r, "settings.holiday.remove", map[string]string{"date": date}, "removed")
}

// settingsChanged audits a saved change, recomputes every thread's status
// against the new calendar, and redirects back to the page.
func (a *Admin) settingsChanged(w http.ResponseWriter, r *http.Request, action string, args map[string]string, done string) {
	b, _ := json.Marshal(args)
	a.audit(r, action, string(b))
	if err := sync.RecomputeAllStatus(r.Context(), a.store); err != nil {
		log.Printf("admin: recompute status after %s: %v", action, err)
		a.renderSettings(w, r, http.StatusInternalServerError,
			View{Error: "Saved, but recomputing thread deadlines failed. They will update on the next sync."})
		return
	}
	http.Redirect(w, r, Prefix+"/settings?done="+done, http.StatusSeeOther)
}

func holidayLabel(s string) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > maxHolidayLabel {
		s = string(r[:maxHolidayLabel])
	}
	return s
}

// validZoneName accepts IANA names only: "Local" is the server's zone under
// another name and would silently change meaning if the server moved.
func validZoneName(name string) bool {
	if name == "" || name == "Local" {
		return false
	}
	_, err := time.LoadLocation(name)
	return err == nil
}

// systemZone returns the IANA name of the server's own time zone: $TZ if it
// names one, else the zoneinfo file /etc/localtime links to, else UTC.
func systemZone() string {
	if tz := strings.TrimPrefix(os.Getenv("TZ"), ":"); tz != "" && validZoneName(tz) {
		return tz
	}
	if target, err := os.Readlink("/etc/localtime"); err == nil {
		if _, name, ok := strings.Cut(target, "zoneinfo/"); ok && validZoneName(name) {
			return name
		}
	}
	if name := time.Local.String(); validZoneName(name) {
		return name
	}
	return "UTC"
}

var zoneList struct {
	once  gosync.Once
	names []string
}

// zoneNames lists the IANA zone names in the system zoneinfo database, for
// the time zone field's suggestions. It is empty where there is none.
func zoneNames() []string {
	zoneList.once.Do(func() {
		const root = "/usr/share/zoneinfo"
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			name, err := filepath.Rel(root, p)
			if err != nil || !strings.Contains(name, "/") || !unicode.IsUpper(rune(name[0])) ||
				strings.HasPrefix(name, "Etc/") || strings.HasPrefix(name, "posix/") || strings.HasPrefix(name, "right/") {
				return nil
			}
			zoneList.names = append(zoneList.names, filepath.ToSlash(name))
			return nil
		})
		zoneList.names = append(zoneList.names, "UTC")
		sort.Strings(zoneList.names)
	})
	return zoneList.names
}
