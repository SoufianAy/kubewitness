package tools

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/SoufianAy/kubewitness/internal/logpattern"
	"github.com/SoufianAy/kubewitness/internal/logs"
	"github.com/SoufianAy/kubewitness/internal/redact"
	"github.com/SoufianAy/kubewitness/internal/traces"
)

type investigateIn struct {
	Kind      string `json:"kind" jsonschema:"Deployment, StatefulSet, DaemonSet, ReplicaSet, Job, CronJob or Pod"`
	Name      string `json:"name" jsonschema:"name of the workload"`
	Namespace string `json:"namespace" jsonschema:"namespace of the workload"`
	Service   string `json:"service,omitempty" jsonschema:"service name in traces; default the app.kubernetes.io/name or app label, else the workload name"`
	Since     string `json:"since,omitempty" jsonschema:"time window ending now, e.g. 30m or 6h; default 1h"`
}

// timelineEntry is one dated observation from any signal.
type timelineEntry struct {
	at     time.Time
	signal string
	text   string
}

func registerInvestigate(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "investigate",
		Description: "Correlate every configured signal for one workload in one call: the Kubernetes diagnosis, firing alerts, " +
			"resource usage (Prometheus), error log patterns (Loki or the pods' logs), failing traces (Tempo), and a timeline " +
			"that puts rollouts, scaling, container exits, events, first errors and alerts in order. Use it when the cause is not obvious from " +
			"diagnose_workload alone, or to answer \"what happened to this service?\".",
		Annotations: readOnly("Investigate"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in investigateIn) (*mcp.CallToolResult, any, error) {
		if in.Namespace == "" || in.Name == "" {
			return nil, nil, fmt.Errorf("namespace and name are required")
		}
		if err := d.Policy.CheckNamespace(in.Namespace); err != nil {
			return nil, nil, err
		}
		window, err := parseWindow(in.Since)
		if err != nil {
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
		snapshot, err := d.diagnose(ctx, t, r, false)
		if err != nil {
			return nil, nil, explain(err)
		}
		// Keep the diagnosis findings and use the selected window for metrics.
		r.sections = nil
		r.header = strings.Replace(r.header, ":", fmt.Sprintf(" (investigation, last %s):", short(window)), 1)

		inv := &investigation{d: d, t: t, r: r, window: window, now: d.now(), pods: snapshot.pods}
		checkDrift(t, snapshot.pods, r)
		d.checkPlacement(ctx, snapshot.pods, r)
		d.checkQuota(ctx, t, r, snapshot.events, window)
		for _, change := range d.checkHPAs(ctx, t, r) {
			inv.at(change.at, change.signal, "%s", change.text)
		}
		inv.rollout(ctx)
		inv.previousExits()
		inv.events(snapshot.events)
		inv.alerts(ctx)
		inv.metrics(ctx)
		inv.logs(ctx)
		inv.traces(ctx, orDefault(in.Service, serviceName(t)))
		r.sections = append([]section{{title: "Timeline (UTC, oldest first)", lines: inv.timeline()}}, r.sections...)
		return d.text(redact.Text(r.String())), nil, nil
	})
}

type investigation struct {
	d       *Deps
	t       *target
	r       *report
	pods    []corev1.Pod
	window  time.Duration
	now     time.Time
	entries []timelineEntry
}

func (inv *investigation) at(at time.Time, signal, format string, args ...any) {
	inv.add(at, false, signal, format, args...)
}

// ongoing records something that started before the window and still
// matters; it is shown at the start of the window.
func (inv *investigation) ongoing(since time.Time, signal, format string, args ...any) {
	inv.add(since, true, signal, format, args...)
}

func (inv *investigation) add(at time.Time, ongoing bool, signal, format string, args ...any) {
	start := inv.now.Add(-inv.window)
	if at.IsZero() || at.After(inv.now) {
		return
	}
	text := fmt.Sprintf(format, args...)
	if at.Before(start) {
		if !ongoing {
			return
		}
		text = fmt.Sprintf("already since %s ago: %s", age(inv.now.Sub(at)), text)
		at = start
	}
	inv.entries = append(inv.entries, timelineEntry{at: at, signal: signal, text: text})
}

