package tools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/SoufianAy/kubewitness/internal/audit"
	"github.com/SoufianAy/kubewitness/internal/kube"
	"github.com/SoufianAy/kubewitness/internal/metrics"
	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/server"
	"github.com/SoufianAy/kubewitness/internal/tools"
)

var now = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

func crashingPod() *corev1.Pod {
	return &corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "web-1", Namespace: "app-shop", Labels: map[string]string{"app": "web"},
			CreationTimestamp: metav1.NewTime(now.Add(-3 * time.Hour)),
			OwnerReferences:   []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "web-abc", UID: "rs-uid", Controller: ptr(true)}},
		},
		Spec: corev1.PodSpec{
			NodeName: "node-1",
			Containers: []corev1.Container{{
				Name:  "web",
				Image: "shop/web:2.0",
				Env: []corev1.EnvVar{
					{Name: "DB_PASSWORD", Value: "hunter2"},
					{Name: "LOG_LEVEL", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "web-config"}, Key: "log_level"}}},
				},
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("256Mi")}},
			}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "web", Ready: false, RestartCount: 7,
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					ExitCode: 137, Reason: "OOMKilled", FinishedAt: metav1.NewTime(now.Add(-time.Minute))}},
			}},
		},
	}
}

func newTestClients(t *testing.T, extra func([]runtime.Object) []runtime.Object) *kube.Clients {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	pod := crashingPod()
	event := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "web-1.1", Namespace: "app-shop"},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "web-1", Namespace: "app-shop"},
		Type:           corev1.EventTypeWarning,
		Reason:         "BackOff",
		Message:        "Back-off restarting failed container web",
		Count:          12,
		LastTimestamp:  metav1.NewTime(now.Add(-2 * time.Minute)),
	}

	pending := &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: "reports-1", Namespace: "app-shop", CreationTimestamp: metav1.NewTime(now.Add(-time.Hour))},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("64")}}}},
			Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "reports-data"}}}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
			Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable",
			Message: "0/1 nodes are available: 1 Insufficient cpu.",
		}}},
	}

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	metricsGVR := schema.GroupVersionResource{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "nodes"}
	nodeMetrics := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "metrics.k8s.io/v1beta1", "kind": "NodeMetrics",
		"metadata": map[string]any{"name": "node-1"},
		"usage":    map[string]any{"cpu": "1500m", "memory": "2Gi"},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{podsGVR: "PodList", metricsGVR: "NodeMetricsList"}, pod, pending)
	// Created explicitly: the tracker would guess the resource "nodemetrics" from the kind.
	if _, err := dyn.Resource(metricsGVR).Create(context.Background(), nodeMetrics, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Node"}, meta.RESTScopeRoot)

	objs := append(workloadObjects(), pod.DeepCopy(), pending.DeepCopy(), event)
	if extra != nil {
		objs = extra(objs)
	}
	typed := fake.NewClientset(objs...)
	fakeAuthorizer(typed)
	return &kube.Clients{
		Typed:       typed,
		Dynamic:     dyn,
		Discovery:   typed.Discovery(),
		Mapper:      mapper,
		ContextName: "test",
		Server:      "https://test.invalid",
	}
}

// connect starts the real server over in-memory transports, like a client would see it.
func connect(t *testing.T, pol policy.Policy, auditBuf *bytes.Buffer) *mcp.ClientSession {
	t.Helper()
	return connectClients(t, pol, auditBuf, newTestClients(t, nil), nil)
}

// connectWith adds or replaces typed objects before the server starts.
func connectWith(t *testing.T, pol policy.Policy, extra func([]runtime.Object) []runtime.Object) *mcp.ClientSession {
	t.Helper()
	return connectClients(t, pol, nil, newTestClients(t, extra), nil)
}

func connectClients(t *testing.T, pol policy.Policy, auditBuf *bytes.Buffer, clients *kube.Clients, prom *metrics.Client) *mcp.ClientSession {
	t.Helper()
	return connectDepsAudit(t, &tools.Deps{Clients: clients, Policy: pol, Now: nowFunc, Metrics: prom}, auditBuf)
}

func nowFunc() time.Time { return now }

func connectDeps(t *testing.T, deps *tools.Deps) *mcp.ClientSession {
	t.Helper()
	return connectDepsAudit(t, deps, nil)
}

func connectDepsAudit(t *testing.T, deps *tools.Deps, auditBuf *bytes.Buffer) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	var al *audit.Logger
	if auditBuf != nil {
		al = audit.New(auditBuf)
	}
	srv := server.New(deps, al, nil)

	ct, st := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", name, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

