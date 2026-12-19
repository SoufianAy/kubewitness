package tools

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/SoufianAy/kubewitness/internal/kube"
	"github.com/SoufianAy/kubewitness/internal/redact"
)

type listResourcesIn struct {
	Resource      string `json:"resource" jsonschema:"resource type as in kubectl: pods, po, deploy, deployments.apps, nodes, or a CRD like certificates.cert-manager.io"`
	Namespace     string `json:"namespace,omitempty" jsonschema:"namespace to list in; empty lists all namespaces (refused when kubewitness is scoped)"`
	LabelSelector string `json:"labelSelector,omitempty" jsonschema:"label selector, e.g. app=web,tier!=cache"`
	FieldSelector string `json:"fieldSelector,omitempty" jsonschema:"field selector, e.g. status.phase!=Running or spec.nodeName=node-1"`
	Limit         int64  `json:"limit,omitempty" jsonschema:"maximum number of objects, default 100, max 500"`
}

type getResourceIn struct {
	Resource  string `json:"resource" jsonschema:"resource type as in kubectl: pod, deploy, statefulsets.apps, a CRD, ..."`
	Name      string `json:"name" jsonschema:"object name"`
	Namespace string `json:"namespace,omitempty" jsonschema:"namespace of the object; omit for cluster-scoped resources such as nodes"`
}

func registerListResources(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "list_resources",
		Description: "List objects of any resource type, including CRDs, as a compact table with namespace, name, age and a status summary " +
			"(pods: phase, ready containers, restarts, waiting reason; workloads: ready replicas; others: Ready/Available conditions). " +
			"Use selectors to narrow large lists.",
		Annotations: readOnly("List resources"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in listResourcesIn) (*mcp.CallToolResult, any, error) {
		res, err := d.resolve(in.Resource)
		if err != nil {
			return nil, nil, err
		}
		ns := in.Namespace
		if !res.Namespaced {
			ns = ""
		} else if err := d.Policy.CheckNamespace(ns); err != nil {
			return nil, nil, err
		}

		limit := clamp(in.Limit, 100, 500)
		list, err := d.Clients.Dynamic.Resource(res.GVR).Namespace(ns).List(ctx, metav1.ListOptions{
			LabelSelector: in.LabelSelector,
			FieldSelector: in.FieldSelector,
			Limit:         limit,
		})
		if err != nil {
			return nil, nil, explain(err)
		}

		items := list.Items
		sort.Slice(items, func(i, j int) bool {
			if items[i].GetNamespace() != items[j].GetNamespace() {
				return items[i].GetNamespace() < items[j].GetNamespace()
			}
			return items[i].GetName() < items[j].GetName()
		})

		var b strings.Builder
		if len(items) == 0 {
			fmt.Fprintf(&b, "No %s found", res.GVR.Resource)
			if ns != "" {
				fmt.Fprintf(&b, " in namespace %s", ns)
			}
			b.WriteString(".\n")
			return d.text(b.String()), nil, nil
		}

		tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
		if res.Namespaced {
			fmt.Fprintln(tw, "NAMESPACE\tNAME\tAGE\tSTATUS")
		} else {
			fmt.Fprintln(tw, "NAME\tAGE\tSTATUS")
		}
		now := d.now()
		for i := range items {
			o := &items[i]
			a := age(now.Sub(o.GetCreationTimestamp().Time))
			if res.Namespaced {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", o.GetNamespace(), o.GetName(), a, redact.Text(statusSummary(o)))
			} else {
				fmt.Fprintf(tw, "%s\t%s\t%s\n", o.GetName(), a, redact.Text(statusSummary(o)))
			}
		}
		_ = tw.Flush()
		if list.GetContinue() != "" {
			fmt.Fprintf(&b, "\n[more than %d objects; narrow with namespace or selectors]\n", limit)
		}
		return d.text(b.String()), nil, nil
	})
}

