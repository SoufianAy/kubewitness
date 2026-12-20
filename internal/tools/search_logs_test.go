package tools_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/SoufianAy/kubewitness/internal/config"
	"github.com/SoufianAy/kubewitness/internal/logs"
	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/tools"
)

func fakeLoki(t *testing.T) (*logs.Loki, *[]string) {
	t.Helper()
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		queries = append(queries, q)
		var data any
		switch {
		case r.URL.Path == "/loki/api/v1/labels":
			data = []string{"namespace", "pod"}
		case strings.HasPrefix(q, "sum"):
			data = map[string]any{"resultType": "matrix", "result": []any{
				map[string]any{"metric": map[string]string{"pod": "web-1"}, "values": []any{[]any{float64(now.Unix() - 60), "4"}, []any{float64(now.Unix()), "6"}}}}}
		default:
			ts := func(ago int64) string { return strconv.FormatInt((now.Unix()-ago)*1e9, 10) }
			data = map[string]any{"resultType": "streams", "result": []any{
				map[string]any{"stream": map[string]string{"namespace": "app-shop", "pod": "web-1", "container": "web"}, "values": [][2]string{
					{ts(60), "dial tcp 10.0.0.1:5432: connect: connection refused password=hunter2"},
					{ts(120), "dial tcp 10.0.0.2:5432: connect: connection refused password=s3cret"},
				}},
				map[string]any{"stream": map[string]string{"namespace": "app-shop", "pod": "web-2", "container": "web"}, "values": [][2]string{
					{ts(30), `{"level":"error","msg":"payment failed"}`},
				}},
			}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": data})
	}))
	t.Cleanup(srv.Close)
	c := config.Default().Backends.Loki
	c.URL = srv.URL
	l, err := logs.NewLoki(c)
	if err != nil {
		t.Fatal(err)
	}
	return l, &queries
}

func connectLogs(t *testing.T, pol policy.Policy, l *logs.Loki) func(args map[string]any) (string, bool) {
	t.Helper()
	cs := connectDeps(t, &tools.Deps{Clients: newTestClients(t, nil), Policy: pol, Now: nowFunc, Logs: l})
	return func(args map[string]any) (string, bool) { return call(t, cs, "search_logs", args) }
}

func TestSearchLogs(t *testing.T) {
	l, queries := fakeLoki(t)
	search := connectLogs(t, policy.Default(), l)

	out, isErr := search(map[string]any{"namespace": "app-shop", "pod": "web-.*", "contains": "refused"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, `query: {namespace="app-shop", pod=~"web-.*"} |= "refused"`, "2 patterns in 3 lines",
		"[error] x1 in web-2, 30s ago: payment failed",
		"[warning] x2 in web-1, first 2m ago, last 1m ago: dial tcp <ip>: connect: connection refused password=[REDACTED]")
	if strings.Contains(out, "hunter2") || strings.Contains(out, "s3cret") {
		t.Errorf("credential not redacted:\n%s", out)
	}

	out, _ = search(map[string]any{"query": `{namespace="app-shop"}`, "mode": "lines", "limit": 3})
	mustContain(t, out, "3 lines, newest first", "web-2/web: {\"level\":\"error\"", "note: the line limit (3) was reached")
	if i, j := strings.Index(out, "web-2/web"), strings.Index(out, "10.0.0.2"); i > j {
		t.Errorf("lines not newest first:\n%s", out)
	}

	out, _ = search(map[string]any{"query": `sum by (pod) (count_over_time({namespace="app-shop"} |= "refused" [5m]))`})
	mustContain(t, out, "1 series, highest maximum first", `{pod="web-1"} now 6, avg 5, max 6`)

	for args, want := range map[string]string{
		`{}`: "give a LogQL query or at least a namespace",
		`{"query":"{namespace=\"a\"}","namespace":"b"}`: "not both",
		`{"query":"rate(x[5m])"}`:                       "no stream selector",
		`{"namespace":"a","mode":"raw"}`:                "want patterns or lines",
		`{"namespace":"a","pod":"web-("}`:               "not a valid regular expression",
	} {
		var m map[string]any
		_ = json.Unmarshal([]byte(args), &m)
		if out, isErr := search(m); !isErr || !strings.Contains(out, want) {
			t.Errorf("%s: want error %q, got %s", args, want, out)
		}
	}
	_ = queries
}

func TestSearchLogsScope(t *testing.T) {
	l, queries := fakeLoki(t)
	search := connectLogs(t, policy.Policy{Namespaces: []string{"app-*"}, MaxOutputBytes: 64 << 10, MaxLogLines: 100}, l)
	if out, isErr := search(map[string]any{"query": `{namespace="app-shop"} |= "x"`}); isErr {
		t.Errorf("query in scope refused: %s", out)
	}
	before := len(*queries)
	for q, want := range map[string]string{
		`{pod="web-1"}`:             `needs namespace="<namespace>"`,
		`{namespace=~"app-.*"}`:     `needs namespace="<namespace>"`,
		`{namespace="kube-system"}`: "outside the configured scope",
		`sum(count_over_time({namespace="app-shop"}[5m])) / sum(count_over_time({namespace="kube-system"}[5m]))`: "outside the configured scope",
		`{namespace="app-shop"} or {app="x"}`: `needs namespace="<namespace>"`,
	} {
		out, isErr := search(map[string]any{"query": q})
		if !isErr || !strings.Contains(out, want) {
			t.Errorf("%s: want error %q, got %s", q, want, out)
		}
	}
	if len(*queries) != before {
		t.Errorf("refused queries reached the backend: %v", (*queries)[before:])
	}
}
