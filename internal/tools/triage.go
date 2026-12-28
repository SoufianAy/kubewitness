package tools

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/SoufianAy/kubewitness/internal/redact"
)

type clusterTriageIn struct {
	Namespace string `json:"namespace,omitempty" jsonschema:"limit the triage to one namespace; empty means every namespace in scope"`
	Limit     int64  `json:"limit,omitempty" jsonschema:"maximum number of problems listed; default 20, max 50"`
}

// triageProblem is one broken thing, usually a workload, with the most
// severe finding about it and the call that investigates it further.
type triageProblem struct {
	sev   severity
	what  string // e.g. "Deployment shop/checkout"
	text  string
	pods  int
	total int
	next  string
}

// workloadRef identifies the top-level controller of a pod.
type workloadRef struct {
	kind, namespace, name string
}

func (w workloadRef) String() string { return w.kind + " " + w.namespace + "/" + w.name }

func registerClusterTriage(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "cluster_triage",
		Description: "First look at a cluster or namespace: what is broken right now, most severe first. Groups unhealthy pods by " +
			"their workload and names the cause (crash loop, image pull, scheduling, probes, config), and adds nodes that are not " +
			"Ready, workloads below their desired replicas, autoscaling failures, failed Jobs, PVCs, certificate expiry and the most frequent warning events. " +
			"Each problem names the call to investigate it further. Use it when the question is \"what is wrong?\" without a specific workload.",
		Annotations: readOnly("Cluster triage"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in clusterTriageIn) (*mcp.CallToolResult, any, error) {
		namespaces, scopeLabel, err := d.triageNamespaces(ctx, in.Namespace)
		if err != nil {
			return nil, nil, err
		}
		t := &triage{d: d, now: d.now(), owners: map[types.UID]workloadRef{}, reasons: map[string]int{}}
		for _, ns := range namespaces {
			if err := t.collect(ctx, ns); err != nil {
				return nil, nil, explain(err)
			}
		}
		if in.Namespace == "" && !d.Policy.Scoped() {
			t.nodes(ctx)
			t.openShift(ctx)
			t.scaling(ctx)
		}
		if d.Metrics != nil {
			t.alerts(ctx, in.Namespace)
		}
		return d.text(t.render(scopeLabel, int(clamp(in.Limit, 20, 50)))), nil, nil
	})
}

