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
type Router struct {
	a   *Admin
	mux *http.ServeMux
}

// Page registers a GET route: a page, a static asset or the OAuth callback.
// There is no login; the guard middleware's Host check covers every route.
func (rt *Router) Page(pattern string, h http.HandlerFunc) {
	rt.mux.Handle(checkPattern(pattern), h)
}

// Action registers a state-changing route (POST, PUT, DELETE). It requires
// the CSRF token: forms include {{template "csrf" .}}, fetch calls send the
// X-CSRF-Token header. The guard middleware has already checked the origin.
func (rt *Router) Action(pattern string, h http.HandlerFunc) {
	rt.mux.Handle(checkPattern(pattern), rt.a.RequireCSRF(h))
}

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
	rt.Page("GET "+Prefix+"/static/", http.StripPrefix(Prefix+"/static/", http.FileServerFS(sub)).ServeHTTP)
	for _, fn := range routeFuncs {
		fn(a, rt)
	}
	return rt.mux
}
