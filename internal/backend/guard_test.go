package backend

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type okTransport struct{ calls atomic.Int32 }

func (t *okTransport) RoundTrip(*http.Request) (*http.Response, error) {
	t.calls.Add(1)
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}}, nil
}

func guard(t *testing.T, kind Kind, base string) (*Guard, *okTransport) {
	t.Helper()
	next := &okTransport{}
	g, err := NewGuard(kind, base, DefaultBudget(), next)
	if err != nil {
		t.Fatal(err)
	}
	return g, next
}

func do(g *Guard, method, rawURL string) error {
	req, _ := http.NewRequestWithContext(context.Background(), method, rawURL, nil)
	resp, err := g.RoundTrip(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	return err
}

const (
	now   = "1766140000"
	hour  = "1766136400"
	month = "1763548000"
)

func TestPrometheusGuard(t *testing.T) {
	g, next := guard(t, Prometheus, "https://prom.example/prometheus/")
	base := "https://prom.example/prometheus"
	allowed := []string{
		"GET " + base + "/api/v1/query?query=up",
		"GET " + base + "/api/v1/query_range?query=up&start=" + hour + "&end=" + now + "&step=15s",
		"GET " + base + "/api/v1/series?match[]=up&limit=100",
		"GET " + base + "/api/v1/labels?limit=10",
		"GET " + base + "/api/v1/label/job/values?limit=10",
		"GET " + base + "/api/v1/alerts",
		"GET " + base + "/api/v1/rules",
		"GET " + base + "/api/v1/metadata",
		"GET " + base + "/api/v1/status/buildinfo",
	}
	for _, c := range allowed {
		m, u, _ := strings.Cut(c, " ")
		if err := do(g, m, u); err != nil {
			t.Errorf("%s: %v", c, err)
		}
	}
	if int(next.calls.Load()) != len(allowed) {
		t.Errorf("backend called %d times, want %d", next.calls.Load(), len(allowed))
	}

	blocked := map[string]string{
		"POST " + base + "/api/v1/admin/tsdb/delete_series?match[]=up":  "not a prometheus query endpoint",
		"POST " + base + "/api/v1/admin/tsdb/snapshot":                  "not a prometheus query endpoint",
		"PUT " + base + "/api/v1/admin/tsdb/clean_tombstones":           "not a prometheus query endpoint",
		"POST " + base + "/-/quit":                                      "not a prometheus query endpoint",
		"POST " + base + "/-/reload":                                    "not a prometheus query endpoint",
		"POST " + base + "/api/v1/write":                                "not a prometheus query endpoint",
		"GET " + base + "/federate?match[]=up":                          "not a prometheus query endpoint",
		"GET " + base + "/api/v1/status/config":                         "not a prometheus query endpoint",
		"DELETE " + base + "/api/v1/query":                              "method not allowed",
		"GET " + base + "/api/v1/query/../admin/tsdb/snapshot":          "non-canonical",
		"GET " + base + "/api/v1//query":                                "non-canonical",
		"GET " + base + "/api/v1/%61dmin/tsdb/snapshot":                 "non-canonical",
		"GET " + base + "/api/v1/query/":                                "non-canonical",
		"GET https://prom.example/api/v1/query?query=up":                "outside the backend's base path",
		"GET https://prom.example/prometheusx/api/v1/query?query=up":    "outside the backend's base path",
		"GET https://evil.example/prometheus/api/v1/query?query=up":     "not the configured",
		"GET http://prom.example/prometheus/api/v1/query?query=up":      "not the configured",
		"GET https://u:p@prom.example/prometheus/api/v1/query?query=up": "credentials",
	}
	for c, want := range blocked {
		m, u, _ := strings.Cut(c, " ")
		err := do(g, m, u)
		if !errors.Is(err, ErrBlocked) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want blocked (%s), got %v", c, want, err)
		}
	}
}

