package tools

import (
	"context"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/SoufianAy/kubewitness/internal/redact"
)

// configMapRef is one ConfigMap a pod template depends on.
type configMapRef struct {
	keys     map[string]bool
	optional bool
}

// podRefs are the objects a pod spec references.
type podRefs struct {
	configMaps map[string]*configMapRef
	secrets    map[string]bool
	pvcs       map[string]bool
}

func collectRefs(spec *corev1.PodSpec) *podRefs {
	refs := &podRefs{configMaps: map[string]*configMapRef{}, secrets: map[string]bool{}, pvcs: map[string]bool{}}
	addCM := func(name, key string, optional *bool) {
		if name == "" {
			return
		}
		ref, ok := refs.configMaps[name]
		if !ok {
			ref = &configMapRef{keys: map[string]bool{}, optional: true}
			refs.configMaps[name] = ref
		}
		// A ConfigMap is optional only if every reference says so.
		if optional == nil || !*optional {
			ref.optional = false
		}
		if key != "" {
			ref.keys[key] = true
		}
	}
	addSecret := func(name string) {
		if name != "" {
			refs.secrets[name] = true
		}
	}

	for _, v := range spec.Volumes {
		switch {
		case v.ConfigMap != nil:
			addCM(v.ConfigMap.Name, "", v.ConfigMap.Optional)
			for _, it := range v.ConfigMap.Items {
				addCM(v.ConfigMap.Name, it.Key, v.ConfigMap.Optional)
			}
		case v.Secret != nil:
			addSecret(v.Secret.SecretName)
		case v.PersistentVolumeClaim != nil:
			refs.pvcs[v.PersistentVolumeClaim.ClaimName] = true
		case v.Projected != nil:
			for _, src := range v.Projected.Sources {
				if src.ConfigMap != nil {
					addCM(src.ConfigMap.Name, "", src.ConfigMap.Optional)
				}
				if src.Secret != nil {
					addSecret(src.Secret.Name)
				}
			}
		}
	}
	containers := append(append([]corev1.Container{}, spec.InitContainers...), spec.Containers...)
	for _, c := range containers {
		for _, e := range c.Env {
			if e.ValueFrom == nil {
				continue
			}
			if r := e.ValueFrom.ConfigMapKeyRef; r != nil {
				addCM(r.Name, r.Key, r.Optional)
			}
			if r := e.ValueFrom.SecretKeyRef; r != nil {
				addSecret(r.Name)
			}
		}
		for _, ef := range c.EnvFrom {
			if ef.ConfigMapRef != nil {
				addCM(ef.ConfigMapRef.Name, "", ef.ConfigMapRef.Optional)
			}
			if ef.SecretRef != nil {
				addSecret(ef.SecretRef.Name)
			}
		}
	}
	for _, s := range spec.ImagePullSecrets {
		addSecret(s.Name)
	}
	return refs
}

