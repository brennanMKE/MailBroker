package admin

import (
	"io/fs"
	"net/http"
	"sort"
	"strings"
)

// Router registers admin routes. Patterns are net/http ServeMux patterns
// with a method and the full path, e.g. "GET /admin/groups" or
// "POST /admin/groups/{id}/members".
//
// Every route needs a login session (login.go) unless it is registered with
// PublicPage or PublicAction, which only the login page and the static
// assets use. The guard middleware's Host, API-key and Origin checks cover
// every route, public or not.
type Router struct {
	a   *Admin
	mux *http.ServeMux
}

// Route is a registered admin route, for tests that walk them all.
type Route struct {
	Pattern string
	Public  bool // served without a session
}

func (rt *Router) handle(pattern string, public bool, h http.Handler) {
	rt.a.routeList = append(rt.a.routeList, Route{Pattern: checkPattern(pattern), Public: public})
	if !public {
		h = rt.a.requireSession(h)
	}
	rt.mux.Handle(pattern, h)
}

// Page registers a GET route that needs a session: without one, a browser
// is sent to the login page and a fetch call gets 401.
func (rt *Router) Page(pattern string, h http.HandlerFunc) { rt.handle(pattern, false, h) }

// Action registers a state-changing route (POST, PUT, DELETE) that needs a
// session and the CSRF token: forms include {{template "csrf" .}}, fetch
// calls send the X-CSRF-Token header. The guard middleware has already
// checked the origin.
func (rt *Router) Action(pattern string, h http.HandlerFunc) {
	rt.handle(pattern, false, rt.a.RequireCSRF(h))
}

// PublicPage registers a GET route served without a session: only the
// login page and the static assets it needs.
func (rt *Router) PublicPage(pattern string, h http.HandlerFunc) { rt.handle(pattern, true, h) }

// PublicAction registers a state-changing route served without a session
// (only the login POST). It still needs the CSRF token.
func (rt *Router) PublicAction(pattern string, h http.HandlerFunc) {
	rt.handle(pattern, true, rt.a.RequireCSRF(h))
}

// Routes lists every registered admin route.
func (a *Admin) Routes() []Route { return append([]Route(nil), a.routeList...) }

func checkPattern(p string) string {
	_, path, _ := strings.Cut(p, " ")
	if path == "" {
		path = p
	}
	if path != Prefix+"/" && path != Prefix+"/{$}" && !strings.HasPrefix(path, Prefix+"/") {
		panic("admin: route " + p + " is outside " + Prefix + "/")
	}
	return p
}

// Feature registration. Each feature file calls registerRoutes (and
// registerNav for a top-level page) from its init function, so features
// developed in parallel don't edit a shared list.

type routeFunc func(a *Admin, rt *Router)

var routeFuncs []routeFunc

func registerRoutes(fn routeFunc) { routeFuncs = append(routeFuncs, fn) }

// NavItem is an entry in the admin navigation bar.
type NavItem struct {
	Label string
	Path  string
	// Order sorts the bar, lowest first. Suggested: Threads 10, Groups 20,
	// Accounts 30, Agent keys 40, Settings 50, Audit log 60.
	Order int
}

var navItems []NavItem

func registerNav(item NavItem) { navItems = append(navItems, item) }

func sortedNav() []NavItem {
	out := append([]NavItem(nil), navItems...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Order < out[j].Order })
	return out
}

func (a *Admin) routes() http.Handler {
	rt := &Router{a: a, mux: http.NewServeMux()}
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(err)
	}
	// The static assets are the embedded CSS, JS and icons, the same for
	// everyone, and the login page needs them.
	rt.PublicPage("GET "+Prefix+"/static/", http.StripPrefix(Prefix+"/static/", http.FileServerFS(sub)).ServeHTTP)
	for _, fn := range routeFuncs {
		fn(a, rt)
	}
	return rt.mux
}
