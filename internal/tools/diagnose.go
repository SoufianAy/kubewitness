package tools

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type diagnoseWorkloadIn struct {
	Kind      string `json:"kind" jsonschema:"Deployment, StatefulSet, DaemonSet, ReplicaSet, Job, CronJob, Pod or DeploymentConfig (OpenShift); kubectl short names (deploy, sts, ds, rs, cj, po, dc) work too"`
	Name      string `json:"name" jsonschema:"name of the workload"`
	Namespace string `json:"namespace" jsonschema:"namespace of the workload"`
}

// target is the workload under diagnosis, normalised across kinds.
type target struct {
	kind, name, ns string
	healthy        bool
	state          string // headline word, e.g. READY, FAILED
	status         string // headline detail
	template       *corev1.PodTemplateSpec
	selector       *metav1.LabelSelector
	owners         map[types.UID]bool // pods owned by one of these belong to the workload
	events         map[string]bool    // "Kind/name" of objects whose events matter
	pod            *corev1.Pod        // set when the target is a single pod
	claimTemplates []string           // StatefulSet volumeClaimTemplates
	createFailure  string             // active FailedCreate controller condition
	failures       []string           // messages of pod creation failures
}

const (
	maxDetailedPods = 10
	// Infer a loop between restarts only for a currently unready container.
	crashLoopRestarts = 3
	crashLoopWindow   = 15 * time.Minute
)

func registerDiagnoseWorkload(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "diagnose_workload",
		Description: "Answer \"why is this workload not working?\" in one call. For a Deployment, StatefulSet, DaemonSet, ReplicaSet, Job, " +
			"CronJob, Pod or OpenShift DeploymentConfig it correlates the rollout state and revisions, every pod's container states (waiting reasons and messages, " +
			"last exit codes, OOMKills, restarts), scheduling failures, candidate nodes, Pod template drift, failing probes, referenced ConfigMaps, PVCs, " +
			"StorageClasses and the ServiceAccount, Services selecting the pods and their endpoints, credentials set as literal env " +
			"values, horizontal autoscaling, quota rejections, OpenShift SecurityContextConstraint rejections, and recent events. Returns findings ordered by severity, then the evidence. Use it first for a broken workload; " +
			"use get_pod_logs for crash details.",
		Annotations: readOnly("Diagnose workload"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in diagnoseWorkloadIn) (*mcp.CallToolResult, any, error) {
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
		r := newReport()
		t := &target{kind: kind, name: in.Name, ns: in.Namespace, owners: map[types.UID]bool{}, events: map[string]bool{kind + "/" + in.Name: true}}
		if err := d.loadTarget(ctx, t, r); err != nil {
			return nil, nil, explain(err)
		}
		snapshot, err := d.diagnose(ctx, t, r, true)
		if err != nil {
			return nil, nil, explain(err)
		}
		checkDrift(t, snapshot.pods, r)
		d.checkPlacement(ctx, snapshot.pods, r)
		d.checkQuota(ctx, t, r, snapshot.events, time.Hour)
		d.checkHPAs(ctx, t, r)
		return d.text(r.String()), nil, nil
	})
}

func workloadKind(s string) (string, error) {
	k := strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(s), ".apps"), ".batch"))
	switch k {
	case "deployment", "deployments", "deploy":
		return "Deployment", nil
	case "statefulset", "statefulsets", "sts":
		return "StatefulSet", nil
	case "daemonset", "daemonsets", "ds":
		return "DaemonSet", nil
	case "replicaset", "replicasets", "rs":
		return "ReplicaSet", nil
	case "job", "jobs":
		return "Job", nil
	case "cronjob", "cronjobs", "cj":
		return "CronJob", nil
	case "pod", "pods", "po":
		return "Pod", nil
	case "deploymentconfig", "deploymentconfigs", "dc", "deploymentconfig.apps.openshift.io":
		return "DeploymentConfig", nil
	}
	return "", fmt.Errorf("unsupported kind %q: use Deployment, StatefulSet, DaemonSet, ReplicaSet, Job, CronJob, Pod or DeploymentConfig "+
		"(for other resources use get_resource and list_events)", s)
}

