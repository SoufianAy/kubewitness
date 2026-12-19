package kube

import (
	"errors"
	"fmt"
	"net/http"
	pathpkg "path"
	"strings"
)

// ErrBlocked is returned for every request the read-only guard refuses.
// It never reaches the API server.
var ErrBlocked = errors.New("blocked by kubewitness read-only guard")

// allowedPosts are the only non-GET requests kubewitness may send. They ask
// the API server about the caller's own identity and permissions and change
// nothing in the cluster.
var allowedPosts = map[string]bool{
	"/apis/authentication.k8s.io/v1/selfsubjectreviews":      true,
	"/apis/authorization.k8s.io/v1/selfsubjectaccessreviews": true,
	"/apis/authorization.k8s.io/v1/selfsubjectrulesreviews":  true,
}

// streamingSubresources open interactive or proxied channels into workloads.
// Some of them use GET with a protocol upgrade, so the verb alone is not enough.
var streamingSubresources = map[string]bool{
	"exec":        true,
	"attach":      true,
	"portforward": true,
	"proxy":       true,
}

// readOnlyGuard is an http.RoundTripper that sits between client-go and the
// API server. It is defense in depth: Kubernetes RBAC stays the authority,
// but even a token with write rights cannot be used to change anything
// through kubewitness. See docs/adr/0004-read-only-and-rbac.md.
type readOnlyGuard struct {
	next http.RoundTripper
}

// WrapReadOnly returns a transport wrapper for rest.Config.Wrap.
func WrapReadOnly(rt http.RoundTripper) http.RoundTripper {
	return &readOnlyGuard{next: rt}
}

func (g *readOnlyGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := checkRequest(req.Method, req.URL.Path); err != nil {
		return nil, err
	}
	return g.next.RoundTrip(req)
}

// checkRequest decides whether a request may pass. It is a pure function so it
// can be tested exhaustively.
func checkRequest(method, path string) error {
	// Paths like /api/v1//secrets or /pods/../secrets could be resolved
	// differently by the API server than by the checks below. client-go never
	// sends them (object names cannot contain "/", "." or ".."), so they are
	// refused instead of interpreted.
	if !canonical(path) {
		return fmt.Errorf("%w: %s %q (non-canonical path)", ErrBlocked, method, path)
	}
	core, rest := resourcePath(path)

	if len(rest) > 0 && rest[0] == "proxy" { // legacy /api/v1/proxy/...
		return fmt.Errorf("%w: %s %s (proxy)", ErrBlocked, method, path)
	}
	if len(rest) >= 3 && streamingSubresources[rest[2]] {
		return fmt.Errorf("%w: %s %s (streaming or proxy subresource)", ErrBlocked, method, path)
	}
	if core && len(rest) > 0 && rest[0] == "secrets" {
		return fmt.Errorf("%w: %s %s (secrets are never read)", ErrBlocked, method, path)
	}

	switch method {
	case http.MethodGet, http.MethodHead:
		return nil
	case http.MethodPost:
		if allowedPosts[strings.TrimSuffix(path, "/")] {
			return nil
		}
	}
	return fmt.Errorf("%w: %s %s (mutating request)", ErrBlocked, method, path)
}

// resourcePath splits an API path into whether it belongs to the core group
// and the segments after the group/version and an optional namespaces/<ns>
// prefix, i.e. [resource, name, subresource...].
func resourcePath(path string) (core bool, rest []string) {
	seg := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case len(seg) >= 2 && seg[0] == "api":
		core, rest = true, seg[2:]
	case len(seg) >= 3 && seg[0] == "apis":
		rest = seg[3:]
	default:
		return false, nil
	}
	if len(rest) >= 3 && rest[0] == "namespaces" {
		rest = rest[2:]
	}
	return core, rest
}

// canonical reports whether p is an absolute, clean path: no empty, "." or
// ".." segments. A single trailing slash is tolerated.
func canonical(p string) bool {
	if !strings.HasPrefix(p, "/") {
		return false
	}
	trimmed := p
	if len(p) > 1 {
		trimmed = strings.TrimSuffix(p, "/")
	}
	return pathpkg.Clean(trimmed) == trimmed
}
