package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	gkHTTPRoute = schema.GroupKind{Group: "gateway.networking.k8s.io", Kind: "HTTPRoute"}
	gkGateway   = schema.GroupKind{Group: "gateway.networking.k8s.io", Kind: "Gateway"}
)

type diagnoseRouteIn struct {
	Host      string `json:"host,omitempty" jsonschema:"host name to look up in Ingresses, HTTPRoutes and OpenShift Routes, e.g. shop.example.com"`
	Kind      string `json:"kind,omitempty" jsonschema:"Ingress, HTTPRoute or Route (OpenShift), with namespace and name instead of host"`
	Namespace string `json:"namespace,omitempty" jsonschema:"namespace of the Ingress or HTTPRoute; with host it limits the search"`
	Name      string `json:"name,omitempty" jsonschema:"name of the Ingress or HTTPRoute"`
}

func registerDiagnoseRoute(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "diagnose_route",
		Description: "Why does a host name or path not reach the application from outside? Follows an Ingress or a Gateway API " +
			"HTTPRoute or an OpenShift Route to its backends: ingress class or parent Gateway present and accepted, route conditions, " +
			"Route admission by the OpenShift routers (HostAlreadyClaimed), address assigned, " +
			"backend Services existing with the referenced port and ready endpoints, TLS secret covered by a ready cert-manager " +
			"Certificate. Give a host, or kind, namespace and name.",
		Annotations: readOnly("Diagnose route"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in diagnoseRouteIn) (*mcp.CallToolResult, any, error) {
		if in.Namespace != "" {
			if err := d.Policy.CheckNamespace(in.Namespace); err != nil {
				return nil, nil, err
			}
		}
		kind := strings.ToLower(in.Kind)
		switch {
		case in.Host != "":
			return d.routesForHost(ctx, strings.ToLower(strings.TrimSuffix(in.Host, ".")), in.Namespace)
		case in.Namespace == "" || in.Name == "":
			return nil, nil, fmt.Errorf("give host, or kind, namespace and name")
		case kind == "ingress" || kind == "ing" || kind == "":
			ing, err := d.Clients.Typed.NetworkingV1().Ingresses(in.Namespace).Get(ctx, in.Name, metav1.GetOptions{})
			if err != nil {
				return nil, nil, explain(err)
			}
			return d.text(d.diagnoseIngress(ctx, ing).String()), nil, nil
		case kind == "route" || kind == "routes":
			u, err := d.getObject(ctx, gkOpenShiftRoute, in.Namespace, in.Name)
			if err != nil {
				return nil, nil, err
			}
			return d.text(d.diagnoseOpenShiftRoute(ctx, u).String()), nil, nil
		case kind == "httproute":
			u, err := d.getObject(ctx, gkHTTPRoute, in.Namespace, in.Name)
			if err != nil {
				return nil, nil, err
			}
			return d.text(d.diagnoseHTTPRoute(ctx, u).String()), nil, nil
		default:
			return nil, nil, fmt.Errorf("kind %q: want Ingress, HTTPRoute or Route (OpenShift)", in.Kind)
		}
	})
}

func (d *Deps) getObject(ctx context.Context, gk schema.GroupKind, ns, name string) (*unstructured.Unstructured, error) {
	m, err := d.Clients.Mapper.RESTMapping(gk)
	if err != nil {
		return nil, fmt.Errorf("%s is not served by this cluster", gk.Kind)
	}
	u, err := d.Clients.Dynamic.Resource(m.Resource).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, explain(err)
	}
	return u, nil
}

func hostMatches(pattern, host string) bool {
	pattern = strings.ToLower(pattern)
	if strings.HasPrefix(pattern, "*.") {
		suffix := pattern[1:]
		return strings.HasSuffix(host, suffix) && !strings.Contains(strings.TrimSuffix(host, suffix), ".")
	}
	return pattern == host
}

