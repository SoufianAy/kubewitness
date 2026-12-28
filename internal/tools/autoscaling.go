package tools

import (
	"context"
	"fmt"
	"sort"
	"strings"

	autoscaling "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// A CRD can have the same kind and name as an apps workload. Match the
// scale target group as well, independent of the served API version.
func scaleGroup(kind string) string {
	switch kind {
	case "Deployment", "StatefulSet", "ReplicaSet":
		return "apps"
	case "DeploymentConfig":
		return "apps.openshift.io"
	}
	return ""
}

func knownScaleTarget(ref autoscaling.CrossVersionObjectReference) bool {
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	return err == nil && gv.Group != "" && gv.Version != "" && gv.Group == scaleGroup(ref.Kind)
}

// Match resource utilization by name. A missing sample must not appear
// as zero utilization when a metrics adapter is unavailable.
func hpaUtilization(h *autoscaling.HorizontalPodAutoscaler, valid bool) string {
	current := map[corev1.ResourceName]int32{}
	for _, m := range h.Status.CurrentMetrics {
		if r := m.Resource; r != nil && r.Current.AverageUtilization != nil {
			current[r.Name] = *r.Current.AverageUtilization
		}
	}
	var b strings.Builder
	for _, m := range h.Spec.Metrics {
		if r := m.Resource; r != nil && r.Target.AverageUtilization != nil {
			value := "unknown"
			if n, ok := current[r.Name]; valid && ok {
				value = fmt.Sprintf("%d%%", n)
			}
			fmt.Fprintf(&b, ", %s utilization %s (target %d%%)", r.Name, value, *r.Target.AverageUtilization)
		}
	}
	return b.String()
}

type hpaStatus struct {
	summary          string
	scaleUnavailable bool
	warnings         []string
	gaps             []string
}

func describeHPA(h *autoscaling.HorizontalPodAutoscaler) hpaStatus {
	st := h.Status
	minimum := int32(1)
	if h.Spec.MinReplicas != nil {
		minimum = *h.Spec.MinReplicas
	}
	s := hpaStatus{summary: fmt.Sprintf("HPA %s: min %d, max %d", h.Name, minimum, h.Spec.MaxReplicas)}
	if st.ObservedGeneration != nil && *st.ObservedGeneration < h.Generation {
		s.gaps = append(s.gaps, fmt.Sprintf("HPA %s: status covers generation %d of %d", h.Name, *st.ObservedGeneration, h.Generation))
		return s
	}
	if len(st.Conditions) == 0 {
		s.gaps = append(s.gaps, "HPA "+h.Name+": no controller conditions reported")
		return s
	}
	// Failed metric reads can leave a zero or an old desired count and
	// an unrelated ScalingLimited condition in status.
	recommendation := true
	for _, c := range st.Conditions {
		stale := c.ObservedGeneration != nil && *c.ObservedGeneration < h.Generation
		if c.Type == autoscaling.AbleToScale && !stale && c.Status == corev1.ConditionFalse && c.Reason == "FailedGetScale" {
			s.scaleUnavailable = true
		}
		if c.Type == autoscaling.ScalingActive && (c.Status != corev1.ConditionTrue || stale) {
			recommendation = false
		}
	}
	if s.scaleUnavailable {
		recommendation = false
		s.summary += ", current unknown"
	} else {
		s.summary += fmt.Sprintf(", current %d", st.CurrentReplicas)
	}
	if recommendation {
		s.summary += fmt.Sprintf(", desired %d", st.DesiredReplicas)
	} else {
		s.summary += ", desired unknown"
	}
	s.summary += hpaUtilization(h, recommendation)
	for _, c := range st.Conditions {
		if c.ObservedGeneration != nil && *c.ObservedGeneration < h.Generation {
			s.gaps = append(s.gaps, fmt.Sprintf("HPA %s: stale %s condition", h.Name, c.Type))
			continue
		}
		switch c.Type {
		case autoscaling.AbleToScale, autoscaling.ScalingActive:
			if c.Status == corev1.ConditionTrue {
				continue
			}
			if c.Status != corev1.ConditionFalse {
				s.gaps = append(s.gaps, fmt.Sprintf("HPA %s: %s unknown (%s)", h.Name, c.Type, oneLine(c.Reason, 80)))
				continue
			}
			// A target deliberately scaled to zero can disable the controller.
			if c.Reason == "ScalingDisabled" && st.CurrentReplicas == 0 {
				s.summary += ", scaling disabled at zero"
				continue
			}
		case autoscaling.ScalingLimited:
			// A recommendation below minReplicas is normal at low load.
			if !recommendation || c.Status != corev1.ConditionTrue {
				continue
			}
			if c.Reason != "TooManyReplicas" {
				s.summary += ", scaling limited (" + oneLine(c.Reason, 80) + ")"
				continue
			}
		default:
			continue
		}
		text := fmt.Sprintf("%s=%s (%s)", c.Type, c.Status, oneLine(c.Reason, 80))
		if c.Type == autoscaling.ScalingLimited {
			text += fmt.Sprintf(" at maxReplicas=%d", h.Spec.MaxReplicas)
		}
		if c.Message != "" {
			text += ": " + oneLine(c.Message, 160)
		}
		s.warnings = append(s.warnings, text)
	}
	return s
}

// checkHPAs uses one namespace list regardless of the replica count. The
// controller timestamp dates the last scale operation, not a recommendation.
func (d *Deps) checkHPAs(ctx context.Context, t *target, r *report) []timelineEntry {
	if scaleGroup(t.kind) == "" {
		return nil
	}
	list, err := d.Clients.Typed.AutoscalingV2().HorizontalPodAutoscalers(t.ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		r.notChecked = append(r.notChecked, "horizontal pod autoscalers: "+shortErr(err))
		return nil
	}
	var matches []*autoscaling.HorizontalPodAutoscaler
	for i := range list.Items {
		h := &list.Items[i]
		ref := h.Spec.ScaleTargetRef
		if h.Namespace == t.ns && ref.Name == t.name && ref.Kind == t.kind && knownScaleTarget(ref) {
			matches = append(matches, h)
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].Name < matches[j].Name })
	if len(matches) > 1 {
		r.add(sevWarning, "%d HPAs target this workload and can compete over the replica count", len(matches))
	}
	var lines []string
	var changes []timelineEntry
	for _, h := range matches {
		status := describeHPA(h)
		lines = append(lines, status.summary)
		r.notChecked = append(r.notChecked, status.gaps...)
		for _, warning := range status.warnings {
			r.add(sevWarning, "HPA %s: %s", h.Name, warning)
		}
		if ts := h.Status.LastScaleTime; ts != nil && !ts.IsZero() && (h.Status.ObservedGeneration == nil || *h.Status.ObservedGeneration >= h.Generation) {
			changes = append(changes, timelineEntry{at: ts.Time, signal: "scale", text: "HPA " + h.Name + " last changed the replica count"})
		}
	}
	r.section("Horizontal autoscaling", lines...)
	return changes
}

