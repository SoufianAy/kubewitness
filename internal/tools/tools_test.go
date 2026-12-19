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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/SoufianAy/kubewitness/internal/audit"
	"github.com/SoufianAy/kubewitness/internal/kube"
	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/server"
	"github.com/SoufianAy/kubewitness/internal/tools"
)

var now = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

func crashingPod() *corev1.Pod {
	return &corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "web-1", Namespace: "app-shop",
			CreationTimestamp: metav1.NewTime(now.Add(-3 * time.Hour)),
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "web",
			Env:  []corev1.EnvVar{{Name: "DB_PASSWORD", Value: "hunter2"}},
		}}},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "web", Ready: false, RestartCount: 7,
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
			}},
		},
	}
}

func newTestClients(t *testing.T) *kube.Clients {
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

	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{podsGVR: "PodList"}, pod)

	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Node"}, meta.RESTScopeRoot)

	typed := fake.NewClientset(pod.DeepCopy(), event)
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
	ctx := context.Background()
	deps := &tools.Deps{Clients: newTestClients(t), Policy: pol, Now: func() time.Time { return now }}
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

func TestToolsAreReadOnly(t *testing.T) {
	cs := connect(t, policy.Default(), nil)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tools) != 5 {
		t.Errorf("want 5 tools, got %d", len(res.Tools))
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
