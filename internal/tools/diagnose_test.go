package tools_test

import (
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/SoufianAy/kubewitness/internal/policy"
)

func ptr[T any](v T) *T { return &v }

// workloadObjects builds a Deployment that owns the crash-looping pod web-1,
// a Service in front of it, a PVC with a missing StorageClass and a node.
func workloadObjects() []runtime.Object {
	labels := map[string]string{"app": "web"}
	template := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: labels},
		Spec:       crashingPod().Spec,
	}
	template.Spec.NodeName = ""
	return []runtime.Object{
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "app-shop", UID: "deploy-uid"},
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr(int32(1)),
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: template,
			},
			Status: appsv1.DeploymentStatus{UpdatedReplicas: 1, Conditions: []appsv1.DeploymentCondition{{
				Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded",
				Message: `ReplicaSet "web-abc" has timed out progressing.`,
			}}},
		},
		&appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "web-abc", Namespace: "app-shop", UID: "rs-uid", Labels: labels,
				Annotations:     map[string]string{"deployment.kubernetes.io/revision": "2"},
				OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "web", UID: "deploy-uid", Controller: ptr(true)}},
			},
			Spec: appsv1.ReplicaSetSpec{Replicas: ptr(int32(1)), Template: template},
		},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "app-shop"}},
		&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "app-shop"},
			Spec: corev1.ServiceSpec{
				Type: corev1.ServiceTypeClusterIP, Selector: labels,
				Ports: []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromString("http")}},
			},
		},
		&discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{Name: "web-x1", Namespace: "app-shop", Labels: map[string]string{discoveryv1.LabelServiceName: "web"}},
			Endpoints: []discoveryv1.Endpoint{{
				Addresses:  []string{"10.0.0.7"},
				Conditions: discoveryv1.EndpointConditions{Ready: ptr(false)},
				TargetRef:  &corev1.ObjectReference{Kind: "Pod", Name: "web-1"},
			}},
		},
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "reports-data", Namespace: "app-shop"},
			Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: ptr("fast-ssd")},
			Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimPending},
		},
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "standard"}, Provisioner: "rancher.io/local-path"},
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
			Spec:       corev1.NodeSpec{Taints: []corev1.Taint{{Key: "dedicated", Value: "db", Effect: corev1.TaintEffectNoSchedule}}},
			Status: corev1.NodeStatus{
				Allocatable: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("8Gi"), corev1.ResourcePods: resource.MustParse("110"),
				},
				Conditions: []corev1.NodeCondition{
					{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
					{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionTrue, Reason: "KubeletHasInsufficientMemory", Message: "memory is low"},
				},
			},
		},
	}
}

// fakeAuthorizer answers access reviews like an RBAC setup that grants
// reading everything except pod logs and metrics, and (wrongly) Secrets.
func fakeAuthorizer(c *fake.Clientset) {
	c.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		review := a.(k8stesting.CreateAction).GetObject().(*authzv1.SelfSubjectAccessReview)
		attrs := review.Spec.ResourceAttributes
		review.Status.Allowed = attrs.Subresource != "log" && attrs.Group != "metrics.k8s.io"
		return true, review, nil
	})
	c.PrependReactor("create", "selfsubjectrulesreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		review := a.(k8stesting.CreateAction).GetObject().(*authzv1.SelfSubjectRulesReview)
		review.Status.ResourceRules = []authzv1.ResourceRule{
			{Verbs: []string{"list", "get", "watch"}, APIGroups: []string{""}, Resources: []string{"pods", "secrets"}},
			{Verbs: []string{"get", "list", "watch"}, APIGroups: []string{"apps"}, Resources: []string{"deployments"}},
		}
		return true, review, nil
	})
}

