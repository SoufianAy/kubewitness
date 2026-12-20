package tools_test

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/tools"
)

func obj(apiVersion, kind, ns, name string, fields map[string]any) *unstructured.Unstructured {
	o := map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": map[string]any{"name": name, "namespace": ns}}
	for k, v := range fields {
		o[k] = v
	}
	return &unstructured.Unstructured{Object: o}
}

func TestGitOpsStatus(t *testing.T) {
	clients := newTestClients(t, nil)
	apps := schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}
	ks := schema.GroupVersionResource{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}
	hr := schema.GroupVersionResource{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}
	clients.Dynamic = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{apps: "ApplicationList", ks: "KustomizationList", hr: "HelmReleaseList"},
		obj("argoproj.io/v1alpha1", "Application", "argocd", "shop", map[string]any{
			"spec": map[string]any{"source": map[string]any{"repoURL": "https://git.example/shop.git", "targetRevision": "main", "path": "prod"},
				"destination": map[string]any{"namespace": "app-shop"}, "syncPolicy": map[string]any{"automated": map[string]any{}}},
			"status": map[string]any{
				"sync":   map[string]any{"status": "OutOfSync", "revision": "0123456789abcdef0123456789abcdef01234567"},
				"health": map[string]any{"status": "Degraded"},
				"operationState": map[string]any{"phase": "Failed", "finishedAt": "2026-12-19T11:50:00Z",
					"message": "one or more objects failed to apply: Deployment.apps \"web\" is invalid"},
				"resources": []any{
					map[string]any{"kind": "Deployment", "namespace": "app-shop", "name": "web", "status": "OutOfSync",
						"health": map[string]any{"status": "Degraded", "message": "Deployment exceeded its progress deadline"}},
					map[string]any{"kind": "Service", "namespace": "app-shop", "name": "web", "status": "Synced", "health": map[string]any{"status": "Healthy"}},
				},
			}}),
		obj("argoproj.io/v1alpha1", "Application", "argocd", "ok", map[string]any{
			"spec":   map[string]any{"destination": map[string]any{"namespace": "other"}},
			"status": map[string]any{"sync": map[string]any{"status": "Synced"}, "health": map[string]any{"status": "Healthy"}}}),
		obj("kustomize.toolkit.fluxcd.io/v1", "Kustomization", "flux-system", "apps", map[string]any{
			"spec": map[string]any{"targetNamespace": "app-shop", "sourceRef": map[string]any{"kind": "GitRepository", "name": "fleet"}},
			"status": map[string]any{"lastAppliedRevision": "main@sha1:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				"lastAttemptedRevision": "main@sha1:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				"conditions": []any{map[string]any{"type": "Ready", "status": "False", "reason": "BuildFailed",
					"message": "kustomize build failed: accumulating resources", "lastTransitionTime": "2026-12-19T11:30:00Z"}}}}),
		obj("helm.toolkit.fluxcd.io/v2", "HelmRelease", "app-shop", "redis", map[string]any{
			"spec":   map[string]any{"suspend": true},
			"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True", "reason": "UpgradeSucceeded"}}}}),
	)
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}, apps.GroupVersion(), ks.GroupVersion(), hr.GroupVersion()})
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, meta.RESTScopeNamespace)
	clients.Mapper = mapper
	mapper.Add(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Application"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Kind: "Kustomization"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmRelease"}, meta.RESTScopeNamespace)

	cs := connectDeps(t, &tools.Deps{Clients: clients, Policy: policy.Default(), Now: nowFunc})
	out, isErr := call(t, cs, "gitops_status", nil)
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"GitOps: 2 Applications (Argo CD) (1 with problems), 1 Kustomization (Flux) (1 with problems), 1 HelmRelease (Flux) (1 with problems)",
		"[error] Application argocd/shop: sync OutOfSync, health Degraded\n"+
			"  source https://git.example/shop.git @ main, path prod, synced revision 0123456789ab, into namespace app-shop, auto-sync\n"+
			"  last sync Failed 10m ago: one or more objects failed to apply",
		"  out of sync: Deployment app-shop/web\n  unhealthy: Deployment app-shop/web Degraded (Deployment exceeded its progress deadline)",
		"[error] Kustomization flux-system/apps: Ready False (BuildFailed) for 30m\n  kustomize build failed",
		"applied revision main@sha1:aaaaaaaaaaaa, failing revision main@sha1:bbbbbbbbbbbb",
		"[warning] HelmRelease app-shop/redis: Ready True (UpgradeSucceeded), suspended: changes are not applied",
	)
	if strings.Contains(out, "argocd/ok") {
		t.Errorf("healthy application listed without all=true:\n%s", out)
	}
	out, _ = call(t, cs, "gitops_status", map[string]any{"all": true})
	mustContain(t, out, "[info] Application argocd/ok: sync Synced, health Healthy")

	scoped := connectDeps(t, &tools.Deps{Clients: clients, Policy: policy.Policy{Namespaces: []string{"other"}, MaxOutputBytes: 64 << 10, MaxLogLines: 100}, Now: nowFunc})
	out, _ = call(t, scoped, "gitops_status", map[string]any{"all": true})
	mustContain(t, out, "GitOps: 1 Application (Argo CD) (0 with problems)", "argocd/ok")
	if strings.Contains(out, "argocd/shop") || strings.Contains(out, "flux-system/apps") {
		t.Errorf("objects outside the scope shown:\n%s", out)
	}

	plain := connect(t, policy.Default(), nil)
	out, _ = call(t, plain, "gitops_status", nil)
	mustContain(t, out, "Neither Argo CD nor Flux is installed")
}
