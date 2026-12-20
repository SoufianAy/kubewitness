package tools

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	gkDestinationRule = schema.GroupKind{Group: "networking.istio.io", Kind: "DestinationRule"}
	gkVirtualService  = schema.GroupKind{Group: "networking.istio.io", Kind: "VirtualService"}
	gkIstioGateway    = schema.GroupKind{Group: "networking.istio.io", Kind: "Gateway"}
	gkPeerAuth        = schema.GroupKind{Group: "security.istio.io", Kind: "PeerAuthentication"}
	gkAuthzPolicy     = schema.GroupKind{Group: "security.istio.io", Kind: "AuthorizationPolicy"}
)

// istioRootNamespace holds mesh-wide policies in a default installation.
const istioRootNamespace = "istio-system"

// envoyFlags explains Envoy response flags in istio_requests_total.
var envoyFlags = map[string]string{
	"UF":   "upstream connection failure (often mTLS mismatch or the app not listening)",
	"UH":   "no healthy upstream (no ready endpoints, or all ejected by outlier detection)",
	"NR":   "no route configured (VirtualService or subset does not match)",
	"URX":  "upstream retry limit exceeded",
	"UO":   "upstream overflow (circuit breaker of a DestinationRule)",
	"UT":   "upstream request timeout",
	"UC":   "upstream connection termination",
	"URR":  "upstream remote reset",
	"DC":   "downstream connection termination (the client went away)",
	"RL":   "rate limited",
	"UAEX": "denied by an external authorization service",
	"NC":   "no cluster found for the destination",
	"DPE":  "downstream protocol error",
}

type diagnoseMeshIn struct {
	Namespace string `json:"namespace" jsonschema:"namespace of the Service or workload"`
	Name      string `json:"name" jsonschema:"Service name, or the name of a Deployment or StatefulSet without a Service of the same name"`
}

func registerDiagnoseMesh(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "diagnose_mesh",
		Description: "Istio service mesh diagnosis for a Service or workload: whether its pods are in the mesh (sidecar or ambient), " +
			"the effective mTLS mode and clients that cannot meet it, DestinationRules (subsets without pods, TLS settings " +
			"that clash with STRICT), VirtualServices routing to it (missing subsets or hosts, which return 503 NR), " +
			"AuthorizationPolicies that allow or deny traffic (403 RBAC: access denied), and with Prometheus the response " +
			"codes and Envoy flags of the last 15 minutes. Use it for 503, 403, \"upstream connect error\" or " +
			"\"connection reset\" between meshed services.",
		Annotations: readOnly("Diagnose mesh"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in diagnoseMeshIn) (*mcp.CallToolResult, any, error) {
		if in.Namespace == "" || in.Name == "" {
			return nil, nil, errors.New("namespace and name are required")
		}
		if err := d.Policy.CheckNamespace(in.Namespace); err != nil {
			return nil, nil, err
		}
		r, err := d.diagnoseMesh(ctx, in.Namespace, in.Name)
		if err != nil {
			return nil, nil, err
		}
		return d.text(r.String()), nil, nil
	})
}

type meshTarget struct {
	ns, name string
	svc      *corev1.Service
	pods     []corev1.Pod
	labels   labels.Set // labels shared by the target's pods (selector)
}

func (t meshTarget) fqdn() string { return t.name + "." + t.ns + ".svc.cluster.local" }