func (inv *investigation) timeline() []string {
	sort.Slice(inv.entries, func(i, j int) bool {
		a, b := inv.entries[i], inv.entries[j]
		if !a.at.Equal(b.at) {
			return a.at.Before(b.at)
		}
		if a.signal != b.signal {
			return a.signal < b.signal
		}
		return a.text < b.text
	})
	if len(inv.entries) == 0 {
		return []string{"nothing dated in the window"}
	}
	entries := inv.entries
	var out []string
	if len(entries) > 25 {
		out = append(out, fmt.Sprintf("(%d older entries not shown)", len(entries)-25))
		entries = entries[len(entries)-25:]
	}
	for _, e := range entries {
		out = append(out, fmt.Sprintf("%s %-7s %s", e.at.UTC().Format(time.RFC3339), e.signal, oneLine(e.text, 200)))
	}
	return out
}

// Only the last termination has an observed timestamp. The restart
// counter spans the lifetime of the pod, not the investigation window.
func (inv *investigation) previousExits() {
	for i := range inv.pods {
		p := &inv.pods[i]
		for _, statuses := range [][]corev1.ContainerStatus{p.Status.InitContainerStatuses, p.Status.ContainerStatuses} {
			for _, cs := range statuses {
				last := cs.LastTerminationState.Terminated
				if last == nil || last.ExitCode == 0 {
					continue
				}
				inv.at(last.FinishedAt.Time, "exit", "Pod %s container %s: previous exit %d (%s, Pod status)", p.Name, cs.Name, last.ExitCode, orDefault(last.Reason, "unknown"))
			}
		}
	}
}

// rollout dates the revision objects kept by the workload controller.
func (inv *investigation) rollout(ctx context.Context) {
	var revisions []revisionInfo
	var err error
	switch inv.t.kind {
	case "Deployment":
		revisions, err = inv.d.deploymentRevisions(ctx, inv.t.ns, inv.t.name)
	case "StatefulSet", "DaemonSet":
		revisions, err = inv.d.controllerRevisions(ctx, inv.t.kind, inv.t.ns, inv.t.name)
	default:
		return
	}
	if err != nil {
		inv.r.notChecked = append(inv.r.notChecked, "rollouts: "+oneLine(explain(err).Error(), 120))
		return
	}
	if len(revisions) == 0 {
		inv.r.notChecked = append(inv.r.notChecked, "rollouts: controller retained no revision history")
		return
	}
	sort.Slice(revisions, func(i, j int) bool { return revisions[i].number < revisions[j].number })
	for i, revision := range revisions {
		record := inv.at
		if i == len(revisions)-1 {
			record = inv.ongoing
		}
		record(revision.created.Time, "rollout", "%s created (revision %d)", revision.name, revision.number)
	}
}

func (inv *investigation) metrics(ctx context.Context) {
	if inv.d.Metrics == nil {
		return
	}
	u, err := inv.d.workloadUsage(ctx, inv.t, inv.pods, inv.window)
	if err != nil {
		inv.r.notChecked = append(inv.r.notChecked, "usage: "+oneLine(err.Error(), 120))
		return
	}
	if len(u.containers) == 0 {
		inv.r.notChecked = append(inv.r.notChecked, "usage: no container samples in the window")
	}
	for _, event := range u.changes {
		inv.at(event.at, event.signal, "%s", event.text)
	}
	for _, finding := range u.findings {
		inv.r.add(finding.sev, "%s", finding.text)
	}
	inv.r.section(fmt.Sprintf("Usage over the last %s (Prometheus; details with workload_metrics)", short(inv.window)), u.lines()...)
}

// events adds the first occurrence of each warning reason per object.
func (inv *investigation) events(events []corev1.Event) {
	podUIDs := map[string]types.UID{}
	for _, p := range inv.pods {
		podUIDs[p.Name] = p.UID
	}
	// API list order carries no chronology. Choose the earliest overlapping
	// record per reason and object, keeping its own message and count.
	type occurrence struct {
		first time.Time
		event *corev1.Event
	}
	selected := map[string]occurrence{}
	for i := range events {
		e := &events[i]
		if e.Type != corev1.EventTypeWarning {
			continue
		}
		obj := e.InvolvedObject.Kind + "/" + e.InvolvedObject.Name
		first, last := e.FirstTimestamp.Time, lastSeen(*e)
		if first.IsZero() {
			first = e.EventTime.Time
		}
		if last.IsZero() {
			last = first
		}
		if first.IsZero() {
			first = last
		}
		if first.IsZero() || first.After(inv.now) || last.Before(inv.now.Add(-inv.window)) {
			continue
		}
		key := e.Reason + "/" + obj
		if e.InvolvedObject.Kind == "Pod" {
			key += "/" + string(e.InvolvedObject.UID)
		}
		old, ok := selected[key]
		if !ok || first.Before(old.first) || (first.Equal(old.first) && e.Name < old.event.Name) {
			selected[key] = occurrence{first, e}
		}
	}
	for _, entry := range selected {
		e := entry.event
		obj := e.InvolvedObject.Kind + "/" + e.InvolvedObject.Name
		if ref := e.InvolvedObject; ref.Kind == "Pod" && ref.UID != "" {
			if current := podUIDs[ref.Name]; current != "" && current != ref.UID {
				obj += " (different pod UID " + string(ref.UID) + ")"
			}
		}
		count := max(e.Count, 1)
		if e.Series != nil {
			count = max(count, e.Series.Count)
		}
		inv.ongoing(entry.first, "event", "%s %s: %s (x%d; Event %s)", e.Reason, obj, e.Message, count, e.Name)
	}
}

