package tools_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/SoufianAy/kubewitness/internal/config"
	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/tools"
	"github.com/SoufianAy/kubewitness/internal/traces"
)

func fakeTempo(t *testing.T) (*traces.Tempo, *[]string) {
	t.Helper()
	raw, err := os.ReadFile("../traces/testdata/trace.json")
	if err != nil {
		t.Fatal(err)
	}
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/status/buildinfo":
			_, _ = w.Write([]byte(`{"version":"2.9.0"}`))
		case strings.HasPrefix(r.URL.Path, "/api/v2/traces/"):
			_, _ = w.Write(raw)
		case r.URL.Path == "/api/search":
			queries = append(queries, r.URL.Query().Get("q"))
			_, _ = w.Write([]byte(`{"traces":[
				{"traceID":"aaa","rootServiceName":"frontend","rootTraceName":"GET /","startTimeUnixNano":"` + nanosAgo(120) + `","durationMs":40},
				{"traceID":"bbb","rootServiceName":"frontend","rootTraceName":"POST /checkout","startTimeUnixNano":"` + nanosAgo(60) + `","durationMs":1200,
				 "spanSets":[{"matched":2,"spans":[]}]}]}`))
		}
	}))
	t.Cleanup(srv.Close)
	c := config.Default().Backends.Tempo
	c.URL = srv.URL
	tempo, err := traces.NewTempo(c)
	if err != nil {
		t.Fatal(err)
	}
	return tempo, &queries
}

func nanosAgo(sec int64) string {
	return strconv.FormatInt(now.Add(-time.Duration(sec)*time.Second).UnixNano(), 10)
}

