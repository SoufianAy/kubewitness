package tools_test

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/tools"
)

func TestDiagnoseRouteIngress(t *testing.T) {
	cs := connectWith(t, policy.Default(), func(objs []runtime.Object) []runtime.Object {
		return append(objs,
			&networkingv1.IngressClass{ObjectMeta: metav1.ObjectMeta{Name: "nginx"}, Spec: networkingv1.IngressClassSpec{Controller: "k8s.io/ingress-nginx"}},
			&networkingv1.Ingress{
				ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: "app-shop"},
				Spec: networkingv1.IngressSpec{
					IngressClassName: ptr("nginx"),
					TLS:              []networkingv1.IngressTLS{{Hosts: []string{"shop.example.com"}, SecretName: "shop-tls"}},
					Rules: []networkingv1.IngressRule{{Host: "shop.example.com", IngressRuleValue: networkingv1.IngressRuleValue{
						HTTP: &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{
							{Path: "/", Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: "web", Port: networkingv1.ServiceBackendPort{Number: 80}}}},
							{Path: "/api", Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: "api", Port: networkingv1.ServiceBackendPort{Name: "http"}}}},
							{Path: "/admin", Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: "web", Port: networkingv1.ServiceBackendPort{Number: 8443}}}},
						}},
					}}},
				},
			},
			&networkingv1.Ingress{
				ObjectMeta: metav1.ObjectMeta{Name: "legacy", Namespace: "app-shop"},
				Spec: networkingv1.IngressSpec{IngressClassName: ptr("traefik"),
					Rules: []networkingv1.IngressRule{{Host: "*.example.org"}}},
				Status: networkingv1.IngressStatus{LoadBalancer: networkingv1.IngressLoadBalancerStatus{Ingress: []networkingv1.IngressLoadBalancerIngress{{IP: "203.0.113.7"}}}},
			},
		)
	})
	out, isErr := call(t, cs, "diagnose_route", map[string]any{"host": "Shop.Example.com."})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"Ingress app-shop/shop: PROBLEMS",
		"- [error] Backend Service app-shop/api does not exist",
		"- [error] Backend Service app-shop/web has no port 8443 (ports 80->http)",
		"- [error] Backend Service app-shop/web: NO READY BACKENDS; next: diagnose_service namespace=app-shop name=web",
		"- [warning] No address in the Ingress status",
		"class nginx (controller k8s.io/ingress-nginx), hosts shop.example.com, address none",
		"shop.example.com/api -> Service api:http",
		"secret shop-tls for shop.example.com, not checked (cert-manager not installed or not readable)",
	)
	out, _ = call(t, cs, "diagnose_route", map[string]any{"host": "a.example.org"})
	mustContain(t, out, "Ingress app-shop/legacy: PROBLEMS", "IngressClass traefik does not exist", "address 203.0.113.7")
	out, _ = call(t, cs, "diagnose_route", map[string]any{"host": "a.b.example.org"})
	mustContain(t, out, "No Ingress, HTTPRoute or OpenShift Route in scope routes host a.b.example.org")
	if out, isErr := call(t, cs, "diagnose_route", map[string]any{"kind": "Service", "namespace": "app-shop", "name": "web"}); !isErr {
		t.Errorf("bad kind accepted: %s", out)
	}
}

