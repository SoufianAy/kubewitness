// Package policy holds the scoping rules kubewitness applies on top of
// Kubernetes RBAC. Scoping keeps agents focused; it is not a security
// boundary. Use RBAC for that (docs/adr/0004-read-only-and-rbac.md).
package policy

import (
	"fmt"
	"path"
	"strings"
)

// Policy limits which namespaces tools may look at and how much they return.
type Policy struct {
	// Namespaces is a list of glob patterns (path.Match syntax, e.g. "app-*").
	// Empty means every namespace RBAC allows.
	Namespaces []string
	// MaxOutputBytes caps a single tool result.
	MaxOutputBytes int
	// MaxLogLines caps get_pod_logs.
	MaxLogLines int64
}

// Default returns the policy used when nothing is configured.
func Default() Policy {
	return Policy{MaxOutputBytes: 64 << 10, MaxLogLines: 2000}
}

// Validate checks the glob patterns.
func (p Policy) Validate() error {
	for _, pat := range p.Namespaces {
		if _, err := path.Match(pat, ""); err != nil {
			return fmt.Errorf("invalid namespace pattern %q: %w", pat, err)
		}
	}
	return nil
}

// Scoped reports whether a namespace allowlist is configured.
func (p Policy) Scoped() bool { return len(p.Namespaces) > 0 }

// CheckNamespace returns an error an agent can act on if ns is out of scope.
// An empty ns means "all namespaces" and is refused when a scope is set.
func (p Policy) CheckNamespace(ns string) error {
	if !p.Scoped() {
		return nil
	}
	if ns == "" {
		return fmt.Errorf("a namespace is required: kubewitness is scoped to namespaces matching %s", strings.Join(p.Namespaces, ", "))
	}
	for _, pat := range p.Namespaces {
		if ok, _ := path.Match(pat, ns); ok {
			return nil
		}
	}
	return fmt.Errorf("namespace %q is outside the configured scope (%s)", ns, strings.Join(p.Namespaces, ", "))
}

// Truncate shortens s to the output budget and tells the agent how to get
// the rest instead of silently dropping it.
func (p Policy) Truncate(s string) string {
	limit := p.MaxOutputBytes
	if limit <= 0 || len(s) <= limit {
		return s
	}
	cut := s[:limit]
	if i := strings.LastIndexByte(cut, '\n'); i > limit/2 {
		cut = cut[:i]
	}
	return fmt.Sprintf("%s\n\n[kubewitness: output truncated, %d of %d bytes shown. Narrow the query: namespace, labelSelector, limit, tailLines or sinceSeconds.]", cut, len(cut), len(s))
}