// checkReferences verifies that ConfigMaps, PVCs and the ServiceAccount a
// pod template needs exist. Secrets are listed by name only: kubewitness
// never reads them, not even to check that they exist.
func (d *Deps) checkReferences(ctx context.Context, t *target, r *report, spec *corev1.PodSpec, pods []corev1.Pod) {
	core := d.Clients.Typed.CoreV1()
	refs := collectRefs(spec)
	// StatefulSet claims and other per-pod claims are only visible on the pods.
	for i := range pods {
		for _, v := range pods[i].Spec.Volumes {
			if v.PersistentVolumeClaim != nil {
				refs.pvcs[v.PersistentVolumeClaim.ClaimName] = true
			}
		}
	}
	if len(pods) == 0 {
		for _, tpl := range t.claimTemplates {
			refs.pvcs[fmt.Sprintf("%s-%s-0", tpl, t.name)] = true
		}
	}

	var lines []string

	sa := spec.ServiceAccountName
	if sa == "" {
		sa = "default"
	}
	switch saObj, err := core.ServiceAccounts(t.ns).Get(ctx, sa, metav1.GetOptions{}); {
	case err == nil:
		lines = append(lines, "ServiceAccount "+sa+": exists")
		for _, l := range d.checkWorkloadIdentity(ctx, r, saObj, t.template, pods) {
			lines = append(lines, "  cloud identity: "+l)
		}
	case apierrors.IsNotFound(err):
		r.add(sevError, "ServiceAccount %s does not exist: the controller cannot create pods until it does", sa)
		lines = append(lines, "ServiceAccount "+sa+": MISSING")
	default:
		lines = append(lines, "ServiceAccount "+sa+": not checked ("+shortErr(err)+")")
	}

	for _, name := range sortedKeys(refs.configMaps) {
		ref := refs.configMaps[name]
		cm, err := core.ConfigMaps(t.ns).Get(ctx, name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			if ref.optional {
				lines = append(lines, "ConfigMap "+name+": missing (all references are optional)")
				continue
			}
			r.add(sevError, "ConfigMap %s does not exist but the pod template requires it", name)
			lines = append(lines, "ConfigMap "+name+": MISSING")
		case err != nil:
			lines = append(lines, "ConfigMap "+name+": not checked ("+shortErr(err)+")")
		default:
			var missing []string
			for _, k := range sortedKeys(ref.keys) {
				_, inData := cm.Data[k]
				_, inBinary := cm.BinaryData[k]
				if !inData && !inBinary {
					missing = append(missing, k)
				}
			}
			if len(missing) > 0 && !ref.optional {
				r.add(sevError, "ConfigMap %s has no key %s, which the pod template requires", name, strings.Join(missing, ", "))
				lines = append(lines, fmt.Sprintf("ConfigMap %s: exists, MISSING keys %s", name, strings.Join(missing, ", ")))
			} else {
				lines = append(lines, "ConfigMap "+name+": exists")
			}
		}
	}

	attachments := &volumeAttachments{}
	for i, name := range sortedKeys(refs.pvcs) {
		if i >= 20 {
			lines = append(lines, "PVC checks limited to the first 20 claims")
			break
		}
		t.events["PersistentVolumeClaim/"+name] = true
		lines = append(lines, d.checkPVC(ctx, r, t.ns, name, attachments)...)
	}

	if len(refs.secrets) > 0 {
		lines = append(lines, "Secrets "+strings.Join(sortedKeys(refs.secrets), ", ")+
			": not checked (kubewitness never reads Secrets; if a pod reports CreateContainerConfigError, ask a human to verify them)")
	}
	r.section("References", lines...)
}

func (d *Deps) checkPVC(ctx context.Context, r *report, ns, name string, attachments *volumeAttachments) []string {
	pvc, err := d.Clients.Typed.CoreV1().PersistentVolumeClaims(ns).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		r.add(sevError, "PersistentVolumeClaim %s does not exist", name)
		return []string{"PVC " + name + ": MISSING"}
	case err != nil:
		return []string{"PVC " + name + ": not checked (" + shortErr(err) + ")"}
	}
	class := ""
	if pvc.Spec.StorageClassName != nil {
		class = *pvc.Spec.StorageClassName
	}
	if pvc.Status.Phase == corev1.ClaimBound {
		capacity := pvc.Status.Capacity[corev1.ResourceStorage]
		return append([]string{fmt.Sprintf("PVC %s: Bound to %s, %s, storageClass %q", name, pvc.Spec.VolumeName, capacity.String(), class)},
			d.boundVolumeEvidence(ctx, r, pvc, class, attachments)...)
	}

	line := fmt.Sprintf("PVC %s: %s, storageClass %q", name, pvc.Status.Phase, class)
	storage := d.Clients.Typed.StorageV1()
	classes, err := storage.StorageClasses().List(ctx, metav1.ListOptions{})
	if err != nil {
		r.add(sevWarning, "PersistentVolumeClaim %s is %s; see its events", name, pvc.Status.Phase)
		return []string{line}
	}
	var names, defaults []string
	for _, sc := range classes.Items {
		names = append(names, sc.Name)
		if sc.Annotations["storageclass.kubernetes.io/is-default-class"] == "true" {
			defaults = append(defaults, sc.Name)
		}
	}
	available := strings.Join(names, ", ")
	if available == "" {
		available = "none"
	}
	if pvc.Spec.StorageClassName == nil {
		if len(defaults) == 0 {
			r.add(sevError, "PersistentVolumeClaim %s is %s: it names no StorageClass and the cluster has no default StorageClass (available: %s)",
				name, pvc.Status.Phase, available)
		} else {
			r.add(sevWarning, "PersistentVolumeClaim %s is %s with the default StorageClass %s; see its events", name, pvc.Status.Phase, defaults[0])
		}
		return []string{line}
	}
	for _, sc := range classes.Items {
		if sc.Name != class {
			continue
		}
		if sc.VolumeBindingMode != nil && *sc.VolumeBindingMode == "WaitForFirstConsumer" {
			r.add(sevInfo, "PersistentVolumeClaim %s waits for its first pod to be scheduled (StorageClass %s uses WaitForFirstConsumer)", name, class)
		} else {
			r.add(sevWarning, "PersistentVolumeClaim %s is %s; the provisioner %s has not created a volume, see its events", name, pvc.Status.Phase, sc.Provisioner)
		}
		return []string{line}
	}
	r.add(sevError, "PersistentVolumeClaim %s is %s: StorageClass %q does not exist (available: %s)", name, pvc.Status.Phase, class, available)
	return []string{line}
}