func TestFindTraces(t *testing.T) {
	tempo, queries := fakeTempo(t)
	cs := connectDeps(t, &tools.Deps{Clients: newTestClients(t, nil), Policy: policy.Default(), Now: nowFunc, Traces: tempo})
	out, isErr := call(t, cs, "find_traces", map[string]any{"service": "frontend", "errorsOnly": true, "minDuration": "500ms"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, `query: { resource.service.name = "frontend" && status = error && duration > 500ms }`,
		"2 traces, slowest first",
		"bbb     1.2s  frontend: POST /checkout, 1m ago, 2 matching spans\naaa")
	if (*queries)[0] != `{ resource.service.name = "frontend" && status = error && duration > 500ms }` {
		t.Errorf("query sent: %v", *queries)
	}
	for args, want := range map[string]map[string]any{
		"give a service or a TraceQL query": {},
		"not both":                          {"query": "{}", "service": "x"},
		"minDuration":                       {"service": "x", "minDuration": "slow"},
	} {
		if out, isErr := call(t, cs, "find_traces", want); !isErr || !strings.Contains(out, args) {
			t.Errorf("%v: want error %q, got %s", want, args, out)
		}
	}
	out, _ = call(t, cs, "cluster_info", nil)
	mustContain(t, out, "trace backend: Tempo 2.9.0")
}

func TestGetTrace(t *testing.T) {
	tempo, _ := fakeTempo(t)
	cs := connectDeps(t, &tools.Deps{Clients: newTestClients(t, nil), Policy: policy.Default(), Now: nowFunc, Traces: tempo})
	out, isErr := call(t, cs, "get_trace", map[string]any{"traceId": "abc"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"trace abc: frontend POST /checkout, 1.2s, 8 spans in 2 services, 2 failing spans",
		"Failing spans, deepest first (the first is usually the cause):\n- payments charge (1.03s): card service timeout\n    exception TimeoutError: deadline exceeded after 1s",
		"- frontend POST /checkout (1.2s): upstream failed\n    http.route=/checkout http.response.status_code=502 k8s.pod.name=frontend-1",
		"Critical path", "- payments charge: 1.03s, self 20ms [error]", "- payments POST card-api: 930ms, self 930ms",
		"Self time per service: payments 1.03s, frontend 170ms",
		"+120ms 1.03s payments charge [error]",
		"    4x payments SELECT, 80ms in total (repeated calls)",
	)
	if strings.Contains(out, "hunter2") {
		t.Errorf("credential in an attribute not redacted:\n%s", out)
	}

	scoped := connectDeps(t, &tools.Deps{Clients: newTestClients(t, nil), Policy: policy.Policy{Namespaces: []string{"app-*"}, MaxOutputBytes: 64 << 10, MaxLogLines: 100},
		Now: nowFunc, Traces: tempo, Tools: mustResolve(t, tools.Selection{Scoped: true})})
	res, err := scoped.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if strings.Contains(tool.Name, "trace") {
			t.Errorf("%s exposed under a namespace scope", tool.Name)
		}
	}
}

func mustResolve(t *testing.T, sel tools.Selection) []string {
	t.Helper()
	names, err := sel.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	return names
}

func TestInvestigate(t *testing.T) {
	prom, _ := fakePrometheus(t)
	loki, _ := fakeLoki(t)
	tempo, _ := fakeTempo(t)
	cs := connectDeps(t, &tools.Deps{Clients: newTestClients(t, nil), Policy: policy.Default(), Now: nowFunc,
		Metrics: prom, Logs: loki, Traces: tempo})
	out, isErr := call(t, cs, "investigate", map[string]any{"kind": "pod", "name": "web-1", "namespace": "app-shop"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"Pod app-shop/web-1 (investigation, last 1h):",
		"Timeline (UTC, oldest first):",
		"T11:00:00Z alert   already since 2h ago: KubePodCrashLooping active (warning)",
		"event   BackOff Pod/web-1: Back-off restarting failed container web (x12; Event web-1.1)",
		"logs    first \"payment failed\"",
		"Alerts (Prometheus):\n  [warning] KubePodCrashLooping since 2h ago: Pod is crash looping. (pod app-shop/web-1)",
		"metric  Prometheus container web cpu rising",
		"Usage over the last 1h (Prometheus",
		"Error and warning log patterns (Loki, 3 lines read):",
		"Failing traces of service \"web\" (Tempo):\n  2 failing traces in the window\n  latest bbb: deepest failing span payments charge: card service timeout\n  next: get_trace traceId=bbb",
	)
	if strings.Contains(out, "Not checked") {
		t.Errorf("all backends are configured:\n%s", out)
	}

	plain := connect(t, policy.Default(), nil)
	out, isErr = call(t, plain, "investigate", map[string]any{"kind": "pod", "name": "web-1", "namespace": "app-shop"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, "Error and warning log patterns (pod logs,", "Not checked:", "alerts and usage: no metrics backend", "traces: no trace backend")
}

func TestTraceToolsWithJaeger(t *testing.T) {
	raw, err := os.ReadFile("../traces/testdata/jaeger.json")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v3/services":
			_, _ = w.Write([]byte(`{"services":["checkout"]}`))
		case strings.HasPrefix(r.URL.Path, "/api/v3/traces"):
			_, _ = w.Write(raw)
		}
	}))
	t.Cleanup(srv.Close)
	c := config.Default().Backends.Jaeger
	c.URL = srv.URL
	jaeger, err := traces.NewJaeger(c)
	if err != nil {
		t.Fatal(err)
	}
	cs := connectDeps(t, &tools.Deps{Clients: newTestClients(t, nil), Policy: policy.Default(), Now: nowFunc, Traces: jaeger})
	out, isErr := call(t, cs, "find_traces", map[string]any{"service": "payments", "errorsOnly": true})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, `Jaeger query: service "payments", errors only`, "4bf92f3577b34da6a3ce929d0e0e4736", "checkout: POST /checkout", "1 matching spans")
	if out, isErr := call(t, cs, "find_traces", map[string]any{"query": "{ status = error }"}); !isErr {
		t.Errorf("TraceQL accepted by Jaeger: %s", out)
	} else {
		mustContain(t, out, "jaeger has no query language")
	}
	out, _ = call(t, cs, "get_trace", map[string]any{"traceId": "4bf92f3577b34da6a3ce929d0e0e4736"})
	mustContain(t, out, "payments", "card processor timeout", "TimeoutError", "processor did not answer within 1s")
	if strings.Contains(out, "hunter2secret") {
		t.Errorf("credential in span attribute not redacted:\n%s", out)
	}
	out, _ = call(t, cs, "cluster_info", nil)
	mustContain(t, out, "trace backend: Jaeger (1 services)")
}
