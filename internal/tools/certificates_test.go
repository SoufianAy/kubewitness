package tools_test

import (
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/tools"
)

func owned(o map[string]any, kind, name string) map[string]any {
	md := o["metadata"].(map[string]any)
	md["ownerReferences"] = []any{map[string]any{"apiVersion": "x/v1", "kind": kind, "name": name, "uid": name + "-uid"}}
	return o
}

func TestDiagnoseCertificate(t *testing.T) {
	clients := newTestClients(t, nil)
	gvrs := map[schema.GroupVersionResource]string{}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "cert-manager.io", Version: "v1"}, {Group: "acme.cert-manager.io", Version: "v1"}})
	for _, k := range []struct{ group, version, kind, resource string }{
		{"cert-manager.io", "v1", "Certificate", "certificates"},
		{"cert-manager.io", "v1", "CertificateRequest", "certificaterequests"},
		{"cert-manager.io", "v1", "Issuer", "issuers"},
		{"cert-manager.io", "v1", "ClusterIssuer", "clusterissuers"},
		{"acme.cert-manager.io", "v1", "Order", "orders"},
		{"acme.cert-manager.io", "v1", "Challenge", "challenges"},
	} {
		gvrs[schema.GroupVersionResource{Group: k.group, Version: k.version, Resource: k.resource}] = k.kind + "List"
		scope := meta.RESTScopeNamespace
		if k.kind == "ClusterIssuer" {
			scope = meta.RESTScopeRoot
		}
		mapper.Add(schema.GroupVersionKind{Group: k.group, Version: k.version, Kind: k.kind}, scope)
	}
	ready := func(status, reason, msg string) map[string]any {
		return map[string]any{"type": "Ready", "status": status, "reason": reason, "message": msg}
	}
	web := obj("cert-manager.io/v1", "Certificate", "app-shop", "web", map[string]any{
		"spec": map[string]any{"secretName": "web-tls", "dnsNames": []any{"shop.example.com"},
			"issuerRef": map[string]any{"name": "letsencrypt", "kind": "ClusterIssuer"}},
		"status": map[string]any{"conditions": []any{ready("False", "Expired", "Certificate expired")},
			"notAfter": "2026-12-18T12:00:00Z", "failedIssuanceAttempts": int64(3), "lastFailureTime": "2026-12-19T11:00:00Z"}})
	soon := obj("cert-manager.io/v1", "Certificate", "app-shop", "api", map[string]any{
		"spec":   map[string]any{"secretName": "api-tls", "issuerRef": map[string]any{"name": "gone"}},
		"status": map[string]any{"conditions": []any{ready("True", "Ready", "")}, "notAfter": "2026-12-24T12:00:00Z"}})
	issuer := obj("cert-manager.io/v1", "ClusterIssuer", "", "letsencrypt", map[string]any{
		"spec":   map[string]any{"acme": map[string]any{"server": "https://acme.example/directory"}},
		"status": map[string]any{"conditions": []any{ready("True", "ACMEAccountRegistered", "")}}})
	req := obj("cert-manager.io/v1", "CertificateRequest", "app-shop", "web-4", map[string]any{
		"status": map[string]any{"conditions": []any{
			map[string]any{"type": "Approved", "status": "True"}, ready("False", "Pending", "Waiting on certificate issuance from order app-shop/web-4-1")}}})
	req.SetAnnotations(map[string]string{"cert-manager.io/certificate-revision": "4"})
	owned(req.Object, "Certificate", "web")
	order := obj("acme.cert-manager.io/v1", "Order", "app-shop", "web-4-1", map[string]any{"status": map[string]any{"state": "pending"}})
	owned(order.Object, "CertificateRequest", "web-4")
	challenge := obj("acme.cert-manager.io/v1", "Challenge", "app-shop", "web-4-1-1", map[string]any{
		"spec":   map[string]any{"type": "HTTP-01", "dnsName": "shop.example.com"},
		"status": map[string]any{"state": "pending", "presented": true, "reason": "Waiting for HTTP-01 challenge propagation: wrong status code '404', expected '200'"}})
	owned(challenge.Object, "Order", "web-4-1")
	clients.Dynamic = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrs, web, soon, issuer, req, order, challenge)
	clients.Mapper = mapper

	cs := connectDeps(t, &tools.Deps{Clients: clients, Policy: policy.Default(), Now: nowFunc})
	out, isErr := call(t, cs, "diagnose_certificate", nil)
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, "2 Certificates checked, 2 with problems",
		"- [error] Certificate app-shop/web not ready (Expired): Certificate expired",
		"- [warning] Certificate app-shop/api expires in 5d and was not renewed")

	out, isErr = call(t, cs, "diagnose_certificate", map[string]any{"namespace": "app-shop", "name": "web"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"Certificate app-shop/web: Ready False (Expired)",
		"- [error] The certificate expired 24h ago (2026-12-18T12:00:00Z)",
		"web-4-1: state pending\n",
		"- [error] 3 failed issuance attempts, last 1h ago",
		"- [error] Challenge for shop.example.com is failing: the ACME server must reach http://shop.example.com/.well-known/acme-challenge/",
		"ClusterIssuer letsencrypt (acme): Ready True, ACME server https://acme.example/directory",
		"web-4 (revision 4): Ready False Pending",
		"challenge web-4-1-1 HTTP-01 for shop.example.com: state pending, presented true: Waiting for HTTP-01 challenge propagation",
	)
	out, _ = call(t, cs, "diagnose_certificate", map[string]any{"namespace": "app-shop", "name": "api"})
	mustContain(t, out, "- [error] Issuer gone does not exist in namespace app-shop")

	if out, isErr := call(t, cs, "diagnose_certificate", map[string]any{"namespace": "app-shop", "name": "nope"}); !isErr {
		t.Errorf("missing certificate: %s", out)
	} else {
		mustContain(t, out, "Certificates in the namespace: api, web")
	}
	plain := connect(t, policy.Default(), nil)
	out, _ = call(t, plain, "diagnose_certificate", nil)
	mustContain(t, out, "cert-manager is not installed")
}