// checkLiteralCredentials flags env vars whose name looks like a credential
// but whose value is written into the pod spec. The value itself is never
// shown.
func checkLiteralCredentials(r *report, kind string, spec *corev1.PodSpec) {
	containers := append(append([]corev1.Container{}, spec.InitContainers...), spec.Containers...)
	for _, c := range containers {
		for _, e := range c.Env {
			if e.Value != "" && e.ValueFrom == nil && redact.IsSensitiveName(e.Name) {
				r.add(sevWarning, "Container %s sets %s as a literal value in the pod spec (value redacted here): everyone who can read the %s can read it. "+
					"Store it in a Secret and use valueFrom.secretKeyRef", c.Name, e.Name, kind)
			}
		}
	}
}

// checkServices finds Services that select the workload's pods and reports
// their endpoints.
func (d *Deps) checkServices(ctx context.Context, t *target, r *report, pods []corev1.Pod) {
	list, err := d.Clients.Typed.CoreV1().Services(t.ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		r.section("Services", "not checked: "+shortErr(err))
		return
	}
	podLabels := labels.Set(t.template.Labels)
	var lines []string
	for i := range list.Items {
		svc := &list.Items[i]
		if len(svc.Spec.Selector) == 0 || !labels.SelectorFromSet(svc.Spec.Selector).Matches(podLabels) {
			continue
		}
		lines = append(lines, d.serviceEvidence(ctx, r, svc, pods)...)
	}
	r.section("Services selecting these pods", lines...)
}

// serviceEvidence describes a Service's endpoints and port mapping and adds
// findings for Services that cannot route traffic.
func (d *Deps) serviceEvidence(ctx context.Context, r *report, svc *corev1.Service, pods []corev1.Pod) []string {
	ready, notReady, err := d.endpoints(ctx, svc)
	var lines []string
	if err != nil {
		if svc.Spec.Type != corev1.ServiceTypeExternalName {
			r.add(sevError, "Cannot verify endpoints of Service %s: %s", svc.Name, shortErr(err))
		}
		lines = append(lines, fmt.Sprintf("Service %s: endpoints not checked (%s)", svc.Name, shortErr(err)))
	} else {
		lines = append(lines, strings.TrimSpace(fmt.Sprintf("Service %s (%s, ports %s): %d ready endpoints %s, %d not ready %s",
			svc.Name, svc.Spec.Type, servicePorts(svc), len(ready), nameList(ready), len(notReady), nameList(notReady))))
		if len(ready) == 0 && svc.Spec.Type != corev1.ServiceTypeExternalName {
			r.add(sevError, "Service %s has no ready endpoints: connections to it fail", svc.Name)
		}
	}

	declared := map[string]bool{}
	numbers := map[int]bool{}
	for i := range pods {
		for _, c := range pods[i].Spec.Containers {
			for _, p := range c.Ports {
				if p.Name != "" {
					declared[p.Name] = true
				}
				numbers[int(p.ContainerPort)] = true
			}
		}
	}
	if len(pods) == 0 {
		return lines
	}
	for _, p := range svc.Spec.Ports {
		tp := p.TargetPort
		switch {
		case tp.Type == intstr.String && tp.StrVal != "" && !declared[tp.StrVal]:
			r.add(sevError, "Service %s port %d targets the named port %q, which no container of the selected pods declares", svc.Name, p.Port, tp.StrVal)
		case tp.Type == intstr.Int && len(numbers) > 0 && !numbers[tp.IntValue()]:
			r.add(sevInfo, "Service %s port %d targets port %d, which the containers do not declare; check that the application listens on it",
				svc.Name, p.Port, tp.IntValue())
		}
	}
	return lines
}

