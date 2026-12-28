package tools

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"
)

// checkPlacement shares one bounded cluster snapshot across pending pods. A
// partial list could make a busy node look empty, so never estimate from one.
func (d *Deps) checkPlacement(ctx context.Context, pods []corev1.Pod, r *report) {
	const maxNodes, maxPods, maxPending = 200, 2000, 3
	var pending []*corev1.Pod
	for i := range pods {
		p := &pods[i]
		if p.Status.Phase != corev1.PodPending || p.Spec.NodeName != "" || p.DeletionTimestamp != nil {
			continue
		}
		if len(p.Spec.SchedulingGates) > 0 {
			r.addPod(p.Name, sevInfo, "Scheduling gates must be removed before placement")
			continue
		}
		pending = append(pending, p)
	}
	if len(pending) == 0 {
		return
	}
	if d.Policy.Scoped() {
		r.notChecked = append(r.notChecked, "pod placement: namespace scope prevents counting requests across all namespaces")
		return
	}
	core := d.Clients.Typed.CoreV1()
	nodes, err := core.Nodes().List(ctx, metav1.ListOptions{Limit: maxNodes})
	if err != nil {
		r.notChecked = append(r.notChecked, "pod placement: list nodes: "+shortErr(err))
		return
	}
	if nodes.Continue != "" || len(nodes.Items) > maxNodes {
		r.notChecked = append(r.notChecked, fmt.Sprintf("pod placement: incomplete node list (limit %d)", maxNodes))
		return
	}
	list, err := core.Pods("").List(ctx, metav1.ListOptions{
		FieldSelector: "spec.nodeName!=,status.phase!=Succeeded,status.phase!=Failed", Limit: maxPods,
	})
	if err != nil {
		r.notChecked = append(r.notChecked, "pod placement: list pods across all namespaces: "+shortErr(err))
		return
	}
	if list.Continue != "" || len(list.Items) > maxPods {
		r.notChecked = append(r.notChecked, fmt.Sprintf("pod placement: incomplete pod list (limit %d)", maxPods))
		return
	}

	used := map[string]corev1.ResourceList{}
	for i := range list.Items {
		p := &list.Items[i]
		node := p.Spec.NodeName
		if node == "" || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		if used[node] == nil {
			used[node] = corev1.ResourceList{}
		}
		addRequests(used[node], placementRequests(&p.Spec))
	}
	lines := []string{"Each pod is assessed independently against allocatable resources minus assigned requests. " +
		"Exclusions can overlap. Pod affinity, topology spread, volumes, host ports, preemption and scheduler plugins are outside this estimate."}
	for _, p := range pending[:min(len(pending), maxPending)] {
		evidence, candidates := placementLines(ctx, p, nodes.Items, used)
		if candidates == 0 {
			r.addPod(p.Name, sevWarning, "No candidate node in the placement estimate. Check resource requests and hard scheduling constraints")
		}
		lines = append(lines, evidence...)
	}
	if len(pending) > maxPending {
		lines = append(lines, fmt.Sprintf("(%d more pending pods not assessed)", len(pending)-maxPending))
	}
	r.section("Pod placement (estimate)", lines...)
}

// Restartable init containers keep running alongside subsequent init
// containers and the apps. Each resource can peak at a different stage.
func placementRequests(spec *corev1.PodSpec) corev1.ResourceList {
	running, peak := corev1.ResourceList{}, corev1.ResourceList{}
	for i := range spec.InitContainers {
		c := &spec.InitContainers[i]
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			addRequests(running, c.Resources.Requests)
			continue
		}
		for name, q := range c.Resources.Requests {
			q.Add(running[name])
			if q.Cmp(peak[name]) > 0 {
				peak[name] = q
			}
		}
	}
	for i := range spec.Containers {
		addRequests(running, spec.Containers[i].Resources.Requests)
	}
	for name, q := range peak {
		if q.Cmp(running[name]) > 0 {
			running[name] = q
		}
	}
	if spec.Resources != nil {
		maps.Copy(running, spec.Resources.Requests)
	}
	addRequests(running, spec.Overhead)
	running[corev1.ResourcePods] = *resource.NewQuantity(1, resource.DecimalSI)
	return running
}

func addRequests(dst, src corev1.ResourceList) {
	for name, q := range src {
		sum := dst[name]
		sum.Add(q)
		dst[name] = sum
	}
}

