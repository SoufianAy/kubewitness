package tools

import (
	"fmt"
	"math"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/SoufianAy/kubewitness/internal/metrics"
)

// replicaHistory checks individual series before aggregation can hide a busy
// replica, duplicate samples, or a gap affecting just one pod. Prometheus
// returns one series per (pod, container) on a regular query_range grid.
func (u *workloadUsage) replicaHistory(series []metrics.Series, start time.Time) (float64, bool) {
	if u.window < 24*time.Hour || len(series) != len(u.pods) || u.window/u.step < 24 {
		return 0, false
	}
	seen := make(map[string]bool, len(series))
	var highest float64
	for _, s := range series {
		pod := s.Labels["pod"]
		if pod == "" || seen[pod] {
			return 0, false
		}
		seen[pod] = true
		// The API rounds query timestamps to milliseconds.
		const tolerance = time.Millisecond
		var prev time.Time
		for _, point := range s.Points {
			if point.T.Before(start.Add(-tolerance)) || point.T.After(start.Add(u.window+tolerance)) ||
				(!prev.IsZero() && point.T.Sub(prev) < u.step-tolerance) ||
				point.V < 0 || math.IsNaN(point.V) || math.IsInf(point.V, 0) {
				return 0, false
			}
			prev = point.T
		}
		st, ok := summarize([]metrics.Series{s})
		if !ok || st.n*5 < 4*int(u.window/u.step+1) || st.coverage < u.window*4/5 {
			return 0, false
		}
		highest = max(highest, st.p95)
	}
	for i := range u.pods {
		if !seen[u.pods[i].Name] {
			return 0, false
		}
	}
	return highest, true
}

// Ignore rollouts, admission-time request changes and reused Pod names.
// Only count regular containers that have been running for the whole window.
func (u *workloadUsage) stableReplicas(want *corev1.Container, start time.Time) bool {
	if n, ok := u.restarts[want.Name]; !ok || n != 0 {
		return false
	}
	for i := range u.pods {
		p := &u.pods[i]
		if p.DeletionTimestamp != nil || p.Status.Phase != corev1.PodRunning || p.Spec.Resources != nil ||
			!slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
				return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue && !c.LastTransitionTime.After(start)
			}) {
			return false
		}
		index := slices.IndexFunc(p.Spec.Containers, func(c corev1.Container) bool { return c.Name == want.Name })
		if index < 0 {
			return false
		}
		got := p.Spec.Containers[index]
		if len(containerDrift(*want, got)) != 0 ||
			resourceDrift(got.Resources.Requests, want.Resources.Requests) ||
			resourceDrift(got.Resources.Limits, want.Resources.Limits) {
			return false
		}
		if !slices.ContainsFunc(p.Status.ContainerStatuses, func(c corev1.ContainerStatus) bool {
			running := c.State.Running
			return c.Name == want.Name && c.Ready && running != nil && !running.StartedAt.IsZero() &&
				!running.StartedAt.After(start)
		}) {
			return false
		}
	}
	return true
}

// Show the gap above the busiest observed replica. Sampling can miss peaks,
// so this is a reason to investigate, never a proposed replacement request.
func (u *workloadUsage) costFindings(start time.Time) []usageFinding {
	if u.window < 24*time.Hour {
		return nil
	}
	var out []usageFinding
	for _, name := range sortedKeys(u.containers) {
		spec := containerSpec(u.template, name)
		if spec == nil || !u.stableReplicas(spec, start) {
			continue
		}
		m := u.containers[name]
		throttle, measured := m["throttled"]
		if (measured || spec.Resources.Limits.Cpu().Sign() > 0) && (!throttle.complete || throttle.max >= 0.1) {
			continue
		}
		for _, k := range workloadMetricKinds {
			if k.resource == "" {
				continue
			}
			st := m[k.name]
			q := spec.Resources.Requests[k.resource]
			request := q.AsApproximateFloat64()
			if !st.complete || request <= 0 || st.max >= request*0.5 || st.highestP95 >= request*0.3 {
				continue
			}
			gap := (request - st.max) * float64(len(u.pods))
			out = append(out, usageFinding{sevInfo, fmt.Sprintf(
				"Review potentially oversized %s request for %s: %s per replica, highest replica p95 %s, peak %s over %s. "+
					"Across %d pods, requests exceed that peak per replica by %s total. Check bursts and autoscaling before resizing.",
				k.name, name, q.String(), k.format(st.highestP95), k.format(st.max), short(u.window), len(u.pods), k.format(gap))})
		}
	}
	return out
}

// A snapshot cannot establish how long a claim has gone unused. Include
// references from pending and completed pods and preserve namespace identity.
func (t *triage) storageReview(claims []corev1.PersistentVolumeClaim, pods []corev1.Pod) {
	if len(claims) == 0 {
		return
	}
	referenced := map[string]bool{}
	for i := range pods {
		p := &pods[i]
		for _, v := range p.Spec.Volumes {
			if claim := v.PersistentVolumeClaim; claim != nil {
				referenced[p.Namespace+"/"+claim.ClaimName] = true
			}
			if v.Ephemeral != nil {
				referenced[p.Namespace+"/"+p.Name+"-"+v.Name] = true
			}
		}
	}
	for i := range claims {
		c := &claims[i]
		key := c.Namespace + "/" + c.Name
		if referenced[key] || c.Status.Phase != corev1.ClaimBound || c.DeletionTimestamp != nil ||
			c.CreationTimestamp.IsZero() || t.now.Sub(c.CreationTimestamp.Time) < 7*24*time.Hour {
			continue
		}
		size := "capacity unknown"
		if q := c.Status.Capacity.Storage(); q.Sign() > 0 {
			size = q.String()
		}
		t.add(&triageProblem{sev: sevInfo, what: "PersistentVolumeClaim " + key,
			text: fmt.Sprintf("Bound (%s), created %s ago, no current Pod reference. Check scaled-down workloads and retained data before reclaiming storage.", size, age(t.now.Sub(c.CreationTimestamp.Time))),
			next: fmt.Sprintf("get_resource resource=persistentvolumeclaims namespace=%s name=%s", c.Namespace, c.Name)})
	}
}