// endpoints returns the pod (or address) names behind a Service, split by readiness.
func (d *Deps) endpoints(ctx context.Context, svc *corev1.Service) (ready, notReady []string, err error) {
	slices, err := d.Clients.Typed.DiscoveryV1().EndpointSlices(svc.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: discoveryv1.LabelServiceName + "=" + svc.Name,
	})
	if err != nil {
		return nil, nil, err
	}
	for _, s := range slices.Items {
		for _, ep := range s.Endpoints {
			name := strings.Join(ep.Addresses, ",")
			if ep.TargetRef != nil && ep.TargetRef.Name != "" {
				name = ep.TargetRef.Name
			}
			if ep.Conditions.Ready == nil || *ep.Conditions.Ready {
				ready = append(ready, name)
			} else {
				notReady = append(notReady, name)
			}
		}
	}
	sort.Strings(ready)
	sort.Strings(notReady)
	return ready, notReady, nil
}

func servicePorts(svc *corev1.Service) string {
	var out []string
	for _, p := range svc.Spec.Ports {
		out = append(out, fmt.Sprintf("%d->%s", p.Port, p.TargetPort.String()))
	}
	if len(out) == 0 {
		return "none"
	}
	return strings.Join(out, ", ")
}

func nameList(names []string) string {
	if len(names) == 0 {
		return ""
	}
	if len(names) > 5 {
		return fmt.Sprintf("(%s and %d more)", strings.Join(names[:5], ", "), len(names)-5)
	}
	return "(" + strings.Join(names, ", ") + ")"
}

// eventLines returns the warnings about the given objects, newest first, or
// the latest normal events when there are no warnings.
func (d *Deps) eventLines(ctx context.Context, ns string, objects map[string]bool, limit int) ([]string, error) {
	events, err := d.eventsFor(ctx, ns, objects)
	if err != nil {
		return nil, err
	}
	return d.formatEvents(events, limit), nil
}

// Keep one set of related events for all checks in a workload request.
func (d *Deps) eventsFor(ctx context.Context, ns string, objects map[string]bool) ([]corev1.Event, error) {
	list, err := d.Clients.Typed.CoreV1().Events(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var related []corev1.Event
	for _, e := range list.Items {
		if objects[e.InvolvedObject.Kind+"/"+e.InvolvedObject.Name] {
			related = append(related, e)
		}
	}
	return related, nil
}

func (d *Deps) formatEvents(related []corev1.Event, limit int) []string {
	var warnings, normal []corev1.Event
	for _, e := range related {
		if e.Type == corev1.EventTypeWarning {
			warnings = append(warnings, e)
		} else {
			normal = append(normal, e)
		}
	}
	events := warnings
	if len(events) == 0 {
		events = normal
		if len(events) > 5 {
			limit = 5
		}
	}
	sort.Slice(events, func(i, j int) bool { return newerEvent(&events[i], &events[j]) })
	if len(events) == 0 {
		return []string{"none (events expire after about an hour; the pod states above keep the last error messages)"}
	}
	now := d.now()
	var lines []string
	for i, e := range events {
		if i == limit {
			lines = append(lines, fmt.Sprintf("(%d older events not shown)", len(events)-limit))
			break
		}
		count := ""
		if e.Count > 1 {
			count = fmt.Sprintf(" (x%d)", e.Count)
		}
		lines = append(lines, fmt.Sprintf("%s ago %s %s %s/%s: %s%s", age(now.Sub(lastSeen(e))), e.Type, e.Reason,
			e.InvolvedObject.Kind, e.InvolvedObject.Name, oneLine(e.Message, 300), count))
	}
	return lines
}

func shortErr(err error) string {
	if apierrors.IsForbidden(err) {
		return "forbidden by RBAC"
	}
	return oneLine(err.Error(), 120)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
