package tools

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	authzv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type checkAccessIn struct {
	Namespace string           `json:"namespace,omitempty" jsonschema:"namespace to check; default: default"`
	Operation *accessOperation `json:"operation,omitempty" jsonschema:"check a specific namespaced operation and explain it using visible RBAC bindings"`
}

// accessCheck is one permission the tools rely on.
type accessCheck struct {
	what      string
	attrs     authzv1.ResourceAttributes
	namespace bool // checked in the requested namespace, otherwise cluster-wide
}

var accessChecks = []accessCheck{
	{what: "list pods (list_resources, diagnose_*)", attrs: authzv1.ResourceAttributes{Verb: "list", Resource: "pods"}, namespace: true},
	{what: "read pod logs (get_pod_logs)", attrs: authzv1.ResourceAttributes{Verb: "get", Resource: "pods", Subresource: "log"}, namespace: true},
	{what: "list events (list_events, diagnose_*)", attrs: authzv1.ResourceAttributes{Verb: "list", Resource: "events"}, namespace: true},
	{what: "read deployments", attrs: authzv1.ResourceAttributes{Verb: "get", Group: "apps", Resource: "deployments"}, namespace: true},
	{what: "read configmaps (diagnose_workload references)", attrs: authzv1.ResourceAttributes{Verb: "get", Resource: "configmaps"}, namespace: true},
	{what: "read PVCs", attrs: authzv1.ResourceAttributes{Verb: "get", Resource: "persistentvolumeclaims"}, namespace: true},
	{what: "list EndpointSlices (diagnose_service)", attrs: authzv1.ResourceAttributes{Verb: "list", Group: "discovery.k8s.io", Resource: "endpointslices"}, namespace: true},
	{what: "list nodes (node_capacity)", attrs: authzv1.ResourceAttributes{Verb: "list", Resource: "nodes"}},
	{what: "list pods in all namespaces (node_capacity requests)", attrs: authzv1.ResourceAttributes{Verb: "list", Resource: "pods"}},
	{what: "list StorageClasses", attrs: authzv1.ResourceAttributes{Verb: "list", Group: "storage.k8s.io", Resource: "storageclasses"}},
	{what: "read node metrics (node_capacity usage)", attrs: authzv1.ResourceAttributes{Verb: "list", Group: "metrics.k8s.io", Resource: "nodes"}},
}

func registerCheckAccess(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "check_access",
		Description: "Show what the identity kubewitness acts as may read in a namespace (from Kubernetes RBAC) and which " +
			"kubewitness features that covers, so you know your blind spots: a missing permission makes objects look absent. " +
			"Also warns when the identity is allowed more than kubewitness needs, such as reading Secrets.",
		Annotations: readOnly("Check access"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in checkAccessIn) (*mcp.CallToolResult, any, error) {
		ns := in.Namespace
		if ns == "" && !d.Policy.Scoped() {
			ns = "default"
		}
		if err := d.Policy.CheckNamespace(ns); err != nil {
			return nil, nil, err
		}
		if in.Operation != nil {
			r, err := d.operationAccess(ctx, ns, *in.Operation)
			if err != nil {
				return nil, nil, err
			}
			return d.text(r.String()), nil, nil
		}
		authz := d.Clients.Typed.AuthorizationV1()
		var b strings.Builder
		fmt.Fprintf(&b, "Access of this identity, checked in namespace %s:\n\n", ns)

		allowed := func(a authzv1.ResourceAttributes) (bool, error) {
			review, err := authz.SelfSubjectAccessReviews().Create(ctx, &authzv1.SelfSubjectAccessReview{
				Spec: authzv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &a},
			}, metav1.CreateOptions{})
			if err != nil {
				return false, err
			}
			return review.Status.Allowed, nil
		}

		b.WriteString("Features:\n")
		var missing int
		for _, c := range accessChecks {
			a := c.attrs
			if c.namespace {
				a.Namespace = ns
			}
			ok, err := allowed(a)
			switch {
			case err != nil:
				fmt.Fprintf(&b, "  ?   %s (%s)\n", c.what, shortErr(err))
			case ok:
				fmt.Fprintf(&b, "  yes %s\n", c.what)
			default:
				missing++
				fmt.Fprintf(&b, "  no  %s\n", c.what)
			}
		}
		if missing > 0 {
			b.WriteString("Missing permissions make objects look absent or empty. Tell the user which ones you lack instead of concluding that nothing is there.\n")
		}

		if ok, err := allowed(authzv1.ResourceAttributes{Verb: "get", Resource: "secrets", Namespace: ns}); err == nil && ok {
			b.WriteString("\nWarning: RBAC lets this identity read Secrets in this namespace. kubewitness blocks that anyway, " +
				"but the credential is over-privileged: bind it to the kubewitness-reader ClusterRole instead.\n")
		}

		rules, err := authz.SelfSubjectRulesReviews().Create(ctx, &authzv1.SelfSubjectRulesReview{
			Spec: authzv1.SelfSubjectRulesReviewSpec{Namespace: ns},
		}, metav1.CreateOptions{})
		if err != nil {
			fmt.Fprintf(&b, "\nRBAC rules: not available (%s)\n", shortErr(err))
			return d.text(b.String()), nil, nil
		}
		b.WriteString("\nRBAC rules (resources by verbs):\n")
		for _, l := range summariseRules(rules.Status.ResourceRules) {
			b.WriteString("  " + l + "\n")
		}
		if rules.Status.Incomplete {
			b.WriteString("  (incomplete: the authorizer could not list every rule, e.g. webhook authorization)\n")
		}
		return d.text(b.String()), nil, nil
	})
}

// summariseRules groups resources by their verb set, e.g.
// "get, list, watch: pods, services, apps/deployments".
func summariseRules(rules []authzv1.ResourceRule) []string {
	byVerbs := map[string]map[string]bool{}
	for _, r := range rules {
		verbs := append([]string(nil), r.Verbs...)
		sort.Strings(verbs)
		key := strings.Join(verbs, ", ")
		if byVerbs[key] == nil {
			byVerbs[key] = map[string]bool{}
		}
		groups := r.APIGroups
		if len(groups) == 0 {
			groups = []string{""}
		}
		for _, g := range groups {
			for _, res := range r.Resources {
				name := res
				if g == "*" {
					name = "*/" + res
				} else if g != "" {
					name = g + "/" + res
				}
				byVerbs[key][name] = true
			}
		}
	}
	var lines []string
	for _, verbs := range sortedKeys(byVerbs) {
		names := sortedKeys(byVerbs[verbs])
		// Core resources first: they matter most and have no group prefix.
		sort.SliceStable(names, func(i, j int) bool {
			ci, cj := !strings.Contains(names[i], "/"), !strings.Contains(names[j], "/")
			return ci && !cj
		})
		if len(names) > 40 {
			names = append(names[:40], fmt.Sprintf("and %d more", len(names)-40))
		}
		lines = append(lines, verbs+": "+strings.Join(names, ", "))
	}
	if len(lines) == 0 {
		lines = []string{"none"}
	}
	return lines
}
