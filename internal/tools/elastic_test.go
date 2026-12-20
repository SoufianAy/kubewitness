package tools_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SoufianAy/kubewitness/internal/config"
	"github.com/SoufianAy/kubewitness/internal/logs"
	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/tools"
)

func fakeElastic(t *testing.T) (*logs.Elastic, *[]string) {
	t.Helper()
	var bodies []string
	ts := now.Add(-2 * 60e9).UTC().Format("2006-01-02T15:04:05Z")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			_, _ = w.Write([]byte(`{"version":{"number":"8.19.0"}}`))
		default:
			raw, _ := io.ReadAll(r.Body)
			bodies = append(bodies, string(raw))
			hits := []map[string]any{}
			for i := 0; i < 3; i++ {
				hits = append(hits, map[string]any{"_source": map[string]any{"@timestamp": ts,
					"message":    "ERROR connecting to postgres://app:s3cretpw@db:5432 failed",
					"kubernetes": map[string]any{"namespace": "app-shop", "pod": map[string]any{"name": "web-1"}, "container": map[string]any{"name": "app"}}}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"hits": map[string]any{"hits": hits}})
		}
	}))
	t.Cleanup(srv.Close)
	c := config.Default().Backends.Elasticsearch
	c.URL = srv.URL
	e, err := logs.NewElastic(c)
	if err != nil {
		t.Fatal(err)
	}
	return e, &bodies
}

func TestSearchLogsElastic(t *testing.T) {
	e, bodies := fakeElastic(t)
	cs := connectDeps(t, &tools.Deps{Clients: newTestClients(t, nil), Policy: policy.Default(), Now: nowFunc, Elastic: e})
	out, isErr := call(t, cs, "search_logs", map[string]any{"namespace": "app-shop", "pod": "web-*", "query": "ERROR"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, "index: logs-*", `filter: namespace="app-shop" pod="web-*" query="ERROR"`, "1 patterns in 3 lines",
		"[error] x3 in web-1")
	if strings.Contains(out, "s3cretpw") {
		t.Errorf("credential not redacted:\n%s", out)
	}
	if !strings.Contains((*bodies)[0], `"prefix":{"kubernetes.pod.name":"web-"}`) {
		t.Errorf("body: %s", (*bodies)[0])
	}
	out, _ = call(t, cs, "search_logs", map[string]any{"namespace": "app-shop", "mode": "lines", "limit": 2})
	mustContain(t, out, "3 lines, newest first", "web-1/app: ERROR connecting")
	out, _ = call(t, cs, "cluster_info", nil)
	mustContain(t, out, "log backend: Elasticsearch 8.19.0, index logs-*")

	if out, isErr := call(t, cs, "search_logs", map[string]any{}); !isErr {
		t.Errorf("search without namespace or query accepted: %s", out)
	}
	if out, isErr := call(t, cs, "search_logs", map[string]any{"query": "ERROR"}); isErr {
		t.Errorf("cluster-wide query without a scope refused: %s", out)
	}

	scoped := connectDeps(t, &tools.Deps{Clients: newTestClients(t, nil), Now: nowFunc, Elastic: e,
		Policy: policy.Policy{Namespaces: []string{"app-*"}, MaxOutputBytes: 64 << 10, MaxLogLines: 100}})
	before := len(*bodies)
	for _, args := range []map[string]any{{"query": "ERROR"}, {"namespace": "kube-system"}, {"query": "kubernetes.namespace:kube-system"}} {
		if out, isErr := call(t, scoped, "search_logs", args); !isErr {
			t.Errorf("%v accepted under a scope: %s", args, out)
		}
	}
	if len(*bodies) != before {
		t.Errorf("refused searches reached the backend")
	}
	if _, isErr := call(t, scoped, "search_logs", map[string]any{"namespace": "app-shop", "query": "kubernetes.namespace:kube-system"}); isErr {
		t.Error("query string with a namespace filter refused")
	}
	// The namespace term filter stays, whatever the query string says.
	if last := (*bodies)[len(*bodies)-1]; !strings.Contains(last, `"filter":[`) || !strings.Contains(last, `{"term":{"kubernetes.namespace":"app-shop"}}`) {
		t.Errorf("scope filter missing: %s", last)
	}
}