func TestDiscoveredToolsAreExposedOverMCP(t *testing.T) {
	selection := tools.Selection{
		Toolsets: []string{"gitops", "platform"},
		Enable:   []string{"diagnose_certificate"},
		Disable:  []string{"diagnose_route"},
	}
	selected, err := selection.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	cs := connectDeps(t, &tools.Deps{
		Clients: newTestClients(t, nil),
		Policy:  policy.Default(),
		Tools:   tools.FilterDiscovered(selected, selection.Enable, map[string]bool{"argoproj.io": true}),
	})
	res, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"gitops_status": true, "diagnose_certificate": true, "network_policies": true}
	for _, tool := range res.Tools {
		if !want[tool.Name] {
			t.Errorf("unexpected tool %q", tool.Name)
		}
		delete(want, tool.Name)
	}
	if len(want) != 0 {
		t.Errorf("missing tools: %v", want)
	}
}

func TestToolsAreReadOnly(t *testing.T) {
	cs := connect(t, policy.Default(), nil)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tools) != 19 {
		t.Errorf("want 19 tools, got %d", len(res.Tools))
	}
	for _, tool := range res.Tools {
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("tool %s is not annotated read-only", tool.Name)
		}
	}
}

func TestListResourcesSummarisesPods(t *testing.T) {
	cs := connect(t, policy.Default(), nil)
	out, isErr := call(t, cs, "list_resources", map[string]any{"resource": "pods", "namespace": "app-shop"})
	if isErr {
		t.Fatal(out)
	}
	for _, want := range []string{"web-1", "3h", "ready 0/1", "restarts 7", "CrashLoopBackOff"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestGetResourceRedacts(t *testing.T) {
	cs := connect(t, policy.Default(), nil)
	out, isErr := call(t, cs, "get_resource", map[string]any{"resource": "pod", "name": "web-1", "namespace": "app-shop"})
	if isErr {
		t.Fatal(out)
	}
	if strings.Contains(out, "hunter2") {
		t.Errorf("password leaked:\n%s", out)
	}
	if !strings.Contains(out, "DB_PASSWORD") {
		t.Errorf("env var name should stay visible:\n%s", out)
	}
}

func TestSecretsAreRefused(t *testing.T) {
	cs := connect(t, policy.Default(), nil)
	out, isErr := call(t, cs, "list_resources", map[string]any{"resource": "secrets", "namespace": "app-shop"})
	if !isErr || !strings.Contains(out, "never reads Secrets") {
		t.Errorf("want refusal, got isErr=%v: %s", isErr, out)
	}
}

func TestNamespaceScope(t *testing.T) {
	pol := policy.Default()
	pol.Namespaces = []string{"app-*"}
	cs := connect(t, pol, nil)

	if out, isErr := call(t, cs, "list_resources", map[string]any{"resource": "pods", "namespace": "kube-system"}); !isErr {
		t.Errorf("kube-system should be out of scope: %s", out)
	}
	if out, isErr := call(t, cs, "list_resources", map[string]any{"resource": "pods"}); !isErr {
		t.Errorf("all-namespace list should be refused when scoped: %s", out)
	}
	if out, isErr := call(t, cs, "list_resources", map[string]any{"resource": "pods", "namespace": "app-shop"}); isErr {
		t.Errorf("app-shop should be in scope: %s", out)
	}
}

func TestListEvents(t *testing.T) {
	cs := connect(t, policy.Default(), nil)
	out, isErr := call(t, cs, "list_events", map[string]any{"namespace": "app-shop", "kind": "Pod", "name": "web-1"})
	if isErr {
		t.Fatal(out)
	}
	for _, want := range []string{"2m ago", "Warning", "BackOff", "Pod/web-1", "(x12)"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestGetPodLogs(t *testing.T) {
	cs := connect(t, policy.Default(), nil)
	out, isErr := call(t, cs, "get_pod_logs", map[string]any{"namespace": "app-shop", "name": "web-1"})
	if isErr {
		t.Fatal(out)
	}
	if out == "" {
		t.Error("empty logs output")
	}
}

func TestClusterInfo(t *testing.T) {
	cs := connect(t, policy.Default(), nil)
	out, isErr := call(t, cs, "cluster_info", nil)
	if isErr {
		t.Fatal(out)
	}
	for _, want := range []string{"context: test", "read-only", "Secrets are never read"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestAuditLogRecordsCalls(t *testing.T) {
	var buf bytes.Buffer
	cs := connect(t, policy.Default(), &buf)
	call(t, cs, "list_resources", map[string]any{"resource": "pods", "namespace": "app-shop"})
	call(t, cs, "list_resources", map[string]any{"resource": "secrets", "namespace": "app-shop"})

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 audit lines, got %d:\n%s", len(lines), buf.String())
	}
	var first, second audit.Entry
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatal(err)
	}
	if first.Tool != "list_resources" || first.Outcome != "ok" || first.Client != "test-client" {
		t.Errorf("unexpected first entry: %+v", first)
	}
	if second.Outcome != "tool_error" {
		t.Errorf("refused call should be audited as tool_error: %+v", second)
	}
}
