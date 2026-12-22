package tools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/SoufianAy/kubewitness/internal/config"
	"github.com/SoufianAy/kubewitness/internal/metrics"
	"github.com/SoufianAy/kubewitness/internal/policy"
)

// fakePrometheus answers the queries the metric tools send with fixed data
// for the pod web-1 (container web) and records every query.
func fakePrometheus(t *testing.T) (*metrics.Client, *[]string) {
	t.Helper()
	var queries []string
	matrix := func(labels map[string]string, values func(i int) float64) map[string]any {
		var vals [][2]any
		for i := range 60 {
			ts := float64(now.Add(time.Duration(i-59) * time.Minute).Unix())
			vals = append(vals, [2]any{ts, fmt.Sprint(values(i))})
		}
		return map[string]any{"metric": labels, "values": vals}
	}
	pod := map[string]string{"pod": "web-1", "container": "web"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		queries = append(queries, r.URL.Path+" "+q)
		var data any
		switch {
		case r.URL.Path == "/api/v1/status/buildinfo":
			data = map[string]any{"version": "3.0.0"}
		case r.URL.Path == "/api/v1/alerts":
			data = map[string]any{"alerts": []map[string]any{
				{"labels": map[string]string{"alertname": "KubePodCrashLooping", "severity": "warning", "namespace": "app-shop", "pod": "web-1"},
					"annotations": map[string]string{"summary": "Pod is crash looping."}, "state": "firing", "activeAt": now.Add(-time.Hour)},
				{"labels": map[string]string{"alertname": "KubePodCrashLooping", "severity": "warning", "namespace": "app-shop", "pod": "web-2"},
					"annotations": map[string]string{"summary": "Pod is crash looping."}, "state": "firing", "activeAt": now.Add(-2 * time.Hour)},
				{"labels": map[string]string{"alertname": "TargetDown", "severity": "critical", "namespace": "monitoring", "service": "api"},
					"annotations": map[string]string{"summary": "Target api is down; token=abcdef0123456789abcdef"}, "state": "firing", "activeAt": now.Add(-time.Hour)},
				{"labels": map[string]string{"alertname": "Watchdog", "severity": "none"}, "state": "firing", "activeAt": now},
				{"labels": map[string]string{"alertname": "HighLatency", "severity": "warning", "namespace": "app-shop"}, "state": "pending", "activeAt": now},
			}}
		case r.URL.Path == "/api/v1/query_range" && strings.Contains(q, "container_cpu_usage"):
			data = map[string]any{"resultType": "matrix", "result": []any{matrix(pod, func(i int) float64 { return 0.2 + float64(i)/100 })}}
		case r.URL.Path == "/api/v1/query_range" && strings.Contains(q, "working_set"):
			data = map[string]any{"resultType": "matrix", "result": []any{matrix(pod, func(int) float64 { return 250 << 20 })}}
		case r.URL.Path == "/api/v1/query_range" && strings.Contains(q, "throttled"):
			data = map[string]any{"resultType": "matrix", "result": []any{matrix(pod, func(int) float64 { return 0.6 })}}
		case r.URL.Path == "/api/v1/query_range":
			data = map[string]any{"resultType": "matrix", "result": []any{
				matrix(map[string]string{"namespace": "app-shop"}, func(int) float64 { return 2 }),
				matrix(map[string]string{"namespace": "kube-system"}, func(i int) float64 { return float64(i) }),
			}}
		case strings.Contains(q, "istio_requests_total"):
			row := func(code, flags, v string) map[string]any {
				return map[string]any{"metric": map[string]string{"response_code": code, "response_flags": flags}, "value": [2]any{1.0, v}}
			}
			data = map[string]any{"resultType": "vector", "result": []any{row("200", "-", "100"), row("503", "NR", "25"), row("403", "-", "10")}}
		case strings.Contains(q, "restarts"):
			data = map[string]any{"resultType": "vector", "result": []any{map[string]any{"metric": map[string]string{"container": "web"}, "value": [2]any{1.0, "4"}}}}
		default:
			data = map[string]any{"resultType": "vector", "result": []any{
				map[string]any{"metric": map[string]string{"__name__": "up", "job": "a"}, "value": [2]any{1.0, "0"}},
				map[string]any{"metric": map[string]string{"__name__": "up", "job": "b"}, "value": [2]any{1.0, "1"}},
			}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": data})
	}))
	t.Cleanup(srv.Close)
	c := config.Default().Backends.Prometheus
	c.URL = srv.URL
	client, err := metrics.New(c)
	if err != nil {
		t.Fatal(err)
	}
	return client, &queries
}

// withLimits gives web-1 limits so usage can be compared with them.
func withLimits(objs []runtime.Object) []runtime.Object {
	for _, o := range objs {
		if p, ok := o.(*corev1.Pod); ok && p.Name == "web-1" {
			p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("256Mi")}
		}
	}
	return objs
}

