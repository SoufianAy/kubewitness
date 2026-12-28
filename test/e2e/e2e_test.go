//go:build e2e

// Package e2e runs kubewitness against a real kind cluster prepared by
// hack/e2e.sh. Run it with `make e2e` (see docs/testing.md).
package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

var binary string

func TestMain(m *testing.M) {
	if os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG") == "" {
		// Not started through hack/e2e.sh: nothing to test against.
		os.Exit(0)
	}
	dir, err := os.MkdirTemp("", "kubewitness-e2e")
	if err != nil {
		panic(err)
	}
	binary = filepath.Join(dir, "kubewitness")
	build := exec.CommandContext(context.Background(), "go", "build", "-o", binary, "../../cmd/kubewitness")
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// session starts kubewitness over stdio with the given kubeconfig, exactly
// like an agent would, and returns a connected MCP client session.
func session(t *testing.T, kubeconfig string, extraArgs ...string) (*mcp.ClientSession, string) {
	t.Helper()
	auditLog := filepath.Join(t.TempDir(), "audit.jsonl")
	args := append([]string{"--kubeconfig", kubeconfig, "--log-level", "warn", "--audit-log", auditLog}, extraArgs...)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Stderr = os.Stderr

	client := mcp.NewClient(&mcp.Implementation{Name: "kubewitness-e2e", Version: "0"}, nil)
	cs, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs, auditLog
}

