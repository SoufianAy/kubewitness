package traces

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/SoufianAy/kubewitness/internal/config"
)

func loadTree(t *testing.T) *Tree {
	t.Helper()
	raw, err := os.ReadFile("testdata/trace.json")
	if err != nil {
		t.Fatal(err)
	}
	spans, err := ParseOTLP(raw)
	if err != nil {
		t.Fatal(err)
	}
	return Build(spans)
}

func TestParseAndAnalyze(t *testing.T) {
	tr := loadTree(t)
	if len(tr.Spans) != 8 || len(tr.Roots) != 1 || tr.Duration() != 1200*time.Millisecond {
		t.Fatalf("spans %d, roots %d, duration %s", len(tr.Spans), len(tr.Roots), tr.Duration())
	}
	charge := tr.Children["0000000000000001"][1]
	if charge.ID != "0000000000000003" || charge.Service != "payments" || !charge.Error || charge.Events[0].Attributes["exception.type"] != "TimeoutError" {
		t.Errorf("base64 IDs or status not parsed: %+v", charge)
	}
	if root := tr.Root(); !root.Error || root.Attributes["http.response.status_code"] != "502" || root.Attributes["k8s.pod.name"] != "frontend-1" || root.Kind != "SERVER" {
		t.Errorf("root: %+v", root)
	}
	var names []string
	for _, s := range tr.CriticalPath() {
		names = append(names, s.Name)
	}
	if got := strings.Join(names, " > "); got != "POST /checkout > charge > POST card-api" {
		t.Errorf("critical path %q", got)
	}
	// charge: 1030ms minus children 130-210 (80ms) and 210-1140 (930ms) = 20ms
	if got := tr.SelfTime(charge); got != 20*time.Millisecond {
		t.Errorf("self time of charge = %s", got)
	}
	if st := tr.ServiceTime(); st["frontend"] != 1200*time.Millisecond-100*time.Millisecond-1030*time.Millisecond+100*time.Millisecond {
		t.Errorf("service time %v", st)
	}
	if errs := tr.Errors(); len(errs) != 2 || errs[0].Name != "charge" {
		t.Errorf("deepest error first: %v", errs)
	}
}

func TestOrphans(t *testing.T) {
	spans := []*Span{{ID: "b", ParentID: "missing", Start: time.Unix(1, 0), End: time.Unix(2, 0)}, {ID: "a", Start: time.Unix(0, 0), End: time.Unix(3, 0)}}
	tr := Build(spans)
	if len(tr.Roots) != 2 || tr.Root().ID != "a" {
		t.Errorf("orphans must become roots after the real root: %+v", tr.Roots)
	}
}

func TestTempoClient(t *testing.T) {
	raw, _ := os.ReadFile("testdata/trace.json")
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path+"?"+r.URL.RawQuery)
		switch r.URL.Path {
		case "/api/v2/traces/abc":
			http.NotFound(w, r)
		case "/api/traces/abc":
			_, _ = w.Write(raw)
		case "/api/search":
			_, _ = w.Write([]byte(`{"traces":[{"traceID":"abc","rootServiceName":"frontend","rootTraceName":"POST /checkout",
				"startTimeUnixNano":"1700000000000000000","durationMs":1200,"spanSets":[{"matched":2,"spans":[]}]}]}`))
		}
	}))
	defer srv.Close()
	c := config.Default().Backends.Tempo
	c.URL = srv.URL
	tempo, err := NewTempo(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	spans, err := tempo.Trace(ctx, "abc")
	if err != nil || len(spans) != 8 {
		t.Fatalf("v1 fallback: %d spans, %v", len(spans), err)
	}
	if _, err := tempo.Trace(ctx, "../admin"); err == nil {
		t.Error("invalid trace ID accepted")
	}
	end := time.Unix(1700000060, 0)
	found, err := tempo.Search(ctx, Query{Raw: `{ status = error }`}, end.Add(-time.Hour), end, 20)
	if err != nil || len(found) != 1 || found[0].Duration != 1200*time.Millisecond || found[0].MatchedSpans != 2 {
		t.Fatalf("search: %+v, %v", found, err)
	}
	if _, err := tempo.Search(ctx, Query{Raw: `{}`}, end.Add(-time.Hour), end, 500); err == nil {
		t.Error("limit above the budget accepted")
	}
	if !strings.Contains(strings.Join(paths, "\n"), "limit=20") {
		t.Errorf("paths: %v", paths)
	}
}

