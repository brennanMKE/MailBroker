package admin

import "net/url"

// postForm posts a urlencoded form with the session's CSRF token added,
// unless the form already carries a "csrf" key (even an empty one, which
// tests use to exercise CSRF rejection).
func (b *browser) postForm(path string, form url.Values) resp {
	b.e.t.Helper()
	if form == nil {
		form = url.Values{}
	}
	if _, ok := form["csrf"]; !ok {
		form.Set("csrf", b.csrf)
	}
	return b.do("POST", path, []byte(form.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
}