func call(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

func mustContain(t *testing.T, out string, patterns ...string) {
	t.Helper()
	for _, p := range patterns {
		if !regexp.MustCompile(p).MatchString(out) {
			t.Errorf("output does not match %q:\n%s", p, out)
		}
	}
}

// fakeSecrets are the credential values planted in test/e2e/fixtures.
var fakeSecrets = []string{
	"e2e-secret-must-never-appear",
	"e2e-configmap-password",
	"e2e-env-password",
	"e2e-log-password",
}

func mustNotLeak(t *testing.T, out string) {
	t.Helper()
	for _, s := range fakeSecrets {
		if strings.Contains(out, s) {
			t.Errorf("leaked %q:\n%s", s, out)
		}
	}
}

func podName(t *testing.T, app string) string {
	t.Helper()
	cfg, err := clientcmd.BuildConfigFromFlags("", os.Getenv("KUBEWITNESS_E2E_ADMIN_KUBECONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	pods, err := cs.CoreV1().Pods("shop").List(context.Background(), metav1.ListOptions{LabelSelector: "app=" + app})
	if err != nil || len(pods.Items) == 0 {
		t.Fatalf("no pod for app=%s: %v", app, err)
	}
	return pods.Items[0].Name
}

func TestServiceAccountInvestigation(t *testing.T) {
	cs, auditLog := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"))

	t.Run("cluster_info shows identity and version", func(t *testing.T) {
		out, isErr := call(t, cs, "cluster_info", nil)
		if isErr {
			t.Fatal(out)
		}
		mustContain(t, out, `kubernetes: v1\.\d+`, `identity: system:serviceaccount:kubewitness:kubewitness`)
	})

	t.Run("list_resources summarises broken pods", func(t *testing.T) {
		out, isErr := call(t, cs, "list_resources", map[string]any{"resource": "po", "namespace": "shop"})
		if isErr {
			t.Fatal(out)
		}
		mustContain(t, out,
			`checkout-\S+.*restarts [1-9]`,
			`catalog-\S+.*(ErrImagePull|ImagePullBackOff)`,
			`search-\S+.*Pending`,
			`reports-\S+.*Pending`,
			`payments-\S+.*ready 0/1`,
			`cart-\S+.*Running, ready 1/1`,
		)
		mustNotLeak(t, out)
	})

	t.Run("list_resources resolves group-qualified types", func(t *testing.T) {
		out, isErr := call(t, cs, "list_resources", map[string]any{"resource": "deployments.apps", "namespace": "shop"})
		if isErr {
			t.Fatal(out)
		}
		mustContain(t, out, `cart\s.*ready 2/2`, `checkout\s.*ready 0/1`)
	})

	t.Run("get_resource redacts env values", func(t *testing.T) {
		out, isErr := call(t, cs, "get_resource", map[string]any{"resource": "deploy", "name": "checkout", "namespace": "shop"})
		if isErr {
			t.Fatal(out)
		}
		mustContain(t, out, `DB_PASSWORD`, `secretKeyRef`)
		mustNotLeak(t, out)
	})

	t.Run("get_resource redacts configmap values", func(t *testing.T) {
		out, isErr := call(t, cs, "get_resource", map[string]any{"resource": "cm", "name": "checkout-config", "namespace": "shop"})
		if isErr {
			t.Fatal(out)
		}
		mustContain(t, out, `smtp_password: '?\[REDACTED\]'?`, `log_level: info`)
		mustNotLeak(t, out)
	})

	t.Run("get_pod_logs shows the crash and redacts credentials", func(t *testing.T) {
		out, isErr := call(t, cs, "get_pod_logs", map[string]any{"namespace": "shop", "name": podName(t, "checkout")})
		if isErr {
			t.Fatal(out)
		}
		mustContain(t, out, `FATAL: could not connect to database`, `postgres://app:\[REDACTED\]@db`)
		mustNotLeak(t, out)
	})

	t.Run("get_pod_logs previous never returns kubelet errors as logs", func(t *testing.T) {
		out, isErr := call(t, cs, "get_pod_logs", map[string]any{
			"namespace": "shop", "name": podName(t, "checkout"), "previous": true,
		})
		// Depending on kubelet log garbage collection the previous instance's
		// logs are either there or gone; both must be handled cleanly.
		if isErr {
			mustContain(t, out, `try previous=false`)
		} else {
			mustContain(t, out, `FATAL: could not connect to database`)
		}
		if strings.Contains(out, "unable to retrieve container logs") {
			t.Errorf("kubelet error passed through as log output:\n%s", out)
		}
		mustNotLeak(t, out)
	})

	t.Run("list_events explains the failures", func(t *testing.T) {
		out, isErr := call(t, cs, "list_events", map[string]any{"namespace": "shop", "warningsOnly": true, "limit": 200})
		if isErr {
			t.Fatal(out)
		}
		mustContain(t, out, `BackOff`, `FailedScheduling`, `Pod/search-`)
	})

	t.Run("secrets are refused", func(t *testing.T) {
		out, isErr := call(t, cs, "list_resources", map[string]any{"resource": "secrets", "namespace": "shop"})
		if !isErr {
			t.Fatalf("want refusal, got:\n%s", out)
		}
		mustContain(t, out, `never reads Secrets`)
	})

	t.Run("RBAC denials are reported, not hidden", func(t *testing.T) {
		out, isErr := call(t, cs, "list_resources", map[string]any{"resource": "roles.rbac.authorization.k8s.io", "namespace": "shop"})
		if !isErr {
			t.Fatalf("want RBAC error, got:\n%s", out)
		}
		mustContain(t, out, `(?i)forbidden`)
	})

	t.Run("audit log records every call", func(t *testing.T) {
		f, err := os.Open(auditLog)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		n := 0
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			var e map[string]any
			if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
				t.Fatalf("invalid audit line %q: %v", sc.Text(), err)
			}
			n++
		}
		if n < 10 {
			t.Errorf("want at least 10 audit entries, got %d", n)
		}
	})
}

// The diagnose tools must explain every broken scenario in shop.yaml with
// the least-privilege ServiceAccount, without leaking credentials.
func TestDiagnostics(t *testing.T) {
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"))

	cases := []struct {
		name  string
		tool  string
		args  map[string]any
		wants []string
	}{
		{"crash loop and literal credential", "diagnose_workload", map[string]any{"kind": "deploy", "name": "checkout", "namespace": "shop"},
			[]string{`NOT READY`, `\[error\] Container app is crash-looping: the last run exited with code 1`,
				`\[warning\] Container app sets DB_PASSWORD as a literal value`, `Secrets db: not checked`}},
		{"image pull", "diagnose_workload", map[string]any{"kind": "deploy", "name": "catalog", "namespace": "shop"},
			[]string{`\[error\] Container app cannot pull image registry\.invalid/shop/catalog:1\.0\.0`}},
		{"insufficient cpu", "diagnose_workload", map[string]any{"kind": "deploy", "name": "search", "namespace": "shop"},
			[]string{`\[error\] Pod cannot be scheduled \(Unschedulable\):.*Insufficient cpu.*requests cpu 500`,
				`Pod placement \(estimate\)`, `0 candidate nodes`, `insufficient cpu`}},
		{"failing readiness probe and empty service", "diagnose_workload", map[string]any{"kind": "deploy", "name": "payments", "namespace": "shop"},
			[]string{`\[error\] Container app is running but its readiness probe fails \(HTTP GET :8080/healthz`,
				`\[error\] Service payments has no ready endpoints`}},
		{"missing storage class", "diagnose_workload", map[string]any{"kind": "deploy", "name": "reports", "namespace": "shop"},
			[]string{`StorageClass "fast-ssd" does not exist \(available: standard\)`}},
		{"missing configmap", "diagnose_workload", map[string]any{"kind": "deploy", "name": "notifier", "namespace": "shop"},
			[]string{`\[error\] Container app cannot start \(CreateContainerConfigError\)`, `\[error\] ConfigMap notifier-config does not exist`}},
		{"healthy workload", "diagnose_workload", map[string]any{"kind": "deploy", "name": "cart", "namespace": "shop"},
			[]string{`READY \(2/2 ready`, `- none: no problems detected`, `Service cart .*2 ready endpoints`}},
		{"pod directly", "diagnose_workload", map[string]any{"kind": "po", "name": podName(t, "checkout"), "namespace": "shop"},
			[]string{`crash-looping`, `managed by ReplicaSet checkout-`}},
		{"system daemonset", "diagnose_workload", map[string]any{"kind": "ds", "name": "kube-proxy", "namespace": "kube-system"},
			[]string{`DaemonSet kube-system/kube-proxy: READY`}},
		{"missing service", "diagnose_service", map[string]any{"name": "db:5432", "namespace": "shop"},
			[]string{`Service shop/db: NOT FOUND`, `Existing Services: cart, payments`}},
		{"service without ready backends", "diagnose_service", map[string]any{"name": "payments", "namespace": "shop"},
			[]string{`NO READY BACKENDS`, `owned by ReplicaSet payments-`, `Potential impact`,
				`Backend workload: Deployment shop/payments`, `Ingress shop/storefront: shop\.example\.test/pay -> Service payments:80`}},
		{"node capacity", "node_capacity", nil,
			[]string{`kubewitness-e2e-\S+-worker\s+Ready`, `node-role.kubernetes.io/control-plane:NoSchedule`, `shop/search-\S+ requests cpu 500`}},
		{"check access", "check_access", map[string]any{"namespace": "shop"},
			[]string{`yes list pods`, `yes read pod logs`, `get, list, watch: .*pods`}},
		{"cluster triage", "cluster_triage", nil,
			[]string{`Cluster triage \(all namespaces\): \d+ errors`, `Nodes: 2, 2 Ready`,
				`\[error\] Deployment shop/checkout .*crash-looping`, `\[error\] Deployment shop/catalog .*cannot pull image`,
				`\[error\] Deployment shop/search .*cannot be scheduled`, `\[error\] Deployment shop/notifier .*CreateContainerConfigError`,
				`next: diagnose_workload kind=Deployment name=payments namespace=shop`}},
		{"namespace triage", "cluster_triage", map[string]any{"namespace": "kube-system"},
			[]string{`Cluster triage \(namespace kube-system\): OK: nothing needs attention`}},
		{"deployment rollout history", "get_rollout_history", map[string]any{"kind": "deploy", "name": "cart", "namespace": "shop"},
			[]string{`Deployment shop/cart: \d+ revisions`, `revision \d+ \(current\), ReplicaSet cart-\S+, created .* ago, \d+/\d+ ready`, `images: `}},
		{"daemonset rollout history", "get_rollout_history", map[string]any{"kind": "ds", "name": "kube-proxy", "namespace": "kube-system"},
			[]string{`DaemonSet kube-system/kube-proxy: \d+ revisions`, `ControllerRevision kube-proxy-`, `images: .*kube-proxy`}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, isErr := call(t, cs, c.tool, c.args)
			if isErr {
				t.Fatal(out)
			}
			mustContain(t, out, c.wants...)
			mustNotLeak(t, out)
		})
	}
}