func (inv *investigation) alerts(ctx context.Context) {
	if inv.d.Metrics == nil {
		inv.r.notChecked = append(inv.r.notChecked, "alerts and usage: no metrics backend")
		return
	}
	groups, _, err := inv.d.alertGroups(ctx, inv.t.ns, "all")
	if err != nil {
		inv.r.notChecked = append(inv.r.notChecked, "alerts: "+oneLine(err.Error(), 120))
		return
	}
	podNames := map[string]bool{}
	for _, p := range inv.pods {
		podNames[p.Name] = true
	}
	var lines []string
	for _, g := range groups {
		var affected []string
		for obj := range g.objects {
			name := obj[strings.LastIndex(obj, "/")+1:]
			if name == inv.t.name || podNames[name] || strings.HasPrefix(name, inv.t.name+"-") {
				affected = append(affected, obj)
			}
		}
		if len(affected) == 0 {
			continue
		}
		lines = append(lines, fmt.Sprintf("[%s] %s since %s ago: %s (%s)", g.severity, g.name, age(inv.now.Sub(g.since)),
			oneLine(g.summary, 160), joinLimited(sortedKeys(setOf(affected)), 3)))
		inv.ongoing(g.since, "alert", "%s active (%s)", g.name, g.severity)
		if severityRank[g.severity] >= 3 {
			inv.r.add(sevError, "Alert %s is firing for this workload", g.name)
		}
	}
	if len(lines) == 0 {
		lines = []string{"none for this workload"}
	}
	inv.r.section("Alerts (Prometheus)", lines...)
}

func setOf(s []string) map[string]bool {
	m := map[string]bool{}
	for _, v := range s {
		m[v] = true
	}
	return m
}

// logs adds the error and warning patterns, from Loki when configured (it
// also has the logs of replaced pods), else from the pods.
func (inv *investigation) logs(ctx context.Context) {
	var lines []logpattern.Line
	source := ""
	if inv.d.Logs != nil {
		query := fmt.Sprintf("{%s=%s, %s=~%s}", inv.d.Logs.NamespaceLabel, strconv.Quote(inv.t.ns), inv.d.Logs.PodLabel,
			strconv.Quote(regexp.QuoteMeta(inv.t.name)+"-.*"))
		if inv.t.kind == "Pod" {
			query = fmt.Sprintf("{%s=%s, %s=%s}", inv.d.Logs.NamespaceLabel, strconv.Quote(inv.t.ns), inv.d.Logs.PodLabel, strconv.Quote(inv.t.name))
		}
		res, err := inv.d.Logs.QueryRange(ctx, query, inv.now.Add(-inv.window), inv.now, inv.d.Logs.Budget().MaxLines, 0)
		if err == nil {
			for _, e := range res.Entries {
				lines = append(lines, logpattern.Line{Time: e.Time, Source: inv.d.logSource(e.Labels), Text: redact.Text(e.Line)})
			}
			source = "Loki"
		} else {
			inv.r.notChecked = append(inv.r.notChecked, "Loki: "+oneLine(err.Error(), 120)+"; used the pods' logs instead")
		}
	}
	if inv.d.Elastic != nil {
		pod := inv.t.name + "-*"
		if inv.t.kind == "Pod" {
			pod = inv.t.name
		}
		entries, err := inv.d.Elastic.Search(ctx, logs.Filter{Namespace: inv.t.ns, Pod: pod}, inv.now.Add(-inv.window), inv.now,
			inv.d.Elastic.Budget().MaxLines)
		if err == nil {
			for _, e := range entries {
				lines = append(lines, logpattern.Line{Time: e.Time, Source: elasticSource(e.Labels), Text: redact.Text(e.Line)})
			}
			source = "Elasticsearch"
		} else {
			inv.r.notChecked = append(inv.r.notChecked, "Elasticsearch: "+oneLine(err.Error(), 120)+"; used the pods' logs instead")
		}
	}
	if source == "" {
		res := inv.d.collectLogs(ctx, inv.pods, "", inv.window, min(300, inv.d.Policy.MaxLogLines))
		source = "pod logs"
		if res.podsRead == 0 {
			inv.r.notChecked = append(inv.r.notChecked, "pod logs: no readable pod logs")
		}
		lines = res.lines
		for _, note := range res.notes {
			inv.r.notChecked = append(inv.r.notChecked, "pod logs: "+note)
		}
	}
	// Previous container logs may include older crashes. Undated lines
	// cannot establish when a pattern first occurred.
	start := inv.now.Add(-inv.window)
	filtered := lines[:0]
	undated := 0
	for _, line := range lines {
		if line.Time.IsZero() {
			undated++
		} else if !line.Time.Before(start) && !line.Time.After(inv.now) {
			filtered = append(filtered, line)
		}
	}
	if undated > 0 {
		inv.r.notChecked = append(inv.r.notChecked, fmt.Sprintf("%s: excluded %d undated lines", source, undated))
	}
	lines = filtered
	ps := logpattern.Group(lines)
	logpattern.Sort(ps)
	var problems []*logpattern.Pattern
	for _, p := range ps {
		if p.Level >= logpattern.LevelWarning {
			problems = append(problems, p)
		}
	}
	title := fmt.Sprintf("Error and warning log patterns (%s, %d lines read)", source, len(lines))
	if len(lines) == 0 {
		inv.r.section(title, "no log lines available for analysis")
		return
	}
	if len(problems) == 0 {
		inv.r.section(title, "none")
		return
	}
	for i, p := range problems {
		if i < 3 {
			inv.at(p.First, "logs", "first %q (x%d in the window; %s)", p.Template, p.Count, source)
		}
	}
	if len(problems) > 6 {
		problems = problems[:6]
	}
	inv.r.section(title, strings.Split(strings.TrimSpace(renderPatterns(problems, 6, inv.now)), "\n")...)
}