func (d *Deps) routesForHost(ctx context.Context, host, ns string) (*mcp.CallToolResult, any, error) {
	var reports []string
	namespaces, _, err := d.triageNamespaces(ctx, ns)
	if err != nil {
		return nil, nil, err
	}
	for _, n := range namespaces {
		list, err := d.Clients.Typed.NetworkingV1().Ingresses(n).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, nil, explain(err)
		}
		for i := range list.Items {
			ing := &list.Items[i]
			for _, rule := range ing.Spec.Rules {
				if hostMatches(rule.Host, host) {
					reports = append(reports, d.diagnoseIngress(ctx, ing).String())
					break
				}
			}
		}
		routes, err := d.listKindInNamespace(ctx, gkHTTPRoute, n)
		if err != nil && !errors.Is(err, errNotInstalled) {
			return nil, nil, explain(err)
		}
		for i := range routes {
			u := &routes[i]
			if (n != "" && u.GetNamespace() != n) || d.Policy.CheckNamespace(u.GetNamespace()) != nil {
				continue
			}
			hosts, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "hostnames")
			for _, h := range hosts {
				if hostMatches(h, host) {
					reports = append(reports, d.diagnoseHTTPRoute(ctx, u).String())
					break
				}
			}
		}
		osRoutes, err := d.openShiftRoutesForHost(ctx, host, n)
		if err != nil {
			return nil, nil, explain(err)
		}
		reports = append(reports, osRoutes...)
	}
	if len(reports) == 0 {
		return d.text(fmt.Sprintf("No Ingress, HTTPRoute or OpenShift Route in scope routes host %s. Check the DNS record and the host names "+
			"in your routes (list_resources kind=Ingress).\n", host)), nil, nil
	}
	return d.text(strings.Join(reports, "\n---\n")), nil, nil
}

func (d *Deps) diagnoseIngress(ctx context.Context, ing *networkingv1.Ingress) *report {
	r := newReport()
	ns := ing.Namespace

	// Ingress class.
	class := ""
	if ing.Spec.IngressClassName != nil {
		class = *ing.Spec.IngressClassName
	} else if a := ing.Annotations["kubernetes.io/ingress.class"]; a != "" {
		class = a
	}
	classLine := ""
	classes, err := d.Clients.Typed.NetworkingV1().IngressClasses().List(ctx, metav1.ListOptions{})
	if err == nil {
		var names, defaults []string
		found := false
		for _, c := range classes.Items {
			names = append(names, c.Name)
			if c.Annotations["ingressclass.kubernetes.io/is-default-class"] == "true" {
				defaults = append(defaults, c.Name)
			}
			if c.Name == class {
				found = true
				classLine = fmt.Sprintf("class %s (controller %s)", c.Name, c.Spec.Controller)
			}
		}
		switch {
		case class == "" && len(defaults) == 0:
			r.add(sevError, "The Ingress names no class and no IngressClass is marked default: no controller picks it up. Classes: %s",
				orDefault(strings.Join(names, ", "), "none"))
		case class == "":
			classLine = "no class set, default class " + strings.Join(defaults, ", ")
		case !found:
			r.add(sevError, "IngressClass %s does not exist: no controller serves this Ingress. Classes: %s", class,
				orDefault(strings.Join(names, ", "), "none"))
		}
	}
	var addrs []string
	for _, a := range ing.Status.LoadBalancer.Ingress {
		addrs = append(addrs, orDefault(a.IP, a.Hostname))
	}
	if len(addrs) == 0 {
		r.add(sevWarning, "No address in the Ingress status: the controller has not admitted it (yet), or publishes no status")
	}
	var hosts []string
	for _, rule := range ing.Spec.Rules {
		hosts = append(hosts, orDefault(rule.Host, "*"))
	}
	r.section("Ingress", fmt.Sprintf("%s, hosts %s, address %s", orDefault(classLine, "class "+orDefault(class, "none")),
		joinLimited(hosts, 6), orDefault(strings.Join(addrs, ", "), "none")))

	// Backends.
	type backend struct {
		svc  string
		port networkingv1.ServiceBackendPort
	}
	var paths []string
	seen := map[string]bool{}
	var backends []backend
	addBackend := func(where string, b *networkingv1.IngressBackend) {
		if b == nil {
			return
		}
		if b.Resource != nil {
			paths = append(paths, fmt.Sprintf("%s -> %s %s (not checked)", where, b.Resource.Kind, b.Resource.Name))
			return
		}
		if b.Service == nil {
			return
		}
		port := b.Service.Port.Name
		if port == "" {
			port = fmt.Sprint(b.Service.Port.Number)
		}
		paths = append(paths, fmt.Sprintf("%s -> Service %s:%s", where, b.Service.Name, port))
		key := b.Service.Name + ":" + port
		if !seen[key] {
			seen[key] = true
			backends = append(backends, backend{b.Service.Name, b.Service.Port})
		}
	}
	addBackend("default backend", ing.Spec.DefaultBackend)
	for _, rule := range ing.Spec.Rules {
		if rule.HTTP == nil {
			continue
		}
		for _, p := range rule.HTTP.Paths {
			addBackend(orDefault(rule.Host, "*")+orDefault(p.Path, "/"), &p.Backend)
		}
	}
	r.section("Paths", paths...)
	var blines []string
	for _, b := range backends {
		port := b.port.Name
		if port == "" {
			port = fmt.Sprint(b.port.Number)
		}
		blines = append(blines, d.checkBackend(ctx, r, ns, b.svc, port))
	}
	r.section("Backends", blines...)

	// TLS.
	var tls []string
	for _, t := range ing.Spec.TLS {
		tls = append(tls, d.tlsLine(ctx, r, ns, t.SecretName, t.Hosts))
		for _, h := range t.Hosts {
			covered := false
			for _, rule := range ing.Spec.Rules {
				covered = covered || hostMatches(h, strings.ToLower(rule.Host)) || hostMatches(rule.Host, strings.ToLower(h))
			}
			if !covered {
				r.add(sevWarning, "TLS host %s has no matching rule", h)
			}
		}
	}
	if len(tls) > 0 {
		r.section("TLS", tls...)
	}
	if lines, err := d.eventLines(ctx, ns, map[string]bool{"Ingress/" + ing.Name: true}, 8, nil); err == nil {
		r.section("Recent events", lines...)
	}
	state := "OK"
	if r.hasErrors() {
		state = "PROBLEMS"
	}
	r.header = fmt.Sprintf("Ingress %s/%s: %s", ns, ing.Name, state)
	return r
}