// Triage deliberately ignores Pending claims during their first minute.
// A warm build cache can make the rest of the suite faster than that.
func TestPendingClaimTriage(t *testing.T) {
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"))
	const warning = "[warning] PersistentVolumeClaim shop/reports-data: Pending"
	deadline := time.Now().Add(90 * time.Second)
	for {
		out, isErr := call(t, cs, "cluster_triage", nil)
		if isErr {
			t.Fatal(out)
		}
		mustNotLeak(t, out)
		if strings.Contains(out, warning) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("missing %q after waiting for the claim to age:\n%s", warning, out)
		}
		time.Sleep(3 * time.Second)
	}
}

// With cluster-admin credentials, RBAC allows everything: the read-only guard
// must still stop Secrets and mutations.
func TestGuardWithAdminCredentials(t *testing.T) {
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_ADMIN_KUBECONFIG"))

	out, _ := call(t, cs, "cluster_info", nil)
	mustContain(t, out, `identity: kubernetes-admin`)

	for _, resource := range []string{"secrets", "secret", "v1/secrets"} {
		out, isErr := call(t, cs, "get_resource", map[string]any{"resource": resource, "name": "db", "namespace": "shop"})
		if !isErr {
			t.Errorf("%s: want refusal, got:\n%s", resource, out)
		}
		mustNotLeak(t, out)
	}
}