func (inv *investigation) traces(ctx context.Context, service string) {
	if inv.d.Traces == nil {
		inv.r.notChecked = append(inv.r.notChecked, "traces: no trace backend")
		return
	}
	if inv.d.Policy.Scoped() && !contains(inv.d.Tools, "find_traces") {
		inv.r.notChecked = append(inv.r.notChecked, "traces: not read under a namespace scope unless find_traces is enabled")
		return
	}
	title := fmt.Sprintf("Failing traces of service %q (%s)", service, inv.d.Traces.Kind())
	found, err := inv.d.Traces.Search(ctx, traces.Query{Service: service, ErrorsOnly: true}, inv.now.Add(-inv.window), inv.now, inv.d.Traces.Budget().MaxTraces)
	if err != nil {
		inv.r.notChecked = append(inv.r.notChecked, "trace search: "+oneLine(err.Error(), 160))
		return
	}
	if len(found) == 0 {
		inv.r.section(title, fmt.Sprintf("none (no failing traces of %q in the window; check the service name with find_traces)", service))
		return
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].Start.Before(found[j].Start) })
	inv.at(found[0].Start, "trace", "first failing trace %s (%s; %s)", found[0].TraceID, found[0].RootName, inv.d.Traces.Kind())
	lines := []string{fmt.Sprintf("%d failing traces in the window%s", len(found), map[bool]string{true: " (search limit reached)", false: ""}[len(found) >= inv.d.Traces.Budget().MaxTraces])}
	latest := found[len(found)-1]
	spans, err := inv.d.Traces.Trace(ctx, latest.TraceID)
	switch {
	case err != nil:
		inv.r.notChecked = append(inv.r.notChecked, "trace details: "+oneLine(err.Error(), 160))
	case len(spans) == 0:
		inv.r.notChecked = append(inv.r.notChecked, "trace details: no spans returned")
	default:
		tree := traces.Build(spans)
		if errs := tree.Errors(); len(errs) > 0 {
			s := errs[0]
			cause := fmt.Sprintf("latest %s: deepest failing span %s %s", latest.TraceID, s.Service, s.Name)
			if s.StatusMsg != "" {
				cause += ": " + oneLine(s.StatusMsg, 160)
			}
			lines = append(lines, cause)
		}
	}
	lines = append(lines, "next: get_trace traceId="+latest.TraceID)
	inv.r.section(title, lines...)
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// serviceName guesses the trace service name of a workload.
func serviceName(t *target) string {
	if t.template != nil {
		l := t.template.Labels
		for _, k := range []string{"app.kubernetes.io/name", "app", "k8s-app"} {
			if v := l[k]; v != "" {
				return v
			}
		}
	}
	return t.name
}