func TestLokiAndTempoGuards(t *testing.T) {
	loki, _ := guard(t, Loki, "http://loki:3100")
	for c, ok := range map[string]bool{
		"GET http://loki:3100/loki/api/v1/query_range?query={app=\"x\"}&start=" + hour + "&end=" + now + "&limit=100": true,
		"GET http://loki:3100/loki/api/v1/labels":                                                          true,
		"POST http://loki:3100/loki/api/v1/push":                                                           false,
		"POST http://loki:3100/loki/api/v1/delete?query={app=\"x\"}":                                       false,
		"GET http://loki:3100/flush":                                                                       false,
		"GET http://loki:3100/config":                                                                      false,
		"GET http://loki:3100/loki/api/v1/tail?query={app=\"x\"}":                                          false,
		"GET http://loki:3100/loki/api/v1/query_range?query=x&start=" + month + "&end=" + now + "&limit=1": false,
	} {
		m, u, _ := strings.Cut(c, " ")
		if err := do(loki, m, u); (err == nil) != ok {
			t.Errorf("loki %s: allowed=%v, err=%v", c, ok, err)
		}
	}
	tempo, _ := guard(t, Tempo, "http://tempo:3200")
	for c, ok := range map[string]bool{
		"GET http://tempo:3200/api/traces/4bf92f3577b34da6a3ce929d0e0e4736":            true,
		"GET http://tempo:3200/api/search?q={}&limit=20&start=" + hour + "&end=" + now: true,
		"GET http://tempo:3200/api/search?q={}":                                        false,
		"GET http://tempo:3200/api/traces/not-hex":                                     false,
		"GET http://tempo:3200/flush":                                                  false,
		"GET http://tempo:3200/shutdown":                                               false,
	} {
		m, u, _ := strings.Cut(c, " ")
		if err := do(tempo, m, u); (err == nil) != ok {
			t.Errorf("tempo %s: allowed=%v, err=%v", c, ok, err)
		}
	}
}

func TestJaegerGuard(t *testing.T) {
	g, _ := guard(t, Jaeger, "http://jaeger:16686")
	iso := func(sec string) string {
		n, _ := strconv.ParseInt(sec, 10, 64)
		return time.Unix(n, 0).UTC().Format(time.RFC3339)
	}
	search := "GET http://jaeger:16686/api/v3/traces?query.service_name=x"
	for c, ok := range map[string]bool{
		"GET http://jaeger:16686/api/v3/traces/4bf92f3577b34da6a3ce929d0e0e4736":                                   true,
		search + "&query.search_depth=20&query.start_time_min=" + iso(hour) + "&query.start_time_max=" + iso(now):  true,
		"GET http://jaeger:16686/api/v3/services":                                                                  true,
		"GET http://jaeger:16686/api/v3/operations?service=checkout":                                               true,
		search + "&query.start_time_min=" + iso(hour) + "&query.start_time_max=" + iso(now):                        false,
		search + "&query.search_depth=500&query.start_time_min=" + iso(hour) + "&query.start_time_max=" + iso(now): false,
		search + "&query.search_depth=20&query.start_time_min=" + iso(month) + "&query.start_time_max=" + iso(now): false,
		search + "&query.search_depth=20":                                                                          false,
		"GET http://jaeger:16686/api/traces/4bf92f3577b34da6a3ce929d0e0e4736":                                      false,
		"GET http://jaeger:16686/api/dependencies?endTs=1&lookback=1":                                              false,
		"POST http://jaeger:16686/api/archive/4bf92f3577b34da6a3ce929d0e0e4736":                                    false,
		"GET http://jaeger:16686/api/v3/traces/abc":                                                                false,
	} {
		m, u, _ := strings.Cut(c, " ")
		if err := do(g, m, u); (err == nil) != ok {
			t.Errorf("jaeger %s: allowed=%v, err=%v", c, ok, err)
		}
	}
}

func TestBudget(t *testing.T) {
	g, _ := guard(t, Prometheus, "http://prom:9090")
	for q, want := range map[string]string{
		"query_range?query=up&start=" + month + "&end=" + now + "&step=1h": "time range",
		"query_range?query=up&start=" + hour + "&end=" + now + "&step=1s":  "points per series exceed",
		"query_range?query=up&start=" + hour + "&end=" + now:               "step: required",
		"query_range?query=up&start=" + now + "&end=" + hour + "&step=1m":  "end must be after start",
		"query_range?query=up&end=" + now + "&step=1m":                     "both start and end",
		"query_range?query=up&start=x&end=" + now + "&step=1m":             "not a timestamp",
		"series?match[]=up":              "a limit parameter is required",
		"series?match[]=up&limit=100000": "exceeds the maximum of 500",
		"labels?limit=-1":                "positive integer",
		"labels?limit=10&start=" + hour:  "both start and end",
	} {
		err := do(g, http.MethodGet, "http://prom:9090/api/v1/"+q)
		if !errors.Is(err, ErrBudget) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want budget error %q, got %v", q, want, err)
		}
	}
	for _, q := range []string{
		"query_range?query=up&start=2026-12-19T10:00:00Z&end=2026-12-19T11:00:00Z&step=1m",
		"query_range?query=up&start=" + hour + "&end=" + now + "&step=60",
		"query_range?query=up&start=" + month + "&end=" + "1764148000" + "&step=1d",
	} {
		if err := do(g, http.MethodGet, "http://prom:9090/api/v1/"+q); err != nil {
			t.Errorf("%s: %v", q, err)
		}
	}
}