func (d *Deps) diagnoseMesh(ctx context.Context, ns, name string) (*report, error) {
	r := newReport()
	if _, err := d.Clients.Mapper.RESTMapping(gkDestinationRule); err != nil {
		r.header = fmt.Sprintf("%s/%s: Istio is not installed", ns, name)
		r.add(sevInfo, "The networking.istio.io API is not served by this cluster, so there is no Istio mesh to diagnose")
		return r, nil
	}
	t, err := d.meshTarget(ctx, ns, name)
	if err != nil {
		return nil, err
	}

	nsObj, _ := d.Clients.Typed.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
	mode := meshMode(nsObj)
	var ctrl []string
	if deps, err := d.Clients.Typed.AppsV1().Deployments(istioRootNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app=istiod"}); err == nil {
		for _, dep := range deps.Items {
			img := ""
			if len(dep.Spec.Template.Spec.Containers) > 0 {
				img = dep.Spec.Template.Spec.Containers[0].Image
			}
			ctrl = append(ctrl, fmt.Sprintf("%s %d/%d ready (%s)", dep.Name, dep.Status.ReadyReplicas, ptrOr(dep.Spec.Replicas, 1), img))
			if dep.Status.ReadyReplicas == 0 {
				r.add(sevError, "istiod %s has no ready replica: proxies get no new configuration", dep.Name)
			}
		}
	}
	r.section("Mesh", fmt.Sprintf("namespace %s: %s", ns, mode), "control plane: "+orDefault(strings.Join(ctrl, ", "), "no istiod Deployment in "+istioRootNamespace))

	// Pods in the mesh.
	inMesh, plines := d.meshPods(r, t, mode)
	r.section(fmt.Sprintf("Pods (%d)", len(t.pods)), plines...)

	// mTLS.
	pas, _ := d.listKind(ctx, gkPeerAuth)
	mtls, source := effectiveMTLS(pas, t)
	mtlsLine := fmt.Sprintf("effective mode %s (%s)", mtls, source)
	if mtls == "STRICT" {
		var plain []string
		if pods, err := d.Clients.Typed.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{}); err == nil {
			for i := range pods.Items {
				p := &pods.Items[i]
				if !hasSidecar(p) && p.Status.Phase == corev1.PodRunning && mode != "ambient" {
					plain = append(plain, p.Name)
				}
			}
		}
		if len(plain) > 0 {
			r.add(sevWarning, "mTLS is STRICT, but pods in namespace %s run without a sidecar and cannot connect in plain text: %s. "+
				"Clients outside the mesh in other namespaces fail the same way (connection reset)", ns, joinLimited(plain, 6))
		}
		if !inMesh && len(t.pods) > 0 {
			r.add(sevError, "mTLS is STRICT for %s, but its pods have no sidecar: the policy cannot be enforced and meshed clients may fail", name)
		}
	}
	r.section("mTLS", mtlsLine)

	// DestinationRules for the host.
	drs, _ := d.listKind(ctx, gkDestinationRule)
	subsets := map[string]bool{}
	var drLines []string
	for i := range drs {
		dr := &drs[i]
		if !meshHostMatches(normalizeHost(str(dr, "spec", "host"), dr.GetNamespace()), t.fqdn()) {
			continue
		}
		line := fmt.Sprintf("%s/%s host %s", dr.GetNamespace(), dr.GetName(), str(dr, "spec", "host"))
		if tls := str(dr, "spec", "trafficPolicy", "tls", "mode"); tls != "" {
			line += ", tls " + tls
			if mtls == "STRICT" && (tls == "DISABLE" || tls == "SIMPLE") {
				r.add(sevError, "DestinationRule %s/%s sets tls.mode %s while %s requires mTLS (STRICT): clients send plain text or "+
					"one-way TLS and the server resets the connection (503 UF/URX). Use ISTIO_MUTUAL or remove tls", dr.GetNamespace(),
					dr.GetName(), tls, name)
			}
		}
		if cb, ok, _ := unstructured.NestedMap(dr.Object, "spec", "trafficPolicy", "connectionPool"); ok && len(cb) > 0 {
			line += ", connection pool limits (circuit breaker)"
		}
		if _, ok, _ := unstructured.NestedMap(dr.Object, "spec", "trafficPolicy", "outlierDetection"); ok {
			line += ", outlier detection"
		}
		list, _, _ := unstructured.NestedSlice(dr.Object, "spec", "subsets")
		for _, s := range list {
			m, _ := s.(map[string]any)
			sname, _ := m["name"].(string)
			sl, _ := m["labels"].(map[string]any)
			sel := labels.Set{}
			for k, v := range sl {
				sel[k], _ = v.(string)
			}
			subsets[sname] = true
			n := 0
			for i := range t.pods {
				if labels.SelectorFromSet(sel).Matches(labels.Set(t.pods[i].Labels)) {
					n++
				}
			}
			line += fmt.Sprintf("\n    subset %s (%s): %d pods", sname, orDefault(sel.String(), "all"), n)
			if n == 0 && len(t.pods) > 0 {
				r.add(sevError, "Subset %s of DestinationRule %s/%s selects no pod (%s): traffic routed to it fails with 503 UH "+
					"(no healthy upstream)", sname, dr.GetNamespace(), dr.GetName(), sel)
			}
		}
		drLines = append(drLines, line)
	}
	if len(drLines) > 0 {
		r.section("DestinationRules", drLines...)
	}

	// VirtualServices routing to the host.
	vss, _ := d.listKind(ctx, gkVirtualService)
	gateways, _ := d.listKind(ctx, gkIstioGateway)
	var vsLines []string
	for i := range vss {
		vs := &vss[i]
		hosts, _, _ := unstructured.NestedStringSlice(vs.Object, "spec", "hosts")
		ownHost := false
		for _, h := range hosts {
			ownHost = ownHost || meshHostMatches(normalizeHost(h, vs.GetNamespace()), t.fqdn())
		}
		dests := vsDestinations(vs)
		routesHere := false
		for _, dst := range dests {
			routesHere = routesHere || normalizeHost(dst.host, vs.GetNamespace()) == t.fqdn()
		}
		if !ownHost && !routesHere {
			continue
		}
		line := fmt.Sprintf("%s/%s hosts %s", vs.GetNamespace(), vs.GetName(), strings.Join(hosts, ", "))
		gws, _, _ := unstructured.NestedStringSlice(vs.Object, "spec", "gateways")
		if len(gws) > 0 {
			line += ", gateways " + strings.Join(gws, ", ")
			for _, g := range gws {
				if g == "mesh" {
					continue
				}
				gns, gname := vs.GetNamespace(), g
				if i := strings.Index(g, "/"); i >= 0 {
					gns, gname = g[:i], g[i+1:]
				}
				found := false
				for j := range gateways {
					found = found || (gateways[j].GetNamespace() == gns && gateways[j].GetName() == gname)
				}
				if !found {
					r.add(sevError, "VirtualService %s/%s references Gateway %s/%s, which does not exist", vs.GetNamespace(), vs.GetName(), gns, gname)
				}
			}
		}
		for _, dst := range dests {
			fq := normalizeHost(dst.host, vs.GetNamespace())
			line += fmt.Sprintf("\n    -> %s", dst.host)
			if dst.subset != "" {
				line += " subset " + dst.subset
			}
			if dst.weight != "" {
				line += " weight " + dst.weight
			}
			if fq == t.fqdn() && dst.subset != "" && !subsets[dst.subset] {
				r.add(sevError, "VirtualService %s/%s routes to subset %s of %s, but no DestinationRule defines it: these requests "+
					"fail with 503 NR (no route)", vs.GetNamespace(), vs.GetName(), dst.subset, name)
			}
			if fq != t.fqdn() && strings.HasSuffix(fq, ".svc.cluster.local") {
				parts := strings.SplitN(fq, ".", 3)
				if d.Policy.CheckNamespace(parts[1]) == nil {
					if _, err := d.Clients.Typed.CoreV1().Services(parts[1]).Get(ctx, parts[0], metav1.GetOptions{}); apierrors.IsNotFound(err) {
						r.add(sevError, "VirtualService %s/%s routes to %s, but Service %s/%s does not exist", vs.GetNamespace(),
							vs.GetName(), dst.host, parts[1], parts[0])
					}
				}
			}
		}
		vsLines = append(vsLines, line)
	}
	if len(vsLines) > 0 {
		r.section("VirtualServices", vsLines...)
	}

	// AuthorizationPolicies for the workload.
	aps, _ := d.listKind(ctx, gkAuthzPolicy)
	var apLines []string
	allows := 0
	for i := range aps {
		ap := &aps[i]
		if !policyApplies(ap, t) {
			continue
		}
		action := orDefault(str(ap, "spec", "action"), "ALLOW")
		rules, hasRules, _ := unstructured.NestedSlice(ap.Object, "spec", "rules")
		scope := "namespace-wide"
		if ap.GetNamespace() == istioRootNamespace && ap.GetNamespace() != t.ns {
			scope = "mesh-wide"
		}
		if sel, ok, _ := unstructured.NestedStringMap(ap.Object, "spec", "selector", "matchLabels"); ok && len(sel) > 0 {
			scope = "selector " + labels.Set(sel).String()
		}
		line := fmt.Sprintf("%s %s/%s (%s)", action, ap.GetNamespace(), ap.GetName(), scope)
		switch {
		case action == "ALLOW" && !hasRules:
			line += ": no rules, denies every request"
			r.add(sevError, "AuthorizationPolicy %s/%s is ALLOW without rules: it denies every request to %s (403 RBAC: access denied)",
				ap.GetNamespace(), ap.GetName(), name)
		case len(rules) == 0 && hasRules && action == "ALLOW":
			line += ": empty rule list, denies every request"
		default:
			for _, rule := range rules {
				line += "\n    " + authzRuleText(rule)
			}
		}
		if action == "ALLOW" {
			allows++
		}
		if action == "DENY" {
			r.add(sevInfo, "DENY policy %s/%s applies: matching requests get 403 RBAC: access denied", ap.GetNamespace(), ap.GetName())
		}
		apLines = append(apLines, line)
	}
	if allows > 0 {
		r.add(sevInfo, "%d ALLOW policies apply: requests that match none of their rules are denied with 403", allows)
	}
	if len(apLines) > 0 {
		r.section("AuthorizationPolicies", apLines...)
	}

	// Telemetry.
	if d.Metrics != nil {
		r.section("Requests in the last 15m (istio_requests_total, reported by the clients)", d.meshTraffic(ctx, r, t)...)
	}

	state := "OK"
	if r.hasErrors() {
		state = "PROBLEMS"
	}
	kind := "Service"
	if t.svc == nil {
		kind = "Workload"
	}
	r.header = fmt.Sprintf("%s %s/%s in the mesh: %s", kind, ns, name, state)
	return r, nil
}

