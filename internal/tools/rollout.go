package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/SoufianAy/kubewitness/internal/redact"
)

type rolloutHistoryIn struct {
	Kind             string `json:"kind" jsonschema:"Deployment, StatefulSet or DaemonSet (deploy, sts, ds work too)"`
	Name             string `json:"name" jsonschema:"name of the workload"`
	Namespace        string `json:"namespace" jsonschema:"namespace of the workload"`
	Limit            int64  `json:"limit,omitempty" jsonschema:"number of revisions, newest first; default 5, max 20"`
	Compare          bool   `json:"compare,omitempty" jsonschema:"compare current revision with a healthy or explicit baseline"`
	BaselineRevision int64  `json:"baselineRevision,omitempty" jsonschema:"revision known to be healthy; implies compare"`
}

// revisionInfo is one revision of a workload's pod template.
type revisionInfo struct {
	number   int64
	name     string // ReplicaSet or ControllerRevision
	created  metav1.Time
	template *corev1.PodTemplateSpec
	status   string // e.g. "2/2 ready" for ReplicaSets
	ready    bool
	cause    string // kubernetes.io/change-cause
}

func registerRolloutHistory(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "get_rollout_history",
		Description: "Show the revisions of a Deployment, StatefulSet or DaemonSet, newest first, and what changed in the pod " +
			"template from one revision to the next: images, commands, env vars (names only, values are never shown), " +
			"resources, probes, volumes, labels. Use it to answer \"what changed before it broke?\".",
		Annotations: readOnly("Rollout history"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in rolloutHistoryIn) (*mcp.CallToolResult, any, error) {
		if in.Namespace == "" || in.Name == "" {
			return nil, nil, fmt.Errorf("namespace and name are required")
		}
		if err := d.Policy.CheckNamespace(in.Namespace); err != nil {
			return nil, nil, err
		}
		kind, err := workloadKind(in.Kind)
		if err != nil {
			return nil, nil, err
		}
		var revs []revisionInfo
		switch kind {
		case "Deployment":
			revs, err = d.deploymentRevisions(ctx, in.Namespace, in.Name)
		case "StatefulSet", "DaemonSet":
			revs, err = d.controllerRevisions(ctx, kind, in.Namespace, in.Name)
		default:
			return nil, nil, fmt.Errorf("rollout history exists for Deployments, StatefulSets and DaemonSets, not %s", kind)
		}
		if err != nil {
			return nil, nil, explain(err)
		}
		if in.Compare || in.BaselineRevision != 0 {
			r, err := d.compareRollout(ctx, in, revs)
			if err != nil {
				return nil, nil, err
			}
			return d.text(r.String()), nil, nil
		}
		return d.text(d.renderHistory(kind, in, revs)), nil, nil
	})
}

