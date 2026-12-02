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

// Public registers a route that needs no session (sign-in, setup, assets).
// Most features never need it.
func (rt *Router) Public(pattern string, h http.HandlerFunc) {
	rt.mux.Handle(checkPattern(pattern), h)
}

// Page registers a signed-in route. Use it for GET pages; signed-out
// visitors are redirected to the sign-in page.
func (rt *Router) Page(pattern string, h http.HandlerFunc) {
	rt.mux.Handle(checkPattern(pattern), rt.a.RequireSession(h))
}

// Action registers a signed-in, state-changing route (POST, PUT, DELETE).
// It requires the session and its CSRF token: forms include
// {{template "csrf" .}}, fetch calls send the X-CSRF-Token header.
func (rt *Router) Action(pattern string, h http.HandlerFunc) {
	rt.mux.Handle(checkPattern(pattern), rt.a.RequireSession(rt.a.RequireCSRF(h)))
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
	// Accounts 30, Agent keys 40, Settings 50, Audit log 60, Passkeys 90.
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
	rt.Public("GET "+Prefix+"/static/", http.StripPrefix(Prefix+"/static/", http.FileServerFS(sub)).ServeHTTP)
	for _, fn := range routeFuncs {
		fn(a, rt)
	}
	return rt.mux
}