func registerGetResource(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "get_resource",
		Description: "Get one object of any resource type as YAML, including spec and status. managedFields and " +
			"last-applied-configuration are removed and credentials are redacted.",
		Annotations: readOnly("Get resource"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in getResourceIn) (*mcp.CallToolResult, any, error) {
		res, err := d.resolve(in.Resource)
		if err != nil {
			return nil, nil, err
		}
		ns := in.Namespace
		if res.Namespaced {
			if ns == "" {
				return nil, nil, fmt.Errorf("%s is namespaced: pass namespace", res.GVR.Resource)
			}
			if err := d.Policy.CheckNamespace(ns); err != nil {
				return nil, nil, err
			}
		} else {
			ns = ""
		}

		obj, err := d.Clients.Dynamic.Resource(res.GVR).Namespace(ns).Get(ctx, in.Name, metav1.GetOptions{})
		if err != nil {
			return nil, nil, explain(err)
		}
		redact.Object(obj)
		out, err := yaml.Marshal(obj.Object)
		if err != nil {
			return nil, nil, err
		}
		return d.text(string(out)), nil, nil
	})
}

func (d *Deps) resolve(arg string) (kube.Resource, error) {
	res, err := d.Clients.Resolve(arg)
	if err != nil {
		return res, err
	}
	if res.GVR == secretsGVR {
		return res, errSecrets()
	}
	return res, nil
}

// statusSummary condenses an object's status into one line.
func statusSummary(o *unstructured.Unstructured) string {
	if o.GetDeletionTimestamp() != nil {
		return "Terminating"
	}
	switch o.GetKind() {
	case "Pod":
		return podSummary(o)
	case "Node":
		s := conditionStatus(o, "Ready")
		if u, _, _ := unstructured.NestedBool(o.Object, "spec", "unschedulable"); u {
			s += ", SchedulingDisabled"
		}
		return s
	}

	var parts []string
	if phase, ok, _ := unstructured.NestedString(o.Object, "status", "phase"); ok && phase != "" {
		parts = append(parts, phase)
	}
	if want, ok, _ := unstructured.NestedInt64(o.Object, "spec", "replicas"); ok {
		ready, _, _ := unstructured.NestedInt64(o.Object, "status", "readyReplicas")
		parts = append(parts, fmt.Sprintf("ready %d/%d", ready, want))
	}
	for _, c := range []string{"Ready", "Available"} {
		if s := conditionStatus(o, c); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, ", ")
}

func podSummary(o *unstructured.Unstructured) string {
	phase, _, _ := unstructured.NestedString(o.Object, "status", "phase")
	statuses, _, _ := unstructured.NestedSlice(o.Object, "status", "containerStatuses")
	ready, restarts := 0, int64(0)
	reason := ""
	for _, raw := range statuses {
		cs, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if r, _ := cs["ready"].(bool); r {
			ready++
		}
		if n, ok := cs["restartCount"].(int64); ok {
			restarts += n
		}
		if reason == "" {
			if w, ok, _ := unstructured.NestedString(cs, "state", "waiting", "reason"); ok {
				reason = w
			} else if t, ok, _ := unstructured.NestedString(cs, "state", "terminated", "reason"); ok {
				reason = t
			}
		}
	}
	// Pending pods have no container statuses yet; count the spec instead.
	total := len(statuses)
	if total == 0 {
		containers, _, _ := unstructured.NestedSlice(o.Object, "spec", "containers")
		total = len(containers)
	}
	s := fmt.Sprintf("%s, ready %d/%d, restarts %d", phase, ready, total, restarts)
	if reason != "" {
		s += ", " + reason
	}
	return s
}

func conditionStatus(o *unstructured.Unstructured, condType string) string {
	conds, _, _ := unstructured.NestedSlice(o.Object, "status", "conditions")
	for _, raw := range conds {
		c, ok := raw.(map[string]any)
		if !ok || c["type"] != condType {
			continue
		}
		s := fmt.Sprintf("%s=%v", condType, c["status"])
		if c["status"] != "True" {
			if r, ok := c["reason"].(string); ok && r != "" {
				s += " (" + r + ")"
			}
		}
		return s
	}
	return ""
}
