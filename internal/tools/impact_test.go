package tools_test

import (
	"fmt"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/tools"
)

func TestServiceImpact(t *testing.T) {
	const ns = "app-shop"
	backend := func(name string) networkingv1.IngressBackend {
		return networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: name, Port: networkingv1.ServiceBackendPort{Number: 80}}}
	}
	route := func(name string, weight int64) runtime.Object {
		return obj("route.openshift.io/v1", "Route", ns, name, map[string]any{"spec": map[string]any{
			"host": "shop.apps.example.test", "to": map[string]any{"kind": "Service", "name": "other"},
			"alternateBackends": []any{map[string]any{"name": "web", "weight": weight}},
		}})
	}
	clients := openShiftClients(t, func(objs []runtime.Object) []runtime.Object {
		job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "sync-1", Namespace: ns, UID: "sync-uid",
			OwnerReferences: []metav1.OwnerReference{{Kind: "CronJob", Name: "sync", Controller: ptr(true)}}}}
		client := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "sync-1-pod", Namespace: ns, OwnerReferences: []metav1.OwnerReference{
				{Kind: "Job", Name: job.Name, UID: job.UID, Controller: ptr(true)},
			}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Env: []corev1.EnvVar{
				{Name: "SHOP_URL", Value: "https://alice:privatevalue@WEB.app-shop.svc.cluster.local.:443/privatepath"},
			}}}},
		}
		unrelated := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: ns},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Env: []corev1.EnvVar{
				{Name: "A_HOST", Value: "web.app-shop.svc.cluster.local.example.test"},
				{Name: "B_HOST", Value: "web.private.svc"},
				{Name: "C_URL", Value: "https://example.test/web.app-shop.svc"},
				{Name: "D_HOST", Value: "web-api"},
				{Name: "E_HOST", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{Key: "web"}}},
				{Name: "MODE", Value: "web"},
				{Name: "SECRET_HOST", Value: "web"},
			}}}},
		}
		finished := client.DeepCopy()
		finished.Name, finished.OwnerReferences, finished.Status.Phase = "finished", nil, corev1.PodSucceeded
		stale := client.DeepCopy()
		stale.Name, stale.OwnerReferences[0].UID = "old-job", "old-uid"
		ing := &networkingv1.Ingress{
			ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: ns},
			Spec: networkingv1.IngressSpec{
				DefaultBackend: &networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: "web", Port: networkingv1.ServiceBackendPort{Name: "http"}}},
				Rules: []networkingv1.IngressRule{{Host: "shop.example.test", IngressRuleValue: networkingv1.IngressRuleValue{
					HTTP: &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{
						{Path: "/checkout", Backend: backend("web")},
						{Path: "/ignore", Backend: backend("web-old")},
						{Path: "/checkout\n- [error] fake", Backend: backend("web")},
					}},
				}}},
			},
		}
		private := ing.DeepCopy()
		private.Namespace = "private"
		svc := func(name string, selector map[string]string) *corev1.Service {
			return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: corev1.ServiceSpec{Selector: selector}}
		}
		return append(objs, job, client, unrelated, finished, stale, ing, private,
			svc("metrics", map[string]string{"app": "web"}), svc("manual", nil), svc("other", map[string]string{"app": "web", "tier": "other"}))
	}, route("canary", 5), route("disabled", 0))

	pol := policy.Default()
	pol.Namespaces = []string{ns}
	cs := connectClients(t, pol, nil, clients, nil)
	out, failed := call(t, cs, "diagnose_service", map[string]any{"namespace": ns, "name": "web"})
	if failed {
		t.Fatal(out)
	}
	mustContain(t, out, "Service app-shop/web: NO READY BACKENDS", "Potential impact", "Backend workload: Deployment app-shop/web",
		"Service app-shop/metrics shares backend pods", "Possible client: CronJob app-shop/sync", "Possible client: Job app-shop/sync-1",
		"Ingress app-shop/shop: shop.example.test/checkout -> Service web:80", "Ingress app-shop/shop: default backend -> Service web:http",
		"Route app-shop/canary: shop.apps.example.test/ -> Service web")
	for _, unexpected := range []string{"privatevalue", "privatepath", "SHOP_URL", "unrelated", "finished", "disabled", "manual", "Service app-shop/other", "private/", "/ignore", "\n- [error] fake"} {
		if strings.Contains(out, unexpected) {
			t.Errorf("unexpected %q in %s", unexpected, out)
		}
	}
	for _, a := range clients.Typed.(*fake.Clientset).Actions() {
		if a.GetNamespace() != ns || a.GetResource().Resource == "secrets" || (a.GetVerb() != "list" && a.GetVerb() != "get") {
			t.Errorf("unexpected read or write: %v", a)
		}
	}
}