func TestNamespaceScope(t *testing.T) {
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"), "--namespaces", "shop")
	if out, isErr := call(t, cs, "list_resources", map[string]any{"resource": "pods", "namespace": "kube-system"}); !isErr {
		t.Errorf("kube-system should be out of scope:\n%s", out)
	}
	if out, isErr := call(t, cs, "list_resources", map[string]any{"resource": "pods", "namespace": "shop"}); isErr {
		t.Errorf("shop should be in scope:\n%s", out)
	}
}

// The full profile installs common platform add-ons; their CRDs must resolve.
func TestAddonCRDs(t *testing.T) {
	if os.Getenv("KUBEWITNESS_E2E_PROFILE") != "full" {
		t.Skip("needs the full profile")
	}
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_ADMIN_KUBECONFIG"))
	for resource, ns := range map[string]string{
		"applications.argoproj.io":              "argocd",
		"servicemonitors.monitoring.coreos.com": "monitoring",
		"certificates.cert-manager.io":          "cert-manager",
	} {
		if out, isErr := call(t, cs, "list_resources", map[string]any{"resource": resource, "namespace": ns}); isErr {
			t.Errorf("%s: %s", resource, out)
		}
	}
	out, isErr := call(t, cs, "list_resources", map[string]any{"resource": "nodes"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, `Ready=True`)
}

type bearer struct {
	token string
	next  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(r)
}

// kubewitness running as a pod with its ServiceAccount, reached over HTTP.
func TestInClusterHTTP(t *testing.T) {
	url := os.Getenv("KUBEWITNESS_E2E_HTTP_URL")
	if url == "" {
		t.Skip("kubewitness is not deployed (hack/e2e.sh deploy)")
	}
	raw, err := os.ReadFile(os.Getenv("KUBEWITNESS_E2E_HTTP_TOKEN_FILE"))
	if err != nil {
		t.Fatal(err)
	}
	token := strings.TrimSpace(string(raw))

	t.Run("requests without token are rejected", func(t *testing.T) {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(`{}`))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("want 401, got %d", resp.StatusCode)
		}
	})

	t.Run("agent session with token", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		transport := &mcp.StreamableClientTransport{
			Endpoint:   url,
			HTTPClient: &http.Client{Transport: bearer{token: token, next: http.DefaultTransport}},
		}
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "kubewitness-e2e-http", Version: "0"}, nil).Connect(ctx, transport, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cs.Close() }()

		out, isErr := call(t, cs, "cluster_info", nil)
		if isErr {
			t.Fatal(out)
		}
		mustContain(t, out, `identity: system:serviceaccount:kubewitness:kubewitness`, `context: in-cluster`)

		out, isErr = call(t, cs, "list_resources", map[string]any{"resource": "pods", "namespace": "shop"})
		if isErr {
			t.Fatal(out)
		}
		mustContain(t, out, `checkout-`)
	})
}