// checkBackend verifies that a Service exists, exposes the port and has
// ready endpoints, and returns a summary line.
func (d *Deps) checkBackend(ctx context.Context, r *report, ns, name, port string) string {
	svc, err := d.Clients.Typed.CoreV1().Services(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		r.add(sevError, "Backend Service %s/%s does not exist", ns, name)
		return fmt.Sprintf("Service %s: NOT FOUND", name)
	}
	if err != nil {
		return uncheckedBackend(r, ns, name, err)
	}
	if port != "" && !servicePortExists(svc, port) {
		r.add(sevError, "Backend Service %s/%s has no port %s (ports %s)", ns, name, port, servicePorts(svc))
	}
	sr, err := d.diagnoseService(ctx, ns, name)
	if err != nil {
		return uncheckedBackend(r, ns, name, err)
	}
	state := sr.header[strings.LastIndex(sr.header, ": ")+2:]
	if state != "OK" {
		r.add(sevError, "Backend Service %s/%s: %s; next: diagnose_service namespace=%s name=%s", ns, name, state, ns, name)
	}
	return fmt.Sprintf("Service %s:%s: %s", name, port, state)
}

func uncheckedBackend(r *report, ns, name string, err error) string {
	r.add(sevError, "Cannot verify backend Service %s/%s: %s", ns, name, oneLine(explain(err).Error(), 120))
	return fmt.Sprintf("Service %s: NOT CHECKED", name)
}

func servicePortExists(svc *corev1.Service, port string) bool {
	if svc.Spec.Type == corev1.ServiceTypeExternalName {
		return true
	}
	for _, p := range svc.Spec.Ports {
		if p.Name == port || fmt.Sprint(p.Port) == port {
			return true
		}
	}
	return false
}

// tlsLine reports the cert-manager Certificate that writes a TLS secret.
// The Secret itself is not read: kubewitness has no access to Secrets.
func (d *Deps) tlsLine(ctx context.Context, r *report, ns, secret string, hosts []string) string {
	line := fmt.Sprintf("secret %s for %s", orDefault(secret, "(none: controller default certificate)"), joinLimited(hosts, 4))
	if secret == "" {
		return line
	}
	certs, err := d.listKind(ctx, gkCertificate)
	if err != nil {
		return line + ", not checked (cert-manager not installed or not readable)"
	}
	for i := range certs {
		c := &certs[i]
		if c.GetNamespace() != ns || str(c, "spec", "secretName") != secret {
			continue
		}
		ready, reason, _ := condition(c, "Ready")
		if ready != "True" {
			r.add(sevError, "Certificate %s for TLS secret %s is not ready (%s); next: diagnose_certificate namespace=%s name=%s",
				c.GetName(), secret, reason, ns, c.GetName())
		}
		return fmt.Sprintf("%s, Certificate %s Ready %s", line, c.GetName(), orDefault(ready, "Unknown"))
	}
	return line + ", no cert-manager Certificate writes it (Secret contents are not read)"
}

