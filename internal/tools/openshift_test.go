package tools_test

import (
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/SoufianAy/kubewitness/internal/kube"
	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/tools"
)

// openShiftKinds registers the OpenShift kinds used below with explicit
// plurals and returns the list kinds for the fake dynamic client.
func openShiftKinds(mapper *meta.DefaultRESTMapper) map[schema.GroupVersionResource]string {
	gvrs := map[schema.GroupVersionResource]string{}
	for _, k := range []struct {
		group, kind, resource string
		cluster               bool
	}{
		{"route.openshift.io", "Route", "routes", false},
		{"apps.openshift.io", "DeploymentConfig", "deploymentconfigs", false},
		{"image.openshift.io", "ImageStream", "imagestreams", false},
		{"project.openshift.io", "Project", "projects", true},
		{"config.openshift.io", "ClusterVersion", "clusterversions", true},
		{"config.openshift.io", "ClusterOperator", "clusteroperators", true},
	} {
		gv := schema.GroupVersion{Group: k.group, Version: "v1"}
		scope := meta.RESTScopeNamespace
		if k.cluster {
			scope = meta.RESTScopeRoot
		}
		mapper.AddSpecific(gv.WithKind(k.kind), gv.WithResource(k.resource), gv.WithResource(strings.ToLower(k.kind)), scope)
		gvrs[gv.WithResource(k.resource)] = k.kind + "List"
	}
	return gvrs
}

func cond(typ, status, reason, msg string) map[string]any {
	return map[string]any{"type": typ, "status": status, "reason": reason, "message": msg}
}

func openShiftClients(t *testing.T, extra func([]runtime.Object) []runtime.Object, objs ...runtime.Object) *kube.Clients {
	t.Helper()
	clients := newTestClients(t, extra)
	// The mapper only resolves groups it was created with.
	var gvs []schema.GroupVersion
	for _, g := range []string{"", "route.openshift.io", "apps.openshift.io", "image.openshift.io", "project.openshift.io", "config.openshift.io"} {
		gvs = append(gvs, schema.GroupVersion{Group: g, Version: "v1"})
	}
	mapper := meta.NewDefaultRESTMapper(gvs)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Node"}, meta.RESTScopeRoot)
	clients.Mapper = mapper
	gvrs := openShiftKinds(mapper)
	clients.Dynamic = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrs, objs...)
	return clients
}

func TestOpenShiftRoute(t *testing.T) {
	claimed := obj("route.openshift.io/v1", "Route", "app-shop", "shop", map[string]any{
		"spec": map[string]any{"host": "shop.apps.example.com", "to": map[string]any{"kind": "Service", "name": "storefront", "weight": int64(100)},
			"port": map[string]any{"targetPort": "metrics"}, "tls": map[string]any{"termination": "edge", "insecureEdgeTerminationPolicy": "Redirect"}},
		"status": map[string]any{"ingress": []any{map[string]any{"routerName": "default", "host": "shop.apps.example.com",
			"conditions": []any{cond("Admitted", "False", "HostAlreadyClaimed", "route shop already exposes shop.apps.example.com and is older")}}}}})
	orphan := obj("route.openshift.io/v1", "Route", "app-shop", "internal", map[string]any{
		"spec": map[string]any{"host": "internal.apps.example.com", "to": map[string]any{"kind": "Service", "name": "gone"}}})
	clients := openShiftClients(t, func(objs []runtime.Object) []runtime.Object {
		return append(objs, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "storefront", Namespace: "app-shop"},
			Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "web"},
				Ports: []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromString("http")}}}})
	}, claimed, orphan)
	cs := connectDeps(t, &tools.Deps{Clients: clients, Policy: policy.Default(), Now: nowFunc})

	out, isErr := call(t, cs, "diagnose_route", map[string]any{"host": "shop.apps.example.com"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"Route app-shop/shop (shop.apps.example.com/): PROBLEMS",
		"Router default does not admit the route (HostAlreadyClaimed)",
		"Route targetPort metrics matches no port of Service app-shop/storefront",
		"router default: NOT admitted (HostAlreadyClaimed)",
		"termination edge, plain HTTP: Redirect, router default certificate")

	out, isErr = call(t, cs, "diagnose_route", map[string]any{"kind": "Route", "namespace": "app-shop", "name": "internal"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, "No router has admitted or rejected the route", "Backend Service app-shop/gone does not exist", "TLS:\n  none")
}

func TestOpenShiftClusterTriage(t *testing.T) {
	cv := obj("config.openshift.io/v1", "ClusterVersion", "", "version", map[string]any{
		"spec": map[string]any{"channel": "stable-4.20"},
		"status": map[string]any{"desired": map[string]any{"version": "4.20.3"}, "conditions": []any{
			cond("Failing", "True", "ClusterOperatorDegraded", "Cluster operator ingress is degraded"),
			cond("Progressing", "True", "", "Working towards 4.20.3: 812 of 905 done (89% complete)")}}})
	ingress := obj("config.openshift.io/v1", "ClusterOperator", "", "ingress", map[string]any{"status": map[string]any{"conditions": []any{
		cond("Available", "True", "", ""), cond("Degraded", "True", "IngressDegraded", "The default IngressController has 0 of 2 ready replicas")}}})
	auth := obj("config.openshift.io/v1", "ClusterOperator", "", "authentication", map[string]any{"status": map[string]any{"conditions": []any{
		cond("Available", "False", "OAuthServerDown", "oauth-openshift has no ready endpoints")}}})
	fine := obj("config.openshift.io/v1", "ClusterOperator", "", "dns", map[string]any{"status": map[string]any{"conditions": []any{
		cond("Available", "True", "", ""), cond("Degraded", "False", "", "")}}})
	clients := openShiftClients(t, nil, cv, ingress, auth, fine)
	cs := connectDeps(t, &tools.Deps{Clients: clients, Policy: policy.Default(), Now: nowFunc})

	out, isErr := call(t, cs, "cluster_triage", nil)
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"ClusterOperator authentication: not available (OAuthServerDown): oauth-openshift has no ready endpoints",
		"ClusterOperator ingress: degraded (IngressDegraded)",
		"ClusterVersion 4.20.3: failing (ClusterOperatorDegraded)",
		"update in progress: Working towards 4.20.3",
		"OpenShift 4.20.3: 3 ClusterOperators, 2 unavailable or degraded")
	if strings.Contains(out, "ClusterOperator dns") {
		t.Errorf("healthy operator reported:\n%s", out)
	}
	out, _ = call(t, cs, "cluster_info", nil)
	mustContain(t, out, "distribution: OpenShift 4.20.3 (channel stable-4.20)")
}

