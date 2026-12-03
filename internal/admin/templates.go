package admin

import (
	"bytes"
	"embed"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"path"
	"strings"
	"time"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// View is the data every page template gets. Page-specific data goes in Data.
type View struct {
	Title  string
	Nav    []NavItem
	Active string // path of the current page, to highlight its nav entry
	CSRF   string // the token for forms ({{template "csrf" .}}) and fetch calls
	Flash  string // a one-line notice shown above the content
	Error  string // a one-line error shown above the content
	// LoggedIn shows the nav and the Log out button. render sets it.
	LoggedIn bool
	Data     any
}

type pageSet struct {
	pages map[string]*template.Template
}

var templateFuncs = template.FuncMap{
	"add": func(a, b int) int { return a + b },
	"fmtTime": func(t any) string {
		switch v := t.(type) {
		case time.Time:
			if v.IsZero() {
				return ""
			}
			return v.Local().Format("2006-01-02 15:04")
		case *time.Time:
			if v == nil || v.IsZero() {
				return ""
			}
			return v.Local().Format("2006-01-02 15:04")
		}
		return fmt.Sprint(t)
	},
}

// parsePages parses each page file in templates/ together with layout.html
// and the shared _*.html partials.
func parsePages() (*pageSet, error) {
	names, err := fs.Glob(templateFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	shared := []string{"templates/layout.html"}
	var pages []string
	for _, n := range names {
		base := path.Base(n)
		switch {
		case base == "layout.html":
		case strings.HasPrefix(base, "_"):
			shared = append(shared, n)
		default:
			pages = append(pages, n)
		}
	}
	ps := &pageSet{pages: map[string]*template.Template{}}
	for _, p := range pages {
		t, err := template.New(path.Base(p)).Funcs(templateFuncs).ParseFS(templateFS, append(shared, p)...)
		if err != nil {
			return nil, fmt.Errorf("admin: parse %s: %w", p, err)
		}
		ps.pages[path.Base(p)] = t
	}
	return ps, nil
}

// render writes page (a file name in templates/, e.g. "groups.html") inside
// the layout, with the nav and CSRF token filled in.
func (a *Admin) render(w http.ResponseWriter, r *http.Request, status int, page string, v View) {
	t, ok := a.pages.pages[page]
	if !ok {
		http.Error(w, "unknown page "+page, http.StatusInternalServerError)
		return
	}
	v.CSRF = a.csrf
	v.LoggedIn = a.hasSession(r)
	if v.LoggedIn {
		v.Nav = sortedNav()
	}
	if v.Active == "" {
		v.Active = r.URL.Path
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout", v); err != nil {
		log.Printf("admin: render %s: %v", page, err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	buf.WriteTo(w)
}