func ptrOr(p *int32, def int32) int32 {
	if p == nil {
		return def
	}
	return *p
}

// meshTarget finds the Service, or the Deployment/StatefulSet, and its pods.
func (d *Deps) meshTarget(ctx context.Context, ns, name string) (meshTarget, error) {
	t := meshTarget{ns: ns, name: name}
	var sel labels.Set
	svc, err := d.Clients.Typed.CoreV1().Services(ns).Get(ctx, name, metav1.GetOptions{})
	switch {
	case err == nil:
		t.svc, sel = svc, svc.Spec.Selector
	case apierrors.IsNotFound(err):
		if dep, err := d.Clients.Typed.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{}); err == nil && dep.Spec.Selector != nil {
			sel = dep.Spec.Selector.MatchLabels
		} else if sts, err := d.Clients.Typed.AppsV1().StatefulSets(ns).Get(ctx, name, metav1.GetOptions{}); err == nil && sts.Spec.Selector != nil {
			sel = sts.Spec.Selector.MatchLabels
		} else {
			return t, fmt.Errorf("no Service, Deployment or StatefulSet %s in namespace %s", name, ns)
		}
	default:
		return t, explain(err)
	}
	t.labels = sel
	if len(sel) > 0 {
		pods, err := d.Clients.Typed.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: sel.String()})
		if err != nil {
			return t, explain(err)
		}
		for _, p := range pods.Items {
			if p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
				t.pods = append(t.pods, p)
			}
		}
	}
	return t, nil
}

