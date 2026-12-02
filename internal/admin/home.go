package admin

import "net/http"

// The home page: links to every section.

func init() {
	registerRoutes(func(a *Admin, rt *Router) {
		rt.Page("GET "+Prefix+"/{$}", a.home)
	})
}

func (a *Admin) home(w http.ResponseWriter, r *http.Request) {
	a.render(w, r, http.StatusOK, "home.html", View{Title: "MailBroker"})
}
