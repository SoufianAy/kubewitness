// Package backend holds what every HTTP backend client of kubewitness
// (Prometheus, Loki, Tempo, ...) must go through: a read-only guard that only
// lets documented query endpoints pass, and query budgets that keep a single
// agent request from overloading a backend. See docs/adr/0012-backend-guard-and-query-budgets.md.
package backend

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
)

// ErrBlocked is returned for every request the backend guard refuses. It
// never reaches the backend.
var ErrBlocked = errors.New("blocked by kubewitness backend guard")

// Kind is a backend type with its own API.
type Kind string

// Backend kinds kubewitness knows. Compatible products share a kind:
// Thanos, Mimir and VictoriaMetrics speak the Prometheus query API.
const (
	Prometheus Kind = "prometheus"
	Loki       Kind = "loki"
	Tempo      Kind = "tempo"
	Jaeger     Kind = "jaeger"
	// Elasticsearch covers OpenSearch, which kept the search API.
	Elasticsearch Kind = "elasticsearch"
)

// endpoint is one allowed request: methods and a path pattern relative to
// the backend's base URL.
type endpoint struct {
	methods []string
	path    *regexp.Regexp
}

func ep(pattern string, methods ...string) endpoint {
	return endpoint{methods: methods, path: regexp.MustCompile("^" + pattern + "$")}
}

const label = `[a-zA-Z_][a-zA-Z0-9_.]*`

// allowlists name every endpoint kubewitness may call. Everything else
// (admin, write, delete, snapshot, config, reload, shutdown, push, flush and
// federation) is refused. POST is allowed only where the API accepts queries
// as form bodies.
var allowlists = map[Kind][]endpoint{
	Prometheus: {
		ep(`/api/v1/query`, http.MethodGet, http.MethodPost),
		ep(`/api/v1/query_range`, http.MethodGet, http.MethodPost),
		ep(`/api/v1/query_exemplars`, http.MethodGet, http.MethodPost),
		ep(`/api/v1/series`, http.MethodGet, http.MethodPost),
		ep(`/api/v1/labels`, http.MethodGet, http.MethodPost),
		ep(`/api/v1/label/`+label+`/values`, http.MethodGet),
		ep(`/api/v1/metadata`, http.MethodGet),
		ep(`/api/v1/alerts`, http.MethodGet),
		ep(`/api/v1/rules`, http.MethodGet),
		ep(`/api/v1/status/buildinfo`, http.MethodGet),
	},
	Loki: {
		ep(`/loki/api/v1/query`, http.MethodGet),
		ep(`/loki/api/v1/query_range`, http.MethodGet),
		ep(`/loki/api/v1/labels`, http.MethodGet),
		ep(`/loki/api/v1/label/`+label+`/values`, http.MethodGet),
		ep(`/loki/api/v1/series`, http.MethodGet),
		ep(`/loki/api/v1/index/stats`, http.MethodGet),
		ep(`/loki/api/v1/patterns`, http.MethodGet),
		ep(`/loki/api/v1/status/buildinfo`, http.MethodGet),
	},
	Tempo: {
		ep(`/api/traces/[0-9a-fA-F]{1,32}`, http.MethodGet),
		ep(`/api/v2/traces/[0-9a-fA-F]{1,32}`, http.MethodGet),
		ep(`/api/search`, http.MethodGet),
		ep(`/api/search/tags`, http.MethodGet),
		ep(`/api/v2/search/tags`, http.MethodGet),
		ep(`/api/search/tag/`+label+`/values`, http.MethodGet),
		ep(`/api/v2/search/tag/[a-zA-Z_.:]+/values`, http.MethodGet),
		ep(`/api/status/buildinfo`, http.MethodGet),
	},
	// Jaeger Query's API v3. The older internal API (/api/traces), the
	// dependencies, metrics and archive endpoints stay closed.
	Jaeger: {
		ep(`/api/v3/traces`, http.MethodGet),
		ep(`/api/v3/traces/[0-9a-fA-F]{32}`, http.MethodGet),
		ep(`/api/v3/services`, http.MethodGet),
		ep(`/api/v3/operations`, http.MethodGet),
	},
	// Elasticsearch and OpenSearch: the cluster info and search on index
	// patterns. No _bulk, _doc, _delete_by_query, _update, scroll, PIT,
	// async search, SQL, _cat or _cluster endpoints.
	Elasticsearch: {
		ep(`/`, http.MethodGet),
		ep(`/`+esIndex+`(,`+esIndex+`)*/_search`, http.MethodPost),
	},
}

const esIndex = `[a-z0-9*][a-z0-9*._\-]*`

// Kinds returns the backend kinds the guard knows.
func Kinds() []Kind { return []Kind{Prometheus, Loki, Tempo, Jaeger, Elasticsearch} }

