package kube

import (
	"net/http"
	"path"
	"regexp"
	"testing"
)

// Independent oracles for the guard's promises, written as patterns over the
// canonical path rather than with the guard's own parsing.
var (
	secretsPath   = regexp.MustCompile(`^/api/v1/(namespaces/[^/]+/)?secrets(/|$)`)
	streamingPath = regexp.MustCompile(`^/api/v1/namespaces/[^/]+/pods/[^/]+/(exec|attach|portforward)(/|$)`)
	proxyPath     = regexp.MustCompile(`^/api/v1/(proxy(/|$)|(namespaces/[^/]+/)?(services|pods)/[^/]+/proxy(/|$)|nodes/[^/]+/proxy(/|$))`)
)

// FuzzCheckRequest checks the guard's guarantees for arbitrary methods and
// paths: only reads and the self-review POSTs pass, and nothing that
// resolves to Secrets, exec/attach/port-forward or a proxy passes, however
// the path is spelled.
func FuzzCheckRequest(f *testing.F) {
	seeds := []struct{ method, path string }{
		{"GET", "/api/v1/namespaces/default/pods"},
		{"GET", "/api/v1/namespaces/default/secrets/db"},
		{"GET", "/api/v1//namespaces/default/secrets"},
		{"GET", "/api/v1/namespaces/default/pods/../secrets"},
		{"GET", "/api/v1/namespaces/default/pods/web/./exec"},
		{"GET", "/api/v1/nodes/n1/proxy/metrics"},
		{"GET", "/api/v1/proxy/namespaces/default/pods/web"},
		{"POST", "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews"},
		{"POST", "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews/../../../api/v1/namespaces/default/pods"},
		{"DELETE", "/api/v1/namespaces/default/pods/web"},
		{"get", "/api/v1/pods"},
	}
	for _, s := range seeds {
		f.Add(s.method, s.path)
	}
	f.Fuzz(func(t *testing.T, method, p string) {
		if checkRequest(method, p) != nil {
			return // refusing is always safe
		}
		switch method {
		case http.MethodGet, http.MethodHead:
		case http.MethodPost:
			if !allowedPosts[path.Clean(p)] {
				t.Fatalf("POST %q passed but is not a self-review", p)
			}
		default:
			t.Fatalf("method %q passed", method)
		}
		clean := path.Clean("/" + p)
		for _, re := range []*regexp.Regexp{secretsPath, streamingPath, proxyPath} {
			if re.MatchString(clean) {
				t.Fatalf("%s %q passed although it resolves to %q", method, p, clean)
			}
		}
	})
}