// triageNamespaces returns the namespaces to look at; "" stands for all.
func (d *Deps) triageNamespaces(ctx context.Context, ns string) ([]string, string, error) {
	if ns != "" {
		if err := d.Policy.CheckNamespace(ns); err != nil {
			return nil, "", err
		}
		return []string{ns}, "namespace " + ns, nil
	}
	if !d.Policy.Scoped() {
		// Users of OpenShift projects often may not list pods cluster-wide;
		// their projects are the namespaces they can see.
		_, err := d.Clients.Typed.CoreV1().Pods("").List(ctx, metav1.ListOptions{Limit: 1})
		if !apierrors.IsForbidden(err) {
			return []string{""}, "all namespaces", nil
		}
		projects, perr := d.projectNames(ctx)
		if perr != nil || len(projects) == 0 {
			return []string{""}, "all namespaces", nil
		}
		return projects, "projects " + strings.Join(projects, ", "), nil
	}
	var names []string
	list, err := d.Clients.Typed.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err == nil {
		for _, n := range list.Items {
			names = append(names, n.Name)
		}
	} else if names, err = d.projectNames(ctx); err != nil {
		// Without a namespace list the patterns cannot be expanded.
		return nil, "", d.Policy.CheckNamespace("")
	}
	var out []string
	for _, n := range names {
		if d.Policy.CheckNamespace(n) == nil {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return nil, "", fmt.Errorf("no existing namespace matches the configured scope (%s)", strings.Join(d.Policy.Namespaces, ", "))
	}
	return out, "namespaces " + strings.Join(out, ", "), nil
}

type triage struct {
	d        *Deps
	now      time.Time
	problems []*triageProblem
	owners   map[types.UID]workloadRef // ReplicaSet or Job uid -> top-level controller
	covered  map[workloadRef]bool
	// latest FailedCreate event per workload
	createFail map[workloadRef]*corev1.Event

	podsTotal, podsHealthy int
	nodeLines              []string
	reasons                map[string]int // warning event reasons in the last hour
	notes                  []string       // what could not be read
}

func (t *triage) add(p *triageProblem) { t.problems = append(t.problems, p) }

func (t *triage) note(what string, err error) {
	t.notes = append(t.notes, fmt.Sprintf("%s: %s", what, shortErr(err)))
}

// collect reads one namespace ("" for all). Only the pod list is required;
// everything else adds context and is skipped when RBAC hides it.
func (t *triage) collect(ctx context.Context, ns string) error {
	core, apps, batch := t.d.Clients.Typed.CoreV1(), t.d.Clients.Typed.AppsV1(), t.d.Clients.Typed.BatchV1()
	if t.covered == nil {
		t.covered = map[workloadRef]bool{}
		t.createFail = map[workloadRef]*corev1.Event{}
	}

	if rss, err := apps.ReplicaSets(ns).List(ctx, metav1.ListOptions{}); err == nil {
		for _, rs := range rss.Items {
			t.owners[rs.UID] = controllerOf(rs.Namespace, rs.OwnerReferences, workloadRef{"ReplicaSet", rs.Namespace, rs.Name})
		}
	} else {
		t.note("ReplicaSets", err)
	}
	rcs, rcErr := core.ReplicationControllers(ns).List(ctx, metav1.ListOptions{})
	if rcErr == nil {
		for _, rc := range rcs.Items {
			t.owners[rc.UID] = controllerOf(rc.Namespace, rc.OwnerReferences, workloadRef{"ReplicationController", rc.Namespace, rc.Name})
		}
	}
	jobs, err := batch.Jobs(ns).List(ctx, metav1.ListOptions{})
	if err == nil {
		for _, j := range jobs.Items {
			t.owners[j.UID] = controllerOf(j.Namespace, j.OwnerReferences, workloadRef{"Job", j.Namespace, j.Name})
		}
	} else {
		t.note("Jobs", err)
	}

	// Warning events, before the replica checks: FailedCreate explains
	// workloads without pods.
	if evs, err := core.Events(ns).List(ctx, metav1.ListOptions{FieldSelector: "type=Warning"}); err == nil {
		for i := range evs.Items {
			e := &evs.Items[i]
			if at := lastSeen(*e); e.Type != corev1.EventTypeWarning || at.After(t.now) || t.now.Sub(at) > time.Hour {
				continue
			}
			t.reasons[e.Reason] += int(max(e.Count, 1))
			if ref, ok := t.owners[e.InvolvedObject.UID]; ok && e.Reason == "FailedCreate" && (t.createFail[ref] == nil || newerEvent(e, t.createFail[ref])) {
				// Do not retain the entire EventList for each namespace.
				failure := *e
				t.createFail[ref] = &failure
			}
		}
	} else {
		t.note("Events", err)
	}

	pods, err := core.Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	t.pods(pods.Items)
	t.horizontalScaling(ctx, ns)
	t.certificates(ctx, ns)

	if deps, err := apps.Deployments(ns).List(ctx, metav1.ListOptions{}); err == nil {
		for _, x := range deps.Items {
			t.replicaGap(workloadRef{"Deployment", x.Namespace, x.Name}, replicas(x.Spec.Replicas), x.Status.AvailableReplicas, x.Spec.Paused)
		}
	} else {
		t.note("Deployments", err)
	}
	if sts, err := apps.StatefulSets(ns).List(ctx, metav1.ListOptions{}); err == nil {
		for _, x := range sts.Items {
			t.replicaGap(workloadRef{"StatefulSet", x.Namespace, x.Name}, replicas(x.Spec.Replicas), x.Status.AvailableReplicas, false)
		}
	} else {
		t.note("StatefulSets", err)
	}
	if dss, err := apps.DaemonSets(ns).List(ctx, metav1.ListOptions{}); err == nil {
		for _, x := range dss.Items {
			t.replicaGap(workloadRef{"DaemonSet", x.Namespace, x.Name}, x.Status.DesiredNumberScheduled, x.Status.NumberAvailable, false)
		}
	} else {
		t.note("DaemonSets", err)
	}
	if rcErr == nil {
		for i := range rcs.Items {
			rc := &rcs.Items[i]
			if ref, ok := dcOwner(rc); ok && replicas(rc.Spec.Replicas) > 0 {
				t.replicaGap(ref, replicas(rc.Spec.Replicas), rc.Status.AvailableReplicas, false)
			}
		}
	}
	if jobs != nil {
		t.failedJobs(jobs.Items)
	}

	if pvcs, err := core.PersistentVolumeClaims(ns).List(ctx, metav1.ListOptions{}); err == nil {
		t.storageReview(pvcs.Items, pods.Items)
		for _, p := range pvcs.Items {
			if p.Status.Phase == corev1.ClaimPending && t.now.Sub(p.CreationTimestamp.Time) > time.Minute {
				t.add(&triageProblem{sev: sevWarning, what: fmt.Sprintf("PersistentVolumeClaim %s/%s", p.Namespace, p.Name),
					text: fmt.Sprintf("Pending for %s (storage class %s)", age(t.now.Sub(p.CreationTimestamp.Time)), orDefault(ptrValue(p.Spec.StorageClassName), "default")),
					next: fmt.Sprintf("list_events kind=pvc name=%s namespace=%s", p.Name, p.Namespace)})
			}
		}
	} else {
		t.note("PersistentVolumeClaims", err)
	}

	return nil
}

// pods groups unhealthy pods by their workload and keeps the most severe
// finding of each group.
func (t *triage) pods(items []corev1.Pod) {
	type group struct {
		ref        workloadRef
		sev        severity
		text       string
		bad, total int
	}
	groups := map[workloadRef]*group{}
	var order []workloadRef
	for i := range items {
		p := &items[i]
		ref := t.podOwner(p)
		g, ok := groups[ref]
		if !ok {
			g = &group{ref: ref, sev: -1}
			groups[ref] = g
			order = append(order, ref)
		}
		g.total++
		t.podsTotal++
		if podHealthy(p) {
			t.podsHealthy++
			continue
		}
		r := newReport()
		analyzePod(r, p, t.now)
		sev, text := sevWarning, ""
		for _, f := range r.findings {
			if text == "" || f.sev > sev {
				sev, text = f.sev, f.text
			}
		}
		if text == "" {
			if t.now.Sub(p.CreationTimestamp.Time) < 2*time.Minute {
				continue // still starting
			}
			text = fmt.Sprintf("Pod is %s", podSummaryTyped(p))
		}
		g.bad++
		if g.sev < 0 || sev > g.sev {
			g.sev, g.text = sev, text
		}
	}
	for _, ref := range order {
		g := groups[ref]
		if g.bad == 0 {
			continue
		}
		t.covered[ref] = true
		kind := ref.kind
		if kind == "Pod" {
			kind = "pod"
		}
		t.add(&triageProblem{sev: g.sev, what: ref.String(), text: g.text, pods: g.bad, total: g.total,
			next: fmt.Sprintf("diagnose_workload kind=%s name=%s namespace=%s", kind, ref.name, ref.namespace)})
	}
}

func (t *triage) podOwner(p *corev1.Pod) workloadRef {
	for _, o := range p.OwnerReferences {
		if o.Controller == nil || !*o.Controller {
			continue
		}
		if ref, ok := t.owners[o.UID]; ok {
			return ref
		}
		return workloadRef{o.Kind, p.Namespace, o.Name}
	}
	return workloadRef{"Pod", p.Namespace, p.Name}
}

// controllerOf resolves a ReplicaSet to its Deployment or a Job to its CronJob.
func controllerOf(ns string, refs []metav1.OwnerReference, self workloadRef) workloadRef {
	for _, o := range refs {
		if o.Controller != nil && *o.Controller {
			return workloadRef{o.Kind, ns, o.Name}
		}
	}
	return self
}

// replicaGap reports workloads below their desired replicas whose pods did
// not explain it already, e.g. because no pod could be created at all.
func (t *triage) replicaGap(ref workloadRef, desired, available int32, paused bool) {
	if t.covered[ref] || available >= desired {
		return
	}
	text := fmt.Sprintf("%d of %d replicas available and no unhealthy pod explains it (quota, admission or a controller problem?)", available, desired)
	sev := sevWarning
	msg := ""
	if e := t.createFail[ref]; e != nil {
		msg = e.Message
	}
	switch {
	case strings.Contains(msg, sccRejected):
		sev = sevError
		text = fmt.Sprintf("%d of %d replicas available: OpenShift SecurityContextConstraints reject the pods", available, desired)
		if reasons := sccReasons(msg); len(reasons) > 0 {
			text += " (" + reasons[0] + ")"
		}
	case msg != "":
		sev = sevError
		text = fmt.Sprintf("%d of %d replicas available: pods cannot be created: %s", available, desired, oneLine(msg, 200))
	case paused:
		text = fmt.Sprintf("%d of %d replicas available and the rollout is paused", available, desired)
	}
	t.add(&triageProblem{sev: sev, what: ref.String(), text: text,
		next: fmt.Sprintf("diagnose_workload kind=%s name=%s namespace=%s", ref.kind, ref.name, ref.namespace)})
}

func (t *triage) failedJobs(jobs []batchv1.Job) {
	latest := map[workloadRef]*batchv1.Job{} // newest Job per CronJob
	for i := range jobs {
		j := &jobs[i]
		ref := t.owners[j.UID]
		if ref.kind == "CronJob" {
			if cur, ok := latest[ref]; !ok || j.CreationTimestamp.After(cur.CreationTimestamp.Time) {
				latest[ref] = j
			}
			continue
		}
		t.jobProblem(workloadRef{"Job", j.Namespace, j.Name}, j)
	}
	for ref, j := range latest {
		t.jobProblem(ref, j)
	}
}

func (t *triage) jobProblem(ref workloadRef, j *batchv1.Job) {
	if t.covered[ref] {
		return
	}
	for _, c := range j.Status.Conditions {
		if c.Type == "Failed" && c.Status == corev1.ConditionTrue {
			what := ref.String()
			if ref.kind == "CronJob" {
				what += " (last run " + j.Name + ")"
			}
			t.add(&triageProblem{sev: sevError, what: what, text: fmt.Sprintf("Job failed (%s): %s", c.Reason, oneLine(c.Message, 200)),
				next: fmt.Sprintf("diagnose_workload kind=%s name=%s namespace=%s", ref.kind, ref.name, ref.namespace)})
			return
		}
	}
}

// nodes summarizes node health; only when the whole cluster is in scope.
func (t *triage) nodes(ctx context.Context) {
	list, err := t.d.Clients.Typed.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		t.note("Nodes", err)
		return
	}
	ready := 0
	for _, n := range list.Items {
		isReady := false
		for _, c := range n.Status.Conditions {
			switch {
			case c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue:
				isReady = true
			case c.Type == corev1.NodeReady:
				t.add(&triageProblem{sev: sevError, what: "Node " + n.Name, text: fmt.Sprintf("not Ready (%s): %s", c.Reason, oneLine(c.Message, 200)),
					next: "node_capacity"})
			case c.Status == corev1.ConditionTrue:
				t.add(&triageProblem{sev: sevWarning, what: "Node " + n.Name, text: fmt.Sprintf("reports %s: %s", c.Type, oneLine(c.Message, 200)),
					next: "node_capacity"})
			}
		}
		if isReady {
			ready++
		}
		if n.Spec.Unschedulable {
			t.add(&triageProblem{sev: sevInfo, what: "Node " + n.Name, text: "cordoned (unschedulable)", next: "node_capacity"})
		}
	}
	t.nodeLines = append(t.nodeLines, fmt.Sprintf("Nodes: %d, %d Ready", len(list.Items), ready))
}

