package tools

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// A full namespace quota alone does not establish a cause. Follow only a
// controller rejection, never a pod log, a matching name alone or a guess
// about which quota scopes apply to the pod.
func (t *target) creationFailure(events []corev1.Event, now time.Time, window time.Duration) (string, string) {
	if t.createFailure != "" {
		return t.createFailure, ""
	}
	if t.healthy && t.state != "RUNNING" {
		return "", ""
	}
	var latest *corev1.Event
	for i := range events {
		e := &events[i]
		ref := e.InvolvedObject
		if e.Type != corev1.EventTypeWarning || e.Reason != "FailedCreate" || ref.UID == "" || !t.owners[ref.UID] {
			continue
		}
		at := lastSeen(*e)
		if at.Before(now.Add(-window)) || at.After(now) {
			continue
		}
		if latest == nil || newerEvent(e, latest) {
			latest = e
		}
	}
	if latest == nil {
		return "", ""
	}
	return latest.Message, "Event " + latest.Name
}

// Parse only the standard quota rejection. Other admission errors remain
// available as raw, redacted controller evidence.
func quotaRequest(message string) (string, map[string]resource.Quantity) {
	_, suffix, ok := strings.Cut(message, "exceeded quota: ")
	if !ok {
		return "", nil
	}
	name, rest, ok := strings.Cut(suffix, ", requested: ")
	if !ok || len(validation.IsDNS1123Subdomain(name)) != 0 {
		return "", nil
	}
	values, _, ok := strings.Cut(rest, ", used: ")
	if !ok || len(values) > 4096 {
		return "", nil
	}
	requested := map[string]resource.Quantity{}
	for _, pair := range strings.Split(values, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok || key == "" {
			return "", nil
		}
		q, err := resource.ParseQuantity(value)
		if err != nil || q.Sign() < 0 {
			return "", nil
		}
		requested[key] = q
	}
	return name, requested
}

func (d *Deps) checkQuota(ctx context.Context, t *target, r *report, events []corev1.Event, window time.Duration) {
	message, source := t.creationFailure(events, d.now(), window)
	name, requested := quotaRequest(message)
	if name == "" {
		return
	}
	if source != "" {
		r.add(sevWarning, "Creation was rejected by ResourceQuota %s (%s)", name, source)
	}
	quota, err := d.Clients.Typed.CoreV1().ResourceQuotas(t.ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		r.notChecked = append(r.notChecked, "current ResourceQuota "+name+": "+shortErr(err))
		return
	}
	// The quota may have changed since admission. Compare the rejected
	// increment with current usage using Kubernetes units, without rounding.
	for _, key := range sortedKeys(requested) {
		res := corev1.ResourceName(key)
		used, hasUsed := quota.Status.Used[res]
		hard, hasHard := quota.Status.Hard[res]
		spec, hasSpec := quota.Spec.Hard[res]
		if !hasHard || !hasUsed || !hasSpec || !hard.Equal(spec) {
			r.notChecked = append(r.notChecked, fmt.Sprintf("ResourceQuota %s: missing or outdated status for %s", name, oneLine(key, 100)))
			continue
		}
		inc := requested[key]
		total := used
		total.Add(inc)
		text := fmt.Sprintf("ResourceQuota %s %s: used %s, hard %s, rejected request %s", name, key, used.String(), hard.String(), inc.String())
		if total.Cmp(hard) > 0 {
			total.Sub(hard)
			r.add(sevError, "%s (would exceed the current limit by %s)", text, total.String())
		} else {
			r.add(sevInfo, "%s (now fits this limit)", text)
		}
	}
}