func (d *Deps) deploymentRevisions(ctx context.Context, ns, name string) ([]revisionInfo, error) {
	apps := d.Clients.Typed.AppsV1()
	dep, err := apps.Deployments(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	list, err := apps.ReplicaSets(ns).List(ctx, selectorOptions(dep.Spec.Selector))
	if err != nil {
		return nil, err
	}
	var revs []revisionInfo
	for i := range list.Items {
		rs := &list.Items[i]
		if !ownedBy(rs.OwnerReferences, dep.UID) {
			continue
		}
		revs = append(revs, revisionInfo{
			number: revision(rs), name: "ReplicaSet " + rs.Name, created: rs.CreationTimestamp,
			template: &rs.Spec.Template, cause: rs.Annotations["kubernetes.io/change-cause"],
			status: fmt.Sprintf("%d/%d ready", rs.Status.ReadyReplicas, replicas(rs.Spec.Replicas)),
			ready: rs.Status.ReadyReplicas > 0 && rs.Status.ReadyReplicas >= replicas(rs.Spec.Replicas) &&
				rs.Status.ObservedGeneration >= rs.Generation,
		})
	}
	return revs, nil
}

// controllerRevisions reads StatefulSet and DaemonSet history. Each
// ControllerRevision stores the pod template as a patch {"spec":{"template":...}}.
func (d *Deps) controllerRevisions(ctx context.Context, kind, ns, name string) ([]revisionInfo, error) {
	apps := d.Clients.Typed.AppsV1()
	var uid types.UID
	var sel *metav1.LabelSelector
	switch kind {
	case "StatefulSet":
		sts, err := apps.StatefulSets(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		uid, sel = sts.UID, sts.Spec.Selector
	default:
		ds, err := apps.DaemonSets(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		uid, sel = ds.UID, ds.Spec.Selector
	}
	list, err := apps.ControllerRevisions(ns).List(ctx, selectorOptions(sel))
	if err != nil {
		return nil, err
	}
	var revs []revisionInfo
	for i := range list.Items {
		cr := &list.Items[i]
		if !ownedBy(cr.OwnerReferences, uid) {
			continue
		}
		revs = append(revs, revisionInfo{
			number: cr.Revision, name: "ControllerRevision " + cr.Name, created: cr.CreationTimestamp,
			template: revisionTemplate(cr), cause: cr.Annotations["kubernetes.io/change-cause"],
		})
	}
	return revs, nil
}

func revisionTemplate(cr *appsv1.ControllerRevision) *corev1.PodTemplateSpec {
	var patch struct {
		Spec struct {
			Template corev1.PodTemplateSpec `json:"template"`
		} `json:"spec"`
	}
	if cr.Data.Raw == nil || json.Unmarshal(cr.Data.Raw, &patch) != nil {
		return nil
	}
	return &patch.Spec.Template
}

func (d *Deps) renderHistory(kind string, in rolloutHistoryIn, revs []revisionInfo) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s/%s: %d revisions\n", kind, in.Namespace, in.Name, len(revs))
	if len(revs) == 0 {
		b.WriteString("No revisions found: the workload has not created any yet.\n")
		return b.String()
	}
	sort.Slice(revs, func(i, j int) bool { return revs[i].number > revs[j].number })
	limit := int(clamp(in.Limit, 5, 20))
	now := d.now()
	for i, r := range revs {
		if i == limit {
			fmt.Fprintf(&b, "\n(%d older revisions not shown)\n", len(revs)-limit)
			break
		}
		label := ""
		if i == 0 {
			label = " (current)"
		}
		fmt.Fprintf(&b, "\nrevision %d%s, %s", r.number, label, r.name)
		if !r.created.IsZero() {
			fmt.Fprintf(&b, ", created %s ago", age(now.Sub(r.created.Time)))
		}
		if r.status != "" {
			b.WriteString(", " + r.status)
		}
		b.WriteString("\n")
		if r.cause != "" {
			fmt.Fprintf(&b, "  change cause: %s\n", oneLine(redact.Text(r.cause), 200))
		}
		if r.template != nil {
			fmt.Fprintf(&b, "  images: %s\n", images(&r.template.Spec))
		}
		if i+1 < len(revs) {
			changes := templateDiff(revs[i+1].template, r.template)
			if len(changes) == 0 {
				fmt.Fprintf(&b, "  changes since revision %d: none in the pod template (for example a rollback or a restart annotation)\n", revs[i+1].number)
				continue
			}
			fmt.Fprintf(&b, "  changes since revision %d:\n", revs[i+1].number)
			for _, c := range changes {
				b.WriteString("    - " + c + "\n")
			}
		}
	}
	return redact.Text(b.String())
}

// templateDiff lists what changed between two pod templates in terms an
// operator would use. Env values are never compared in the output, only
// reported as changed.
func templateDiff(old, cur *corev1.PodTemplateSpec) []string {
	if old == nil || cur == nil {
		return []string{"pod template not available for comparison"}
	}
	var out []string
	add := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }

	oldC := containerMap(old.Spec)
	curC := containerMap(cur.Spec)
	for _, name := range sortedKeys(curC) {
		c := curC[name]
		o, ok := oldC[name]
		if !ok {
			add("container %s added (image %s)", name, c.Image)
			continue
		}
		if o.Image != c.Image {
			add("container %s: image %s -> %s", name, o.Image, c.Image)
		}
		if !reflect.DeepEqual(o.Command, c.Command) || !reflect.DeepEqual(o.Args, c.Args) {
			add("container %s: command or args changed", name)
		}
		out = append(out, envDiff(name, o.Env, c.Env)...)
		if !reflect.DeepEqual(o.EnvFrom, c.EnvFrom) {
			add("container %s: envFrom changed", name)
		}
		if !reflect.DeepEqual(o.Resources, c.Resources) {
			add("container %s: resources %s -> %s", name, resourcesString(o.Resources), resourcesString(c.Resources))
		}
		for _, p := range []struct {
			kind     string
			old, cur *corev1.Probe
		}{{"liveness", o.LivenessProbe, c.LivenessProbe}, {"readiness", o.ReadinessProbe, c.ReadinessProbe}, {"startup", o.StartupProbe, c.StartupProbe}} {
			switch {
			case p.old == nil && p.cur != nil:
				add("container %s: %s probe added (%s)", name, p.kind, describeProbe(p.cur))
			case p.old != nil && p.cur == nil:
				add("container %s: %s probe removed", name, p.kind)
			case !reflect.DeepEqual(p.old, p.cur):
				add("container %s: %s probe %s -> %s", name, p.kind, describeProbe(p.old), describeProbe(p.cur))
			}
		}
		if !reflect.DeepEqual(o.Ports, c.Ports) {
			add("container %s: ports changed", name)
		}
		if !reflect.DeepEqual(o.VolumeMounts, c.VolumeMounts) {
			add("container %s: volume mounts changed", name)
		}
		if !reflect.DeepEqual(o.SecurityContext, c.SecurityContext) {
			add("container %s: securityContext changed", name)
		}
	}
	for _, name := range sortedKeys(oldC) {
		if _, ok := curC[name]; !ok {
			add("container %s removed", name)
		}
	}

	oldRefs, currentRefs := collectRefs(&old.Spec), collectRefs(&cur.Spec)
	for _, refs := range []struct {
		kind          string
		before, after []string
	}{
		{"ConfigMap", sortedKeys(oldRefs.configMaps), sortedKeys(currentRefs.configMaps)},
		{"Secret", sortedKeys(oldRefs.secrets), sortedKeys(currentRefs.secrets)},
		{"PVC", sortedKeys(oldRefs.pvcs), sortedKeys(currentRefs.pvcs)},
	} {
		if !reflect.DeepEqual(refs.before, refs.after) {
			add("%s references: %s -> %s", refs.kind, orDefault(strings.Join(refs.before, ", "), "none"),
				orDefault(strings.Join(refs.after, ", "), "none"))
		}
	}
	oldV, curV := volumeNames(old.Spec), volumeNames(cur.Spec)
	for _, v := range sortedKeys(curV) {
		if !oldV[v] {
			add("volume %s added", v)
		}
	}
	for _, v := range sortedKeys(oldV) {
		if !curV[v] {
			add("volume %s removed", v)
		}
	}
	if old.Spec.ServiceAccountName != cur.Spec.ServiceAccountName {
		add("serviceAccountName %q -> %q", old.Spec.ServiceAccountName, cur.Spec.ServiceAccountName)
	}
	if !reflect.DeepEqual(old.Spec.NodeSelector, cur.Spec.NodeSelector) || !reflect.DeepEqual(old.Spec.Affinity, cur.Spec.Affinity) ||
		!reflect.DeepEqual(old.Spec.Tolerations, cur.Spec.Tolerations) {
		add("scheduling constraints changed (nodeSelector, affinity or tolerations)")
	}
	if !reflect.DeepEqual(withoutHash(old.Labels), withoutHash(cur.Labels)) {
		add("pod labels changed")
	}
	if !reflect.DeepEqual(old.Annotations, cur.Annotations) {
		keys := map[string]bool{}
		for k, v := range cur.Annotations {
			if old.Annotations[k] != v {
				keys[k] = true
			}
		}
		for k := range old.Annotations {
			if _, ok := cur.Annotations[k]; !ok {
				keys[k] = true
			}
		}
		add("pod annotations changed: %s", strings.Join(sortedKeys(keys), ", "))
	}
	return out
}

func containerMap(spec corev1.PodSpec) map[string]corev1.Container {
	m := map[string]corev1.Container{}
	for _, c := range spec.InitContainers {
		m["init:"+c.Name] = c
	}
	for _, c := range spec.Containers {
		m[c.Name] = c
	}
	return m
}

func envDiff(container string, old, cur []corev1.EnvVar) []string {
	index := func(env []corev1.EnvVar) map[string]corev1.EnvVar {
		m := map[string]corev1.EnvVar{}
		for _, e := range env {
			m[e.Name] = e
		}
		return m
	}
	o, c := index(old), index(cur)
	var added, removed, changed []string
	for _, k := range sortedKeys(c) {
		if prev, ok := o[k]; !ok {
			added = append(added, k)
		} else if !reflect.DeepEqual(prev, c[k]) {
			changed = append(changed, k)
		}
	}
	for _, k := range sortedKeys(o) {
		if _, ok := c[k]; !ok {
			removed = append(removed, k)
		}
	}
	var out []string
	for _, x := range []struct {
		what  string
		names []string
	}{{"added", added}, {"removed", removed}, {"changed", changed}} {
		if len(x.names) > 0 {
			out = append(out, fmt.Sprintf("container %s: env %s %s", container, x.what, strings.Join(x.names, ", ")))
		}
	}
	return out
}

func resourcesString(r corev1.ResourceRequirements) string {
	part := func(l corev1.ResourceList) string {
		var s []string
		for _, k := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
			if q, ok := l[k]; ok {
				s = append(s, string(k)+"="+q.String())
			}
		}
		if len(s) == 0 {
			return "none"
		}
		return strings.Join(s, ",")
	}
	return "requests " + part(r.Requests) + " limits " + part(r.Limits)
}

func volumeNames(spec corev1.PodSpec) map[string]bool {
	m := map[string]bool{}
	for _, v := range spec.Volumes {
		m[v.Name] = true
	}
	return m
}

func withoutHash(l map[string]string) map[string]string {
	m := map[string]string{}
	for k, v := range l {
		if k != "pod-template-hash" && k != "controller-revision-hash" {
			m[k] = v
		}
	}
	return m
}
