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
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
			"that puts rollouts, events, first errors and alerts in order. Use it when the cause is not obvious from " +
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
		if err := d.diagnose(ctx, t, r); err != nil {
			return nil, nil, explain(err)
		}
		// Keep the diagnosis' findings and its usage section; the evidence
		// sections are what diagnose_workload is for.
		var usage []section
		for _, s := range r.sections {
			if strings.HasPrefix(s.title, "Usage") {
				usage = append(usage, s)
			}
		}
		r.sections = nil
		r.header = strings.Replace(r.header, ":", fmt.Sprintf(" (investigation, last %s):", short(window)), 1)

		inv := &investigation{d: d, t: t, r: r, window: window, now: d.now()}
		pods, _ := d.workloadPods(ctx, t)
		inv.pods = pods
		inv.rollout(ctx)
		inv.events(ctx)
		inv.alerts(ctx)
		r.sections = append(r.sections, usage...)
		inv.logs(ctx)
		inv.traces(ctx, orDefault(in.Service, serviceName(t)))
		r.sections = append([]section{{title: "Timeline (UTC, oldest first)", lines: inv.timeline()}}, r.sections...)
		if len(inv.notChecked) > 0 {
			r.section("Not checked", inv.notChecked...)
		}
		return d.text(redact.Text(r.String())), nil, nil
	})
}

type investigation struct {
	d          *Deps
	t          *target
	r          *report
	pods       []corev1.Pod
	window     time.Duration
	now        time.Time
	entries    []timelineEntry
	notChecked []string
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
	if at.IsZero() {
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
	sort.SliceStable(inv.entries, func(i, j int) bool { return inv.entries[i].at.Before(inv.entries[j].at) })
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
		out = append(out, fmt.Sprintf("%s %-7s %s", e.at.UTC().Format("15:04:05"), e.signal, oneLine(e.text, 200)))
	}
	return out
}

// rollout dates the ReplicaSets of a Deployment: a new one is a rollout.
func (inv *investigation) rollout(ctx context.Context) {
	if inv.t.kind != "Deployment" {
		return
	}
	list, err := inv.d.Clients.Typed.AppsV1().ReplicaSets(inv.t.ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		inv.notChecked = append(inv.notChecked, "rollouts: "+oneLine(explain(err).Error(), 120))
		return
	}
	var owned []*appsv1.ReplicaSet
	for i := range list.Items {
		for _, o := range list.Items[i].OwnerReferences {
			if o.Kind == "Deployment" && o.Name == inv.t.name {
				owned = append(owned, &list.Items[i])
			}
		}
	}
	sort.Slice(owned, func(i, j int) bool { return owned[i].CreationTimestamp.Before(&owned[j].CreationTimestamp) })
	for i, rs := range owned {
		record := inv.at
		if i == len(owned)-1 {
			record = inv.ongoing // the current revision matters even when it is older than the window
		}
		record(rs.CreationTimestamp.Time, "rollout", "ReplicaSet %s created (revision %s, image %s)", rs.Name,
			rs.Annotations["deployment.kubernetes.io/revision"], images(&rs.Spec.Template.Spec))
	}
}

// events adds the first occurrence of each warning reason per object.
func (inv *investigation) events(ctx context.Context) {
	list, err := inv.d.Clients.Typed.CoreV1().Events(inv.t.ns).List(ctx, metav1.ListOptions{FieldSelector: "type=Warning"})
	if err != nil {
		inv.notChecked = append(inv.notChecked, "events: "+oneLine(explain(err).Error(), 120))
		return
	}
	mine := map[string]bool{}
	for k := range inv.t.events {
		mine[k] = true
	}
	for _, p := range inv.pods {
		mine["Pod/"+p.Name] = true
	}
	seen := map[string]bool{}
	for i := range list.Items {
		e := &list.Items[i]
		if e.Type != corev1.EventTypeWarning {
			continue
		}
		obj := e.InvolvedObject.Kind + "/" + e.InvolvedObject.Name
		if !mine[obj] && !strings.HasPrefix(e.InvolvedObject.Name, inv.t.name+"-") {
			continue
		}
		key := e.Reason + "/" + obj
		if seen[key] {
			continue
		}
		seen[key] = true
		first, last := e.FirstTimestamp.Time, e.LastTimestamp.Time
		if first.IsZero() {
			first = e.EventTime.Time
		}
		if last.IsZero() {
			last = first
		}
		if first.IsZero() {
			first = last
		}
		if last.Before(inv.now.Add(-inv.window)) {
			continue // over before the window
		}
		inv.ongoing(first, "event", "%s %s: %s (x%d)", e.Reason, obj, e.Message, max(e.Count, 1))
	}
}

