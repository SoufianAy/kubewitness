// Package tools implements the MCP tools kubewitness exposes. Every tool is
// read-only, returns compact text meant for an LLM context window and passes
// its output through redaction and the output budget.
package tools

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/SoufianAy/kubewitness/internal/kube"
	"github.com/SoufianAy/kubewitness/internal/logs"
	"github.com/SoufianAy/kubewitness/internal/metrics"
	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/traces"
)

// Deps are the shared dependencies of all tools.
type Deps struct {
	Clients *kube.Clients
	Policy  policy.Policy
	// Now is injectable for deterministic ages in tests.
	Now func() time.Time
	// Tools are the enabled tool names; empty means all.
	Tools []string
	// Metrics is the Prometheus-compatible backend; nil when not configured.
	Metrics *metrics.Client
	// Logs is the Loki backend; nil when not configured.
	Logs *logs.Loki
	// Elastic is the Elasticsearch or OpenSearch log backend; nil when not
	// configured. At most one of Logs and Elastic is set.
	Elastic *logs.Elastic
	// Traces is the trace backend (Tempo or Jaeger); nil when not configured.
	Traces traces.Backend
}

func (d *Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// Toolsets group tools so deployments can expose only what they need.
// Fewer tools mean fewer tokens for tool descriptions and a smaller surface.
const (
	ToolsetCore     = "core"
	ToolsetDiagnose = "diagnose"
)

// toolDef is one entry of the tool catalog.
type toolDef struct {
	name, toolset string
	// hint is the line the server instructions carry for this tool.
	hint     string
	register func(*mcp.Server, *Deps)
}

// catalog lists every tool in the order agents should consider them.
var catalog = []toolDef{
	{"cluster_info", ToolsetCore, "Call cluster_info first to see the cluster, your identity, the enabled tools and the limits that apply.", registerClusterInfo},
	{"cluster_triage", ToolsetDiagnose, `For "what is wrong?" without a specific target call cluster_triage first.`, registerClusterTriage},
	{"diagnose_workload", ToolsetDiagnose, "For a broken workload call diagnose_workload first: it returns findings with evidence in one call.", registerDiagnoseWorkload},
	{"diagnose_service", ToolsetDiagnose, "Use diagnose_service for connection problems.", registerDiagnoseService},
	{"node_capacity", ToolsetDiagnose, "Use node_capacity for Pending pods and capacity.", registerNodeCapacity},
	{"get_rollout_history", ToolsetDiagnose, "Use get_rollout_history to see what changed before a workload broke.", registerRolloutHistory},
	{"log_patterns", ToolsetDiagnose, "Use log_patterns to see what all replicas of a workload log, grouped and counted.", registerLogPatterns},
	{"investigate", ToolsetDiagnose, "Use investigate to correlate alerts, usage, logs, traces and events of one workload in a timeline.", registerInvestigate},
	{"check_access", ToolsetCore, "Use check_access when something looks empty (it may be hidden by RBAC).", registerCheckAccess},
	{"list_resources", ToolsetCore, "Use list_resources to find objects and unhealthy ones.", registerListResources},
	{"get_resource", ToolsetCore, "Use get_resource for the spec and status of one object.", registerGetResource},
	{"list_events", ToolsetCore, "Use list_events for the events of an object or namespace.", registerListEvents},
	{"get_pod_logs", ToolsetCore, "Use get_pod_logs for crash details.", registerGetPodLogs},
	{"list_alerts", ToolsetMetrics, "Use list_alerts for firing Prometheus alerts.", registerListAlerts},
	{"workload_metrics", ToolsetMetrics, "Use workload_metrics for the CPU, memory and throttling of a workload over time.", registerWorkloadMetrics},
	{"query_metrics", ToolsetMetrics, "Use query_metrics for any other PromQL question.", registerQueryMetrics},
	{"search_logs", ToolsetLogs, "Use search_logs to search logs in the log backend, also of pods that no longer exist.", registerSearchLogs},
	{"find_traces", ToolsetTraces, "Use find_traces for the slowest or failing requests of a service.", registerFindTraces},
	{"get_trace", ToolsetTraces, "Use get_trace to see where one request failed or spent its time.", registerGetTrace},
	{"gitops_status", ToolsetGitOps, "Use gitops_status for Argo CD and Flux sync and health problems.", registerGitOpsStatus},
	{"diagnose_certificate", ToolsetPlatform, "Use diagnose_certificate when a cert-manager Certificate is not issued or renewed.", registerDiagnoseCertificate},
	{"diagnose_route", ToolsetPlatform, "Use diagnose_route when a host name or path is not reachable from outside the cluster.", registerDiagnoseRoute},
	{"network_policies", ToolsetPlatform, "Use network_policies to see what NetworkPolicies allow for a pod or whether pod A may connect to pod B.", registerNetworkPolicies},
	{"diagnose_mesh", ToolsetPlatform, "Use diagnose_mesh for 503, 403 or connection resets between services in an Istio mesh.", registerDiagnoseMesh},
	{"security_findings", ToolsetSecurity, "Use security_findings for risky pod settings such as privileged containers or missing limits.", registerSecurityFindings},
}

// toolNames lists every tool kubewitness has, in catalog order. It is kept
// apart from catalog so tools can refer to it without an initialization cycle.
var toolNames = []string{
	"cluster_info", "cluster_triage", "diagnose_workload", "diagnose_service", "node_capacity",
	"get_rollout_history", "log_patterns", "investigate", "check_access", "list_resources", "get_resource", "list_events", "get_pod_logs",
	"list_alerts", "workload_metrics", "query_metrics", "search_logs", "find_traces", "get_trace", "gitops_status", "diagnose_certificate", "diagnose_route", "network_policies", "diagnose_mesh", "security_findings",
}

// ToolNames returns every tool kubewitness has, in catalog order.
func ToolNames() []string { return slices.Clone(toolNames) }

// ToolsetNames returns the toolsets this version provides.
func ToolsetNames() []string {
	return []string{ToolsetCore, ToolsetDiagnose, ToolsetMetrics, ToolsetLogs, ToolsetTraces, ToolsetGitOps, ToolsetPlatform, ToolsetSecurity}
}

// Selection is the set of tools a server exposes.
type Selection struct {
	Toolsets []string // enabled toolsets
	Enable   []string // single tools added on top of the toolsets
	Disable  []string // single tools removed
	// Unavailable maps toolsets whose backend is not configured to the
	// setting that enables them. They are left out of the default selection
	// and are an error when named.
	Unavailable map[string]string
	// Scoped is set when a namespace scope is configured. Tools that cannot
	// honour the scope (free PromQL) then need to be enabled by name.
	Scoped bool
}

// unscopedTools read data across namespaces regardless of the scope.
var unscopedTools = map[string]bool{"query_metrics": true, "find_traces": true, "get_trace": true}

// Resolve turns a selection into tool names, in catalog order. An empty
// Toolsets list means every toolset. Unknown names are errors, so a typo
// cannot silently expose or hide tools.
func (sel Selection) Resolve() ([]string, error) {
	sets := map[string]bool{}
	if len(sel.Toolsets) == 0 {
		for _, ts := range ToolsetNames() {
			sets[ts] = sel.Unavailable[ts] == ""
		}
	}
	for _, ts := range sel.Toolsets {
		switch {
		case sel.Unavailable[ts] != "":
			return nil, fmt.Errorf("toolset %q needs %s", ts, sel.Unavailable[ts])
		case slices.Contains(ToolsetNames(), ts):
			sets[ts] = true
		default:
			return nil, fmt.Errorf("unknown toolset %q (available: %s)", ts, strings.Join(ToolsetNames(), ", "))
		}
	}
	known := ToolNames()
	check := func(names []string) error {
		for _, n := range names {
			if !slices.Contains(known, n) {
				return fmt.Errorf("unknown tool %q (available: %s)", n, strings.Join(known, ", "))
			}
		}
		return nil
	}
	if err := check(sel.Enable); err != nil {
		return nil, err
	}
	for _, t := range catalog {
		if slices.Contains(sel.Enable, t.name) && sel.Unavailable[t.toolset] != "" {
			return nil, fmt.Errorf("tool %q needs %s", t.name, sel.Unavailable[t.toolset])
		}
	}
	if err := check(sel.Disable); err != nil {
		return nil, err
	}
	var out []string
	for _, t := range catalog {
		inSet := sets[t.toolset] && (!sel.Scoped || !unscopedTools[t.name])
		on := inSet || slices.Contains(sel.Enable, t.name)
		if on && !slices.Contains(sel.Disable, t.name) {
			out = append(out, t.name)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("the configuration disables every tool")
	}
	return out, nil
}

// enabled reports whether a tool is exposed. Empty d.Tools means every tool
// whose backend is configured.
func (d *Deps) enabled(t toolDef) bool {
	if len(d.Tools) > 0 {
		return slices.Contains(d.Tools, t.name)
	}
	switch t.toolset {
	case ToolsetMetrics:
		return d.Metrics != nil
	case ToolsetLogs:
		return d.Logs != nil || d.Elastic != nil
	case ToolsetTraces:
		return d.Traces != nil
	}
	return true
}

// Register adds the enabled tools to the server.
func Register(s *mcp.Server, d *Deps) {
	for _, t := range catalog {
		if d.enabled(t) {
			t.register(s, d)
		}
	}
}

// Hints returns the server instruction lines for the enabled tools, so
// agents are never pointed to a tool that does not exist.
func Hints(d *Deps) []string {
	var out []string
	for _, t := range catalog {
		if d.enabled(t) {
			out = append(out, t.hint)
		}
	}
	return out
}

// readOnly marks a tool as read-only and closed-world for clients that show
// or use annotations.
func readOnly(title string) *mcp.ToolAnnotations {
	f := false
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, OpenWorldHint: &f}
}

// text builds a successful result after applying the output budget.
func (d *Deps) text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: d.Policy.Truncate(s)}}}
}

var secretsGVR = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

// explain turns API errors into messages an agent can act on.
func explain(err error) error {
	if errors.Is(err, kube.ErrBlocked) {
		return fmt.Errorf("%w. kubewitness is read-only by design and never reads Secrets or opens exec/attach/port-forward/proxy channels", err)
	}
	return err
}

func errSecrets() error {
	return errors.New("kubewitness never reads Secrets, not even their metadata (see ADR 0004). " +
		"Check how a workload references the Secret instead (env valueFrom.secretKeyRef, volumes, imagePullSecrets) and ask a human to verify its content")
}

func clamp(v, def, upper int64) int64 {
	switch {
	case v <= 0:
		return def
	case v > upper:
		return upper
	default:
		return v
	}
}

// age renders a duration like kubectl does: 45s, 12m, 5h, 3d.
func age(d time.Duration) string {
	switch {
	case d < 0:
		return "0s"
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}
