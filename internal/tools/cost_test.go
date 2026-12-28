package tools_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/SoufianAy/kubewitness/internal/config"
	"github.com/SoufianAy/kubewitness/internal/metrics"
	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/tools"
)

func costMetrics(t *testing.T, scenario string) *metrics.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		data := map[string]any{"resultType": "matrix", "result": []any{}}
		switch {
		case strings.Contains(q, "restarts"):
			n := "0"
			if scenario == "restart" {
				n = "1"
			}
			data["resultType"] = "vector"
			data["result"] = []any{map[string]any{"metric": map[string]string{"container": "web"}, "value": [2]any{now.Unix(), n}}}
		case strings.Contains(q, "container_"):
			var series []any
			for i, pod := range []string{"web-1", "web-2"} {
				var values [][2]any
				for j := range 61 {
					ts := now.Add(time.Duration(j-60) * 24 * time.Minute).Unix()
					value := 0.05
					switch {
					case strings.Contains(q, "working_set"):
						value = 32 << 20
					case strings.Contains(q, "throttled"):
						value = 0
						if scenario == "throttled" {
							value = 0.2
						}
					case i == 1 && scenario == "peak" && j == 12:
						value = 0.4
					case i == 1 && scenario == "p95" && j < 5:
						value = 0.2
					}
					if i == 1 {
						switch scenario {
						case "missing":
							continue
						case "sparse":
							if j%2 != 0 {
								continue
							}
						case "duplicate":
							ts = now.Unix()
						}
					}
					values = append(values, [2]any{ts, fmt.Sprint(value)})
				}
				if len(values) > 0 {
					series = append(series, map[string]any{"metric": map[string]string{"pod": pod, "container": "web"}, "values": values})
				}
			}
			data["result"] = series
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": data})
	}))
	t.Cleanup(srv.Close)
	cfg := config.Default().Backends.Prometheus
	cfg.URL = srv.URL
	client, err := metrics.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestCostReview(t *testing.T) {
	for _, scenario := range []string{"stable", "missing", "sparse", "duplicate", "restart", "replaced", "recovered", "drift", "throttled", "short", "peak", "p95"} {
		t.Run(scenario, func(t *testing.T) {
			clients := newTestClients(t, func(objs []runtime.Object) []runtime.Object {
				for _, obj := range objs {
					if d, ok := obj.(*appsv1.Deployment); ok {
						d.Spec.Replicas = ptr(int32(2))
					}
					p, ok := obj.(*corev1.Pod)
					if !ok || p.Name != "web-1" {
						continue
					}
					p.CreationTimestamp = metav1.NewTime(now.Add(-48 * time.Hour))
					p.Status = corev1.PodStatus{Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
						ContainerStatuses: []corev1.ContainerStatus{{Name: "web", Ready: true,
							State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: p.CreationTimestamp}}}}}
					second := p.DeepCopy()
					second.Name = "web-2"
					if scenario == "replaced" {
						second.Status.ContainerStatuses[0].State.Running.StartedAt = metav1.NewTime(now.Add(-time.Hour))
					}
					if scenario == "recovered" {
						second.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now.Add(-time.Hour))
					}
					if scenario == "drift" {
						second.Spec.Containers[0].Image = "shop/web:1.0"
					}
					return append(objs, second)
				}
				t.Fatal("missing test pod")
				return nil
			})
			cs := connectDeps(t, &tools.Deps{Clients: clients, Policy: policy.Default(), Metrics: costMetrics(t, scenario),
				Now: func() time.Time { return now.Add(300 * time.Microsecond) }})
			args := map[string]any{"kind": "Deployment", "namespace": "app-shop", "name": "web", "range": "24h"}
			if scenario == "short" {
				args["range"] = "1h"
			}
			out, failed := call(t, cs, "workload_metrics", args)
			if failed {
				t.Fatal(out)
			}
			mustContain(t, out, "Rightsizing evidence")
			if scenario == "missing" || scenario == "sparse" || scenario == "duplicate" {
				mustContain(t, out, "incomplete per-replica history")
			}
			switch scenario {
			case "stable":
				mustContain(t, out, "potentially oversized cpu request", "Across 2 pods", "900m total", "potentially oversized memory request", "448MiB total")
			case "peak", "p95":
				mustContain(t, out, "potentially oversized memory request")
				if strings.Contains(out, "oversized cpu") {
					t.Fatal(out)
				}
			default:
				if strings.Contains(out, "oversized") {
					t.Fatal(out)
				}
			}
		})
	}
}

func TestBoundClaimReview(t *testing.T) {
	clients := newTestClients(t, func(objs []runtime.Object) []runtime.Object {
		claim := func(ns, name string, days int) *corev1.PersistentVolumeClaim {
			return &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, CreationTimestamp: metav1.NewTime(now.Add(-time.Duration(days) * 24 * time.Hour))},
				Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound, Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("20Gi")}}}
		}
		deleting := claim("storage", "deleting", 10)
		deleting.DeletionTimestamp = &metav1.Time{Time: now}
		return append(objs, claim("storage", "reports-data", 7), claim("storage", "recent", 6), deleting,
			claim("storage", "mounted", 10), claim("storage", "job-cache", 10),
			&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "job", Namespace: "storage"},
				Spec: corev1.PodSpec{Volumes: []corev1.Volume{
					{Name: "cache", VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{}}},
					{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "mounted"}}}}},
				Status: corev1.PodStatus{Phase: corev1.PodSucceeded}})
	})
	cs := connectClients(t, policy.Default(), nil, clients, nil)
	out, failed := call(t, cs, "cluster_triage", map[string]any{"limit": 50})
	if failed || strings.Count(out, "no current Pod reference") != 1 {
		t.Fatal(out)
	}
	mustContain(t, out, "[info] PersistentVolumeClaim storage/reports-data: Bound (20Gi)", "scaled-down workloads", "retained data")
}
