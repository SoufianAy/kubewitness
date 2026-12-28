package tools_test

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/SoufianAy/kubewitness/internal/policy"
)

func placementArgs(name string) map[string]any {
	return map[string]any{"kind": "pod", "name": name, "namespace": "app-shop"}
}

func TestPlacementInBothTools(t *testing.T) {
	cs := connect(t, policy.Default(), nil)
	for _, tool := range []string{"diagnose_workload", "investigate"} {
		out, failed := call(t, cs, tool, placementArgs("reports-1"))
		if failed {
			t.Fatal(out)
		}
		mustContain(t, out, "Pod placement (estimate)", "reports-1: 0 candidate nodes out of 1",
			"insufficient cpu on 1 node: node-1 (3500m free, need 64)", "untolerated taint on 1 node: node-1 (dedicated:NoSchedule)",
			"assessed independently", "preemption")
	}
}

func placementPod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "app-shop"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodPending},
	}
}

func placementNode(name string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"pool": "jobs", "generation": "3"}},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("8Gi"),
				corev1.ResourcePods: resource.MustParse("2"), "example.com/gpu": resource.MustParse("1"),
			},
		},
	}
}

func TestPlacementEffectiveRequests(t *testing.T) {
	pod := placementPod()
	pod.Spec.InitContainers = []corev1.Container{
		{Name: "sidecar", RestartPolicy: ptr(corev1.ContainerRestartPolicyAlways), Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")}}},
		{Name: "bootstrap", Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3")}}},
	}
	pod.Spec.Containers[0].Resources.Requests = corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("256Mi"), "example.com/gpu": resource.MustParse("1"),
	}
	pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: "helper", Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")}}})
	pod.Spec.Resources = &corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("7Gi")}}
	pod.Spec.Overhead = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("1Gi")}

	busy := placementNode("busy")
	busy.Status.Allocatable[corev1.ResourcePods] = resource.MustParse("1")
	resident := placementPod()
	resident.Name, resident.Namespace, resident.Spec.NodeName = "private-workload", "other", busy.Name
	resident.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")}
	// Bound pending pods already use a slot. Completed pods no longer do.
	done := resident.DeepCopy()
	done.Name, done.Spec.NodeName, done.Status.Phase = "finished", "fits", corev1.PodSucceeded
	cs := connectWith(t, policy.Default(), func(objs []runtime.Object) []runtime.Object {
		return append(objs, pod, busy, resident, done, placementNode("fits"))
	})
	out, failed := call(t, cs, "diagnose_workload", placementArgs("worker"))
	if failed || strings.Contains(out, resident.Name) {
		t.Fatal(out)
	}
	mustContain(t, out, "worker: 1 candidate node out of 3 (requests cpu 3750m, memory 8Gi): fits",
		"insufficient cpu on 2 nodes: busy (3500m free, need 3750m)", "insufficient memory on 1 node: node-1",
		"insufficient example.com/gpu on 1 node: node-1", "insufficient pods on 1 node: busy (0 free, need 1)")
}

func TestPlacementHardConstraints(t *testing.T) {
	pod := placementPod()
	pod.Spec.NodeSelector = map[string]string{"pool": "jobs"}
	pod.Spec.Tolerations = []corev1.Toleration{{Key: "batch", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}}
	pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
			{}, // An empty term must never match.
			{MatchExpressions: []corev1.NodeSelectorRequirement{
				{Key: "generation", Operator: corev1.NodeSelectorOpGt, Values: []string{"2"}},
				{Key: "reserved", Operator: corev1.NodeSelectorOpDoesNotExist},
			}, MatchFields: []corev1.NodeSelectorRequirement{
				{Key: "metadata.name", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"excluded"}},
			}},
			{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"override"}}}},
		}},
	}}
	fits := placementNode("fits")
	fits.Spec.Taints = []corev1.Taint{{Key: "batch", Effect: corev1.TaintEffectNoSchedule}, {Key: "soft", Effect: corev1.TaintEffectPreferNoSchedule}}
	tainted := placementNode("tainted")
	tainted.Spec.Taints = []corev1.Taint{{Key: "batch", Effect: corev1.TaintEffectNoExecute}}
	cordoned := placementNode("cordoned")
	cordoned.Spec.Unschedulable = true
	unknown := placementNode("unknown")
	unknown.Status.Conditions[0].Status = corev1.ConditionUnknown
	old := placementNode("old")
	old.Labels["generation"] = "2"
	override := placementNode("override")
	delete(override.Labels, "generation")
	reserved := placementNode("reserved")
	reserved.Labels["reserved"] = ""
	cs := connectWith(t, policy.Default(), func(objs []runtime.Object) []runtime.Object {
		return append(objs, pod, fits, tainted, cordoned, unknown, old, override, reserved, placementNode("excluded"))
	})
	out, failed := call(t, cs, "diagnose_workload", placementArgs("worker"))
	if failed {
		t.Fatal(out)
	}
	mustContain(t, out, "worker: 2 candidate nodes out of 9", ": fits, override", "cordoned on 1 node: cordoned",
		"not Ready on 1 node: unknown", "nodeSelector mismatch on 1 node: node-1", "tainted (batch:NoExecute)",
		"required node affinity mismatch on 4 nodes: excluded, node-1 and 2 more")
}