func TestDeploymentConfig(t *testing.T) {
	dc := obj("apps.openshift.io/v1", "DeploymentConfig", "app-shop", "legacy", map[string]any{
		"spec": map[string]any{"replicas": int64(2), "selector": map[string]any{"app": "legacy"},
			"template": map[string]any{"metadata": map[string]any{"labels": map[string]any{"app": "legacy"}},
				"spec": map[string]any{"serviceAccountName": "legacy", "containers": []any{map[string]any{"name": "app", "image": "legacy:1",
					"securityContext": map[string]any{"runAsUser": int64(0)}}}}}},
		"status": map[string]any{"latestVersion": int64(3), "readyReplicas": int64(0), "replicas": int64(0),
			"conditions": []any{cond("Progressing", "False", "ProgressDeadlineExceeded", "replication controller \"legacy-3\" has failed progressing")}}})
	dc.SetUID("dc-uid")
	scc := `Error creating: pods "legacy-3-" is forbidden: unable to validate against any security context constraint: ` +
		`[provider "anyuid": Forbidden: not usable by user or serviceaccount, provider restricted-v2: .containers[0].runAsUser: ` +
		`Invalid value: 0: must be in the ranges: [1000680000, 1000689999], provider "privileged": Forbidden: not usable by user or serviceaccount]`
	clients := openShiftClients(t, func(objs []runtime.Object) []runtime.Object {
		rc := func(version, phase, reason string, n int32) *corev1.ReplicationController {
			return &corev1.ReplicationController{
				ObjectMeta: metav1.ObjectMeta{Name: "legacy-" + version, Namespace: "app-shop", UID: k8stypes.UID("rc-" + version),
					Annotations: map[string]string{"openshift.io/deployment-config.latest-version": version,
						"openshift.io/deployment.phase": phase, "openshift.io/deployment.status-reason": reason},
					OwnerReferences: []metav1.OwnerReference{{Kind: "DeploymentConfig", Name: "legacy", UID: "dc-uid", Controller: ptr(true)}}},
				Spec: corev1.ReplicationControllerSpec{Replicas: &n, Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "app", Image: "legacy:1"}}}}},
			}
		}
		return append(objs,
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-shop",
				Annotations: map[string]string{"openshift.io/sa.scc.uid-range": "1000680000/10000"}}},
			rc("2", "Complete", "", 0), rc("3", "Failed", "config change", 2),
			&corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "legacy-3.1", Namespace: "app-shop"},
				InvolvedObject: corev1.ObjectReference{Kind: "ReplicationController", Name: "legacy-3", Namespace: "app-shop", UID: "rc-3"},
				Type:           corev1.EventTypeWarning, Reason: "FailedCreate", Message: scc, Count: 7, LastTimestamp: metav1.NewTime(now)})
	}, dc)
	cs := connectDeps(t, &tools.Deps{Clients: clients, Policy: policy.Default(), Now: nowFunc})

	out, isErr := call(t, cs, "diagnose_workload", map[string]any{"kind": "dc", "namespace": "app-shop", "name": "legacy"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"DeploymentConfig app-shop/legacy: NOT READY (0/2 ready, 0 up-to-date, 0 available, version 3)",
		"Rollout is not progressing (ProgressDeadlineExceeded)",
		"Rollout of version 3 failed (config change): see the deployer pod with get_pod_logs name=legacy-3-deploy",
		"version 3, ReplicationController legacy-3: Failed, 0/2 ready",
		"no SecurityContextConstraint available to ServiceAccount legacy allows this pod spec",
		"restricted-v2: .containers[0].runAsUser: Invalid value: 0: must be in the ranges: [1000680000, 1000689999]",
		"namespace range 1000680000/10000",
		"deprecated since OpenShift 4.14")
	finding := out[strings.Index(out, "OpenShift rejects the pods"):]
	finding = finding[:strings.Index(finding, "\n")]
	if strings.Contains(finding, "anyuid") {
		t.Errorf("SCCs the ServiceAccount cannot use should not be listed:\n%s", out)
	}

	// The DeploymentConfig appears in the triage, found through its ReplicationController.
	out, _ = call(t, cs, "cluster_triage", map[string]any{"namespace": "app-shop"})
	mustContain(t, out, "[error] DeploymentConfig app-shop/legacy: 0 of 2 replicas available: OpenShift SecurityContextConstraints reject the pods (restricted-v2: .containers[0].runAsUser: Invalid value: 0: must be in the ranges: [1000680000, 1000689999])",
		"diagnose_workload kind=DeploymentConfig name=legacy namespace=app-shop")
}