func TestWorkloadMetrics(t *testing.T) {
	prom, queries := fakePrometheus(t)
	cs := connectClients(t, policy.Default(), nil, newTestClients(t, withLimits), prom)
	out, isErr := call(t, cs, "workload_metrics", map[string]any{"kind": "pod", "name": "web-1", "namespace": "app-shop"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"Pod app-shop/web-1: usage over the last 1h (1 pods, step 1m)",
		"[warning] Container web used up to 98% of its memory limit (250MiB of 256Mi)",
		"[warning] Container web was CPU-throttled in 60% of periods",
		"[warning] Container web restarted 4 times in the last 1h",
		"cpu       now 790m, avg 495m, p95 760m, max 790m, rising",
		"request 500m, limit 1 (max 79% of it)",
		"web cpu: p95 760m, peak 790m (p95 152% of request), observed peak 79% of limit, CPU throttled in 60%",
		"memory    now 250MiB, avg 250MiB",
	)
	if !strings.Contains(strings.Join(*queries, "\n"), `namespace="app-shop",pod=~"web-1"`) {
		t.Errorf("queries not scoped to the pod:\n%s", strings.Join(*queries, "\n"))
	}

	out, _ = call(t, cs, "diagnose_workload", map[string]any{"kind": "pod", "name": "web-1", "namespace": "app-shop"})
	mustContain(t, out, "Usage over the last 1h (Prometheus", "[warning] Container web used up to 98% of its memory limit")

	if out, isErr := call(t, cs, "workload_metrics", map[string]any{"kind": "pod", "name": "web-1", "namespace": "app-shop", "range": "30d"}); !isErr ||
		!strings.Contains(out, "exceeds the metrics budget") {
		t.Errorf("range beyond the budget accepted: %s", out)
	}
}

func TestQueryMetrics(t *testing.T) {
	prom, _ := fakePrometheus(t)
	cs := connectClients(t, policy.Default(), nil, newTestClients(t, nil), prom)
	out, isErr := call(t, cs, "query_metrics", map[string]any{"query": "up"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, "2 series\nup{job=\"b\"} 1\nup{job=\"a\"} 0")

	out, isErr = call(t, cs, "query_metrics", map[string]any{"query": "sum by (namespace) (x)", "range": "1h"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, "2 series over the last 1h (step 1m), highest maximum first",
		`{namespace="kube-system"} now 59, avg 29.5`, `{namespace="app-shop"} now 2, avg 2, p95 2, max 2, stable`)

	if out, isErr := call(t, cs, "query_metrics", map[string]any{"query": "up", "range": "1h", "step": "1s"}); !isErr || !strings.Contains(out, "points per series") {
		t.Errorf("budget not enforced: %s", out)
	}
}

func TestListAlerts(t *testing.T) {
	prom, _ := fakePrometheus(t)
	cs := connectClients(t, policy.Default(), nil, newTestClients(t, nil), prom)
	out, isErr := call(t, cs, "list_alerts", nil)
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, "3 firing alerts in 2 groups",
		"[critical] TargetDown: 1, since 1h, namespaces monitoring", "affected: service monitoring/api",
		"[warning] KubePodCrashLooping: 2, since 2h, namespaces app-shop", "affected: pod app-shop/web-1, pod app-shop/web-2")
	for _, absent := range []string{"Watchdog", "HighLatency", "abcdef0123456789abcdef"} {
		if strings.Contains(out, absent) {
			t.Errorf("%q must not be shown:\n%s", absent, out)
		}
	}
	out, _ = call(t, cs, "list_alerts", map[string]any{"state": "pending"})
	mustContain(t, out, "1 pending alerts", "HighLatency")

	scoped := connectClients(t, policy.Policy{Namespaces: []string{"app-*"}, MaxOutputBytes: 64 << 10, MaxLogLines: 100}, nil, newTestClients(t, nil), prom)
	out, _ = call(t, scoped, "list_alerts", nil)
	mustContain(t, out, "2 firing alerts in 1 groups", "1 alerts outside the namespace scope")

	out, _ = call(t, cs, "cluster_triage", nil)
	mustContain(t, out, "[error] Alert TargetDown: 1 firing", "[info] Prometheus alerts: also firing: KubePodCrashLooping 2")
	out, _ = call(t, cs, "cluster_info", nil)
	mustContain(t, out, "metrics backend: Prometheus API 3.0.0, query budget 7d range")
}

func TestMetricToolsNeedABackend(t *testing.T) {
	cs := connect(t, policy.Default(), nil)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if strings.Contains(tool.Name, "metrics") || tool.Name == "list_alerts" {
			t.Errorf("metric tool %s registered without a backend", tool.Name)
		}
	}
	out, _ := call(t, cs, "cluster_info", nil)
	mustContain(t, out, "metrics backend: not configured")

	withProm := func(objs []runtime.Object) []runtime.Object {
		svc := func(name string, port int32) *corev1.Service {
			return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "monitoring"},
				Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: port}}}}
		}
		return append(objs, svc("kube-prometheus-stack-prometheus", 9090), svc("prometheus-operated", 9090),
			svc("kube-prometheus-stack-alertmanager", 9093), svc("kube-prometheus-stack-prometheus-node-exporter", 9100))
	}
	out, _ = call(t, connectWith(t, policy.Default(), withProm), "cluster_info", nil)
	mustContain(t, out, "set backends.prometheus.url to one of: http://kube-prometheus-stack-prometheus.monitoring.svc:9090\n")
}

func TestLogPatternsTool(t *testing.T) {
	cs := connect(t, policy.Default(), nil)
	out, isErr := call(t, cs, "log_patterns", map[string]any{"kind": "pod", "name": "web-1", "namespace": "app-shop"})
	if isErr {
		t.Fatal(out)
	}
	// The fake clientset answers every log request with "fake logs".
	mustContain(t, out, "Pod app-shop/web-1: 1 patterns in", "from 1 of 1 pods (last 1h", "[other] x", "fake logs")
	if out, isErr := call(t, cs, "log_patterns", map[string]any{"kind": "pod", "name": "web-1", "namespace": "app-shop", "since": "5s"}); !isErr {
		t.Errorf("window below a minute accepted: %s", out)
	}
}