func (t *triage) render(scope string, limit int) string {
	sort.SliceStable(t.problems, func(i, j int) bool {
		if t.problems[i].sev != t.problems[j].sev {
			return t.problems[i].sev > t.problems[j].sev
		}
		return t.problems[i].what < t.problems[j].what
	})
	count := map[severity]int{}
	for _, p := range t.problems {
		count[p.sev]++
	}

	var b strings.Builder
	state := "OK: nothing needs attention"
	if len(t.notes) > 0 {
		state = "no problems found in the available evidence (partial coverage)"
	}
	if len(t.problems) > 0 {
		state = fmt.Sprintf("%d errors, %d warnings, %d info", count[sevError], count[sevWarning], count[sevInfo])
	}
	fmt.Fprintf(&b, "Cluster triage (%s): %s\n", scope, state)
	for _, l := range t.nodeLines {
		b.WriteString(l + "\n")
	}
	fmt.Fprintf(&b, "Pods: %d, %d healthy or completed\n", t.podsTotal, t.podsHealthy)

	if len(t.problems) > 0 {
		b.WriteString("\nProblems, most severe first:\n")
		for i, p := range t.problems {
			if i == limit {
				fmt.Fprintf(&b, "(%d more not shown; raise limit or narrow by namespace)\n", len(t.problems)-limit)
				break
			}
			pods := ""
			if p.total > 0 {
				pods = fmt.Sprintf(" (%d of %d pods)", p.pods, p.total)
			}
			fmt.Fprintf(&b, "- [%s] %s%s: %s\n", p.sev, p.what, pods, oneLine(p.text, 240))
			if p.next != "" {
				fmt.Fprintf(&b, "    next: %s\n", p.next)
			}
		}
	}

	if len(t.reasons) > 0 {
		reasons := sortedKeys(t.reasons)
		sort.SliceStable(reasons, func(i, j int) bool { return t.reasons[reasons[i]] > t.reasons[reasons[j]] })
		if len(reasons) > 8 {
			reasons = reasons[:8]
		}
		var parts []string
		for _, r := range reasons {
			parts = append(parts, fmt.Sprintf("%s %d", r, t.reasons[r]))
		}
		fmt.Fprintf(&b, "\nWarning events in the last hour: %s\n", strings.Join(parts, ", "))
	}
	if len(t.notes) > 0 {
		b.WriteString("\nNot checked (RBAC, API errors or incomplete status): " + strings.Join(t.notes, "; ") + "\n")
	}
	return redact.Text(b.String())
}

func ptrValue(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