// The full profile runs kube-prometheus-stack; the metric tools query it
// through a port-forward with the ServiceAccount identity for Kubernetes.
func TestMetrics(t *testing.T) {
	promURL := os.Getenv("KUBEWITNESS_E2E_PROMETHEUS_URL")
	if promURL == "" {
		t.Skip("needs the full profile (kube-prometheus-stack)")
	}
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"), "--prometheus-url", promURL)

	out, isErr := call(t, cs, "cluster_info", nil)
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, `metrics backend: Prometheus API \d+\.\d+`)

	// Throttling and memory need a few scrapes after the hot pod started.
	deadline := time.Now().Add(4 * time.Minute)
	for {
		out, isErr = call(t, cs, "workload_metrics", map[string]any{"kind": "deploy", "name": "hot", "namespace": "shop", "range": "15m"})
		if isErr {
			t.Fatal(out)
		}
		if strings.Contains(out, "CPU-throttled") && strings.Contains(out, "of its memory limit") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no throttling or memory finding for shop/hot:\n%s", out)
		}
		time.Sleep(15 * time.Second)
	}
	mustContain(t, out, `container app:`, `memory +now 7\d\.\dMiB.*limit 80Mi \(max 9\d% of it\)`, `throttled +now \d+%`)

	out, _ = call(t, cs, "diagnose_workload", map[string]any{"kind": "deploy", "name": "hot", "namespace": "shop"})
	mustContain(t, out, `\[warning\] Container app was CPU-throttled`, `Usage over the last 1h \(Prometheus`)

	out, _ = call(t, cs, "query_metrics", map[string]any{"query": `sum by (namespace) (kube_pod_container_status_restarts_total{namespace="shop"})`})
	mustContain(t, out, `\{namespace="shop"\} [1-9]`)

	out, _ = call(t, cs, "query_metrics", map[string]any{"query": "up", "range": "30d"})
	mustContain(t, out, `range|budget`)

	// Alerts need their "for" duration; only check the call and the format.
	out, isErr = call(t, cs, "list_alerts", map[string]any{"state": "all"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, `^\d+ all alerts in \d+ groups`)
	if strings.Contains(out, "Watchdog") {
		t.Errorf("meta alert shown:\n%s", out)
	}
	mustNotLeak(t, out)

	// Under a namespace scope, free PromQL is off unless named.
	scoped, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"), "--prometheus-url", promURL, "--namespaces", "shop")
	res, err := scoped.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if tool.Name == "query_metrics" {
			t.Error("query_metrics exposed under a namespace scope")
		}
	}
}

// log_patterns reads logs through the API server and needs no backend.
func TestLogPatterns(t *testing.T) {
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"))
	out, isErr := call(t, cs, "log_patterns", map[string]any{"kind": "deploy", "name": "checkout", "namespace": "shop"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, `^Deployment shop/checkout: \d+ patterns in \d+ lines from \d of \d pods`,
		`\[error\] x\d+ in .*: FATAL: could not connect to database`)
	mustNotLeak(t, out)
}

// The full profile runs Loki with Alloy shipping the shop namespace.
func TestSearchLogs(t *testing.T) {
	lokiURL := os.Getenv("KUBEWITNESS_E2E_LOKI_URL")
	if lokiURL == "" {
		t.Skip("needs the full profile (Loki)")
	}
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"), "--loki-url", lokiURL)
	out, _ := call(t, cs, "cluster_info", nil)
	mustContain(t, out, `log backend: Loki, query budget`)

	// Alloy needs a moment after the cluster came up to ship the first lines.
	deadline := time.Now().Add(3 * time.Minute)
	for {
		var isErr bool
		out, isErr = call(t, cs, "search_logs", map[string]any{"namespace": "shop", "pod": "checkout-.*"})
		if isErr {
			t.Fatal(out)
		}
		if strings.Contains(out, "FATAL: could not connect to database") || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Second)
	}
	mustContain(t, out, `query: \{namespace="shop", pod=~"checkout-\.\*"\}`, `\[error\] x\d+ in .*: FATAL: could not connect to database`)
	mustNotLeak(t, out)

	out, _ = call(t, cs, "search_logs", map[string]any{"query": `sum by (pod) (count_over_time({namespace="shop"} |= "FATAL" [5m]))`, "since": "30m"})
	mustContain(t, out, `\{pod="checkout-[a-z0-9-]+"\} now \d`)

	scoped, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"), "--loki-url", lokiURL, "--namespaces", "shop")
	out, isErr := call(t, scoped, "search_logs", map[string]any{"query": `{namespace="kube-system"}`})
	if !isErr || !strings.Contains(out, "outside the configured scope") {
		t.Errorf("query outside the scope not refused: %s", out)
	}
}

// The full profile runs Tempo; telemetrygen sends traces of a "checkout"
// service every minute, some of them failing.
func TestTraces(t *testing.T) {
	for _, b := range []struct{ name, env, flag, info, query string }{
		{"tempo", "KUBEWITNESS_E2E_TEMPO_URL", "--tempo-url", `trace backend: Tempo v?\d+\.\d+`, `status = error`},
		{"jaeger", "KUBEWITNESS_E2E_JAEGER_URL", "--jaeger-url", `trace backend: Jaeger \(\d+ services\)`, `Jaeger query: service "checkout", errors only`},
	} {
		t.Run(b.name, func(t *testing.T) {
			u := os.Getenv(b.env)
			if u == "" {
				t.Skip("needs the full profile")
			}
			testTraces(t, b.flag, u, b.info, b.query)
		})
	}
}