func meshMode(ns *corev1.Namespace) string {
	if ns == nil {
		return "unknown (namespace not readable)"
	}
	l := ns.Labels
	switch {
	case l["istio.io/dataplane-mode"] == "ambient":
		m := "ambient"
		if w := l["istio.io/use-waypoint"]; w != "" {
			m += ", waypoint " + w
		}
		return m
	case l["istio-injection"] == "enabled":
		return "sidecar injection enabled (istio-injection=enabled)"
	case l["istio.io/rev"] != "":
		return "sidecar injection enabled (revision " + l["istio.io/rev"] + ")"
	case l["istio-injection"] == "disabled":
		return "sidecar injection disabled"
	}
	return "not in the mesh (no injection label)"
}

func hasSidecar(p *corev1.Pod) bool {
	for _, c := range p.Spec.Containers {
		if c.Name == "istio-proxy" {
			return true
		}
	}
	// Native sidecars (Kubernetes 1.29+) are init containers that keep running.
	for _, c := range p.Spec.InitContainers {
		if c.Name == "istio-proxy" && c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			return true
		}
	}
	return false
}

func sidecarReady(p *corev1.Pod) bool {
	for _, s := range append(p.Status.ContainerStatuses, p.Status.InitContainerStatuses...) {
		if s.Name == "istio-proxy" {
			return s.Ready
		}
	}
	return false
}