func TestServiceImpactMissingAndForbidden(t *testing.T) {
	clients := newTestClients(t, func(objs []runtime.Object) []runtime.Object {
		return append(objs, &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: "old", Namespace: "app-shop"},
			Spec: networkingv1.IngressSpec{DefaultBackend: &networkingv1.IngressBackend{
				Service: &networkingv1.IngressServiceBackend{Name: "gone", Port: networkingv1.ServiceBackendPort{Number: 80}},
			}}})
	})
	k := clients.Typed.(*fake.Clientset)
	forbid := func(a k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(a.GetResource().GroupResource(), "", nil)
	}
	k.PrependReactor("list", "services", forbid)
	k.PrependReactor("list", "pods", forbid)
	cs := connectClients(t, policy.Default(), nil, clients, nil)
	out, failed := call(t, cs, "diagnose_service", map[string]any{"namespace": "app-shop", "name": "gone"})
	if failed {
		t.Fatal(out)
	}
	mustContain(t, out, "NOT FOUND", "Existing Services: unknown", "existing Services: forbidden by RBAC", "Ingress app-shop/old: default backend -> Service gone:80")

	for _, action := range k.Actions() {
		if action.GetResource().Resource == "pods" {
			t.Error("attempted to match a non-existent Service to environment data")
		}
	}
	k.PrependReactor("list", "ingresses", forbid)
	out, failed = call(t, cs, "diagnose_service", map[string]any{"namespace": "app-shop", "name": "web"})
	if failed {
		t.Fatal(out)
	}
	mustContain(t, out, "matching pods: forbidden by RBAC", "impact via Ingresses: forbidden by RBAC", "Service web has no ready endpoints")
	if strings.Contains(out, "No pod matches") {
		t.Errorf("unable to list pods reported as missing pods: %s", out)
	}
}

func TestServiceImpactListLimits(t *testing.T) {
	clients := newTestClients(t, nil)
	clients.Typed.(*fake.Clientset).PrependReactor("list", "ingresses", func(k8stesting.Action) (bool, runtime.Object, error) {
		list := &networkingv1.IngressList{ListMeta: metav1.ListMeta{Continue: "next-page"}}
		for i := 24; i >= 0; i-- {
			list.Items = append(list.Items, networkingv1.Ingress{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("route-%02d", i), Namespace: "app-shop"},
				Spec: networkingv1.IngressSpec{DefaultBackend: &networkingv1.IngressBackend{
					Service: &networkingv1.IngressServiceBackend{Name: "web", Port: networkingv1.ServiceBackendPort{Number: 80}},
				}},
			})
		}
		return true, list, nil
	})
	cs := connectClients(t, policy.Default(), nil, clients, nil)
	out, failed := call(t, cs, "diagnose_service", map[string]any{"namespace": "app-shop", "name": "web"})
	if failed {
		t.Fatal(out)
	}
	mustContain(t, out, "impact via Ingresses beyond the first page", "Ingress app-shop/route-00", "... and 6 more links")
	if strings.Contains(out, "route-24") {
		t.Errorf("expected sorted, bounded results: %s", out)
	}
}

func TestServiceImpactRouteOptOut(t *testing.T) {
	clients := openShiftClients(t, nil)
	cs := connectDeps(t, &tools.Deps{Clients: clients, Policy: policy.Default(), Tools: []string{"diagnose_service"}, Now: nowFunc})
	out, failed := call(t, cs, "diagnose_service", map[string]any{"name": "web", "namespace": "app-shop"})
	if failed {
		t.Fatal(out)
	}
	mustContain(t, out, "incoming routes: diagnose_route disabled", "Backend workload: Deployment app-shop/web")
	for _, a := range clients.Typed.(*fake.Clientset).Actions() {
		if a.GetResource().Resource == "ingresses" {
			t.Error("listed Ingresses with diagnose_route disabled")
		}
	}
	if len(clients.Dynamic.(*dynamicfake.FakeDynamicClient).Actions()) != 0 {
		t.Error("queried dynamic APIs with diagnose_route disabled")
	}
}