func TestParseJaeger(t *testing.T) {
	raw, err := os.ReadFile("testdata/jaeger.json")
	if err != nil {
		t.Fatal(err)
	}
	spans, err := parseJaegerResults(raw)
	if err != nil {
		t.Fatal(err)
	}
	tree := Build(spans)
	root := tree.Root()
	if root == nil || root.Service != "checkout" || root.Name != "POST /checkout" || !root.Error || root.Kind != "SERVER" ||
		root.TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("root: %+v", root)
	}
	if tree.Duration() != 1200*time.Millisecond {
		t.Errorf("duration %s", tree.Duration())
	}
	errs := tree.Errors()
	if len(errs) != 2 || errs[0].Service != "payments" || errs[0].StatusMsg != "card processor timeout" {
		t.Fatalf("errors: %+v", errs)
	}
	if ev := errs[0].Events; len(ev) != 1 || ev[0].Name != "exception" || ev[0].Attributes["exception.type"] != "TimeoutError" {
		t.Errorf("events: %+v", ev)
	}
	if errs[0].Attributes["k8s.pod.name"] != "payments-7d9f-x2" || root.Attributes["http.response.status_code"] != "502" {
		t.Errorf("attributes: %v / %v", errs[0].Attributes, root.Attributes)
	}
	if cp := tree.CriticalPath(); len(cp) != 2 || cp[1].Name != "charge" {
		t.Errorf("critical path: %v", cp)
	}
}

func TestJaegerClient(t *testing.T) {
	raw, err := os.ReadFile("testdata/jaeger.json")
	if err != nil {
		t.Fatal(err)
	}
	var params url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/services":
			_, _ = w.Write([]byte(`{"services":["checkout","payments"]}`))
		case "/api/v3/traces":
			params = r.URL.Query()
			if params.Get("query.service_name") == "none" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"httpCode":404,"message":"No traces found"}}`))
				return
			}
			_, _ = w.Write(raw)
		case "/api/v3/traces/4bf92f3577b34da6a3ce929d0e0e4736", "/api/v3/traces/00000000000000000000000000000abc":
			_, _ = w.Write(raw)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := config.Default().Backends.Jaeger
	c.URL = srv.URL
	j, err := NewJaeger(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if v, err := j.BuildInfo(ctx); err != nil || v != "(2 services)" {
		t.Errorf("build info %q, %v", v, err)
	}
	end := time.Unix(1700000060, 0)
	found, err := j.Search(ctx, Query{Service: "payments", ErrorsOnly: true, MinDuration: time.Second}, end.Add(-time.Hour), end, 20)
	if err != nil || len(found) != 1 {
		t.Fatalf("search: %+v, %v", found, err)
	}
	s := found[0]
	if s.RootService != "checkout" || s.RootName != "POST /checkout" || s.Duration != 1200*time.Millisecond || s.MatchedSpans != 1 || s.Errors != 1 {
		t.Errorf("summary: %+v", s)
	}
	if params.Get("query.attributes") != `{"error":"true"}` || params.Get("query.duration_min") != "1s" ||
		params.Get("query.search_depth") != "20" || params.Get("query.start_time_min") != "2023-11-14T21:14:20Z" {
		t.Errorf("params: %v", params)
	}
	if found, err := j.Search(ctx, Query{Service: "none"}, end.Add(-time.Hour), end, 20); err != nil || len(found) != 0 {
		t.Errorf("empty search: %v, %v", found, err)
	}
	if _, err := j.Trace(ctx, "abc"); err != nil {
		t.Errorf("short trace ID not padded: %v", err)
	}
	if _, err := j.Search(ctx, Query{Raw: "{}"}, end.Add(-time.Hour), end, 20); err == nil {
		t.Error("raw query accepted")
	}
	spans, err := j.Trace(ctx, "4BF92F3577B34DA6A3CE929D0E0E4736")
	if err != nil || len(spans) != 3 {
		t.Fatalf("trace: %d spans, %v", len(spans), err)
	}
	if _, err := j.Search(ctx, Query{Service: "x"}, end.Add(-30*24*time.Hour), end, 20); err == nil {
		t.Error("range above the budget accepted")
	}
}