func (t *triage) horizontalScaling(ctx context.Context, ns string) {
	list, err := t.d.Clients.Typed.AutoscalingV2().HorizontalPodAutoscalers(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.note("HorizontalPodAutoscalers", err)
		return
	}
	incomplete := 0
	for i := range list.Items {
		h := &list.Items[i]
		status := describeHPA(h)
		if len(status.gaps) > 0 {
			incomplete++
		}
		if len(status.warnings) == 0 {
			continue
		}
		ref := h.Spec.ScaleTargetRef
		next := fmt.Sprintf("get_resource resource=horizontalpodautoscalers.autoscaling name=%s namespace=%s", h.Name, h.Namespace)
		if !status.scaleUnavailable && knownScaleTarget(ref) {
			next = fmt.Sprintf("diagnose_workload kind=%s name=%s namespace=%s", ref.Kind, ref.Name, h.Namespace)
		}
		t.add(&triageProblem{sev: sevWarning, what: "HPA " + h.Namespace + "/" + h.Name,
			text: fmt.Sprintf("%s/%s: %s", ref.Kind, ref.Name, strings.Join(status.warnings, ", ")), next: next})
	}
	if incomplete > 0 {
		t.notes = append(t.notes, fmt.Sprintf("incomplete or stale status for %d HPAs in %s", incomplete, orDefault(ns, "all namespaces")))
	}
}