func (d *Deps) meshPods(r *report, t meshTarget, mode string) (bool, []string) {
	injected := strings.HasPrefix(mode, "sidecar injection enabled")
	ambient := strings.HasPrefix(mode, "ambient")
	var lines, without []string
	with := 0
	for i := range t.pods {
		p := &t.pods[i]
		switch {
		case hasSidecar(p):
			with++
			state := "sidecar ready"
			if !sidecarReady(p) {
				state = "sidecar NOT ready"
				r.add(sevError, "The istio-proxy sidecar of pod %s is not ready: the pod gets no traffic through the mesh "+
					"(check its logs with get_pod_logs container=istio-proxy)", p.Name)
			}
			lines = append(lines, p.Name+": "+state)
		case ambient:
			lines = append(lines, p.Name+": ambient (ztunnel)")
		default:
			reason := "no sidecar"
			if p.Annotations["sidecar.istio.io/inject"] == "false" || p.Labels["sidecar.istio.io/inject"] == "false" {
				reason += " (sidecar.istio.io/inject=false)"
			}
			without = append(without, p.Name)
			lines = append(lines, p.Name+": "+reason)
		}
	}
	if injected && len(without) > 0 && with > 0 {
		r.add(sevWarning, "Some pods of %s run without a sidecar although injection is enabled: %s. Pods created before injection "+
			"was enabled need a restart", t.name, joinLimited(without, 5))
	} else if injected && len(without) > 0 {
		r.add(sevWarning, "Injection is enabled in %s, but the pods of %s have no sidecar: restart them, or check "+
			"sidecar.istio.io/inject and the injection webhook", t.ns, t.name)
	}
	if len(t.pods) == 0 {
		r.add(sevWarning, "No running pods match %s", orDefault(t.labels.String(), "the target"))
	}
	return with > 0 || (ambient && len(t.pods) > 0), lines
}