func testTraces(t *testing.T, flag, backendURL, info, query string) {
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"), flag, backendURL)
	out, _ := call(t, cs, "cluster_info", nil)
	mustContain(t, out, info)

	deadline := time.Now().Add(3 * time.Minute)
	for {
		var isErr bool
		out, isErr = call(t, cs, "find_traces", map[string]any{"service": "checkout", "errorsOnly": true})
		if isErr {
			t.Fatal(out)
		}
		if regexp.MustCompile(`(?m)^[0-9a-f]{16,32} `).MatchString(out) || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Second)
	}
	mustContain(t, out, query, `(?m)^[0-9a-f]{16,32} +\S+  checkout: `)
	id := regexp.MustCompile(`(?m)^([0-9a-f]{16,32}) `).FindStringSubmatch(out)[1]

	out, isErr := call(t, cs, "get_trace", map[string]any{"traceId": id})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, `^trace `+id+`: checkout `, `Failing spans, deepest first`, `Critical path`, `Self time per service: checkout`)
}

// investigate works with whatever backends the profile has.
func TestInvestigate(t *testing.T) {
	args := []string{}
	for flag, env := range map[string]string{"--prometheus-url": "KUBEWITNESS_E2E_PROMETHEUS_URL", "--loki-url": "KUBEWITNESS_E2E_LOKI_URL",
		"--tempo-url": "KUBEWITNESS_E2E_TEMPO_URL"} {
		if v := os.Getenv(env); v != "" {
			args = append(args, flag, v)
		}
	}
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"), args...)
	out, isErr := call(t, cs, "investigate", map[string]any{"kind": "deploy", "name": "checkout", "namespace": "shop"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, `^Deployment shop/checkout \(investigation, last 1h\): NOT READY`, `crash-looping`,
		`Timeline \(UTC, oldest first\):`, `rollout .*ReplicaSet checkout-`, `FATAL: could not connect to database`)
	if os.Getenv("KUBEWITNESS_E2E_TEMPO_URL") != "" {
		mustContain(t, out, `Failing traces of service "checkout" \(Tempo\):\n  \d+ failing traces`)
	}
	mustNotLeak(t, out)
}

// The full profile has an Argo CD Application with an unreachable repository.
func TestGitOpsStatus(t *testing.T) {
	if os.Getenv("KUBEWITNESS_E2E_PROFILE") != "full" {
		t.Skip("needs the full profile (Argo CD)")
	}
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"))
	deadline := time.Now().Add(2 * time.Minute)
	var out string
	for {
		var isErr bool
		out, isErr = call(t, cs, "gitops_status", map[string]any{"namespace": "shop"})
		if isErr {
			t.Fatal(out)
		}
		if strings.Contains(out, "ComparisonError") || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Second)
	}
	mustContain(t, out, `GitOps: 1 Application \(Argo CD\) \(1 with problems\)`, `\[error\] Application argocd/shop: sync Unknown`,
		`git\.invalid/shop/deploy\.git @ main, path overlays/prod`, `ComparisonError: `)
}