func (d *Deps) diagnoseHTTPRoute(ctx context.Context, u *unstructured.Unstructured) *report {
	r := newReport()
	ns := u.GetNamespace()
	hosts, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "hostnames")
	r.section("HTTPRoute", "hostnames "+orDefault(joinLimited(hosts, 6), "any"))

	// Parents: Gateways and the route status they report.
	parents, _, _ := unstructured.NestedSlice(u.Object, "spec", "parentRefs")
	statuses, _, _ := unstructured.NestedSlice(u.Object, "status", "parents")
	var plines []string
	for _, p := range parents {
		m, _ := p.(map[string]any)
		gwName, _ := m["name"].(string)
		gwNS, _ := m["namespace"].(string)
		gwNS = orDefault(gwNS, ns)
		section, _ := m["sectionName"].(string)
		ref := gwNS + "/" + gwName
		if section != "" {
			ref += " listener " + section
		}
		line := "Gateway " + ref
		gw, err := d.getObject(ctx, gkGateway, gwNS, gwName)
		switch {
		case err != nil && strings.Contains(err.Error(), "not found"):
			r.add(sevError, "Parent Gateway %s/%s does not exist", gwNS, gwName)
			line += ": NOT FOUND"
		case err != nil:
			line += ": " + oneLine(err.Error(), 120)
		default:
			s, rsn, msg := condition(gw, "Programmed")
			line += fmt.Sprintf(": class %s, Programmed %s", str(gw, "spec", "gatewayClassName"), orDefault(s, "Unknown"))
			if s == "False" {
				r.add(sevError, "Gateway %s/%s is not programmed (%s): %s", gwNS, gwName, rsn, oneLine(msg, 200))
			}
			var addrs []string
			list, _, _ := unstructured.NestedSlice(gw.Object, "status", "addresses")
			for _, a := range list {
				am, _ := a.(map[string]any)
				if v, ok := am["value"].(string); ok {
					addrs = append(addrs, v)
				}
			}
			line += ", address " + orDefault(strings.Join(addrs, ", "), "none")
		}
		plines = append(plines, line)
		attached := false
		for _, st := range statuses {
			sm, _ := st.(map[string]any)
			pr, _ := sm["parentRef"].(map[string]any)
			if pr["name"] != gwName {
				continue
			}
			attached = true
			conds, _ := sm["conditions"].([]any)
			for _, c := range conds {
				cm, _ := c.(map[string]any)
				typ, _ := cm["type"].(string)
				status, _ := cm["status"].(string)
				reason, _ := cm["reason"].(string)
				msg, _ := cm["message"].(string)
				plines = append(plines, fmt.Sprintf("  route %s %s (%s)", typ, status, reason))
				if status == "False" && (typ == "Accepted" || typ == "ResolvedRefs") {
					what := "does not accept the route"
					if typ == "ResolvedRefs" {
						what = "cannot resolve the route's backend references"
					}
					r.add(sevError, "Gateway %s/%s %s (%s): %s", gwNS, gwName, what, reason, oneLine(msg, 200))
				}
			}
		}
		if !attached {
			r.add(sevWarning, "Gateway %s/%s reports no status for this route: the Gateway controller has not processed it", gwNS, gwName)
		}
	}
	r.section("Parents", plines...)

	// Backends.
	rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
	var blines []string
	seen := map[string]bool{}
	for _, rule := range rules {
		rm, _ := rule.(map[string]any)
		refs, _ := rm["backendRefs"].([]any)
		for _, b := range refs {
			bm, _ := b.(map[string]any)
			kind, _ := bm["kind"].(string)
			group, _ := bm["group"].(string)
			name, _ := bm["name"].(string)
			bns, _ := bm["namespace"].(string)
			port := fmt.Sprint(bm["port"])
			if (kind != "" && kind != "Service") || group != "" {
				blines = append(blines, fmt.Sprintf("%s %s (not checked)", kind, name))
				continue
			}
			if bns != "" && bns != ns {
				if d.Policy.CheckNamespace(bns) != nil {
					blines = append(blines, fmt.Sprintf("Service %s/%s (outside the namespace scope, not checked)", bns, name))
					continue
				}
				blines = append(blines, fmt.Sprintf("Service %s/%s: cross-namespace, needs a ReferenceGrant in %s", bns, name, bns))
			}
			key := orDefault(bns, ns) + "/" + name + ":" + port
			if seen[key] {
				continue
			}
			seen[key] = true
			blines = append(blines, d.checkBackend(ctx, r, orDefault(bns, ns), name, port))
		}
	}
	r.section("Backends", blines...)
	state := "OK"
	if r.hasErrors() {
		state = "PROBLEMS"
	}
	r.header = fmt.Sprintf("HTTPRoute %s/%s: %s", ns, u.GetName(), state)
	return r
}