func mustContain(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestDiagnoseWorkloadDeployment(t *testing.T) {
	cs := connect(t, policy.Default(), nil)
	out, isErr := call(t, cs, "diagnose_workload", map[string]any{"kind": "deploy", "name": "web", "namespace": "app-shop"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"Deployment app-shop/web: NOT READY",
		"[error] Rollout is stuck",
		"[error] Container web is crash-looping: the last run exited with code 137 (OOMKilled)",
		"(pod web-1)",
		"[error] ConfigMap web-config does not exist",
		"[warning] Container web sets DB_PASSWORD as a literal value",
		"[error] Service web has no ready endpoints",
		`targets the named port "http"`,
		"[warning] Node node-1 reports MemoryPressure",
		"revision 2 (current), ReplicaSet web-abc",
		"ServiceAccount default: exists",
		"Back-off restarting failed container web",
	)
	if strings.Contains(out, "hunter2") {
		t.Errorf("literal credential leaked:\n%s", out)
	}
	// Errors are listed before warnings.
	if strings.Index(out, "[warning]") < strings.Index(out, "[error]") {
		t.Errorf("findings not ordered by severity:\n%s", out)
	}
}

// Between two crashes a crash-looping container runs for a moment; it must
// still be reported as crash-looping.
func TestDiagnoseCrashLoopWhileRunning(t *testing.T) {
	cs := connectWith(t, policy.Default(), func(objs []runtime.Object) []runtime.Object {
		pod := crashingPod()
		pod.Name = "flapping-1"
		pod.OwnerReferences = nil
		pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(now.Add(-2 * time.Second))}}
		pod.Status.ContainerStatuses[0].LastTerminationState.Terminated.ExitCode = 1
		pod.Status.ContainerStatuses[0].LastTerminationState.Terminated.Reason = "Error"
		return append(objs, pod)
	})
	out, isErr := call(t, cs, "diagnose_workload", map[string]any{"kind": "pod", "name": "flapping-1", "namespace": "app-shop"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, "[error] Container web is crash-looping: the last run exited with code 1 (Error)")
	if strings.Contains(out, "restarted before") {
		t.Errorf("crash loop reported as history:\n%s", out)
	}
}

func TestDiagnoseWorkloadPendingPod(t *testing.T) {
	cs := connect(t, policy.Default(), nil)
	out, isErr := call(t, cs, "diagnose_workload", map[string]any{"kind": "Pod", "name": "reports-1", "namespace": "app-shop"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"Pod app-shop/reports-1: NOT READY",
		"Pod cannot be scheduled (Unschedulable): 0/1 nodes are available: 1 Insufficient cpu.",
		"The pod requests cpu 64",
		`StorageClass "fast-ssd" does not exist (available: standard)`,
	)
}

func TestDiagnoseWorkloadErrors(t *testing.T) {
	cs := connect(t, policy.Default(), nil)
	if out, isErr := call(t, cs, "diagnose_workload", map[string]any{"kind": "Ingress", "name": "x", "namespace": "app-shop"}); !isErr || !strings.Contains(out, "unsupported kind") {
		t.Errorf("want unsupported kind error, got %v: %s", isErr, out)
	}
	if out, isErr := call(t, cs, "diagnose_workload", map[string]any{"kind": "deploy", "name": "missing", "namespace": "app-shop"}); !isErr {
		t.Errorf("want not found error: %s", out)
	}

	pol := policy.Default()
	pol.Namespaces = []string{"app-*"}
	scoped := connect(t, pol, nil)
	if out, isErr := call(t, scoped, "diagnose_workload", map[string]any{"kind": "deploy", "name": "coredns", "namespace": "kube-system"}); !isErr {
		t.Errorf("kube-system should be out of scope: %s", out)
	}
}

func TestDiagnoseService(t *testing.T) {
	cs := connect(t, policy.Default(), nil)
	out, isErr := call(t, cs, "diagnose_service", map[string]any{"name": "web", "namespace": "app-shop"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"Service app-shop/web: NO READY BACKENDS",
		"1 pods match the selector but none is ready (owned by ReplicaSet web-abc)",
		"0 ready endpoints",
		"1 not ready (web-1)",
	)

	out, isErr = call(t, cs, "diagnose_service", map[string]any{"name": "db.app-shop.svc.cluster.local:5432", "namespace": "app-shop"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, "Service app-shop/db: NOT FOUND", "Existing Services: web")
}

func TestNodeCapacity(t *testing.T) {
	cs := connect(t, policy.Default(), nil)
	out, isErr := call(t, cs, "node_capacity", nil)
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"node-1",
		"500m/4 (12%)", // requests of web-1
		"3.5",          // free CPU
		"256Mi/8.0Gi",
		"1/110",
		"1.5 (37%)", // usage from metrics
		"taint dedicated=db:NoSchedule",
		"MemoryPressure",
		"app-shop/reports-1 requests cpu 64",
	)

	pol := policy.Default()
	pol.Namespaces = []string{"app-*"}
	out, isErr = call(t, connect(t, pol, nil), "node_capacity", nil)
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, "kubewitness is scoped to namespaces")
}

func TestCheckAccess(t *testing.T) {
	cs := connect(t, policy.Default(), nil)
	out, isErr := call(t, cs, "check_access", map[string]any{"namespace": "app-shop"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"checked in namespace app-shop",
		"yes list pods",
		"no  read pod logs",
		"no  read node metrics",
		"Missing permissions make objects look absent",
		"RBAC lets this identity read Secrets",
		"get, list, watch: pods, secrets, apps/deployments",
	)
}

func TestListResourcesCountsContainersOfPendingPods(t *testing.T) {
	cs := connect(t, policy.Default(), nil)
	out, isErr := call(t, cs, "list_resources", map[string]any{"resource": "pods", "namespace": "app-shop"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, "Pending, ready 0/1")
}

func TestRolloutHistoryDeployment(t *testing.T) {
	cs := connectWith(t, policy.Default(), func(objs []runtime.Object) []runtime.Object {
		var cur *appsv1.ReplicaSet
		for _, o := range objs {
			if rs, ok := o.(*appsv1.ReplicaSet); ok {
				cur = rs
			}
		}
		old := cur.DeepCopy()
		old.Name, old.UID = "web-old", "rs-old-uid"
		old.Annotations = map[string]string{"deployment.kubernetes.io/revision": "1", "kubernetes.io/change-cause": "initial deploy"}
		c := &old.Spec.Template.Spec.Containers[0]
		c.Image = "shop/web:1.9"
		c.Env = []corev1.EnvVar{{Name: "DB_PASSWORD", Value: "older-secret-value"}, {Name: "FEATURE_X", Value: "on"}}
		c.Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")}
		return append(objs, old)
	})
	out, isErr := call(t, cs, "get_rollout_history", map[string]any{"kind": "deploy", "name": "web", "namespace": "app-shop"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"Deployment app-shop/web: 2 revisions",
		"revision 2 (current), ReplicaSet web-abc",
		"changes since revision 1:",
		"container web: image shop/web:1.9 -> shop/web:2.0",
		"container web: env added LOG_LEVEL",
		"container web: env removed FEATURE_X",
		"container web: env changed DB_PASSWORD",
		"container web: resources requests cpu=500m,memory=256Mi limits memory=128Mi -> requests cpu=500m,memory=256Mi limits none",
		"revision 1, ReplicaSet web-old",
		"change cause: initial deploy",
	)
	comparison, isErr := call(t, cs, "get_rollout_history", map[string]any{
		"kind": "deploy", "name": "web", "namespace": "app-shop", "baselineRevision": 1,
	})
	if isErr {
		t.Fatal(comparison)
	}
	mustContain(t, comparison, "operator-selected baseline", "image shop/web:1.9 -> shop/web:2.0", "no metrics backend configured")

	for _, leak := range []string{"hunter2", "older-secret-value"} {
		if strings.Contains(out, leak) {
			t.Errorf("env value %q leaked:\n%s", leak, out)
		}
	}
}

func TestRolloutHistoryStatefulSet(t *testing.T) {
	tpl := func(image string) []byte {
		return []byte(`{"spec":{"template":{"spec":{"containers":[{"name":"db","image":"` + image + `"}]}}}}`)
	}
	cs := connectWith(t, policy.Default(), func(objs []runtime.Object) []runtime.Object {
		labels := map[string]string{"app": "db"}
		owner := []metav1.OwnerReference{{Kind: "StatefulSet", Name: "db", UID: "sts-uid", Controller: ptr(true)}}
		return append(objs,
			&appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "app-shop", UID: "sts-uid"},
				Spec:       appsv1.StatefulSetSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}},
			},
			&appsv1.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "db-1", Namespace: "app-shop", Labels: labels, OwnerReferences: owner},
				Revision: 1, Data: runtime.RawExtension{Raw: tpl("postgres:17")}},
			&appsv1.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "db-2", Namespace: "app-shop", Labels: labels, OwnerReferences: owner},
				Revision: 2, Data: runtime.RawExtension{Raw: tpl("postgres:18")}},
		)
	})
	out, isErr := call(t, cs, "get_rollout_history", map[string]any{"kind": "sts", "name": "db", "namespace": "app-shop"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, "StatefulSet app-shop/db: 2 revisions", "revision 2 (current), ControllerRevision db-2", "container db: image postgres:17 -> postgres:18")

	if out, isErr := call(t, cs, "get_rollout_history", map[string]any{"kind": "job", "name": "x", "namespace": "app-shop"}); !isErr {
		t.Errorf("jobs have no rollout history: %s", out)
	}
}

