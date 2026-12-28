package tools

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	"github.com/SoufianAy/kubewitness/internal/redact"
)

// These lists supplement the targeted selector and EndpointSlice queries.
// Bound the extra reads and make incomplete evidence visible in the report.
const impactLimit = 500

func impactList(r *report, resource string, list metav1.ListInterface, err error) bool {
	if err != nil {
		r.notChecked = append(r.notChecked, "impact via "+resource+": "+shortErr(err))
		return false
	}
	if list.GetContinue() != "" {
		r.notChecked = append(r.notChecked, "impact via "+resource+" beyond the first page")
	}
	return true
}

// Only inspect literal env hosts for an existing Service. A caller cannot
// probe arbitrary environment values by supplying a made-up Service name.
func (d *Deps) workloadImpact(ctx context.Context, r *report, ns, name string, selected []corev1.Pod) map[string]bool {
	lines := map[string]bool{}
	var backends, consumers []*corev1.Pod
	for i := range selected {
		if selected[i].Namespace == ns && activeImpactPod(&selected[i]) {
			backends = append(backends, &selected[i])
		}
	}
	core := d.Clients.Typed.CoreV1()
	opts := metav1.ListOptions{Limit: impactLimit}
	pods, err := core.Pods(ns).List(ctx, opts)
	if impactList(r, "pod environment references", pods, err) {
		for i := range pods.Items {
			p := &pods.Items[i]
			if p.Namespace == ns && activeImpactPod(p) && referencesService(p, name) {
				consumers = append(consumers, p)
			}
		}
	}

	owners := d.impactOwners(ctx, r, ns, backends, consumers)
	for _, p := range backends {
		lines["Backend workload: "+ownerOf(p, owners).String()] = true
	}
	for _, p := range consumers {
		lines["Possible client: "+ownerOf(p, owners).String()+" (literal environment reference)"] = true
	}

	if len(backends) > 0 {
		services, err := core.Services(ns).List(ctx, opts)
		if impactList(r, "shared backends", services, err) {
			for _, svc := range services.Items {
				if svc.Namespace != ns || svc.Name == name || len(svc.Spec.Selector) == 0 || svc.Spec.Type == corev1.ServiceTypeExternalName {
					continue
				}
				selector := labels.SelectorFromSet(svc.Spec.Selector)
				for _, p := range backends {
					if selector.Matches(labels.Set(p.Labels)) {
						lines["Service "+ns+"/"+svc.Name+" shares backend pods"] = true
						break
					}
				}
			}
		}
	}

	return lines
}

func (d *Deps) reportImpact(ctx context.Context, r *report, ns, name string, lines map[string]bool) {
	if d.enabled(toolDef{name: "diagnose_route", toolset: ToolsetPlatform}) {
		ings, err := d.Clients.Typed.NetworkingV1().Ingresses(ns).List(ctx, metav1.ListOptions{Limit: impactLimit})
		if impactList(r, "Ingresses", ings, err) {
			for i := range ings.Items {
				if ing := &ings.Items[i]; ing.Namespace == ns {
					impactIngress(lines, ing, name)
				}
			}
		}
		d.impactRoutes(ctx, r, ns, name, lines)
	} else {
		r.notChecked = append(r.notChecked, "incoming routes: diagnose_route disabled")
	}

	shown := sortedKeys(lines)
	if len(shown) == 0 {
		shown = []string{"No direct links found in the checked resources."}
	}
	const maxLines = 20
	if len(shown) > maxLines {
		shown = append(shown[:maxLines], fmt.Sprintf("... and %d more links", len(shown)-maxLines))
	}
	for i, line := range shown {
		shown[i] = oneLine(line, 320)
	}
	r.section("Potential impact (same namespace, configuration only, no traffic or outage inferred)", shown...)
}

func activeImpactPod(p *corev1.Pod) bool {
	return p.DeletionTimestamp == nil && p.Status.Phase != corev1.PodFailed && p.Status.Phase != corev1.PodSucceeded
}

