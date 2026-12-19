// Package tools implements the MCP tools kubewitness exposes. Every tool is
// read-only, returns compact text meant for an LLM context window and passes
// its output through redaction and the output budget.
package tools

import (
	"errors"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/SoufianAy/kubewitness/internal/kube"
	"github.com/SoufianAy/kubewitness/internal/policy"
)

// Deps are the shared dependencies of all tools.
type Deps struct {
	Clients *kube.Clients
	Policy  policy.Policy
	// Now is injectable for deterministic ages in tests.
	Now func() time.Time
}

func (d *Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// Register adds all tools to the server.
func Register(s *mcp.Server, d *Deps) {
	registerClusterInfo(s, d)
	registerListResources(s, d)
	registerGetResource(s, d)
	registerListEvents(s, d)
	registerGetPodLogs(s, d)
	registerDiagnoseWorkload(s, d)
	registerDiagnoseService(s, d)
	registerNodeCapacity(s, d)
	registerCheckAccess(s, d)
	registerClusterTriage(s, d)
	registerRolloutHistory(s, d)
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
