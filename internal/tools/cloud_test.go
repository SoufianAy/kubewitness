package tools_test

import (
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/tools"
)

func cloudNode(name string, labels map[string]string, ready bool) *corev1.Node {
	status := corev1.ConditionTrue
	if !ready {
		status = corev1.ConditionFalse
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec:       corev1.NodeSpec{ProviderID: "aws:///eu-central-1a/i-0" + name},
		Status: corev1.NodeStatus{
			NodeInfo: corev1.NodeSystemInfo{KubeletVersion: "v1.33.4-eks-a737599"},
			Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("4Gi"),
				corev1.ResourcePods: resource.MustParse("29")},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}},
		},
	}
}

func TestCloudNodePools(t *testing.T) {
	cs := connectWith(t, policy.Default(), func(objs []runtime.Object) []runtime.Object {
		return append(objs,
			cloudNode("a", map[string]string{"eks.amazonaws.com/nodegroup": "general", "eks.amazonaws.com/capacityType": "ON_DEMAND",
				"node.kubernetes.io/instance-type": "m6i.large", "topology.kubernetes.io/zone": "eu-central-1a"}, true),
			cloudNode("b", map[string]string{"eks.amazonaws.com/nodegroup": "general", "eks.amazonaws.com/capacityType": "ON_DEMAND",
				"node.kubernetes.io/instance-type": "m6i.large", "topology.kubernetes.io/zone": "eu-central-1b"}, false),
			cloudNode("c", map[string]string{"karpenter.sh/nodepool": "batch", "karpenter.sh/capacity-type": "spot",
				"node.kubernetes.io/instance-type": "c7g.xlarge", "topology.kubernetes.io/zone": "eu-central-1c"}, true),
		)
	})
	out, isErr := call(t, cs, "node_capacity", nil)
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, "Node pools:",
		"EKS node group general: 2 nodes, 1 Ready, m6i.large, zones eu-central-1a, eu-central-1b, on-demand",
		"Karpenter NodePool batch: 1 nodes, 1 Ready, c7g.xlarge, zones eu-central-1c, spot")
	out, _ = call(t, cs, "cluster_info", nil)
	mustContain(t, out, "provider: Amazon EKS (2 node pools)")
}

func TestCloudScaling(t *testing.T) {
	status := `time: 2026-12-20 10:00:00
autoscalerStatus: Running
clusterWide:
  health:
    status: Healthy
nodeGroups:
- name: eks-general-1a
  health:
    status: Healthy
  scaleUp:
    status: Backoff
    backoffInfo:
      errorCode: OutOfResource
      errorMessage: "InsufficientInstanceCapacity: We currently do not have sufficient m6i.large capacity in eu-central-1a"
- name: eks-general-1b
  health:
    status: Healthy
  scaleUp:
    status: NoActivity
`
	clients := newTestClients(t, func(objs []runtime.Object) []runtime.Object {
		return append(objs, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cluster-autoscaler-status", Namespace: "kube-system"},
			Data: map[string]string{"status": status}})
	})
	gv := schema.GroupVersion{Group: "karpenter.sh", Version: "v1"}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}, gv})
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Node"}, meta.RESTScopeRoot)
	mapper.AddSpecific(gv.WithKind("NodePool"), gv.WithResource("nodepools"), gv.WithResource("nodepool"), meta.RESTScopeRoot)
	mapper.AddSpecific(gv.WithKind("NodeClaim"), gv.WithResource("nodeclaims"), gv.WithResource("nodeclaim"), meta.RESTScopeRoot)
	full := obj("karpenter.sh/v1", "NodePool", "", "batch", map[string]any{
		"spec":   map[string]any{"limits": map[string]any{"cpu": "100"}},
		"status": map[string]any{"resources": map[string]any{"cpu": "100", "memory": "200Gi"}, "conditions": []any{cond("Ready", "True", "", "")}}})
	broken := obj("karpenter.sh/v1", "NodePool", "", "gpu", map[string]any{
		"status": map[string]any{"conditions": []any{cond("Ready", "False", "NodeClassNotReady", "EC2NodeClass gpu not found")}}})
	claim := obj("karpenter.sh/v1", "NodeClaim", "", "batch-x7k2p", map[string]any{
		"status": map[string]any{"conditions": []any{cond("Launched", "False", "InsufficientCapacityError",
			"all requested instance types were unavailable during launch")}}})
	claim.SetLabels(map[string]string{"karpenter.sh/nodepool": "batch"})
	claim.SetCreationTimestamp(metav1.NewTime(now.Add(-20 * 60e9)))
	young := obj("karpenter.sh/v1", "NodeClaim", "", "batch-new", map[string]any{})
	young.SetCreationTimestamp(metav1.NewTime(now))
	clients.Dynamic = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		gv.WithResource("nodepools"): "NodePoolList", gv.WithResource("nodeclaims"): "NodeClaimList"}, full, broken, claim, young)
	clients.Mapper = mapper

	cs := connectDeps(t, &tools.Deps{Clients: clients, Policy: policy.Default(), Now: nowFunc})
	out, isErr := call(t, cs, "cluster_triage", nil)
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"Karpenter NodePool gpu: not ready (NodeClassNotReady): EC2NodeClass gpu not found",
		"Karpenter NodePool batch: reached its cpu limit (100 of 100): Karpenter launches no more nodes for it",
		"Karpenter NodeClaim batch-x7k2p: not launched after 20m (InsufficientCapacityError, NodePool batch)",
		"cluster-autoscaler: node group eks-general-1a is in scale-up backoff (OutOfResource): InsufficientInstanceCapacity")
	for _, bad := range []string{"batch-new", "eks-general-1b"} {
		if strings.Contains(out, bad) {
			t.Errorf("%s should not be reported:\n%s", bad, out)
		}
	}
}