func TestInternalRegistryImage(t *testing.T) {
	is := obj("image.openshift.io/v1", "ImageStream", "app-shop", "web", map[string]any{
		"status": map[string]any{"tags": []any{map[string]any{"tag": "v1"}}}})
	clients := openShiftClients(t, func(objs []runtime.Object) []runtime.Object {
		for _, o := range objs {
			if p, ok := o.(*corev1.Pod); ok && p.Name == "web-1" {
				img := "image-registry.openshift-image-registry.svc:5000/app-shop/web:v2"
				p.Spec.Containers[0].Image = img
				p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "web", Image: img,
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "manifest unknown"}}}}
			}
		}
		return objs
	}, is)
	cs := connectDeps(t, &tools.Deps{Clients: clients, Policy: policy.Default(), Now: nowFunc})
	out, isErr := call(t, cs, "diagnose_workload", map[string]any{"kind": "Pod", "namespace": "app-shop", "name": "web-1"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, "ImageStream app-shop/web has no tag v2 yet: its Build has not pushed it")
}

func TestTriageFallsBackToProjects(t *testing.T) {
	project := func(name string) *unstructured.Unstructured {
		return obj("project.openshift.io/v1", "Project", "", name, map[string]any{})
	}
	clients := openShiftClients(t, nil, project("app-shop"), project("team-b"))
	typed := clients.Typed.(*fake.Clientset)
	typed.PrependReactor("list", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() == "" {
			return true, nil, forbidden("pods")
		}
		return false, nil, nil
	})
	typed.PrependReactor("list", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, forbidden("namespaces")
	})
	cs := connectDeps(t, &tools.Deps{Clients: clients, Policy: policy.Default(), Now: nowFunc})
	out, isErr := call(t, cs, "cluster_triage", nil)
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, "projects app-shop, team-b", "Deployment app-shop/web")
}

func forbidden(resource string) error {
	return apierrors.NewForbidden(schema.GroupResource{Resource: resource}, "", errors.New("RBAC: access denied"))
}

func TestRouteHostNamespaceAndBackendPermissions(t *testing.T) {
	for _, tc := range []struct {
		verb, resource string
	}{
		{"get", "services"},
		{"list", "pods"},
		{"list", "endpointslices"},
	} {
		t.Run(tc.resource, func(t *testing.T) {
			route := obj("route.openshift.io/v1", "Route", "app-shop", "public", map[string]any{
				"spec": map[string]any{"host": "shop.example.org", "to": map[string]any{"name": "storefront"}},
				"status": map[string]any{"ingress": []any{map[string]any{"routerName": "default",
					"conditions": []any{cond("Admitted", "True", "", "")}}}},
			})
			clients := openShiftClients(t, func(objs []runtime.Object) []runtime.Object {
				svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "storefront", Namespace: "app-shop"}}
				if tc.resource == "pods" {
					svc.Spec.Selector = map[string]string{"app": "web"}
				}
				return append(objs, svc)
			}, route)
			clients.Dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("list", "routes", func(a k8stesting.Action) (bool, runtime.Object, error) {
				if a.GetNamespace() != "app-shop" {
					return true, nil, forbidden("routes")
				}
				return false, nil, nil
			})
			clients.Typed.(*fake.Clientset).PrependReactor(tc.verb, tc.resource, func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, forbidden(tc.resource)
			})
			cs := connectDeps(t, &tools.Deps{Clients: clients, Policy: policy.Default(), Now: nowFunc})
			out, isErr := call(t, cs, "diagnose_route", map[string]any{"namespace": "app-shop", "host": "shop.example.org"})
			if isErr {
				t.Fatal(out)
			}
			mustContain(t, out, "Route app-shop/public (shop.example.org/): PROBLEMS", "[error]", "Service app-shop/storefront")
		})
	}
}