// effectiveMTLS resolves PeerAuthentication: workload selector, then
// namespace, then mesh-wide in the root namespace.
func effectiveMTLS(pas []unstructured.Unstructured, t meshTarget) (string, string) {
	var workload, namespace, mesh *unstructured.Unstructured
	for i := range pas {
		pa := &pas[i]
		sel, hasSel, _ := unstructured.NestedStringMap(pa.Object, "spec", "selector", "matchLabels")
		switch {
		case pa.GetNamespace() == t.ns && hasSel && len(sel) > 0:
			for j := range t.pods {
				if labels.SelectorFromSet(sel).Matches(labels.Set(t.pods[j].Labels)) {
					workload = pa
				}
			}
		case pa.GetNamespace() == t.ns && !hasSel:
			namespace = pa
		case pa.GetNamespace() == istioRootNamespace && !hasSel:
			mesh = pa
		}
	}
	for _, c := range []struct {
		pa    *unstructured.Unstructured
		scope string
	}{{workload, "workload"}, {namespace, "namespace"}, {mesh, "mesh-wide"}} {
		if c.pa == nil {
			continue
		}
		mode := str(c.pa, "spec", "mtls", "mode")
		if mode == "" || mode == "UNSET" {
			continue
		}
		src := fmt.Sprintf("PeerAuthentication %s/%s, %s", c.pa.GetNamespace(), c.pa.GetName(), c.scope)
		if pl, ok, _ := unstructured.NestedMap(c.pa.Object, "spec", "portLevelMtls"); ok && len(pl) > 0 {
			src += ", with port-level overrides"
		}
		return mode, src
	}
	return "PERMISSIVE", "Istio default, no PeerAuthentication"
}

type vsDestination struct{ host, subset, weight string }

func vsDestinations(vs *unstructured.Unstructured) []vsDestination {
	var out []vsDestination
	for _, kind := range []string{"http", "tcp", "tls"} {
		routes, _, _ := unstructured.NestedSlice(vs.Object, "spec", kind)
		for _, r := range routes {
			rm, _ := r.(map[string]any)
			list, _ := rm["route"].([]any)
			for _, d := range list {
				dm, _ := d.(map[string]any)
				dst, _ := dm["destination"].(map[string]any)
				host, _ := dst["host"].(string)
				subset, _ := dst["subset"].(string)
				w := ""
				if v, ok := dm["weight"]; ok {
					w = fmt.Sprint(v)
				}
				out = append(out, vsDestination{host, subset, w})
			}
		}
	}
	return out
}

// normalizeHost expands a short host name relative to the namespace of the
// Istio resource that names it, as Istio does.
func normalizeHost(h, ns string) string {
	h = strings.ToLower(strings.TrimSuffix(h, "."))
	switch strings.Count(h, ".") {
	case 0:
		if h == "*" {
			return h
		}
		return h + "." + ns + ".svc.cluster.local"
	case 1:
		return h + ".svc.cluster.local"
	case 2:
		if strings.HasSuffix(h, ".svc") {
			return h + ".cluster.local"
		}
	}
	return h
}

func meshHostMatches(pattern, host string) bool {
	if pattern == "*" {
		return true
	}
	if strings.HasPrefix(pattern, "*.") {
		return strings.HasSuffix(host, pattern[1:])
	}
	return pattern == host
}

func policyApplies(ap *unstructured.Unstructured, t meshTarget) bool {
	if ap.GetNamespace() != t.ns && ap.GetNamespace() != istioRootNamespace {
		return false
	}
	if tr, ok, _ := unstructured.NestedSlice(ap.Object, "spec", "targetRefs"); ok && len(tr) > 0 {
		for _, ref := range tr {
			m, _ := ref.(map[string]any)
			if m["kind"] == "Service" && m["name"] == t.name {
				return true
			}
		}
		return false
	}
	sel, ok, _ := unstructured.NestedStringMap(ap.Object, "spec", "selector", "matchLabels")
	if !ok || len(sel) == 0 {
		return true
	}
	for i := range t.pods {
		if labels.SelectorFromSet(sel).Matches(labels.Set(t.pods[i].Labels)) {
			return true
		}
	}
	return false
}