// Guard is an http.RoundTripper that refuses every request that is not an
// allowed query endpoint of one backend, on that backend's host, and checks
// query parameters against the budget. It is the backend counterpart of the
// Kubernetes read-only guard: defense in depth, independent of what the
// backend's credentials allow.
type Guard struct {
	kind   Kind
	base   *url.URL
	budget Budget
	next   http.RoundTripper
	slots  chan struct{} // budget.MaxConcurrent
}

// NewGuard wraps next for a backend at baseURL (which may carry a path
// prefix, e.g. https://monitoring.example/prometheus).
func NewGuard(kind Kind, baseURL string, budget Budget, next http.RoundTripper) (*Guard, error) {
	if _, ok := allowlists[kind]; !ok {
		return nil, fmt.Errorf("unknown backend kind %q", kind)
	}
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("backend URL %q must be an absolute http or https URL", baseURL)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("backend URL %q must not carry credentials, a query or a fragment", baseURL)
	}
	if err := budget.Validate(); err != nil {
		return nil, err
	}
	if next == nil {
		next = http.DefaultTransport
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	return &Guard{kind: kind, base: u, budget: budget, next: next, slots: make(chan struct{}, budget.MaxConcurrent)}, nil
}

// RoundTrip implements http.RoundTripper.
func (g *Guard) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := g.check(req); err != nil {
		return nil, err
	}
	select {
	case g.slots <- struct{}{}:
		defer func() { <-g.slots }()
	case <-req.Context().Done():
		return nil, fmt.Errorf("%w: waited for one of %d concurrent request slots: %w", ErrBudget, cap(g.slots), req.Context().Err())
	}
	return g.next.RoundTrip(req)
}

// Client returns an http.Client that uses the guard and never follows a
// redirect, so a backend cannot send kubewitness elsewhere.
func (g *Guard) Client() *http.Client {
	return &http.Client{
		Transport: g,
		Timeout:   g.budget.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return fmt.Errorf("%w: redirects are not followed", ErrBlocked)
		},
	}
}

func (g *Guard) check(req *http.Request) error {
	u := req.URL
	if u.Scheme != g.base.Scheme || u.Host != g.base.Host {
		return fmt.Errorf("%w: %s %s (not the configured %s backend)", ErrBlocked, req.Method, redactURL(u), g.kind)
	}
	if u.User != nil {
		return fmt.Errorf("%w: credentials in the URL", ErrBlocked)
	}
	p := u.EscapedPath()
	if p == "" {
		p = "/"
	}
	baseRoot := p == "/" && u.Path == "" // the base URL itself, e.g. the Elasticsearch info endpoint
	if (p != u.Path && !baseRoot) || !canonical(p) {
		return fmt.Errorf("%w: %s %q (non-canonical or encoded path)", ErrBlocked, req.Method, p)
	}
	rel, ok := strings.CutPrefix(p, g.base.Path)
	if !ok || (rel != "" && !strings.HasPrefix(rel, "/")) {
		return fmt.Errorf("%w: %s %s (outside the backend's base path)", ErrBlocked, req.Method, p)
	}
	ep := g.match(rel)
	if ep == nil {
		return fmt.Errorf("%w: %s %s (not a %s query endpoint)", ErrBlocked, req.Method, rel, g.kind)
	}
	allowed := false
	for _, m := range ep.methods {
		allowed = allowed || req.Method == m
	}
	if !allowed {
		return fmt.Errorf("%w: %s %s (method not allowed)", ErrBlocked, req.Method, rel)
	}
	if g.kind == Elasticsearch {
		if u.RawQuery != "" {
			return fmt.Errorf("%w: %s %s (query parameters are not allowed)", ErrBlocked, req.Method, rel)
		}
		if req.Method != http.MethodPost {
			return nil
		}
		body, err := readJSON(req)
		if err != nil {
			return err
		}
		return g.budget.checkElastic(body)
	}
	params := u.Query()
	if req.Method == http.MethodPost {
		form, err := readForm(req)
		if err != nil {
			return err
		}
		for k, v := range form {
			params[k] = append(params[k], v...)
		}
	}
	return g.budget.check(g.kind, rel, params)
}

func (g *Guard) match(rel string) *endpoint {
	for i := range allowlists[g.kind] {
		if allowlists[g.kind][i].path.MatchString(rel) {
			return &allowlists[g.kind][i]
		}
	}
	return nil
}

// canonical reports whether p is absolute and clean: no empty, "." or ".."
// segments. A trailing slash is refused too; no allowed endpoint has one.
func canonical(p string) bool {
	return strings.HasPrefix(p, "/") && path.Clean(p) == p
}

func redactURL(u *url.URL) string {
	c := *u
	c.User, c.RawQuery = nil, ""
	return c.String()
}