func TestClusterTriage(t *testing.T) {
	cs := connect(t, policy.Default(), nil)
	out, isErr := call(t, cs, "cluster_triage", nil)
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"Cluster triage (all namespaces):",
		"Nodes: 1, 1 Ready",
		"- [error] Deployment app-shop/web (1 of 1 pods): Container web",
		"next: diagnose_workload kind=Deployment name=web namespace=app-shop",
		"Pod cannot be scheduled",
		"- [warning] Node node-1: reports MemoryPressure",
		"- [warning] PersistentVolumeClaim app-shop/",
	)
	if strings.Contains(out, "hunter2") {
		t.Errorf("credential leaked:\n%s", out)
	}

	scoped := connectWith(t, policy.Policy{Namespaces: []string{"app-*"}, MaxOutputBytes: 64 << 10, MaxLogLines: 100},
		func(objs []runtime.Object) []runtime.Object {
			for _, ns := range []string{"app-shop", "kube-system"} {
				objs = append(objs, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
			}
			return objs
		})
	out, isErr = call(t, scoped, "cluster_triage", nil)
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, "Cluster triage (namespaces app-shop):")
	if strings.Contains(out, "Node node-1") {
		t.Errorf("scoped triage must not report nodes:\n%s", out)
	}
	if out, isErr := call(t, scoped, "cluster_triage", map[string]any{"namespace": "kube-system"}); !isErr {
		t.Errorf("out-of-scope namespace accepted: %s", out)
	}
}