// Accept exact Service hosts in literal connection settings only. Do not
// expand valueFrom, fetch Secrets or include any environment data in output.
func referencesService(p *corev1.Pod, name string) bool {
	qualified := name + "." + p.Namespace
	for _, containers := range [][]corev1.Container{p.Spec.Containers, p.Spec.InitContainers} {
		for _, c := range containers {
			for _, e := range c.Env {
				if e.ValueFrom != nil || e.Value == "" || redact.IsSensitiveName(e.Name) {
					continue
				}
				key := strings.ToUpper(e.Name)
				switch key[strings.LastIndexByte(key, '_')+1:] {
				case "HOST", "URL", "URI", "ADDR", "ADDRESS", "ENDPOINT":
				default:
					continue
				}
				value := e.Value
				if !strings.Contains(value, "://") {
					value = "//" + value
				}
				u, err := url.Parse(value)
				if err != nil || u.Host == "" {
					continue
				}
				switch strings.ToLower(u.Hostname()) {
				case name, qualified, qualified + ".svc", qualified + ".svc.cluster.local", qualified + ".svc.cluster.local.":
					return true
				}
			}
		}
	}
	return false
}

// Follow controller UIDs, so a deleted and recreated ReplicaSet or Job with
// the same name cannot incorrectly link a pod to an unrelated controller.
func (d *Deps) impactOwners(ctx context.Context, r *report, ns string, groups ...[]*corev1.Pod) map[types.UID]workloadRef {
	needed := map[string]bool{}
	for _, pods := range groups {
		for _, p := range pods {
			if owner := metav1.GetControllerOf(p); owner != nil {
				needed[owner.Kind] = true
			}
		}
	}
	owners := map[types.UID]workloadRef{}
	opts := metav1.ListOptions{Limit: impactLimit}
	if needed["ReplicaSet"] {
		list, err := d.Clients.Typed.AppsV1().ReplicaSets(ns).List(ctx, opts)
		if impactList(r, "ReplicaSet owners", list, err) {
			for _, rs := range list.Items {
				if rs.UID != "" && rs.Namespace == ns {
					owners[rs.UID] = controllerOf(ns, rs.OwnerReferences, workloadRef{"ReplicaSet", ns, rs.Name})
				}
			}
		}
	}
	if needed["Job"] {
		list, err := d.Clients.Typed.BatchV1().Jobs(ns).List(ctx, opts)
		if impactList(r, "Job owners", list, err) {
			for _, job := range list.Items {
				if job.UID != "" && job.Namespace == ns {
					owners[job.UID] = controllerOf(ns, job.OwnerReferences, workloadRef{"Job", ns, job.Name})
				}
			}
		}
	}
	return owners
}

func impactIngress(lines map[string]bool, ing *networkingv1.Ingress, name string) {
	add := func(where string, b *networkingv1.IngressBackend) {
		if b == nil || b.Resource != nil || b.Service == nil || b.Service.Name != name {
			return
		}
		port := b.Service.Port
		lines[fmt.Sprintf("Ingress %s/%s: %s -> Service %s:%s", ing.Namespace, ing.Name, where, name, orDefault(port.Name, fmt.Sprint(port.Number)))] = true
	}
	add("default backend", ing.Spec.DefaultBackend)
	for _, rule := range ing.Spec.Rules {
		if rule.HTTP == nil {
			continue
		}
		for _, path := range rule.HTTP.Paths {
			add(orDefault(rule.Host, "*")+orDefault(path.Path, "/"), &path.Backend)
		}
	}
}

func (d *Deps) impactRoutes(ctx context.Context, r *report, ns, name string, lines map[string]bool) {
	routes, err := d.listKindInNamespace(ctx, gkOpenShiftRoute, ns)
	if errors.Is(err, errNotInstalled) {
		return
	}
	if err != nil {
		r.notChecked = append(r.notChecked, "impact via OpenShift Routes: "+shortErr(err))
		return
	}
	if len(routes) >= maxKindObjects {
		r.notChecked = append(r.notChecked, "impact via OpenShift Routes beyond the list limit")
	}
	for i := range routes {
		u := &routes[i]
		if u.GetNamespace() != ns {
			continue
		}
		to, _, _ := unstructured.NestedMap(u.Object, "spec", "to")
		alts, _, _ := unstructured.NestedSlice(u.Object, "spec", "alternateBackends")
		for _, item := range append(alts, to) {
			b, _ := item.(map[string]any)
			if b["name"] != name || (b["kind"] != nil && b["kind"] != "Service") || fmt.Sprint(b["weight"]) == "0" {
				continue
			}
			where := orDefault(str(u, "spec", "host"), "(generated host)") + orDefault(str(u, "spec", "path"), "/")
			lines[fmt.Sprintf("Route %s/%s: %s -> Service %s", ns, u.GetName(), where, name)] = true
		}
	}
}
