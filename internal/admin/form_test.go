package admin

import "net/url"

// postForm posts a urlencoded form with the session's CSRF token added,
// unless the form already carries a "csrf" key (even an empty one, which
// tests use to exercise CSRF rejection).
func (b *browser) postForm(path string, form url.Values) resp {
	b.e.t.Helper()
	form = cloneValues(form) // never mutate the caller's values
	if _, ok := form["csrf"]; !ok {
		form.Set("csrf", b.csrf)
	}
	return b.do("POST", path, []byte(form.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
}

func cloneValues(v url.Values) url.Values {
	out := url.Values{}
	for k, vs := range v {
		out[k] = append([]string(nil), vs...)
	}
	return out
}
