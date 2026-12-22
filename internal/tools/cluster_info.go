package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type clusterInfoIn struct {
	UpgradeTarget string `json:"upgradeTarget,omitempty" jsonschema:"Kubernetes target version for an upgrade readiness report, e.g. 1.37"`
	Namespace     string `json:"namespace,omitempty" jsonschema:"namespace of workload checks; required with a namespace scope"`
}

func registerClusterInfo(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "cluster_info",
		Description: "Start here. Shows which cluster and context kubewitness is connected to, the Kubernetes version, " +
			"the identity it acts as, and the limits it applies (read-only, Secrets never read, namespace scope). " +
			"What this identity cannot see is decided by Kubernetes RBAC; a 403 means missing permissions, not a missing object.",
		Annotations: readOnly("Cluster info"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in clusterInfoIn) (*mcp.CallToolResult, any, error) {
		if in.UpgradeTarget != "" {
			r, err := d.upgradeReadiness(ctx, in)
			if err != nil {
				return nil, nil, err
			}
			return d.text(r.String()), nil, nil
		}
		c := d.Clients
		var b strings.Builder
		fmt.Fprintf(&b, "context: %s\nserver: %s\n", c.ContextName, c.Server)

		if v, err := c.Discovery.ServerVersion(); err == nil {
			fmt.Fprintf(&b, "kubernetes: %s (%s)\n", v.GitVersion, v.Platform)
			if os := d.openShiftVersion(ctx); os != "" {
				fmt.Fprintf(&b, "distribution: %s\n", os)
			}
			if nodes, err := c.Typed.CoreV1().Nodes().List(ctx, metav1.ListOptions{}); err == nil {
				if p := clusterProvider(nodes.Items); p != "" {
					fmt.Fprintf(&b, "provider: %s\n", p)
				}
			}
		} else {
			fmt.Fprintf(&b, "kubernetes: unknown (%v)\n", err)
		}

		review, err := c.Typed.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authnv1.SelfSubjectReview{}, metav1.CreateOptions{})
		switch {
		case err != nil:
			fmt.Fprintf(&b, "identity: unknown (%v)\n", err)
		case review.Status.UserInfo.Username != "":
			u := review.Status.UserInfo
			fmt.Fprintf(&b, "identity: %s\ngroups: %s\n", u.Username, strings.Join(u.Groups, ", "))
		default:
			b.WriteString("identity: unknown\n")
		}

		b.WriteString("\nkubewitness limits:\n")
		b.WriteString("- read-only: every mutating API request is blocked before it leaves kubewitness\n")
		b.WriteString("- Secrets are never read; exec, attach, port-forward and proxy are blocked\n")
		b.WriteString("- output is redacted (credentials, tokens) and truncated to the output budget\n")
		if d.Policy.Scoped() {
			fmt.Fprintf(&b, "- namespace scope: %s\n", strings.Join(d.Policy.Namespaces, ", "))
		} else {
			b.WriteString("- namespace scope: none (whatever RBAC allows)\n")
		}
		if d.Metrics != nil {
			if v, err := d.Metrics.BuildInfo(ctx); err == nil {
				fmt.Fprintf(&b, "- metrics backend: Prometheus API %s, query budget %s range, %d points per series\n",
					v, short(d.Metrics.Budget().MaxRange), d.Metrics.Budget().MaxPoints)
			} else {
				fmt.Fprintf(&b, "- metrics backend: configured but not reachable (%s)\n", oneLine(err.Error(), 200))
			}
		} else {
			b.WriteString("- metrics backend: not configured (metric tools are off)\n")
			if found := d.discoverPrometheus(ctx); len(found) > 0 {
				fmt.Fprintf(&b, "  Prometheus-compatible Services found; the operator can set backends.prometheus.url to one of: %s\n",
					joinLimited(found, 5))
			}
		}
		if d.Elastic != nil {
			if v, err := d.Elastic.Info(ctx); err == nil {
				f := d.Elastic.Fields()
				fmt.Fprintf(&b, "- log backend: %s, index %s, query budget %s range, %d lines per query, fields %s/%s/%s\n", v,
					d.Elastic.Index(), short(d.Elastic.Budget().MaxRange), d.Elastic.Budget().MaxLines, f.Namespace, f.Pod, f.Container)
			} else {
				fmt.Fprintf(&b, "- log backend: configured but not reachable (%s)\n", oneLine(err.Error(), 200))
			}
		} else if d.Logs != nil {
			if err := d.Logs.Ready(ctx); err == nil {
				fmt.Fprintf(&b, "- log backend: Loki, query budget %s range, %d lines per query, streams labelled %s/%s/%s\n",
					short(d.Logs.Budget().MaxRange), d.Logs.Budget().MaxLines, d.Logs.NamespaceLabel, d.Logs.PodLabel, d.Logs.ContainerLabel)
			} else {
				fmt.Fprintf(&b, "- log backend: configured but not reachable (%s)\n", oneLine(err.Error(), 200))
			}
		} else {
			b.WriteString("- log backend: not configured (search_logs is off; log_patterns reads logs from the API)\n")
		}
		if d.Traces != nil {
			if v, err := d.Traces.BuildInfo(ctx); err == nil {
				fmt.Fprintf(&b, "- trace backend: %s %s, query budget %s range, %d traces per search\n", d.Traces.Kind(), v,
					short(d.Traces.Budget().MaxRange), d.Traces.Budget().MaxTraces)
			} else {
				fmt.Fprintf(&b, "- trace backend: configured but not reachable (%s)\n", oneLine(err.Error(), 200))
			}
		} else {
			b.WriteString("- trace backend: not configured (trace tools are off)\n")
		}
		if len(d.Tools) > 0 && len(d.Tools) < len(ToolNames()) {
			fmt.Fprintf(&b, "- tools enabled by the configuration: %s\n", strings.Join(d.Tools, ", "))
		}
		return d.text(b.String()), nil, nil
	})
}
