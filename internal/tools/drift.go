package tools

import (
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
)

// checkDrift uses only the owned pods already selected for diagnosis. A pod
// from an earlier revision or a mutating admission webhook can legitimately
// differ from the current template, even on a healthy workload.
func checkDrift(t *target, pods []corev1.Pod, r *report) {
	if t.template == nil || t.pod != nil || len(pods) == 0 {
		return
	}
	spec := &t.template.Spec
	want := containerMap(*spec)
	names := sortedKeys(want)
	const maxGroups = 8
	examples := map[string][]string{}
	extra := map[string]int{}
	truncated := false
	live, changed := 0, 0
	for i := range pods {
		p := &pods[i]
		if p.DeletionTimestamp != nil || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		live++
		different := false
		record := func(field string) {
			different = true
			if len(examples) >= maxGroups && examples[field] == nil {
				truncated = true
				return
			}
			if len(examples[field]) < 3 {
				examples[field] = append(examples[field], p.Name)
			} else {
				extra[field]++
			}
		}
		got := containerMap(p.Spec)
		for _, name := range names {
			c, ok := got[name]
			if !ok {
				record("container " + name + ": missing")
			} else if fields := containerDrift(want[name], c); len(fields) > 0 {
				record("container " + name + ": " + strings.Join(fields, ", "))
			}
		}
		if spec.ServiceAccountName != "" && spec.ServiceAccountName != p.Spec.ServiceAccountName {
			record("serviceAccountName")
		}
		volumes := make(map[string]corev1.VolumeSource, len(p.Spec.Volumes))
		for _, v := range p.Spec.Volumes {
			volumes[v.Name] = v.VolumeSource
		}
		for _, v := range spec.Volumes {
			// StatefulSet controllers substitute a per-pod claim.
			if !slices.Contains(t.claimTemplates, v.Name) && !apiequality.Semantic.DeepEqual(v.VolumeSource, volumes[v.Name]) {
				record("volume " + v.Name + ": source")
			}
		}
		if different {
			changed++
		}
	}
	if changed == 0 {
		return
	}
	r.add(sevInfo, "Pod template drift in %d of %d live pods. A rollout or admission mutation can explain these differences", changed, live)
	var lines []string
	for _, field := range sortedKeys(examples) {
		names := strings.Join(examples[field], ", ")
		if n := extra[field]; n > 0 {
			names += fmt.Sprintf(" and %d more", n)
		}
		lines = append(lines, fmt.Sprintf("%s (%s)", field, names))
	}
	if truncated {
		lines = append(lines, "(additional differences omitted)")
	}
	r.section("Pod template drift", lines...)
}

// Only compare fields declared in the template. Ignore extra sidecars, token
// mounts, injected environment variables and resource defaults. Never print
// arguments, env values, reference targets or other configuration contents.
func containerDrift(want, got corev1.Container) []string {
	var fields []string
	if want.Image != got.Image {
		fields = append(fields, "image")
	}
	if len(want.Command) > 0 && !slices.Equal(want.Command, got.Command) {
		fields = append(fields, "command")
	}
	if len(want.Args) > 0 && !slices.Equal(want.Args, got.Args) {
		fields = append(fields, "args")
	}
	if declaredDiffer(want.Env, got.Env, func(e corev1.EnvVar) string { return e.Name }) {
		fields = append(fields, "env")
	}
	// envFrom order determines precedence. Allow added entries between
	// declared sources while retaining their relative order.
	remaining := want.EnvFrom
	for _, source := range got.EnvFrom {
		if len(remaining) > 0 && apiequality.Semantic.DeepEqual(remaining[0], source) {
			remaining = remaining[1:]
		}
	}
	if len(remaining) > 0 {
		fields = append(fields, "envFrom")
	}
	if resourceDrift(want.Resources.Requests, got.Resources.Requests) {
		fields = append(fields, "requests")
	}
	if resourceDrift(want.Resources.Limits, got.Resources.Limits) {
		fields = append(fields, "limits")
	}
	if declaredDiffer(want.VolumeMounts, got.VolumeMounts, func(m corev1.VolumeMount) string { return m.MountPath }) {
		fields = append(fields, "volume mounts")
	}
	return fields
}

func declaredDiffer[T any](want, got []T, key func(T) string) bool {
	if len(want) == 0 {
		return false
	}
	// For repeated env names the final assignment takes precedence.
	byKey := make(map[string]T, len(want))
	for _, v := range want {
		byKey[key(v)] = v
	}
	for _, v := range slices.Backward(got) {
		k := key(v)
		if declared, ok := byKey[k]; ok {
			if !apiequality.Semantic.DeepEqual(declared, v) {
				return true
			}
			delete(byKey, k)
		}
	}
	return len(byKey) != 0
}

func resourceDrift(want, got corev1.ResourceList) bool {
	for name, quantity := range want {
		if actual, ok := got[name]; !ok || !quantity.Equal(actual) {
			return true
		}
	}
	return false
}