func TestCloudWorkloadChecks(t *testing.T) {
	two := int32(1)
	pod := func(name string, env []corev1.EnvVar, labels map[string]string, node string) *corev1.Pod {
		l := map[string]string{"app": "api"}
		for k, v := range labels {
			l[k] = v
		}
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "cloud", Labels: l,
				OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "api-1", UID: "rs-api", Controller: ptr(true)}}},
			Spec: corev1.PodSpec{ServiceAccountName: "api", NodeName: node, Containers: []corev1.Container{{Name: "app", Image: "api:1", Env: env}}},
		}
		if node == "" {
			p.Status = corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled,
				Status: corev1.ConditionFalse, Reason: "Unschedulable",
				Message: "0/3 nodes are available: 1 node(s) had volume node affinity conflict, 2 node(s) didn't match Pod's node affinity/selector."}}}
		} else {
			p.Status = corev1.PodStatus{Phase: corev1.PodPending}
		}
		return p
	}
	event := func(name, pod, reason, msg, source string) *corev1.Event {
		return &corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "cloud"},
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: pod, Namespace: "cloud"},
			Type:           corev1.EventTypeWarning, Reason: reason, Message: msg, Source: corev1.EventSource{Component: source},
			LastTimestamp: metav1.NewTime(now)}
	}
	cs := connectWith(t, policy.Default(), func(objs []runtime.Object) []runtime.Object {
		return append(objs,
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "cloud", UID: "dep-api"},
				Spec: appsv1.DeploymentSpec{Replicas: &two, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
					Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "api"}},
						Spec: corev1.PodSpec{ServiceAccountName: "api", Containers: []corev1.Container{{Name: "app", Image: "api:1"}}}}}},
			&appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "api-1", Namespace: "cloud", UID: "rs-api",
				Labels:          map[string]string{"app": "api"},
				OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "api", UID: "dep-api", Controller: ptr(true)}}},
				Spec: appsv1.ReplicaSetSpec{Replicas: &two, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}}}},
			&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "cloud", Annotations: map[string]string{
				"eks.amazonaws.com/role-arn":        "arn:aws:iam::123456789012:role/api",
				"azure.workload.identity/client-id": "00000000-0000-0000-0000-000000000001"}}},
			pod("api-1-pending", nil, nil, ""),
			pod("api-1-old", []corev1.EnvVar{{Name: "AWS_ROLE_ARN", Value: "arn:aws:iam::123456789012:role/api"}}, nil, "node-1"),
			event("e1", "api-1-pending", "NotTriggerScaleUp", "pod didn't trigger scale-up: 2 max node group size reached, 1 node(s) had volume node affinity conflict", "cluster-autoscaler"),
			event("e2", "api-1-old", "FailedAttachVolume", `AttachVolume.Attach failed for volume "pvc-1" : rpc error: code = Internal desc = Could not attach volume "vol-0abc" to node "i-0b": UnauthorizedOperation: You are not authorized to perform this operation`, "attachdetach-controller"),
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "public", Namespace: "cloud", CreationTimestamp: metav1.NewTime(now.Add(-30 * 60e9)),
				Annotations: map[string]string{"service.beta.kubernetes.io/aws-load-balancer-scheme": "internet-facing"}},
				Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, LoadBalancerClass: ptr("service.k8s.aws/nlb"),
					Selector: map[string]string{"app": "api"}, Ports: []corev1.ServicePort{{Port: 443}}}},
		)
	})
	out, isErr := call(t, cs, "diagnose_workload", map[string]any{"kind": "Deployment", "namespace": "cloud", "name": "api"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"zonal disks (EBS, Azure Disk, Persistent Disk) cannot move",
		"cluster-autoscaler will not add a node: pod didn't trigger scale-up: 2 max node group size reached",
		"Volume of pod api-1-old cannot be attached or mounted: the CSI driver's cloud identity may not attach the disk",
		"cloud identity: AWS IAM role (IRSA) arn:aws:iam::123456789012:role/api",
		"not every pod got AWS_ROLE_ARN",
		"lacks the label azure.workload.identity/use: \"true\"")

	out, isErr = call(t, cs, "diagnose_service", map[string]any{"namespace": "cloud", "name": "public"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, "load balancer (service.k8s.aws/nlb): no address, aws-load-balancer-scheme=internet-facing",
		"LoadBalancer Service has no address after 30m")
}