func TestPlacementCoverage(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		lists      int
	}{
		{"scoped", "namespace scope prevents counting requests", 0},
		{"assigned", "worker", 0},
		{"gated", "Scheduling gates", 0},
		{"terminating", "worker", 0},
		{"nodes forbidden", "list nodes: forbidden by RBAC", 1},
		{"pods forbidden", "list pods across all namespaces: forbidden by RBAC", 2},
		{"nodes partial", "incomplete node list (limit 200)", 1},
		{"pods partial", "incomplete pod list (limit 2000)", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pol := policy.Default()
			pod := placementPod()
			switch tc.name {
			case "scoped":
				pol.Namespaces = []string{"app-shop"}
			case "assigned":
				pod.Spec.NodeName = "node-1"
			case "gated":
				pod.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "example.com/ready"}}
			case "terminating":
				pod.DeletionTimestamp = ptr(metav1.NewTime(now))
			}
			clients := newTestClients(t, func(objs []runtime.Object) []runtime.Object { return append(objs, pod) })
			typed := clients.Typed.(*fake.Clientset)
			typed.PrependReactor("list", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
				name := a.GetResource().Resource
				if a.GetNamespace() != "" || !strings.HasPrefix(tc.name, name+" ") {
					return false, nil, nil
				}
				if strings.HasSuffix(tc.name, "forbidden") {
					return true, nil, forbidden(name)
				}
				meta := metav1.ListMeta{Continue: "next"}
				if name == "nodes" {
					return true, &corev1.NodeList{ListMeta: meta}, nil
				}
				return true, &corev1.PodList{ListMeta: meta}, nil
			})
			cs := connectClients(t, pol, nil, clients, nil)
			out, failed := call(t, cs, "diagnose_workload", placementArgs("worker"))
			if failed || strings.Contains(out, "candidate node") {
				t.Fatal(out)
			}
			mustContain(t, out, tc.want)
			lists := 0
			for _, action := range typed.Actions() {
				if action.GetNamespace() == "" && (action.Matches("list", "pods") || action.Matches("list", "nodes")) {
					lists++
					if action.(k8stesting.ListActionImpl).GetListOptions().Limit <= 0 {
						t.Errorf("unbounded %v list", action.GetResource())
					}
				}
			}
			if lists != tc.lists {
				t.Fatalf("got %d cluster-wide lists, want %d", lists, tc.lists)
			}
		})
	}
}

func TestPlacementPendingReplicaLimit(t *testing.T) {
	clients := newTestClients(t, func(objs []runtime.Object) []runtime.Object {
		for _, name := range []string{"web-2", "web-3", "web-4", "web-5", "web-6"} {
			p := placementPod()
			p.Name = name
			p.Labels = map[string]string{"app": "web"}
			p.OwnerReferences = crashingPod().OwnerReferences
			objs = append(objs, p)
		}
		return objs
	})
	cs := connectClients(t, policy.Default(), nil, clients, nil)
	out, failed := call(t, cs, "diagnose_workload", map[string]any{"kind": "deploy", "namespace": "app-shop", "name": "web"})
	if failed || strings.Count(out, "0 candidate nodes out of 1") != 3 {
		t.Fatal(out)
	}
	mustContain(t, out, "No candidate node in the placement estimate", "2 more pending pods not assessed")
	lists := 0
	for _, action := range clients.Typed.(*fake.Clientset).Actions() {
		if action.GetNamespace() == "" && action.Matches("list", "pods") {
			lists++
		}
	}
	if lists != 1 {
		t.Fatalf("got %d cluster-wide pod lists, want one shared snapshot", lists)
	}
}