func (inv *investigation) alerts(ctx context.Context) {
	if inv.d.Metrics == nil {
		inv.notChecked = append(inv.notChecked, "alerts and usage: no metrics backend")
		return
	}
	groups, _, err := inv.d.alertGroups(ctx, inv.t.ns, "all")
	if err != nil {
		inv.notChecked = append(inv.notChecked, "alerts: "+oneLine(err.Error(), 120))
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
			inv.notChecked = append(inv.notChecked, "Loki: "+oneLine(err.Error(), 120)+"; used the pods' logs instead")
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
			inv.notChecked = append(inv.notChecked, "Elasticsearch: "+oneLine(err.Error(), 120)+"; used the pods' logs instead")
		}
	}
	if source == "" {
		res := inv.d.collectLogs(ctx, inv.pods, "", inv.window, min(300, inv.d.Policy.MaxLogLines))
		lines, source = res.lines, "pod logs"
	}
	ps := logpattern.Group(lines)
	logpattern.Sort(ps)
	var problems []*logpattern.Pattern
	for _, p := range ps {
		if p.Level >= logpattern.LevelWarning {
			problems = append(problems, p)
		}
	}
	title := fmt.Sprintf("Error and warning log patterns (%s, %d lines read)", source, len(lines))
	if len(problems) == 0 {
		inv.r.section(title, "none")
		return
	}
	for i, p := range problems {
		if i < 3 {
			inv.at(p.First, "logs", "first %q (x%d in the window)", p.Template, p.Count)
		}
	}
	if len(problems) > 6 {
		problems = problems[:6]
	}
	inv.r.section(title, strings.Split(strings.TrimSpace(renderPatterns(problems, 6, inv.now)), "\n")...)
}

func (inv *investigation) traces(ctx context.Context, service string) {
	if inv.d.Traces == nil {
		inv.notChecked = append(inv.notChecked, "traces: no trace backend")
		return
	}
	if inv.d.Policy.Scoped() && !contains(inv.d.Tools, "find_traces") {
		inv.notChecked = append(inv.notChecked, "traces: not read under a namespace scope unless find_traces is enabled")
		return
	}
	title := fmt.Sprintf("Failing traces of service %q (%s)", service, inv.d.Traces.Kind())
	found, err := inv.d.Traces.Search(ctx, traces.Query{Service: service, ErrorsOnly: true}, inv.now.Add(-inv.window), inv.now, inv.d.Traces.Budget().MaxTraces)
	if err != nil {
		inv.r.section(title, "not available: "+oneLine(err.Error(), 160))
		return
	}
	if len(found) == 0 {
		inv.r.section(title, fmt.Sprintf("none (no failing traces of %q in the window; check the service name with find_traces)", service))
		return
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].Start.Before(found[j].Start) })
	inv.at(found[0].Start, "trace", "first failing trace %s (%s)", found[0].TraceID, found[0].RootName)
	lines := []string{fmt.Sprintf("%d failing traces in the window%s", len(found), map[bool]string{true: " (search limit reached)", false: ""}[len(found) >= inv.d.Traces.Budget().MaxTraces])}
	latest := found[len(found)-1]
	if spans, err := inv.d.Traces.Trace(ctx, latest.TraceID); err == nil {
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