func TestPostFormIsCheckedAndForwarded(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		got = r.PostForm.Get("query")
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	g, err := NewGuard(Prometheus, srv.URL, DefaultBudget(), nil)
	if err != nil {
		t.Fatal(err)
	}
	c := g.Client()
	post := func(p, contentType, body string) error {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+p, strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		resp, err := c.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		return err
	}
	const form = "application/x-www-form-urlencoded"
	if err := post("/api/v1/query", form, url.Values{"query": {"sum(rate(x[5m]))"}}.Encode()); err != nil {
		t.Fatal(err)
	}
	if got != "sum(rate(x[5m]))" {
		t.Errorf("backend got query %q", got)
	}
	err = post("/api/v1/query_range", form, url.Values{"query": {"up"}, "start": {month}, "end": {now}, "step": {"1h"}}.Encode())
	if !errors.Is(err, ErrBudget) {
		t.Errorf("budget not applied to the POST body: %v", err)
	}
	if err := post("/api/v1/query", "application/json", `{"query":"up"}`); !errors.Is(err, ErrBlocked) {
		t.Errorf("non-form POST passed: %v", err)
	}
}

func TestNoRedirects(t *testing.T) {
	srv := httptest.NewServer(http.RedirectHandler("https://evil.example/", http.StatusFound))
	defer srv.Close()
	g, err := NewGuard(Prometheus, srv.URL, DefaultBudget(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/api/v1/alerts", nil)
	resp, err := g.Client().Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "redirects are not followed") {
		t.Errorf("redirect followed: %v", err)
	}
}

func TestConcurrencyLimit(t *testing.T) {
	block := make(chan struct{})
	var inFlight, peak atomic.Int32
	slow := roundTripFunc(func(*http.Request) (*http.Response, error) {
		n := inFlight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		<-block
		inFlight.Add(-1)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
	})
	b := DefaultBudget()
	b.MaxConcurrent = 2
	g, err := NewGuard(Prometheus, "http://prom:9090", b, slow)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 3)
	for range 3 {
		go func() { done <- do(g, http.MethodGet, "http://prom:9090/api/v1/alerts") }()
	}
	time.Sleep(50 * time.Millisecond)
	if p := peak.Load(); p != 2 {
		t.Errorf("peak in flight = %d, want 2", p)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://prom:9090/api/v1/alerts", nil)
	resp, err := g.RoundTrip(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrBudget) {
		t.Errorf("waiting request: want budget error, got %v", err)
	}
	close(block)
	for range 3 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNewGuardValidation(t *testing.T) {
	for _, c := range []struct {
		kind Kind
		url  string
	}{
		{"graphite", "http://x"}, {Prometheus, "prom:9090"}, {Prometheus, "ftp://x"},
		{Prometheus, "http://u:p@x"}, {Prometheus, "http://x/?a=b"},
	} {
		if _, err := NewGuard(c.kind, c.url, DefaultBudget(), nil); err == nil {
			t.Errorf("%s %s accepted", c.kind, c.url)
		}
	}
	if _, err := NewGuard(Prometheus, "http://x", Budget{}, nil); err == nil {
		t.Error("empty budget accepted")
	}
}

// Independent oracle: what must never pass, whatever the spelling.
var labelSegment = regexp.MustCompile(`/(label|tag)/[^/]+/values$`)

var dangerous = regexp.MustCompile(`(?i)(admin|/-/|write|push|delete|flush|shutdown|federate|snapshot|config|tail)`)

func FuzzGuard(f *testing.F) {
	for _, s := range []string{
		"/api/v1/query", "/api/v1/admin/tsdb/snapshot", "/api/v1/query/../admin", "/api/v1/%61dmin",
		"/loki/api/v1/push", "/api/v1//write", "/-/quit", "/api/v1/label/a/../../admin/values",
		"#", "/logs-*/_search", "/_bulk", "/logs-*/_delete_by_query", "/api/v3/traces",
	} {
		f.Add("GET", s)
		f.Add("POST", s)
	}
	guards := map[Kind]*Guard{}
	for _, k := range Kinds() {
		g, err := NewGuard(k, "http://backend:1", DefaultBudget(), &okTransport{})
		if err != nil {
			f.Fatal(err)
		}
		guards[k] = g
	}
	f.Fuzz(func(t *testing.T, method, p string) {
		u, err := url.Parse("http://backend:1" + p)
		if err != nil || u.Host != "backend:1" {
			return
		}
		for k, g := range guards {
			req := &http.Request{Method: method, URL: u, Header: http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}}
			if g.check(req) != nil {
				continue
			}
			if method != http.MethodGet && method != http.MethodPost {
				t.Fatalf("%s: method %q passed", k, method)
			}
			// Label and tag names are user data ("config" is a valid label).
			p := u.Path
			if p == "" {
				p = "/" // an empty path is the root, as the guard treats it
			}
			names := labelSegment.ReplaceAllString(p, "/$1/NAME/values")
			if clean := path.Clean(p); dangerous.MatchString(names) || clean != p {
				t.Fatalf("%s: %s %q passed", k, method, p)
			}
		}
	})
}

func TestElasticsearchGuard(t *testing.T) {
	g, _ := guard(t, Elasticsearch, "https://es.example:9200")
	iso := func(sec string) string {
		n, _ := strconv.ParseInt(sec, 10, 64)
		return time.Unix(n, 0).UTC().Format(time.RFC3339)
	}
	rng := `{"range":{"@timestamp":{"gte":"` + iso(hour) + `","lte":"` + iso(now) + `"}}}`
	ok := `{"size":100,"query":{"bool":{"filter":[` + rng + `]}}}`
	for _, c := range []struct {
		method, path, body string
		allowed            bool
		want               string
	}{
		{"GET", "/", "", true, ""},
		{"POST", "/logs-*/_search", ok, true, ""},
		{"POST", "/logs-*,logstash-*/_search", ok, true, ""},
		{"POST", "/logs-*/_search", `{"size":5000,"query":{"bool":{"filter":[` + rng + `]}}}`, false, "size 5000 exceeds"},
		{"POST", "/logs-*/_search", `{"query":{"bool":{"filter":[` + rng + `]}}}`, false, "a size is required"},
		{"POST", "/logs-*/_search", `{"size":10,"query":{"match_all":{}}}`, false, "time range filter"},
		{"POST", "/logs-*/_search", `{"size":10,"query":{"range":{"@timestamp":{"gte":"` + iso(month) + `","lte":"` + iso(now) + `"}}}}`, false, "exceeds the maximum"},
		{"POST", "/logs-*/_search", `{"size":10,"query":{"bool":{"filter":[` + rng + `],"must":[{"script":{"script":"1"}}]}}}`, false, `"script" is not allowed`},
		{"POST", "/logs-*/_search", `{"size":0,"aggs":{"x":{"terms":{"field":"a"}}},"query":` + rng + `}`, false, `"aggs" is not allowed`},
		{"POST", "/logs-*/_search", `{"size":10,"runtime_mappings":{},"query":` + rng + `}`, false, "runtime_mappings"},
		{"POST", "/logs-*/_search?scroll=1m", ok, false, "query parameters"},
		{"GET", "/logs-*/_search", "", false, "method not allowed"},
		{"POST", "/logs-*/_bulk", ok, false, "not a elasticsearch query endpoint"},
		{"POST", "/logs-*/_delete_by_query", ok, false, ""},
		{"POST", "/logs-*/_doc", ok, false, ""},
		{"PUT", "/logs-x", "", false, ""},
		{"DELETE", "/logs-*", "", false, ""},
		{"GET", "/_cat/indices", "", false, ""},
		{"POST", "/_sql", ok, false, ""},
		{"POST", "/_search", ok, false, ""},
		{"POST", "/logs-*/_async_search", ok, false, ""},
		{"POST", "/_security/user/x", ok, false, ""},
	} {
		req, err := http.NewRequestWithContext(context.Background(), c.method, "https://es.example:9200"+c.path, strings.NewReader(c.body))
		if err != nil {
			t.Fatal(err)
		}
		if c.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		err = g.check(req)
		if (err == nil) != c.allowed || (err != nil && c.want != "" && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s %s %s: allowed=%v want %q, err=%v", c.method, c.path, c.body, c.allowed, c.want, err)
		}
	}
	// The body is put back for sending.
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://es.example:9200/logs-*/_search", strings.NewReader(ok))
	req.Header.Set("Content-Type", "application/json")
	if err := g.check(req); err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(req.Body); string(b) != ok {
		t.Errorf("body not restored: %q", b)
	}
}
