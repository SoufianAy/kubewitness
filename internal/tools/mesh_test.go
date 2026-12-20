package tools_test

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/tools"
)

func meshPod(name string, lbls map[string]string, sidecar, ready bool) *corev1.Pod {
	p := &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "mesh", Labels: lbls},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	if sidecar {
		p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "istio-proxy"})
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "istio-proxy", Ready: ready}}
	}
	return p
}

func TestDiagnoseMesh(t *testing.T) {
	clients := newTestClients(t, func(objs []runtime.Object) []runtime.Object {
		return append(objs,
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "mesh", Labels: map[string]string{"istio-injection": "enabled"}}},
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "orders", Namespace: "mesh"},
				Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "orders"}}},
			meshPod("orders-1", map[string]string{"app": "orders", "version": "v1"}, true, true),
			meshPod("orders-2", map[string]string{"app": "orders", "version": "v1"}, true, false),
			meshPod("legacy-1", map[string]string{"app": "legacy"}, false, false),
		)
	})
	gvrs := map[schema.GroupVersionResource]string{}
	net, sec := schema.GroupVersion{Group: "networking.istio.io", Version: "v1"}, schema.GroupVersion{Group: "security.istio.io", Version: "v1"}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{net, sec})
	for _, k := range []struct {
		gv             schema.GroupVersion
		kind, resource string
	}{
		{net, "DestinationRule", "destinationrules"}, {net, "VirtualService", "virtualservices"}, {net, "Gateway", "gateways"},
		{sec, "PeerAuthentication", "peerauthentications"}, {sec, "AuthorizationPolicy", "authorizationpolicies"},
	} {
		gvrs[k.gv.WithResource(k.resource)] = k.kind + "List"
		mapper.AddSpecific(k.gv.WithKind(k.kind), k.gv.WithResource(k.resource), k.gv.WithResource(strings.ToLower(k.kind)), meta.RESTScopeNamespace)
	}
	pa := obj("security.istio.io/v1", "PeerAuthentication", "istio-system", "default", map[string]any{
		"spec": map[string]any{"mtls": map[string]any{"mode": "STRICT"}}})
	dr := obj("networking.istio.io/v1", "DestinationRule", "mesh", "orders", map[string]any{
		"spec": map[string]any{"host": "orders", "trafficPolicy": map[string]any{"tls": map[string]any{"mode": "DISABLE"}},
			"subsets": []any{
				map[string]any{"name": "v1", "labels": map[string]any{"version": "v1"}},
				map[string]any{"name": "v2", "labels": map[string]any{"version": "v2"}},
			}}})
	vs := obj("networking.istio.io/v1", "VirtualService", "mesh", "orders", map[string]any{
		"spec": map[string]any{"hosts": []any{"orders.mesh.svc.cluster.local"}, "gateways": []any{"mesh", "istio-ingress/public"},
			"http": []any{map[string]any{"route": []any{
				map[string]any{"destination": map[string]any{"host": "orders", "subset": "v1"}, "weight": int64(80)},
				map[string]any{"destination": map[string]any{"host": "orders", "subset": "canary"}, "weight": int64(20)},
			}}}}})
	other := obj("networking.istio.io/v1", "VirtualService", "mesh", "unrelated", map[string]any{
		"spec": map[string]any{"hosts": []any{"cart"}, "http": []any{map[string]any{"route": []any{
			map[string]any{"destination": map[string]any{"host": "cart"}}}}}}})
	allowNone := obj("security.istio.io/v1", "AuthorizationPolicy", "mesh", "lockdown", map[string]any{
		"spec": map[string]any{"selector": map[string]any{"matchLabels": map[string]any{"app": "orders"}}}})
	deny := obj("security.istio.io/v1", "AuthorizationPolicy", "mesh", "deny-admin", map[string]any{
		"spec": map[string]any{"action": "DENY", "rules": []any{map[string]any{"to": []any{
			map[string]any{"operation": map[string]any{"paths": []any{"/admin*"}}}}}}}})
	foreign := obj("security.istio.io/v1", "AuthorizationPolicy", "shop", "elsewhere", map[string]any{"spec": map[string]any{}})
	clients.Dynamic = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrs, pa, dr, vs, other, allowNone, deny, foreign)
	clients.Mapper = mapper
	prom, queries := fakePrometheus(t)

	cs := connectDeps(t, &tools.Deps{Clients: clients, Policy: policy.Default(), Now: nowFunc, Metrics: prom})
	out, isErr := call(t, cs, "diagnose_mesh", map[string]any{"namespace": "mesh", "name": "orders"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"Service mesh/orders in the mesh: PROBLEMS",
		"namespace mesh: sidecar injection enabled (istio-injection=enabled)",
		"The istio-proxy sidecar of pod orders-2 is not ready",
		"effective mode STRICT (PeerAuthentication istio-system/default, mesh-wide)",
		"pods in namespace mesh run without a sidecar and cannot connect in plain text: legacy-1",
		"DestinationRule mesh/orders sets tls.mode DISABLE",
		"Subset v2 of DestinationRule mesh/orders selects no pod",
		"routes to subset canary of orders, but no DestinationRule defines it: these requests fail with 503 NR",
		"references Gateway istio-ingress/public, which does not exist",
		"AuthorizationPolicy mesh/lockdown is ALLOW without rules: it denies every request",
		"DENY mesh/deny-admin (namespace-wide)",
		"rule: paths /admin*",
		"135 requests, 35 failed (25.9%)",
		"25 of 135 requests in 15m failed with 503 NR: no route configured",
		"10 of 135 requests in 15m were denied with 403",
	)
	for _, bad := range []string{"unrelated", "elsewhere"} {
		if strings.Contains(out, bad) {
			t.Errorf("output mentions %q:\n%s", bad, out)
		}
	}
	last := (*queries)[len(*queries)-1]
	if want := `destination_service_namespace="mesh", destination_service_name="orders"`; !strings.Contains(last, want) {
		t.Errorf("query %q lacks %q", last, want)
	}

	// Without Istio the tool says so instead of failing.
	plain := newTestClients(t, nil)
	cs = connectDeps(t, &tools.Deps{Clients: plain, Policy: policy.Default(), Now: nowFunc})
	out, isErr = call(t, cs, "diagnose_mesh", map[string]any{"namespace": "app-shop", "name": "web"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, "Istio is not installed")

	// The namespace scope applies.
	pol := policy.Default()
	pol.Namespaces = []string{"app-*"}
	cs = connectDeps(t, &tools.Deps{Clients: clients, Policy: pol, Now: nowFunc})
	if out, isErr = call(t, cs, "diagnose_mesh", map[string]any{"namespace": "mesh", "name": "orders"}); !isErr {
		t.Fatalf("out of scope namespace not refused: %s", out)
	}
}