func placementLines(ctx context.Context, p *corev1.Pod, nodes []corev1.Node, used map[string]corev1.ResourceList) ([]string, int) {
	want := placementRequests(&p.Spec)
	selector := labels.SelectorFromSet(p.Spec.NodeSelector)
	logger := klog.FromContext(ctx)
	tolerated := func(taint *corev1.Taint) bool {
		for _, t := range p.Spec.Tolerations {
			if t.ToleratesTaint(logger, taint, true) {
				return true
			}
		}
		return false
	}
	cordon := &corev1.Taint{Key: corev1.TaintNodeUnschedulable, Effect: corev1.TaintEffectNoSchedule}
	var candidates []string
	excluded := map[string][]string{}
	for i := range nodes {
		n := &nodes[i]
		fits := true
		reject := func(reason, detail string) {
			fits = false
			excluded[reason] = append(excluded[reason], n.Name+detail)
		}
		if !nodeReady(n) {
			reject("not Ready", "")
		}
		if n.Spec.Unschedulable && !tolerated(cordon) {
			reject("cordoned", "")
		}
		if !selector.Matches(labels.Set(n.Labels)) {
			reject("nodeSelector mismatch", "")
		}
		if !matchesRequiredAffinity(p.Spec.Affinity, n) {
			reject("required node affinity mismatch", "")
		}
		for _, taint := range n.Spec.Taints {
			if (taint.Effect == corev1.TaintEffectNoSchedule || taint.Effect == corev1.TaintEffectNoExecute) && !tolerated(&taint) {
				reject("untolerated taint", fmt.Sprintf(" (%s:%s)", taint.Key, taint.Effect))
				break
			}
		}
		for name, q := range want {
			free := n.Status.Allocatable[name]
			free.Sub(used[n.Name][name])
			if q.Sign() > 0 && q.Cmp(free) > 0 {
				reject("insufficient "+string(name), fmt.Sprintf(" (%s free, need %s)", free.String(), q.String()))
			}
		}
		if fits {
			candidates = append(candidates, n.Name)
		}
	}
	sort.Strings(candidates)
	summary := fmt.Sprintf("%s: %s out of %d (requests cpu %s, memory %s)", p.Name, plural(len(candidates), "candidate node"),
		len(nodes), want.Cpu().String(), want.Memory().String())
	if len(candidates) > 0 {
		summary += ": " + joinLimited(candidates, 3)
	}
	lines := []string{summary}
	for i, reason := range sortedKeys(excluded) {
		if i == 10 {
			lines = append(lines, fmt.Sprintf("  (%d more exclusion reasons)", len(excluded)-i))
			break
		}
		samples := excluded[reason]
		sort.Strings(samples)
		lines = append(lines, fmt.Sprintf("  %s on %s: %s", reason, plural(len(samples), "node"), joinLimited(samples, 2)))
	}
	return lines, len(candidates)
}

func matchesRequiredAffinity(a *corev1.Affinity, node *corev1.Node) bool {
	if a == nil || a.NodeAffinity == nil || a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return true
	}
	// Terms are alternatives. An empty term matches no nodes. metadata.name
	// is the only supported node field and may be longer than a label value.
	for _, term := range a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
		if len(term.MatchExpressions)+len(term.MatchFields) == 0 {
			continue
		}
		if matchesRequirements(term.MatchExpressions, node.Labels) && matchesRequirements(term.MatchFields, map[string]string{"metadata.name": node.Name}) {
			return true
		}
	}
	return false
}

func matchesRequirements(reqs []corev1.NodeSelectorRequirement, values map[string]string) bool {
	for _, req := range reqs {
		value, found := values[req.Key]
		var match bool
		switch req.Operator {
		case corev1.NodeSelectorOpIn:
			match = found && slices.Contains(req.Values, value)
		case corev1.NodeSelectorOpNotIn:
			match = !found || !slices.Contains(req.Values, value)
		case corev1.NodeSelectorOpExists:
			match = found
		case corev1.NodeSelectorOpDoesNotExist:
			match = !found
		case corev1.NodeSelectorOpGt, corev1.NodeSelectorOpLt:
			if !found || len(req.Values) != 1 {
				return false
			}
			n, err := strconv.ParseInt(value, 10, 64)
			threshold, parseErr := strconv.ParseInt(req.Values[0], 10, 64)
			match = err == nil && parseErr == nil && ((req.Operator == corev1.NodeSelectorOpGt && n > threshold) ||
				(req.Operator == corev1.NodeSelectorOpLt && n < threshold))
		}
		if !match {
			return false
		}
	}
	return true
}