func (d *Deps) loadTarget(ctx context.Context, t *target, r *report) error {
	apps := d.Clients.Typed.AppsV1()
	switch t.kind {
	case "Deployment":
		dep, err := apps.Deployments(t.ns).Get(ctx, t.name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		return d.loadDeployment(ctx, dep, t, r)
	case "StatefulSet":
		sts, err := apps.StatefulSets(t.ns).Get(ctx, t.name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		want, st := replicas(sts.Spec.Replicas), sts.Status
		t.template, t.selector, t.owners[sts.UID] = &sts.Spec.Template, sts.Spec.Selector, true
		t.healthy = st.ReadyReplicas >= want && st.UpdatedReplicas >= want
		t.status = fmt.Sprintf("%d/%d ready, %d updated", st.ReadyReplicas, want, st.UpdatedReplicas)
		if st.UpdateRevision != "" && st.CurrentRevision != st.UpdateRevision {
			t.status += fmt.Sprintf(", rolling from %s to %s", st.CurrentRevision, st.UpdateRevision)
			if !t.healthy && sts.Spec.PodManagementPolicy != appsv1.ParallelPodManagement {
				r.add(sevWarning, "Rolling update in progress with OrderedReady pod management: one pod that never becomes ready blocks all following pods")
			}
		}
		for _, c := range sts.Spec.VolumeClaimTemplates {
			t.claimTemplates = append(t.claimTemplates, c.Name)
		}
	case "DaemonSet":
		ds, err := apps.DaemonSets(t.ns).Get(ctx, t.name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		st := ds.Status
		t.template, t.selector, t.owners[ds.UID] = &ds.Spec.Template, ds.Spec.Selector, true
		t.healthy = st.NumberReady >= st.DesiredNumberScheduled && st.UpdatedNumberScheduled >= st.DesiredNumberScheduled && st.NumberMisscheduled == 0
		t.status = fmt.Sprintf("%d/%d ready, %d updated, %d unavailable, %d misscheduled",
			st.NumberReady, st.DesiredNumberScheduled, st.UpdatedNumberScheduled, st.NumberUnavailable, st.NumberMisscheduled)
		if st.DesiredNumberScheduled == 0 {
			r.add(sevWarning, "No node matches the DaemonSet (0 pods desired): check its nodeSelector, affinity and tolerations against node_capacity")
		}
	case "ReplicaSet":
		rs, err := apps.ReplicaSets(t.ns).Get(ctx, t.name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		want := replicas(rs.Spec.Replicas)
		t.template, t.selector, t.owners[rs.UID] = &rs.Spec.Template, rs.Spec.Selector, true
		t.healthy = rs.Status.ReadyReplicas >= want
		t.status = fmt.Sprintf("%d/%d ready", rs.Status.ReadyReplicas, want)
		for _, c := range rs.Status.Conditions {
			if c.Type == appsv1.ReplicaSetReplicaFailure && c.Status == corev1.ConditionTrue {
				t.replicaFailure(r, c.Reason, c.Message)
			}
		}
	case "Job":
		job, err := d.Clients.Typed.BatchV1().Jobs(t.ns).Get(ctx, t.name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		loadJob(job, t, r)
	case "CronJob":
		return d.loadCronJob(ctx, t, r)
	case "DeploymentConfig":
		return d.loadDeploymentConfig(ctx, t, r)
	case "Pod":
		pod, err := d.Clients.Typed.CoreV1().Pods(t.ns).Get(ctx, t.name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		t.pod = pod
		t.template = &corev1.PodTemplateSpec{ObjectMeta: pod.ObjectMeta, Spec: pod.Spec}
		t.healthy = podHealthy(pod)
		t.status = podSummaryTyped(pod)
		for _, o := range pod.OwnerReferences {
			if o.Controller != nil && *o.Controller {
				r.add(sevInfo, "Pod is managed by %s %s; diagnose that workload for rollout details", o.Kind, o.Name)
			}
		}
	}
	return nil
}

func (t *target) replicaFailure(r *report, reason, message string) {
	t.failures = append(t.failures, message)
	if reason == "FailedCreate" {
		t.createFailure = message
	}
	r.add(sevError, "Replica failure (%s): %s", reason, oneLine(message, 300))
}

func (d *Deps) loadDeployment(ctx context.Context, dep *appsv1.Deployment, t *target, r *report) error {
	want, st := replicas(dep.Spec.Replicas), dep.Status
	t.template, t.selector = &dep.Spec.Template, dep.Spec.Selector
	t.healthy = st.ReadyReplicas >= want && st.UpdatedReplicas >= want && st.AvailableReplicas >= want
	t.status = fmt.Sprintf("%d/%d ready, %d up-to-date, %d available", st.ReadyReplicas, want, st.UpdatedReplicas, st.AvailableReplicas)
	if want == 0 {
		r.add(sevInfo, "Deployment is scaled to 0 replicas")
	}
	if dep.Spec.Paused {
		r.add(sevWarning, "Rollout is paused (spec.paused=true): template changes are not rolled out")
	}
	for _, c := range st.Conditions {
		switch {
		case c.Type == appsv1.DeploymentProgressing && c.Reason == "ProgressDeadlineExceeded":
			r.add(sevError, "Rollout is stuck: %s", c.Message)
		case c.Type == appsv1.DeploymentReplicaFailure && c.Status == corev1.ConditionTrue:
			t.replicaFailure(r, c.Reason, c.Message)
		}
	}

	list, err := d.Clients.Typed.AppsV1().ReplicaSets(t.ns).List(ctx, selectorOptions(dep.Spec.Selector))
	if err != nil {
		return err
	}
	var owned []appsv1.ReplicaSet
	for _, rs := range list.Items {
		if ownedBy(rs.OwnerReferences, dep.UID) {
			owned = append(owned, rs)
			t.owners[rs.UID] = true
			t.events["ReplicaSet/"+rs.Name] = true
		}
	}
	sort.Slice(owned, func(i, j int) bool { return revision(&owned[i]) > revision(&owned[j]) })
	now := d.now()
	var lines []string
	for i := range owned {
		rs := &owned[i]
		if i == 3 {
			lines = append(lines, fmt.Sprintf("(%d older revisions not shown)", len(owned)-3))
			break
		}
		label := "old"
		if i == 0 {
			label = "current"
		}
		lines = append(lines, fmt.Sprintf("revision %d (%s), ReplicaSet %s: %d/%d ready, image %s, created %s ago",
			revision(rs), label, rs.Name, rs.Status.ReadyReplicas, replicas(rs.Spec.Replicas), images(&rs.Spec.Template.Spec),
			age(now.Sub(rs.CreationTimestamp.Time))))
	}
	if len(owned) > 1 && !t.healthy && owned[0].Status.ReadyReplicas == 0 && owned[1].Status.ReadyReplicas > 0 {
		r.add(sevWarning, "The current revision %d has no ready pods while revision %d still serves %d: the latest change probably caused the failure. "+
			"Compare both ReplicaSets with get_resource", revision(&owned[0]), revision(&owned[1]), owned[1].Status.ReadyReplicas)
	}
	r.section("Rollout", lines...)
	return nil
}

func loadJob(job *batchv1.Job, t *target, r *report) {
	t.template, t.selector, t.owners[job.UID] = &job.Spec.Template, job.Spec.Selector, true
	t.events["Job/"+job.Name] = true
	completions := int32(1)
	if job.Spec.Completions != nil {
		completions = *job.Spec.Completions
	}
	backoff := int32(6)
	if job.Spec.BackoffLimit != nil {
		backoff = *job.Spec.BackoffLimit
	}
	t.state, t.healthy = "RUNNING", true
	for _, c := range job.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobFailed:
			t.state, t.healthy = "FAILED", false
			r.add(sevError, "Job %s failed (%s): %s", job.Name, c.Reason, c.Message)
		case batchv1.JobComplete:
			t.state = "COMPLETE"
		case batchv1.JobSuspended:
			t.state = "SUSPENDED"
			r.add(sevInfo, "Job %s is suspended", job.Name)
		}
	}
	if t.state == "RUNNING" && job.Status.Failed > 0 {
		r.add(sevWarning, "Job %s has %d failed pods so far (backoffLimit %d)", job.Name, job.Status.Failed, backoff)
	}
	t.status = fmt.Sprintf("%d active, %d succeeded, %d failed (completions %d, backoffLimit %d)",
		job.Status.Active, job.Status.Succeeded, job.Status.Failed, completions, backoff)
}

func (d *Deps) loadCronJob(ctx context.Context, t *target, r *report) error {
	batch := d.Clients.Typed.BatchV1()
	cj, err := batch.CronJobs(t.ns).Get(ctx, t.name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	now := d.now()
	when := func(ts *metav1.Time) string {
		if ts == nil {
			return "never"
		}
		return age(now.Sub(ts.Time)) + " ago"
	}
	if cj.Spec.Suspend != nil && *cj.Spec.Suspend {
		r.add(sevWarning, "CronJob is suspended: no new Jobs are created")
	}
	t.template = &cj.Spec.JobTemplate.Spec.Template

	list, err := batch.Jobs(t.ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	var jobs []batchv1.Job
	for _, j := range list.Items {
		if ownedBy(j.OwnerReferences, cj.UID) {
			jobs = append(jobs, j)
		}
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].CreationTimestamp.After(jobs[j].CreationTimestamp.Time) })
	lines := []string{fmt.Sprintf("schedule %q, last scheduled %s, last successful %s",
		cj.Spec.Schedule, when(cj.Status.LastScheduleTime), when(cj.Status.LastSuccessfulTime))}
	for i, j := range jobs {
		if i == 5 {
			break
		}
		lines = append(lines, fmt.Sprintf("Job %s: %s, created %s ago", j.Name, jobState(&j), age(now.Sub(j.CreationTimestamp.Time))))
	}
	r.section("Schedule and recent Jobs", lines...)

	if len(jobs) == 0 {
		t.state, t.healthy = "NO JOBS YET", true
		t.status = "no Job has been created yet"
		return nil
	}
	loadJob(&jobs[0], t, r)
	t.status = fmt.Sprintf("latest Job %s: %s", jobs[0].Name, t.status)
	return nil
}

func jobState(j *batchv1.Job) string {
	for _, c := range j.Status.Conditions {
		if c.Status == corev1.ConditionTrue && (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) {
			if c.Reason != "" && c.Type == batchv1.JobFailed {
				return "Failed (" + c.Reason + ")"
			}
			return string(c.Type)
		}
	}
	return fmt.Sprintf("%d active, %d failed", j.Status.Active, j.Status.Failed)
}

type workloadSnapshot struct {
	pods   []corev1.Pod
	events []corev1.Event
}

// diagnose runs the checks that are the same for every kind.
func (d *Deps) diagnose(ctx context.Context, t *target, r *report, includeMetrics bool) (*workloadSnapshot, error) {
	pods, err := d.workloadPods(ctx, t)
	if err != nil {
		return nil, err
	}
	now := d.now()

	// Unhealthy pods first: they carry the evidence.
	sort.SliceStable(pods, func(i, j int) bool {
		hi, hj := podHealthy(&pods[i]), podHealthy(&pods[j])
		if hi != hj {
			return !hi
		}
		return pods[i].Name < pods[j].Name
	})
	var podLines []string
	nodes := map[string]bool{}
	for i := range pods {
		p := &pods[i]
		t.events["Pod/"+p.Name] = true
		healthy := podHealthy(p)
		if !healthy && p.Spec.NodeName != "" {
			nodes[p.Spec.NodeName] = true
		}
		lines := analyzePod(r, p, now)
		if i < maxDetailedPods {
			podLines = append(podLines, lines...)
		}
	}
	if len(pods) > maxDetailedPods {
		podLines = append(podLines, fmt.Sprintf("(%d more pods analysed but not listed)", len(pods)-maxDetailedPods))
	}
	if len(pods) == 0 && !t.healthy && t.kind != "Pod" && len(t.failures) == 0 {
		r.add(sevError, "No pods exist for this workload. Check creation events, quota, admission webhooks and the ServiceAccount")
	}
	r.section(fmt.Sprintf("Pods (%d)", len(pods)), podLines...)

	d.checkNodes(ctx, r, nodes)
	d.internalImages(ctx, r, pods)

	if t.template != nil {
		spec := &t.template.Spec
		d.checkReferences(ctx, t, r, spec, pods)
		checkLiteralCredentials(r, t.kind, spec)
		d.checkServices(ctx, t, r, pods)
	}

	events, err := d.eventsFor(ctx, t.ns, t.events)
	if err != nil {
		r.notChecked = append(r.notChecked, "events: "+shortErr(err))
	}
	// Old pod incarnations belong on the timeline, not in current findings.
	current := currentEvents(pods, events)
	cloudEventHints(r, current, pods)
	if includeMetrics && d.Metrics != nil && len(pods) > 0 {
		d.addUsage(ctx, t, r, pods)
	}

	if s := sccText(append(t.failures, sccEvent(current))...); s != "" {
		var spec *corev1.PodSpec
		if t.template != nil {
			spec = &t.template.Spec
		}
		d.explainSCC(ctx, r, t.ns, spec, s)
	}
	if err == nil {
		r.section("Recent events", d.formatEvents(current, 15)...)
	}

	if t.state == "" {
		t.state = "READY"
		if !t.healthy {
			t.state = "NOT READY"
		}
	}
	if t.healthy && r.hasErrors() && t.state == "READY" {
		t.state = "READY WITH ERRORS"
	}
	r.header = fmt.Sprintf("%s %s/%s: %s (%s)", t.kind, t.ns, t.name, t.state, t.status)
	return &workloadSnapshot{pods: pods, events: events}, nil
}

func currentEvents(pods []corev1.Pod, events []corev1.Event) []corev1.Event {
	current := map[string]*corev1.Pod{}
	for i := range pods {
		current[pods[i].Name] = &pods[i]
	}
	var out []corev1.Event
	for _, e := range events {
		ref := e.InvolvedObject
		if p := current[ref.Name]; ref.Kind == "Pod" && p != nil {
			if ref.UID != "" && p.UID != "" && p.UID != ref.UID {
				continue
			}
			if e.Reason == "FailedScheduling" && p.Spec.NodeName != "" {
				continue
			}
		}
		out = append(out, e)
	}
	return out
}

func (d *Deps) workloadPods(ctx context.Context, t *target) ([]corev1.Pod, error) {
	if t.pod != nil {
		return []corev1.Pod{*t.pod}, nil
	}
	if t.selector == nil || len(t.owners) == 0 {
		return nil, nil
	}
	list, err := d.Clients.Typed.CoreV1().Pods(t.ns).List(ctx, selectorOptions(t.selector))
	if err != nil {
		return nil, err
	}
	var pods []corev1.Pod
	for _, p := range list.Items {
		for _, o := range p.OwnerReferences {
			if t.owners[o.UID] {
				pods = append(pods, p)
				break
			}
		}
	}
	return pods, nil
}

// analyzePod adds findings for one pod and returns its evidence lines.
func analyzePod(r *report, p *corev1.Pod, now time.Time) []string {
	name := p.Name
	node := p.Spec.NodeName
	if node == "" {
		node = "none"
	}
	lines := []string{fmt.Sprintf("%s: %s, node %s, age %s", name, podSummaryTyped(p), node, age(now.Sub(p.CreationTimestamp.Time)))}

	if p.DeletionTimestamp != nil && now.Sub(p.DeletionTimestamp.Time) > 5*time.Minute {
		r.addPod(name, sevWarning, "Pod has been terminating for more than 5 minutes (finalizers: %s); its node may be unreachable",
			strings.Join(p.Finalizers, ", "))
	}
	if p.Status.Reason == "Evicted" {
		r.addPod(name, sevWarning, "Pod was evicted: %s", oneLine(p.Status.Message, 300))
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			msg := oneLine(c.Message, 400)
			if strings.Contains(msg, "Insufficient") {
				cpu, mem := podRequests(&p.Spec)
				msg += fmt.Sprintf(" The pod requests cpu %s and memory %s; compare with node_capacity", cpuString(cpu), memString(mem))
			}
			msg += schedulingHint(c.Message)
			r.addPod(name, sevError, "Pod cannot be scheduled (%s): %s", c.Reason, msg)
		}
	}

	specs := map[string]*corev1.Container{}
	for i := range p.Spec.InitContainers {
		specs[p.Spec.InitContainers[i].Name] = &p.Spec.InitContainers[i]
	}
	for i := range p.Spec.Containers {
		specs[p.Spec.Containers[i].Name] = &p.Spec.Containers[i]
	}
	for _, cs := range p.Status.InitContainerStatuses {
		if t := cs.State.Terminated; t != nil && t.ExitCode == 0 {
			continue // finished init containers are expected
		}
		lines = append(lines, "  "+analyzeContainer(r, p, &cs, specs[cs.Name], true, now))
	}
	for _, cs := range p.Status.ContainerStatuses {
		lines = append(lines, "  "+analyzeContainer(r, p, &cs, specs[cs.Name], false, now))
	}
	if len(p.Status.ContainerStatuses) == 0 && p.Status.Phase == corev1.PodPending && node != "none" &&
		now.Sub(p.CreationTimestamp.Time) > 5*time.Minute {
		r.addPod(name, sevWarning, "Pod is scheduled but its containers have not been created for more than 5 minutes: usually a volume that cannot be attached or mounted, see the events")
	}
	return lines
}

func analyzeContainer(r *report, p *corev1.Pod, cs *corev1.ContainerStatus, spec *corev1.Container, init bool, now time.Time) string {
	kind := "Container"
	if init {
		kind = "Init container"
	}
	image := cs.Image
	if spec != nil {
		image = spec.Image
	}
	detail := strings.ToLower(kind[:1]) + kind[1:] + " " + cs.Name + ": "
	last := cs.LastTerminationState.Terminated

	switch {
	case cs.State.Waiting != nil:
		w := cs.State.Waiting
		detail += "waiting " + w.Reason
		if w.Message != "" {
			detail += ": " + oneLine(w.Message, 300)
		}
		switch w.Reason {
		case "CrashLoopBackOff":
			msg := fmt.Sprintf("%s %s is crash-looping", kind, cs.Name)
			if last != nil {
				msg += fmt.Sprintf(": the last run exited with code %d (%s)", last.ExitCode, last.Reason)
				if last.Reason == "OOMKilled" {
					msg += memoryHint(spec)
				}
			}
			r.addPod(p.Name, sevError, "%s. Read the crash with get_pod_logs", msg)
		case "ImagePullBackOff", "ErrImagePull", "InvalidImageName", "ErrImageNeverPull":
			r.addPod(p.Name, sevError, "%s %s cannot pull image %s: %s", kind, cs.Name, image, oneLine(orDefault(w.Message, w.Reason), 300))
		case "CreateContainerConfigError", "CreateContainerError", "RunContainerError":
			r.addPod(p.Name, sevError, "%s %s cannot start (%s): %s", kind, cs.Name, w.Reason, oneLine(w.Message, 300))
		case "ContainerCreating", "PodInitializing":
			if now.Sub(p.CreationTimestamp.Time) > 5*time.Minute {
				r.addPod(p.Name, sevWarning, "Pod has been in %s for more than 5 minutes: usually a volume that cannot be mounted or a network (CNI) problem, see the events", w.Reason)
			}
		default:
			r.addPod(p.Name, sevWarning, "%s %s is waiting (%s): %s", kind, cs.Name, w.Reason, oneLine(w.Message, 300))
		}
	case cs.State.Terminated != nil:
		t := cs.State.Terminated
		detail += fmt.Sprintf("terminated with exit code %d (%s)", t.ExitCode, t.Reason)
		restarts := !init && p.Spec.RestartPolicy != corev1.RestartPolicyNever && cs.RestartCount > 0
		switch {
		case restarts && t.ExitCode != 0:
			// Between two restarts of a crash loop the container shows as terminated.
			msg := fmt.Sprintf("%s %s is crash-looping: the last run exited with code %d (%s)", kind, cs.Name, t.ExitCode, t.Reason)
			if t.Reason == "OOMKilled" {
				msg += memoryHint(spec)
			}
			r.addPod(p.Name, sevError, "%s. Read the crash with get_pod_logs", msg)
		case t.ExitCode != 0:
			hint := ""
			if t.Reason == "OOMKilled" {
				hint = memoryHint(spec)
			}
			r.addPod(p.Name, sevError, "%s %s exited with code %d (%s)%s", kind, cs.Name, t.ExitCode, t.Reason, hint)
		}
		if t.Message != "" {
			detail += "; termination message: " + oneLine(t.Message, 300)
		}
	case cs.State.Running != nil:
		detail += "running"
		if !init && !cs.Ready {
			detail += ", not ready"
			if spec != nil && spec.ReadinessProbe != nil {
				r.addPod(p.Name, sevError, "Container %s is running but its readiness probe fails (%s); the events show the probe error",
					cs.Name, describeProbe(spec.ReadinessProbe))
			} else {
				r.addPod(p.Name, sevWarning, "Container %s is running but not ready", cs.Name)
			}
		}
		if last != nil {
			// RestartCount is cumulative. A ready container may have survived
			// several node restarts. Keep the exit in evidence without claiming
			// that the current instance is failing.
			sinceExit := now.Sub(last.FinishedAt.Time)
			flapping := !init && !cs.Ready && cs.RestartCount >= crashLoopRestarts && last.ExitCode != 0 &&
				sinceExit >= 0 && sinceExit < crashLoopWindow && last.Reason != "Unknown"
			switch {
			case flapping:
				msg := fmt.Sprintf("%s %s is crash-looping: the last run exited with code %d (%s)", kind, cs.Name, last.ExitCode, last.Reason)
				if last.Reason == "OOMKilled" {
					msg += memoryHint(spec)
				}
				r.addPod(p.Name, sevError, "%s. Read the crash with get_pod_logs (previous=true while it is running)", msg)
			case last.Reason == "OOMKilled":
				r.addPod(p.Name, sevWarning, "Container %s was OOMKilled before its last restart%s", cs.Name, memoryHint(spec))
			case cs.RestartCount > 0 && !cs.Ready:
				r.addPod(p.Name, sevInfo, "Container %s restarted before: last exit code %d (%s)", cs.Name, last.ExitCode, last.Reason)
			}
		}
	}
	if cs.RestartCount > 0 {
		detail += fmt.Sprintf(", %d restarts", cs.RestartCount)
	}
	if last != nil && cs.State.Terminated == nil {
		detail += fmt.Sprintf(", last exit code %d (%s) %s ago", last.ExitCode, last.Reason, age(now.Sub(last.FinishedAt.Time)))
		if last.Message != "" {
			detail += "; termination message: " + oneLine(last.Message, 300)
		}
	}
	if spec != nil {
		if spec.LivenessProbe != nil {
			detail += "; liveness " + describeProbe(spec.LivenessProbe)
		}
		if spec.ReadinessProbe != nil {
			detail += "; readiness " + describeProbe(spec.ReadinessProbe)
		}
	}
	return detail
}

func memoryHint(c *corev1.Container) string {
	if c != nil {
		if lim, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
			return fmt.Sprintf("; its memory limit is %s, raise it or reduce memory use", lim.String())
		}
	}
	return "; it has no memory limit of its own, so a LimitRange default or node memory pressure applies"
}

func describeProbe(p *corev1.Probe) string {
	var what string
	switch h := p.ProbeHandler; {
	case h.HTTPGet != nil:
		what = fmt.Sprintf("HTTP GET :%s%s", h.HTTPGet.Port.String(), h.HTTPGet.Path)
	case h.TCPSocket != nil:
		what = "TCP :" + h.TCPSocket.Port.String()
	case h.GRPC != nil:
		what = fmt.Sprintf("gRPC :%d", h.GRPC.Port)
	case h.Exec != nil:
		what = "exec " + oneLine(strings.Join(h.Exec.Command, " "), 80)
	default:
		what = "unknown handler"
	}
	period := p.PeriodSeconds
	if period == 0 {
		period = 10
	}
	return fmt.Sprintf("%s every %ds", what, period)
}

func (d *Deps) checkNodes(ctx context.Context, r *report, names map[string]bool) {
	n := 0
	for name := range names {
		if n == 5 {
			break
		}
		n++
		node, err := d.Clients.Typed.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			continue // RBAC may hide nodes; the pod findings stand on their own
		}
		for _, c := range node.Status.Conditions {
			switch {
			case c.Type == corev1.NodeReady && c.Status != corev1.ConditionTrue:
				r.add(sevError, "Node %s is not Ready (%s): %s", name, c.Reason, oneLine(c.Message, 200))
			case c.Type != corev1.NodeReady && c.Status == corev1.ConditionTrue:
				r.add(sevWarning, "Node %s reports %s: %s", name, c.Type, oneLine(c.Message, 200))
			}
		}
		if node.Spec.Unschedulable {
			r.add(sevInfo, "Node %s is cordoned (unschedulable)", name)
		}
	}
}

// --- helpers shared by the diagnose tools ---

func replicas(p *int32) int32 {
	if p == nil {
		return 1
	}
	return *p
}

func ownedBy(refs []metav1.OwnerReference, uid types.UID) bool {
	for _, o := range refs {
		if o.UID == uid {
			return true
		}
	}
	return false
}

func revision(rs *appsv1.ReplicaSet) int64 {
	v, _ := strconv.ParseInt(rs.Annotations["deployment.kubernetes.io/revision"], 10, 64)
	return v
}

func images(spec *corev1.PodSpec) string {
	var out []string
	for _, c := range spec.Containers {
		out = append(out, c.Image)
	}
	return strings.Join(out, ", ")
}

func selectorOptions(sel *metav1.LabelSelector) metav1.ListOptions {
	s, err := metav1.LabelSelectorAsSelector(sel)
	if err != nil {
		return metav1.ListOptions{}
	}
	return metav1.ListOptions{LabelSelector: s.String()}
}

func podHealthy(p *corev1.Pod) bool {
	if p.Status.Phase == corev1.PodSucceeded {
		return true
	}
	if p.Status.Phase != corev1.PodRunning || p.DeletionTimestamp != nil {
		return false
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// podSummaryTyped mirrors podSummary in list_resources for typed pods.
func podSummaryTyped(p *corev1.Pod) string {
	ready, restarts, reason := 0, int32(0), ""
	for _, cs := range p.Status.ContainerStatuses {
		if cs.Ready {
			ready++
		}
		restarts += cs.RestartCount
		if reason == "" {
			if cs.State.Waiting != nil {
				reason = cs.State.Waiting.Reason
			} else if cs.State.Terminated != nil {
				reason = cs.State.Terminated.Reason
			}
		}
	}
	s := fmt.Sprintf("%s, ready %d/%d, restarts %d", p.Status.Phase, ready, len(p.Spec.Containers), restarts)
	if reason != "" {
		s += ", " + reason
	}
	return s
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
