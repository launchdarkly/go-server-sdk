package sharedtest

import (
	"net/http"
	"strings"
)

// RedirectTo returns a wrapper that redirects each request to the same path and query under
// prefix. The wrapped handler serves the redirected request, with prefix removed from the path.
func RedirectTo(prefix string) func(http.Handler) http.Handler {
	return func(h http.Handler) http.Handler {
		stripped := http.StripPrefix(prefix, h)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, prefix+"/") {
				stripped.ServeHTTP(w, r)
				return
			}
			target := *r.URL
			target.Path = prefix + r.URL.Path
			//nolint:gosec // test helper: the target is a path on the same test server
			http.Redirect(w, r, target.RequestURI(), http.StatusTemporaryRedirect)
		})
	}
}