func TestNetworkPolicies(t *testing.T) {
	tcp, udp := corev1.ProtocolTCP, corev1.ProtocolUDP
	port := func(p intstr.IntOrString, proto *corev1.Protocol) networkingv1.NetworkPolicyPort {
		return networkingv1.NetworkPolicyPort{Port: &p, Protocol: proto}
	}
	cs := connectWith(t, policy.Default(), func(objs []runtime.Object) []runtime.Object {
		return append(objs,
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-shop", Labels: map[string]string{"kubernetes.io/metadata.name": "app-shop"}}},
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "edge", Labels: map[string]string{"team": "edge"}}},
			&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "proxy-7d9f-x2", Namespace: "edge", Labels: map[string]string{"app": "proxy"}},
				Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.1.5"}},
			&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "batch-1", Namespace: "app-shop", Labels: map[string]string{"app": "batch"}},
				Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.2.9"}},
			&networkingv1.NetworkPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "web-ingress", Namespace: "app-shop"},
				Spec: networkingv1.NetworkPolicySpec{
					PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
					Ingress: []networkingv1.NetworkPolicyIngressRule{{
						From:  []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "edge"}}}},
						Ports: []networkingv1.NetworkPolicyPort{port(intstr.FromString("http"), &tcp)},
					}},
				},
			},
			&networkingv1.NetworkPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "deny-egress", Namespace: "app-shop"},
				Spec: networkingv1.NetworkPolicySpec{
					PodSelector: metav1.LabelSelector{},
					PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
					Egress: []networkingv1.NetworkPolicyEgressRule{{
						To:    []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "10.0.0.0/16", Except: []string{"10.0.9.0/24"}}}},
						Ports: []networkingv1.NetworkPolicyPort{port(intstr.FromInt32(443), &tcp), port(intstr.FromInt32(5353), &udp)},
					}},
				},
			},
		)
	})
	out, isErr := call(t, cs, "network_policies", map[string]any{"namespace": "app-shop", "pod": "web"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"Pod app-shop/web-1 (labels app=web)",
		"Ingress: isolated by web-ingress; allowed only:\n  - from all pods in namespaces team=edge on ports TCP http (web-ingress)",
		"Egress: isolated by deny-egress; allowed only:\n  - to IPs 10.0.0.0/16 except 10.0.9.0/24 on ports TCP 443, UDP 5353 (deny-egress)",
		"[warning] Egress is restricted and no rule allows port 53",
	)
	out, _ = call(t, cs, "network_policies", map[string]any{"namespace": "app-shop", "pod": "web-1", "fromNamespace": "edge", "fromPod": "proxy-7d9f", "port": "http"})
	mustContain(t, out, "Connection edge/proxy-7d9f-x2 -> app-shop/web-1 port http:",
		"egress of proxy-7d9f-x2: not isolated, allowed", "ingress of web-1: allowed by web-ingress", "result: ALLOWED")
	out, _ = call(t, cs, "network_policies", map[string]any{"namespace": "app-shop", "pod": "web-1", "fromPod": "batch-1", "port": "8080"})
	mustContain(t, out, "egress of batch-1: BLOCKED: isolated by deny-egress and no rule matches",
		"ingress of web-1: BLOCKED: isolated by web-ingress", "result: BLOCKED")
	out, _ = call(t, cs, "network_policies", map[string]any{"namespace": "edge", "pod": "proxy-7d9f-x2"})
	mustContain(t, out, "Ingress: not isolated", "Egress: not isolated")
	if out, isErr := call(t, cs, "network_policies", map[string]any{"namespace": "app-shop", "pod": "nope"}); !isErr {
		t.Errorf("missing pod: %s", out)
	}
}

func TestDiagnoseRouteHTTPRoute(t *testing.T) {
	clients := newTestClients(t, nil)
	gv := schema.GroupVersion{Group: "gateway.networking.k8s.io", Version: "v1"}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{gv})
	mapper.Add(gv.WithKind("HTTPRoute"), meta.RESTScopeNamespace)
	mapper.Add(gv.WithKind("Gateway"), meta.RESTScopeNamespace)
	clients.Mapper = mapper
	clients.Dynamic = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{gv.WithResource("httproutes"): "HTTPRouteList", gv.WithResource("gateways"): "GatewayList"},
		obj("gateway.networking.k8s.io/v1", "Gateway", "infra", "public", map[string]any{
			"spec": map[string]any{"gatewayClassName": "envoy"},
			"status": map[string]any{"addresses": []any{map[string]any{"value": "198.51.100.4"}},
				"conditions": []any{map[string]any{"type": "Programmed", "status": "True"}}}}),
		obj("gateway.networking.k8s.io/v1", "HTTPRoute", "app-shop", "web", map[string]any{
			"spec": map[string]any{"hostnames": []any{"*.shop.example"},
				"parentRefs": []any{map[string]any{"name": "public", "namespace": "infra"}, map[string]any{"name": "internal"}},
				"rules": []any{map[string]any{"backendRefs": []any{
					map[string]any{"name": "web", "port": int64(80)}, map[string]any{"name": "web", "port": int64(80)},
					map[string]any{"name": "auth", "namespace": "infra", "port": int64(8080)}}}}},
			"status": map[string]any{"parents": []any{map[string]any{
				"parentRef": map[string]any{"name": "public", "namespace": "infra"},
				"conditions": []any{
					map[string]any{"type": "Accepted", "status": "True", "reason": "Accepted"},
					map[string]any{"type": "ResolvedRefs", "status": "False", "reason": "RefNotPermitted", "message": "backendRef auth/infra not permitted by any ReferenceGrant"}},
			}}}}),
	)
	cs := connectDeps(t, &tools.Deps{Clients: clients, Policy: policy.Default(), Now: nowFunc})
	out, isErr := call(t, cs, "diagnose_route", map[string]any{"host": "www.shop.example"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"HTTPRoute app-shop/web: PROBLEMS",
		"- [error] Parent Gateway app-shop/internal does not exist",
		"- [error] Gateway infra/public cannot resolve the route's backend references (RefNotPermitted): backendRef auth/infra not permitted",
		"- [error] Backend Service app-shop/web: NO READY BACKENDS",
		"- [error] Backend Service infra/auth does not exist",
		"Gateway infra/public: class envoy, Programmed True, address 198.51.100.4",
		"  route ResolvedRefs False (RefNotPermitted)",
		"Service infra/auth: cross-namespace, needs a ReferenceGrant in infra",
	)
	if strings.Count(out, "Service web:80:") != 1 {
		t.Errorf("duplicate backend checked twice:\n%s", out)
	}
	out, _ = call(t, cs, "diagnose_route", map[string]any{"kind": "HTTPRoute", "namespace": "app-shop", "name": "web"})
	mustContain(t, out, "HTTPRoute app-shop/web: PROBLEMS")
}