func authzRuleText(rule any) string {
	m, _ := rule.(map[string]any)
	var parts []string
	list := func(v any, key string) []string {
		mm, _ := v.(map[string]any)
		raw, _ := mm[key].([]any)
		var out []string
		for _, x := range raw {
			out = append(out, fmt.Sprint(x))
		}
		return out
	}
	for _, f := range asSlice(m["from"]) {
		src, _ := f.(map[string]any)["source"]
		for _, k := range []string{"principals", "notPrincipals", "namespaces", "notNamespaces", "ipBlocks", "requestPrincipals"} {
			if v := list(src, k); len(v) > 0 {
				parts = append(parts, "from "+k+" "+joinLimited(v, 4))
			}
		}
	}
	for _, to := range asSlice(m["to"]) {
		op, _ := to.(map[string]any)["operation"]
		for _, k := range []string{"methods", "paths", "notPaths", "ports", "hosts"} {
			if v := list(op, k); len(v) > 0 {
				parts = append(parts, k+" "+joinLimited(v, 4))
			}
		}
	}
	if len(asSlice(m["when"])) > 0 {
		parts = append(parts, fmt.Sprintf("%d conditions", len(asSlice(m["when"]))))
	}
	if len(parts) == 0 {
		return "rule: any request"
	}
	return "rule: " + strings.Join(parts, "; ")
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

// meshTraffic summarises istio_requests_total for the destination over 15
// minutes: response codes and Envoy flags.
func (d *Deps) meshTraffic(ctx context.Context, r *report, t meshTarget) []string {
	var sel string
	if t.svc != nil {
		sel = fmt.Sprintf(`destination_service_namespace=%q, destination_service_name=%q`, t.ns, t.name)
	} else {
		sel = fmt.Sprintf(`destination_workload_namespace=%q, destination_workload=%q`, t.ns, t.name)
	}
	q := fmt.Sprintf(`sum by (response_code, response_flags) (increase(istio_requests_total{reporter="source", %s}[15m]))`, sel)
	res, err := d.Metrics.Query(ctx, q, d.now())
	if err != nil {
		return []string{"not available: " + oneLine(err.Error(), 160)}
	}
	type row struct {
		code, flags string
		n           float64
	}
	var rows []row
	total, failed := 0.0, 0.0
	for _, s := range res {
		v := s.Value
		if v < 0.5 {
			continue
		}
		rows = append(rows, row{s.Labels["response_code"], s.Labels["response_flags"], v})
		total += v
		if !strings.HasPrefix(s.Labels["response_code"], "2") && !strings.HasPrefix(s.Labels["response_code"], "3") {
			failed += v
		}
	}
	if total == 0 {
		return []string{"no requests recorded (no traffic, the clients are not in the mesh, or Prometheus does not scrape the proxies)"}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].n > rows[j].n })
	lines := []string{fmt.Sprintf("%.0f requests, %.0f failed (%.1f%%)", total, failed, 100*failed/total)}
	for i, rw := range rows {
		if i == 8 {
			break
		}
		line := fmt.Sprintf("%s x%.0f", orDefault(rw.code, "?"), rw.n)
		if rw.flags != "" && rw.flags != "-" {
			line += " flags " + rw.flags
			for _, f := range strings.Split(rw.flags, ",") {
				if ex, ok := envoyFlags[f]; ok {
					line += ": " + ex
					if rw.n/total >= 0.05 {
						r.add(sevError, "%.0f of %.0f requests in 15m failed with %s %s: %s", rw.n, total, rw.code, f, ex)
					}
				}
			}
		} else if rw.code == "403" && rw.n/total >= 0.05 {
			r.add(sevWarning, "%.0f of %.0f requests in 15m were denied with 403: check the AuthorizationPolicies above", rw.n, total)
		}
		lines = append(lines, line)
	}
	return lines
}