func TestReadyContainerWithPreviousFailures(t *testing.T) {
	for _, reason := range []string{"Unknown", "Error", "OOMKilled"} {
		t.Run(reason, func(t *testing.T) {
			p := crashingPod()
			p.Name = "recovered"
			p.OwnerReferences = nil
			p.Spec.Containers[0].Env = nil
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			c := &p.Status.ContainerStatuses[0]
			c.Ready = true
			c.State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(now.Add(-9 * time.Minute))}}
			last := c.LastTerminationState.Terminated
			last.ExitCode, last.Reason, last.FinishedAt = 255, reason, metav1.NewTime(now.Add(-10*time.Minute))
			cs := connectWith(t, policy.Default(), func(objs []runtime.Object) []runtime.Object { return append(objs, p) })
			args := map[string]any{"kind": "pod", "name": p.Name, "namespace": p.Namespace}
			out, failed := call(t, cs, "diagnose_workload", args)
			if failed || strings.Contains(out, "crash-looping") {
				t.Fatal(out)
			}
			mustContain(t, out, "last exit code 255 ("+reason+")")
			if reason == "OOMKilled" {
				mustContain(t, out, "[warning] Container web was OOMKilled")
			}
			out, failed = call(t, cs, "investigate", args)
			if failed || strings.Contains(out, "crash-looping") {
				t.Fatal(out)
			}
			mustContain(t, out, "T11:50:00Z exit    Pod recovered container web: previous exit 255 ("+reason)
			args["since"] = "5m"
			if out, failed = call(t, cs, "investigate", args); failed || strings.Contains(out, "previous exit 255") {
				t.Fatal(out)
			}
		})
	}
}
