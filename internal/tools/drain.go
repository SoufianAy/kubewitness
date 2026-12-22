package tools

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
)

func (d *Deps) drainEvidence(ctx context.Context, in nodeCapacityIn) (*report, error) {
	if in.Name == "" {
		return nil, fmt.Errorf("a node name is required for drain diagnosis")
	}
	if err := d.Policy.CheckNamespace(in.Namespace); err != nil {
		return nil, err
	}
	core := d.Clients.Typed.CoreV1()
	node, err := core.Nodes().Get(ctx, in.Name, metav1.GetOptions{})
	if err != nil {
		return nil, explain(err)
	}
	r := newReport()
	r.header = fmt.Sprintf("Drain assessment for node %s (%s, cordoned=%t):", node.Name, orDefault(in.Namespace, "all readable namespaces"), node.Spec.Unschedulable)
	list, err := core.Pods(in.Namespace).List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("spec.nodeName", node.Name).String(), Limit: 200,
	})
	if err != nil {
		r.section("Not checked", "pods on node: "+shortErr(err))
		return r, nil
	}
	nodes, nodeErr := core.Nodes().List(ctx, metav1.ListOptions{Limit: 200})
	if nodeErr != nil || nodes.Continue != "" {
		r.section("Not checked", "complete set of alternative nodes")
		nodes = nil
	}
	if list.Continue != "" {
		r.section("Coverage", "checked the first 200 pods returned by the API")
	}
	pdbs := map[string][]policyv1.PodDisruptionBudget{}
	pdbMatches := map[string]int32{}
	pdbAllowance := map[string]int32{}
	for i := range list.Items {
		pod := &list.Items[i]
		if pod.Spec.NodeName != node.Name || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		if drainPodHints(r, pod, nodes) {
			continue
		}
		if _, loaded := pdbs[pod.Namespace]; !loaded {
			if len(pdbs) == 20 {
				r.section("Not checked", "additional namespaces' PodDisruptionBudgets (limit 20)")
				break
			}
			budgets, err := d.Clients.Typed.PolicyV1().PodDisruptionBudgets(pod.Namespace).List(ctx, metav1.ListOptions{Limit: 100})
			if err != nil {
				r.section("Not checked", fmt.Sprintf("PodDisruptionBudgets in %s: %s", pod.Namespace, shortErr(err)))
				pdbs[pod.Namespace] = nil
			} else {
				pdbs[pod.Namespace] = budgets.Items
				if budgets.Continue != "" {
					r.section("Coverage", fmt.Sprintf("checked the first 100 PodDisruptionBudgets in %s", pod.Namespace))
				}
			}
		}
		checkDrainBudgets(r, pod, pdbs[pod.Namespace], pdbMatches, pdbAllowance)
	}
	for _, name := range sortedKeys(pdbMatches) {
		if count, allowed := pdbMatches[name], pdbAllowance[name]; allowed > 0 && count > allowed {
			r.add(sevWarning, "PDB %s allows %d disruption(s) now for %d matching pods on this node; replacement readiness can change the budget", name, allowed, count)
		}
	}
	r.section("Scope and limits", "Read-only assessment. No eviction or scheduling simulation was run.",
		"Alternative nodes are checked against nodeSelector and readiness. Capacity, taints, affinities and storage topology require scheduler verification.")
	return r, nil
}

// drainPodHints returns true for workloads a standard drain leaves alone.
func drainPodHints(r *report, pod *corev1.Pod, nodes *corev1.NodeList) bool {
	name := pod.Namespace + "/" + pod.Name
	if _, mirror := pod.Annotations[corev1.MirrorPodAnnotationKey]; mirror {
		r.add(sevInfo, "Pod %s is a static mirror pod", name)
		return true
	}
	owner := metav1.GetControllerOf(pod)
	if owner != nil && owner.Kind == "DaemonSet" {
		r.add(sevInfo, "Pod %s belongs to DaemonSet %s and is normally skipped by drain", name, owner.Name)
		return true
	}
	if owner == nil {
		r.add(sevWarning, "Pod %s has no controller to recreate it; standard drain requires explicit force", name)
	}
	for _, vol := range pod.Spec.Volumes {
		switch {
		case vol.EmptyDir != nil:
			r.add(sevWarning, "Pod %s has emptyDir volume %s; draining can discard local data", name, vol.Name)
		case vol.HostPath != nil:
			r.add(sevWarning, "Pod %s has hostPath volume %s; data may be tied to the node", name, vol.Name)
		}
	}
	if nodes != nil && !hasDrainCandidate(pod, nodes.Items) {
		r.add(sevWarning, "Pod %s has no other ready schedulable node matching its nodeSelector", name)
	}
	if pod.Spec.Affinity != nil || len(pod.Spec.TopologySpreadConstraints) > 0 {
		r.add(sevInfo, "Pod %s has affinity or topology constraints to check before rescheduling", name)
	}
	return false
}

func hasDrainCandidate(pod *corev1.Pod, nodes []corev1.Node) bool {
	selector := labels.SelectorFromSet(pod.Spec.NodeSelector)
	for _, node := range nodes {
		if node.Name == pod.Spec.NodeName || node.Spec.Unschedulable || !selector.Matches(labels.Set(node.Labels)) {
			continue
		}
		for _, condition := range node.Status.Conditions {
			if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
				return true
			}
		}
	}
	return false
}

func checkDrainBudgets(r *report, pod *corev1.Pod, budgets []policyv1.PodDisruptionBudget, counts, allowance map[string]int32) {
	var matched int
	ready := false
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			ready = true
		}
	}
	for _, budget := range budgets {
		selector, err := metav1.LabelSelectorAsSelector(budget.Spec.Selector)
		if err != nil || !selector.Matches(labels.Set(pod.Labels)) {
			continue
		}
		matched++
		name := budget.Namespace + "/" + budget.Name
		if budget.Status.ObservedGeneration < budget.Generation {
			r.add(sevWarning, "PDB %s status is stale; allowance for pod %s is unknown", name, pod.Name)
			continue
		}
		if !ready && pod.Status.Phase == corev1.PodRunning && budget.Spec.UnhealthyPodEvictionPolicy != nil &&
			*budget.Spec.UnhealthyPodEvictionPolicy == policyv1.AlwaysAllow {
			r.add(sevInfo, "PDB %s uses AlwaysAllow for unhealthy running pod %s", name, pod.Name)
			continue
		}
		counts[name]++
		allowance[name] = budget.Status.DisruptionsAllowed
		if budget.Status.DisruptionsAllowed == 0 {
			r.add(sevWarning, "PDB %s allows zero disruptions for pod %s", name, pod.Name)
		}
	}
	if matched > 1 {
		r.add(sevWarning, "Pod %s/%s matches multiple PodDisruptionBudgets", pod.Namespace, pod.Name)
	}
}