func TestSecurityFindings(t *testing.T) {
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"))
	out, isErr := call(t, cs, "security_findings", map[string]any{"namespace": "shop"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, `^Security findings for namespace shop: \d+ pods checked`, `\[warning\] No memory limit \(\d+\):\n  - Deployment shop/`)
}

// The full profile has a self-signed Certificate and one whose ClusterIssuer is missing.
func TestDiagnoseCertificate(t *testing.T) {
	if os.Getenv("KUBEWITNESS_E2E_PROFILE") != "full" {
		t.Skip("needs the full profile (cert-manager)")
	}
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"))
	var out string
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(5 * time.Second) {
		out, _ = call(t, cs, "diagnose_certificate", map[string]any{"namespace": "shop", "name": "shop-internal"})
		if strings.Contains(out, "Ready True") || time.Now().After(deadline) {
			break
		}
	}
	mustContain(t, out, `Certificate shop/shop-internal: Ready True`, `ClusterIssuer selfsigned \(selfSigned\): Ready True`, `valid until `)
	out, isErr := call(t, cs, "diagnose_certificate", map[string]any{"namespace": "shop", "name": "shop-public"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, `\[error\] ClusterIssuer letsencrypt-prod does not exist in the cluster`)
	out, _ = call(t, cs, "diagnose_certificate", map[string]any{"namespace": "shop"})
	mustContain(t, out, `Certificate shop/shop-public not ready`)
	mustNotLeak(t, out)
	out, _ = call(t, cs, "cluster_triage", map[string]any{"namespace": "shop", "limit": 50})
	mustContain(t, out, `Certificate shop/shop-public: not ready`, `diagnose_certificate namespace=shop name=shop-public`)
	mustNotLeak(t, out)
}

func TestDiagnoseMesh(t *testing.T) {
	if os.Getenv("KUBEWITNESS_E2E_PROFILE") != "full" {
		t.Skip("needs the full profile (Istio)")
	}
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"))
	out, isErr := call(t, cs, "diagnose_mesh", map[string]any{"namespace": "mesh", "name": "orders"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		`Service mesh/orders in the mesh: PROBLEMS`,
		`istiod 1/1 ready`,
		`orders-[a-z0-9]+-[a-z0-9]+: sidecar ready`,
		`effective mode STRICT \(PeerAuthentication mesh/default, namespace\)`,
		`cannot connect in plain text: legacy-`,
		`Subset v2 of DestinationRule mesh/orders selects no pod`,
		`-> orders subset v2 weight 20`,
		`DENY mesh/deny-admin \(selector app=orders\)`)
	mustNotLeak(t, out)
}

func TestOpenShift(t *testing.T) {
	profile := os.Getenv("KUBEWITNESS_E2E_PROFILE")
	if profile != "full" && profile != "openshift-api" {
		t.Skip("needs the full or openshift-api profile")
	}
	fixtureVersion := os.Getenv("KUBEWITNESS_E2E_OPENSHIFT_VERSION")
	if fixtureVersion == "" {
		t.Fatal("OpenShift fixture version is missing")
	}
	lastDot := strings.LastIndex(fixtureVersion, ".")
	if lastDot < 0 {
		t.Fatalf("invalid OpenShift fixture version %q", fixtureVersion)
	}
	channel := fixtureVersion[:lastDot]
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"))
	out, isErr := call(t, cs, "diagnose_route", map[string]any{"host": "cart.apps.example.test"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		`Route shop/cart \(cart.apps.example.test/\): OK`,
		`router default: admitted`,
		`termination edge, plain HTTP: Redirect`,
		`Route shop/cart-copy \(cart.apps.example.test/v2\): PROBLEMS`,
		`Router default does not admit the route \(HostAlreadyClaimed\)`,
		`Backend Service shop/cart-v2 does not exist`)
	out, isErr = call(t, cs, "cluster_triage", nil)
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		`ClusterVersion `+regexp.QuoteMeta(fixtureVersion)+`: failing \(ClusterOperatorDegraded\)`,
		`ClusterOperator ingress: degraded \(IngressDegraded\)`,
		`OpenShift `+regexp.QuoteMeta(fixtureVersion)+`: 2 ClusterOperators, 1 unavailable or degraded`)
	out, _ = call(t, cs, "cluster_info", nil)
	mustContain(t, out, `distribution: OpenShift `+regexp.QuoteMeta(fixtureVersion)+` \(channel stable-`+regexp.QuoteMeta(channel)+`\)`)
	mustNotLeak(t, out)
}

func TestNetworkTools(t *testing.T) {
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"))
	out, isErr := call(t, cs, "diagnose_route", map[string]any{"host": "shop.example.test"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, `Ingress shop/storefront: PROBLEMS`, `IngressClass nginx does not exist`,
		`Service cart:80: OK`, `Backend Service shop/payments: NO READY BACKENDS`)

	out, isErr = call(t, cs, "network_policies", map[string]any{"namespace": "shop", "pod": "cart", "fromPod": "payments", "port": "8080"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, `Ingress: isolated by cart-ingress`, `pods app=checkout in the same namespace on ports TCP 8080`,
		`ingress of cart-\S+: BLOCKED`, `result: BLOCKED`)
	out, _ = call(t, cs, "network_policies", map[string]any{"namespace": "shop", "pod": "cart", "fromPod": "checkout", "port": "8080"})
	mustContain(t, out, `result: ALLOWED`)
}

// The full profile has OpenSearch with container log lines in ECS fields,
// dynamically mapped (text with .keyword sub-fields, as without a template).
func TestSearchLogsElasticsearch(t *testing.T) {
	esURL := os.Getenv("KUBEWITNESS_E2E_ES_URL")
	if esURL == "" {
		t.Skip("needs the full profile (OpenSearch)")
	}
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	doc := "apiVersion: kubewitness.io/v1alpha1\nkind: Config\nbackends:\n  elasticsearch:\n    url: " + esURL +
		"\n    index: logs-*\n    fields:\n      namespace: kubernetes.namespace.keyword\n      pod: kubernetes.pod.name.keyword\n" +
		"      container: kubernetes.container.name.keyword\n"
	if err := os.WriteFile(cfg, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"), "--config", cfg)
	out, _ := call(t, cs, "cluster_info", nil)
	mustContain(t, out, `log backend: OpenSearch \d+\.\d+`)
	out, isErr := call(t, cs, "search_logs", map[string]any{"namespace": "shop", "pod": "checkout-*", "since": "2h"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, `\[error\] x\d+ in checkout-\S+, .*: FATAL: could not connect to database db:<n> \(attempt <n>\)`)
	if strings.Contains(out, "another namespace") || strings.Contains(out, "cart-") {
		t.Errorf("filters not applied:\n%s", out)
	}
	out, _ = call(t, cs, "search_logs", map[string]any{"namespace": "shop", "query": "slow-upstream", "mode": "lines", "since": "2h"})
	mustContain(t, out, `payments-7d9f-x2/app: level=warn msg=slow-upstream`)
}

// Use the image built for this kind run. No host files, credentials or
// network interfaces other than loopback are available during inspection.
func TestOfflineBundle(t *testing.T) {
	for _, tc := range []struct{ name, limit, want string }{
		{"checkout", "65536", "Timeline"},
		{"bundle-limit", "1024", "output truncated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			collect := exec.CommandContext(ctx, binary, "bundle", "collect", "Deployment", "shop", tc.name, "1h",
				"--kubeconfig", os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"), "--max-output-bytes", tc.limit)
			collect.Stderr = os.Stderr
			data, err := collect.Output()
			if err != nil {
				t.Fatal(err)
			}
			mustNotLeak(t, string(data))
			inspect := exec.CommandContext(ctx, "docker", "run", "--rm", "-i", "--pull=never", "--network=none", "--read-only", "kubewitness:e2e", "bundle", "inspect")
			inspect.Stdin = bytes.NewReader(data)
			inspect.Stderr = os.Stderr
			out, err := inspect.Output()
			if err != nil {
				t.Fatal(err)
			}
			mustNotLeak(t, string(out))
			mustContain(t, string(out), "Saved investigation for Deployment shop/"+tc.name, "Not checked:", "traces: no trace backend", tc.want)
		})
	}
}

func TestScalingDiagnostics(t *testing.T) {
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"))
	const ns = "kw-scaling"
	// Wait for the first HPA reconciliation, independent of metrics-server.
	deadline := time.Now().Add(90 * time.Second)
	for {
		out, failed := call(t, cs, "cluster_triage", map[string]any{"namespace": ns})
		if failed || time.Now().After(deadline) {
			t.Fatal(out)
		}
		if strings.Contains(out, "exceeded quota: pod-budget") && strings.Contains(out, "HPA kw-scaling/orphan: Deployment/missing: AbleToScale=False (FailedGetScale)") {
			mustContain(t, out, "next: get_resource resource=horizontalpodautoscalers.autoscaling name=orphan namespace=kw-scaling")
			break
		}
		time.Sleep(2 * time.Second)
	}
	for _, tool := range []string{"diagnose_workload", "investigate"} {
		out, failed := call(t, cs, tool, map[string]any{"kind": "Deployment", "namespace": ns, "name": "worker"})
		if failed {
			t.Fatal(out)
		}
		mustContain(t, out, "Horizontal autoscaling:", "HPA worker-scaling: min 1, max 3",
			"ResourceQuota pod-budget pods: used 0, hard 0, rejected request 1", "would exceed the current limit by 1")
		mustNotLeak(t, out)
	}
}

func TestPodTemplateDrift(t *testing.T) {
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"))
	for _, tool := range []string{"diagnose_workload", "investigate"} {
		out, failed := call(t, cs, tool, map[string]any{"kind": "ReplicaSet", "namespace": "kw-drift", "name": "worker"})
		if failed || strings.Contains(out, "initial-mode") || strings.Contains(out, "updated-mode") {
			t.Fatalf("%s failed or exposed an environment value", tool)
		}
		mustContain(t, out, "Pod template drift in 1 of 1 live pods", "container worker: env")
		mustNotLeak(t, out)
	}
}
