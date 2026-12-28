package tools

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/SoufianAy/kubewitness/internal/metrics"
	"github.com/SoufianAy/kubewitness/internal/redact"
)

// ToolsetMetrics needs a Prometheus-compatible backend.
const ToolsetMetrics = "metrics"

// errNoMetrics is returned by metric tools when no backend is configured;
// they are not registered then, so this only guards direct calls.
var errNoMetrics = errors.New("no metrics backend is configured (backends.prometheus.url)")

// --- statistics -------------------------------------------------------------

// stats summarises the samples of one metric: what an operator reads off a
// graph, in a few numbers.
type stats struct {
	now, avg, p95, max float64
	trend              string // rising, falling, stable
	n                  int
	coverage           time.Duration
	highestP95         float64 // highest individual replica p95 for cost review
	complete           bool    // sufficient history on every current replica
}

func summarize(series []metrics.Series) (stats, bool) {
	var all []float64
	var latest time.Time
	var coverage time.Duration
	for _, s := range series {
		var first, last time.Time
		for _, p := range s.Points {
			if !math.IsNaN(p.V) && !math.IsInf(p.V, 0) {
				all = append(all, p.V)
				if first.IsZero() || p.T.Before(first) {
					first = p.T
				}
				if p.T.After(last) {
					last = p.T
				}
			}
		}
		coverage = max(coverage, last.Sub(first))
		if n := len(s.Points); n > 0 && s.Points[n-1].T.After(latest) {
			latest = s.Points[n-1].T
		}
	}
	if len(all) == 0 {
		return stats{}, false
	}
	// "now" is the highest current value of the series that are still
	// reported (pods that were replaced stop early).
	now := math.Inf(-1)
	for _, s := range series {
		if n := len(s.Points); n > 0 && !s.Points[n-1].T.Before(latest.Add(-5*time.Minute)) && s.Points[n-1].V > now {
			now = s.Points[n-1].V
		}
	}
	sorted := slices.Clone(all)
	slices.Sort(sorted)
	return stats{
		now:      now,
		avg:      mean(all),
		p95:      sorted[int(math.Ceil(0.95*float64(len(sorted))))-1],
		max:      sorted[len(sorted)-1],
		trend:    trend(series),
		n:        len(all),
		coverage: coverage,
	}, true
}

// trend compares the mean of the last quarter of the window with the first.
func trend(series []metrics.Series) string {
	var first, last []float64
	for _, s := range series {
		q := len(s.Points) / 4
		if q == 0 {
			continue
		}
		for _, p := range s.Points[:q] {
			first = append(first, p.V)
		}
		for _, p := range s.Points[len(s.Points)-q:] {
			last = append(last, p.V)
		}
	}
	a, b := mean(first), mean(last)
	switch {
	case len(first) == 0 || math.IsNaN(a) || math.IsNaN(b):
		return "too few samples for a trend"
	case a == 0 && b == 0:
		return "stable"
	case a == 0:
		return "rising"
	}
	change := (b - a) / a
	switch {
	case change > 0.2:
		return fmt.Sprintf("rising +%.0f%%", change*100)
	case change < -0.2:
		return fmt.Sprintf("falling %.0f%%", change*100)
	}
	return "stable"
}

func mean(v []float64) float64 {
	if len(v) == 0 {
		return math.NaN()
	}
	s := 0.0
	for _, x := range v {
		s += x
	}
	return s / float64(len(v))
}

// --- workload metrics -------------------------------------------------------

type workloadMetricsIn struct {
	Kind      string `json:"kind" jsonschema:"Deployment, StatefulSet, DaemonSet, ReplicaSet, Job, CronJob or Pod"`
	Name      string `json:"name" jsonschema:"name of the workload"`
	Namespace string `json:"namespace" jsonschema:"namespace of the workload"`
	Range     string `json:"range,omitempty" jsonschema:"time window ending now, e.g. 15m, 1h, 24h; default 1h"`
}

// metricKind formats one resource.
type metricKind struct {
	name   string
	format func(float64) string
	query  string // %[1]s = label matcher, %[2]s = rate window
	// resource links the metric to requests and limits.
	resource corev1.ResourceName
}

var workloadMetricKinds = []metricKind{
	{"cpu", cores, `sum by (pod, container) (rate(container_cpu_usage_seconds_total{%[1]s,container!="",container!="POD"}[%[2]s]))`, corev1.ResourceCPU},
	{"memory", bytesIEC, `sum by (pod, container) (container_memory_working_set_bytes{%[1]s,container!="",container!="POD"})`, corev1.ResourceMemory},
	{"throttled", percentOf1, `sum by (pod, container) (rate(container_cpu_cfs_throttled_periods_total{%[1]s,container!=""}[%[2]s])) / ` +
		`sum by (pod, container) (rate(container_cpu_cfs_periods_total{%[1]s,container!=""}[%[2]s]))`, ""},
}

// workloadUsage is the measured usage of a workload's containers.
type workloadUsage struct {
	window, step time.Duration
	pods         []corev1.Pod
	template     *corev1.PodTemplateSpec
	containers   map[string]map[string]stats // container -> metric -> stats
	restarts     map[string]float64          // container -> restarts in window
	rx, tx       *stats
	missing      []string
	findings     []usageFinding
	changes      []timelineEntry
}

type usageFinding struct {
	sev  severity
	text string
}

func (d *Deps) workloadUsage(ctx context.Context, t *target, pods []corev1.Pod, window time.Duration) (*workloadUsage, error) {
	u := &workloadUsage{window: window, pods: pods, template: t.template, containers: map[string]map[string]stats{}, restarts: map[string]float64{}}
	if len(pods) == 0 {
		return u, nil
	}
	names := make([]string, 0, len(pods))
	for _, p := range pods {
		names = append(names, regexp.QuoteMeta(p.Name))
	}
	matcher := fmt.Sprintf(`namespace=%q,pod=~%q`, t.ns, strings.Join(names, "|"))

	budget := d.Metrics.Budget()
	if window > budget.MaxRange {
		return nil, fmt.Errorf("range %s exceeds the metrics budget of %s", window, budget.MaxRange)
	}
	u.step = max(30*time.Second, (window / 60).Round(time.Second))
	for window/u.step > time.Duration(budget.MaxPoints) {
		u.step *= 2
	}
	rateWindow := max(2*u.step, 2*time.Minute).String()
	end := d.now()
	start := end.Add(-window)

	for _, mk := range workloadMetricKinds {
		series, err := d.Metrics.QueryRange(ctx, fmt.Sprintf(mk.query, matcher, rateWindow), start, end, u.step)
		if err != nil {
			return nil, err
		}
		if len(series) == 0 {
			// Throttling only exists for containers with a CPU limit.
			if mk.name != "throttled" || hasCPULimit(t.template) {
				u.missing = append(u.missing, mk.name)
			}
			continue
		}
		byContainer := map[string][]metrics.Series{}
		for _, s := range series {
			byContainer[s.Labels["container"]] = append(byContainer[s.Labels["container"]], s)
		}
		for c, ss := range byContainer {
			if st, ok := summarize(ss); ok {
				if u.containers[c] == nil {
					u.containers[c] = map[string]stats{}
				}
				st.highestP95, st.complete = u.replicaHistory(ss, start)
				u.containers[c][mk.name] = st
				if strings.HasPrefix(st.trend, "rising") || strings.HasPrefix(st.trend, "falling") {
					var latest time.Time
					for _, series := range ss {
						for _, point := range series.Points {
							if !math.IsNaN(point.V) && !math.IsInf(point.V, 0) && point.T.After(latest) {
								latest = point.T
							}
						}
					}
					u.changes = append(u.changes, timelineEntry{at: latest, signal: "metric",
						text: fmt.Sprintf("Prometheus container %s %s %s across the window (last sample; now %s, peak %s)",
							c, mk.name, st.trend, mk.format(st.now), mk.format(st.max))})
				}
			}
		}
	}

	restarts, err := d.Metrics.Query(ctx, fmt.Sprintf(`sum by (container) (increase(kube_pod_container_status_restarts_total{%s}[%s]))`,
		matcher, window.String()), end)
	if err != nil {
		return nil, err
	}
	if len(restarts) == 0 {
		u.missing = append(u.missing, "restarts (kube-state-metrics)")
	}
	for _, s := range restarts {
		u.restarts[s.Labels["container"]] = math.Round(s.Value)
	}
	for i, dir := range []string{"receive", "transmit"} {
		series, err := d.Metrics.QueryRange(ctx, fmt.Sprintf(`sum by (pod) (rate(container_network_%s_bytes_total{%s}[%s]))`, dir, matcher, rateWindow),
			start, end, u.step)
		if err != nil {
			return nil, err
		}
		if st, ok := summarize(series); ok {
			if i == 0 {
				u.rx = &st
			} else {
				u.tx = &st
			}
		}
	}
	u.findings = append(usageFindings(u), u.costFindings(start)...)
	return u, nil
}

// usageFindings turns usage into the conclusions an operator would draw.
func usageFindings(u *workloadUsage) []usageFinding {
	var out []usageFinding
	for _, c := range sortedKeys(u.containers) {
		m := u.containers[c]
		spec := containerSpec(u.template, c)
		if st, ok := m["memory"]; ok && spec != nil {
			if lim, ok := spec.Resources.Limits[corev1.ResourceMemory]; ok && lim.Value() > 0 {
				if ratio := st.max / float64(lim.Value()); ratio >= 0.9 {
					out = append(out, usageFinding{sevWarning, fmt.Sprintf("Container %s used up to %.0f%% of its memory limit (%s of %s) in the last %s: close to an OOMKill",
						c, ratio*100, bytesIEC(st.max), lim.String(), short(u.window))})
				}
			}
		}
		if st, ok := m["throttled"]; ok && st.avg >= 0.25 {
			out = append(out, usageFinding{sevWarning, fmt.Sprintf("Container %s was CPU-throttled in %.0f%% of periods on average in the last %s: its CPU limit slows it down",
				c, st.avg*100, short(u.window))})
		}
		if st, ok := m["cpu"]; ok && spec != nil {
			if req, ok := spec.Resources.Requests[corev1.ResourceCPU]; ok && req.MilliValue() > 0 && st.avg > 2*float64(req.MilliValue())/1000 {
				out = append(out, usageFinding{sevInfo, fmt.Sprintf("Container %s uses on average %s CPU, more than twice its request of %s: the scheduler underestimates it",
					c, cores(st.avg), req.String())})
			}
		}
		if n := u.restarts[c]; n > 0 {
			out = append(out, usageFinding{sevWarning, fmt.Sprintf("Container %s restarted %.0f times in the last %s", c, n, short(u.window))})
		}
	}
	return out
}

func containerSpec(t *corev1.PodTemplateSpec, name string) *corev1.Container {
	if t == nil {
		return nil
	}
	for i := range t.Spec.Containers {
		if t.Spec.Containers[i].Name == name {
			return &t.Spec.Containers[i]
		}
	}
	for i := range t.Spec.InitContainers {
		if t.Spec.InitContainers[i].Name == name {
			return &t.Spec.InitContainers[i]
		}
	}
	return nil
}

// lines renders the usage as evidence lines.
func (u *workloadUsage) lines() []string {
	var out []string
	for _, c := range sortedKeys(u.containers) {
		out = append(out, "container "+c+":")
		spec := containerSpec(u.template, c)
		for _, mk := range workloadMetricKinds {
			st, ok := u.containers[c][mk.name]
			if !ok {
				continue
			}
			line := fmt.Sprintf("  %-9s now %s, avg %s, p95 %s, max %s, %s", mk.name,
				mk.format(st.now), mk.format(st.avg), mk.format(st.p95), mk.format(st.max), st.trend)
			if spec != nil && mk.resource != "" {
				line += resourceContext(spec, mk.resource, st.max)
			}
			out = append(out, line)
		}
		if n, ok := u.restarts[c]; ok {
			out = append(out, fmt.Sprintf("  restarts  %.0f in the last %s", n, short(u.window)))
		}
	}
	if u.rx != nil || u.tx != nil {
		var parts []string
		for _, x := range []struct {
			name string
			st   *stats
		}{{"receive", u.rx}, {"transmit", u.tx}} {
			if x.st != nil {
				parts = append(parts, fmt.Sprintf("%s avg %s/s, max %s/s", x.name, bytesIEC(x.st.avg), bytesIEC(x.st.max)))
			}
		}
		out = append(out, "network per pod: "+strings.Join(parts, "; "))
	}
	if len(u.missing) > 0 {
		out = append(out, "no data for: "+strings.Join(u.missing, ", ")+" (the backend may not scrape cAdvisor or kube-state-metrics)")
	}
	return out
}

func resourceContext(spec *corev1.Container, name corev1.ResourceName, peak float64) string {
	var parts []string
	if q, ok := spec.Resources.Requests[name]; ok {
		parts = append(parts, "request "+q.String())
	}
	if q, ok := spec.Resources.Limits[name]; ok {
		limit := float64(q.MilliValue()) / 1000
		if name == corev1.ResourceMemory {
			limit = float64(q.Value())
		}
		s := "limit " + q.String()
		if limit > 0 {
			s += fmt.Sprintf(" (max %.0f%% of it)", peak/limit*100)
		}
		parts = append(parts, s)
	}
	if len(parts) == 0 {
		return "; no request or limit"
	}
	return "; " + strings.Join(parts, ", ")
}

// rightsizing uses observations from the current pods. Separate the sample
// comparison from a sizing recommendation when the available history is short.
func (u *workloadUsage) rightsizing() []string {
	var lines []string
	for _, name := range sortedKeys(u.containers) {
		spec := containerSpec(u.template, name)
		for _, kind := range workloadMetricKinds {
			if kind.resource == "" {
				continue
			}
			st, ok := u.containers[name][kind.name]
			if !ok || st.n < 8 || st.coverage < u.window/2 {
				lines = append(lines, fmt.Sprintf("%s %s: insufficient history for sizing", name, kind.name))
				continue
			}
			if spec == nil {
				lines = append(lines, fmt.Sprintf("%s %s: container resource settings unavailable", name, kind.name))
				continue
			}
			line := fmt.Sprintf("%s %s: p95 %s, peak %s", name, kind.name, kind.format(st.p95), kind.format(st.max))
			request := spec.Resources.Requests[kind.resource]
			if request.Sign() > 0 {
				line += fmt.Sprintf(" (p95 %.0f%% of request)", st.p95/request.AsApproximateFloat64()*100)
			} else {
				line += "; no request set"
			}
			limit := spec.Resources.Limits[kind.resource]
			if limit.Sign() > 0 {
				line += fmt.Sprintf(", observed peak %.0f%% of limit", st.max/limit.AsApproximateFloat64()*100)
			}
			if u.window >= 24*time.Hour && !st.complete {
				line += ". Cost review skipped due to incomplete per-replica history"
			}
			if kind.resource == corev1.ResourceCPU {
				if throttled, ok := u.containers[name]["throttled"]; ok {
					line += fmt.Sprintf(", CPU throttled in %.0f%% of measured periods on average", throttled.avg*100)
				}
			}
			lines = append(lines, line)
		}
	}
	return lines
}

func registerWorkloadMetrics(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "workload_metrics",
		Description: "Resource usage of a workload's containers from Prometheus, without writing PromQL: CPU, memory working set, " +
			"CPU throttling, restarts and network, each as now, average, p95, max and trend over a window, compared with the " +
			"requests and limits. Use range 24h or longer to check for oversized requests. Adds findings such as \"memory at 94% of the limit\" or \"throttled 70% of the time\".",
		Annotations: readOnly("Workload metrics"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in workloadMetricsIn) (*mcp.CallToolResult, any, error) {
		if d.Metrics == nil {
			return nil, nil, errNoMetrics
		}
		if in.Namespace == "" || in.Name == "" {
			return nil, nil, fmt.Errorf("namespace and name are required")
		}
		if err := d.Policy.CheckNamespace(in.Namespace); err != nil {
			return nil, nil, err
		}
		window, err := parseWindow(in.Range)
		if err != nil {
			return nil, nil, err
		}
		kind, err := workloadKind(in.Kind)
		if err != nil {
			return nil, nil, err
		}
		t := &target{kind: kind, name: in.Name, ns: in.Namespace, owners: map[types.UID]bool{}, events: map[string]bool{}}
		if err := d.loadTarget(ctx, t, newReport()); err != nil {
			return nil, nil, explain(err)
		}
		pods, err := d.workloadPods(ctx, t)
		if err != nil {
			return nil, nil, explain(err)
		}
		u, err := d.workloadUsage(ctx, t, pods, window)
		if err != nil {
			return nil, nil, err
		}
		var b strings.Builder
		fmt.Fprintf(&b, "%s %s/%s: usage over the last %s (%d pods, step %s)\n", kind, in.Namespace, in.Name, short(window), len(u.pods), short(u.step))
		if len(u.pods) == 0 {
			b.WriteString("No pods found: nothing to measure. Use diagnose_workload to see why.\n")
			return d.text(b.String()), nil, nil
		}
		if len(u.findings) > 0 {
			b.WriteString("\nFindings:\n")
			for _, f := range sortFindings(u.findings) {
				fmt.Fprintf(&b, "- [%s] %s\n", f.sev, f.text)
			}
		}
		b.WriteString("\n" + strings.Join(u.lines(), "\n") + "\n")
		if sizing := u.rightsizing(); len(sizing) > 0 {
			fmt.Fprintf(&b, "\nRightsizing evidence (current pods only):\n%s\n", strings.Join(sizing, "\n"))
		}
		return d.text(redact.Text(b.String())), nil, nil
	})
}

func sortFindings(f []usageFinding) []usageFinding {
	out := slices.Clone(f)
	sort.SliceStable(out, func(i, j int) bool { return out[i].sev > out[j].sev })
	return out
}

// --- query_metrics ----------------------------------------------------------

type queryMetricsIn struct {
	Query string `json:"query" jsonschema:"PromQL expression"`
	Range string `json:"range,omitempty" jsonschema:"for a range query: time window ending now, e.g. 1h; empty runs an instant query"`
	Step  string `json:"step,omitempty" jsonschema:"for a range query: resolution, e.g. 1m; default range/60"`
	Limit int64  `json:"limit,omitempty" jsonschema:"maximum number of series shown, highest first; default 20, max 100"`
}

func registerQueryMetrics(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "query_metrics",
		Description: "Run a PromQL query against the configured Prometheus-compatible backend. Instant queries return the series " +
			"sorted by value; range queries return per series now, average, p95, max and trend instead of raw samples. " +
			"Query budgets apply (time range, resolution, timeout). Prefer workload_metrics for the usage of one workload. " +
			"The namespace scope does not filter free PromQL.",
		Annotations: readOnly("Query metrics"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in queryMetricsIn) (*mcp.CallToolResult, any, error) {
		if d.Metrics == nil {
			return nil, nil, errNoMetrics
		}
		if strings.TrimSpace(in.Query) == "" {
			return nil, nil, errors.New("query is required")
		}
		limit := int(clamp(in.Limit, 20, 100))
		var b strings.Builder
		if in.Range == "" {
			samples, err := d.Metrics.Query(ctx, in.Query, d.now())
			if err != nil {
				return nil, nil, err
			}
			sort.SliceStable(samples, func(i, j int) bool { return samples[i].Value > samples[j].Value })
			fmt.Fprintf(&b, "%d series\n", len(samples))
			for i, s := range samples {
				if i == limit {
					fmt.Fprintf(&b, "(%d more; aggregate with sum by (...) or topk)\n", len(samples)-limit)
					break
				}
				fmt.Fprintf(&b, "%s %s\n", labelString(s.Labels), number(s.Value))
			}
			return d.text(redact.Text(b.String())), nil, nil
		}

		window, err := parseWindow(in.Range)
		if err != nil {
			return nil, nil, err
		}
		step := max(15*time.Second, (window / 60).Round(time.Second))
		if in.Step != "" {
			if step, err = time.ParseDuration(in.Step); err != nil || step < time.Second {
				return nil, nil, fmt.Errorf("step %q: want a duration of at least 1s, e.g. 30s or 5m", in.Step)
			}
		}
		end := d.now()
		series, err := d.Metrics.QueryRange(ctx, in.Query, end.Add(-window), end, step)
		if err != nil {
			return nil, nil, err
		}
		type row struct {
			labels string
			st     stats
		}
		var rows []row
		for _, s := range series {
			if st, ok := summarize([]metrics.Series{s}); ok {
				rows = append(rows, row{labelString(s.Labels), st})
			}
		}
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].st.max > rows[j].st.max })
		fmt.Fprintf(&b, "%d series over the last %s (step %s), highest maximum first\n", len(series), short(window), short(step))
		for i, r := range rows {
			if i == limit {
				fmt.Fprintf(&b, "(%d more; aggregate with sum by (...) or topk)\n", len(rows)-limit)
				break
			}
			fmt.Fprintf(&b, "%s now %s, avg %s, p95 %s, max %s, %s\n", r.labels,
				number(r.st.now), number(r.st.avg), number(r.st.p95), number(r.st.max), r.st.trend)
		}
		return d.text(redact.Text(b.String())), nil, nil
	})
}

func labelString(l map[string]string) string {
	if len(l) == 0 {
		return "{}"
	}
	name := l["__name__"]
	var parts []string
	for _, k := range sortedKeys(l) {
		if k != "__name__" {
			parts = append(parts, fmt.Sprintf("%s=%q", k, l[k]))
		}
	}
	return name + "{" + strings.Join(parts, ", ") + "}"
}

// --- list_alerts ------------------------------------------------------------

type listAlertsIn struct {
	Namespace string `json:"namespace,omitempty" jsonschema:"only alerts with this namespace label; empty means all in scope"`
	State     string `json:"state,omitempty" jsonschema:"firing (default), pending or all"`
}

// metaAlerts always fire by design and say nothing about the cluster.
var metaAlerts = map[string]bool{"Watchdog": true, "InfoInhibitor": true, "DeadMansSwitch": true}

var severityRank = map[string]int{"critical": 3, "error": 3, "warning": 2, "info": 1}

// objectLabels name the objects an alert is about, in the order shown.
var objectLabels = []string{"deployment", "statefulset", "daemonset", "job_name", "cronjob", "pod", "container", "service", "node",
	"persistentvolumeclaim", "horizontalpodautoscaler"}

type alertGroup struct {
	name, severity, summary string
	count                   int
	since                   time.Time
	namespaces, objects     map[string]bool
}

func (d *Deps) alertGroups(ctx context.Context, ns, state string) ([]*alertGroup, int, error) {
	alerts, err := d.Metrics.Alerts(ctx)
	if err != nil {
		return nil, 0, err
	}
	groups := map[string]*alertGroup{}
	hidden := 0
	for _, a := range alerts {
		if metaAlerts[a.Labels["alertname"]] || (state != "all" && a.State != state) {
			continue
		}
		alertNS := a.Labels["namespace"]
		if ns != "" && alertNS != ns {
			continue
		}
		if d.Policy.Scoped() && (alertNS == "" || d.Policy.CheckNamespace(alertNS) != nil) {
			hidden++
			continue
		}
		key := a.Labels["alertname"] + "\x00" + a.Labels["severity"]
		g := groups[key]
		if g == nil {
			g = &alertGroup{name: a.Labels["alertname"], severity: orDefault(a.Labels["severity"], "none"),
				summary: orDefault(a.Annotations["summary"], a.Annotations["description"]), since: a.ActiveAt,
				namespaces: map[string]bool{}, objects: map[string]bool{}}
			groups[key] = g
		}
		g.count++
		if a.ActiveAt.Before(g.since) {
			g.since = a.ActiveAt
		}
		if alertNS != "" {
			g.namespaces[alertNS] = true
		}
		for _, l := range objectLabels {
			if v := a.Labels[l]; v != "" {
				obj := strings.TrimSuffix(l, "_name") + " " + v
				if alertNS != "" && l != "node" {
					obj = strings.TrimSuffix(l, "_name") + " " + alertNS + "/" + v
				}
				g.objects[obj] = true
				break
			}
		}
	}
	out := make([]*alertGroup, 0, len(groups))
	for _, g := range groups {
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool {
		if severityRank[out[i].severity] != severityRank[out[j].severity] {
			return severityRank[out[i].severity] > severityRank[out[j].severity]
		}
		if out[i].count != out[j].count {
			return out[i].count > out[j].count
		}
		return out[i].name < out[j].name
	})
	return out, hidden, nil
}

func registerListAlerts(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "list_alerts",
		Description: "Active Prometheus alerts, grouped by alert name and severity, most severe first: how many fire, since when, " +
			"in which namespaces, the affected workloads, pods or nodes, and the alert's summary. Always-firing meta alerts " +
			"(Watchdog, InfoInhibitor) are left out. Follow up with diagnose_workload for an affected workload.",
		Annotations: readOnly("List alerts"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in listAlertsIn) (*mcp.CallToolResult, any, error) {
		if d.Metrics == nil {
			return nil, nil, errNoMetrics
		}
		state := orDefault(in.State, "firing")
		if state != "firing" && state != "pending" && state != "all" {
			return nil, nil, fmt.Errorf("state %q: want firing, pending or all", in.State)
		}
		if in.Namespace != "" {
			if err := d.Policy.CheckNamespace(in.Namespace); err != nil {
				return nil, nil, err
			}
		}
		groups, hidden, err := d.alertGroups(ctx, in.Namespace, state)
		if err != nil {
			return nil, nil, err
		}
		var b strings.Builder
		total := 0
		for _, g := range groups {
			total += g.count
		}
		fmt.Fprintf(&b, "%d %s alerts in %d groups\n", total, state, len(groups))
		now := d.now()
		for _, g := range groups {
			fmt.Fprintf(&b, "\n[%s] %s: %d, since %s", g.severity, g.name, g.count, age(now.Sub(g.since)))
			if len(g.namespaces) > 0 {
				fmt.Fprintf(&b, ", namespaces %s", joinLimited(sortedKeys(g.namespaces), 5))
			}
			b.WriteString("\n")
			if g.summary != "" {
				fmt.Fprintf(&b, "  %s\n", oneLine(g.summary, 240))
			}
			if len(g.objects) > 0 {
				fmt.Fprintf(&b, "  affected: %s\n", joinLimited(sortedKeys(g.objects), 8))
			}
		}
		if hidden > 0 {
			fmt.Fprintf(&b, "\n%d alerts outside the namespace scope or without a namespace are not shown\n", hidden)
		}
		return d.text(redact.Text(b.String())), nil, nil
	})
}

// --- helpers ----------------------------------------------------------------

// parseWindow parses a time window ending now; empty means one hour.
func parseWindow(s string) (time.Duration, error) {
	if s == "" {
		return time.Hour, nil
	}
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.Atoi(days)
		if err == nil && n > 0 {
			return time.Duration(n) * 24 * time.Hour, nil
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < time.Minute {
		return 0, fmt.Errorf("range %q: want a duration of at least 1m, e.g. 15m, 1h, 24h or 7d", s)
	}
	return d, nil
}

// short prints durations without zero units: 1h, 90m -> 1h30m, 24h -> 1d.
func short(d time.Duration) string {
	if d >= 24*time.Hour && d%(24*time.Hour) == 0 {
		return fmt.Sprintf("%dd", d/(24*time.Hour))
	}
	s := d.String() // e.g. 1h0m0s, 1m30s, 45s
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

func cores(v float64) string {
	switch {
	case v == 0:
		return "0"
	case v < 0.001:
		return "<1m"
	case v < 1:
		return fmt.Sprintf("%.0fm", v*1000)
	}
	return strconv.FormatFloat(math.Round(v*100)/100, 'f', -1, 64)
}

func bytesIEC(v float64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	i := 0
	for math.Abs(v) >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	if i == 0 || v >= 100 {
		return fmt.Sprintf("%.0f%s", v, units[i])
	}
	return fmt.Sprintf("%.1f%s", v, units[i])
}

func percentOf1(v float64) string { return fmt.Sprintf("%.0f%%", v*100) }

func number(v float64) string {
	switch {
	case math.IsNaN(v):
		return "NaN"
	case math.Abs(v) >= 1e6 || (v != 0 && math.Abs(v) < 1e-3):
		return strconv.FormatFloat(v, 'g', 4, 64)
	}
	return strconv.FormatFloat(math.Round(v*1000)/1000, 'f', -1, 64)
}

func joinLimited(names []string, limit int) string {
	if len(names) > limit {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:limit], ", "), len(names)-limit)
	}
	return strings.Join(names, ", ")
}

func hasCPULimit(t *corev1.PodTemplateSpec) bool {
	if t == nil {
		return false
	}
	for _, c := range t.Spec.Containers {
		if _, ok := c.Resources.Limits[corev1.ResourceCPU]; ok {
			return true
		}
	}
	return false
}

// addUsage adds metric findings and a usage section to a diagnosis. A failing
// backend never fails the diagnosis; it is reported instead.
func (d *Deps) addUsage(ctx context.Context, t *target, r *report, pods []corev1.Pod) {
	u, err := d.workloadUsage(ctx, t, pods, time.Hour)
	if err != nil {
		r.section("Usage (Prometheus)", "not available: "+oneLine(err.Error(), 200))
		return
	}
	for _, f := range u.findings {
		r.add(f.sev, "%s", f.text)
	}
	r.section("Usage over the last 1h (Prometheus; details with workload_metrics)", u.lines()...)
}

// alertProblems adds firing alerts to a triage: critical groups one by one,
// the rest as one line, so alerts do not drown the cluster's own findings.
func (t *triage) alerts(ctx context.Context, ns string) {
	groups, _, err := t.d.alertGroups(ctx, ns, "firing")
	if err != nil {
		t.note("Prometheus alerts", err)
		return
	}
	var other []string
	for _, g := range groups {
		if severityRank[g.severity] >= 3 {
			text := fmt.Sprintf("%d firing", g.count)
			if g.summary != "" {
				text += ": " + g.summary
			}
			if len(g.objects) > 0 {
				text += " (" + joinLimited(sortedKeys(g.objects), 3) + ")"
			}
			t.add(&triageProblem{sev: sevError, what: "Alert " + g.name, text: text, next: "list_alerts"})
			continue
		}
		other = append(other, fmt.Sprintf("%s %d", g.name, g.count))
	}
	if len(other) > 0 {
		t.add(&triageProblem{sev: sevInfo, what: "Prometheus alerts", text: "also firing: " + joinLimited(other, 6), next: "list_alerts"})
	}
}

// promServices are name fragments and ports of common Prometheus-compatible
// query endpoints.
var promServices = []struct {
	fragment string
	port     int32
}{
	{"thanos-query", 9090}, {"prometheus", 9090}, {"vmselect", 8481}, {"victoria-metrics", 8428}, {"vmsingle", 8429},
	{"mimir-query-frontend", 8080}, {"mimir-nginx", 80},
}

// discoverPrometheus lists in-cluster Services that look like a
// Prometheus-compatible query API, as URLs. It only reads Services and only
// suggests: connecting to a backend is the operator's decision.
func (d *Deps) discoverPrometheus(ctx context.Context) []string {
	var namespaces []string
	if d.Policy.Scoped() {
		namespaces = d.Policy.Namespaces
	} else {
		namespaces = []string{""}
	}
	var out []string
	for _, ns := range namespaces {
		if strings.ContainsAny(ns, "*?[") {
			continue // globs cannot be listed directly
		}
		list, err := d.Clients.Typed.CoreV1().Services(ns).List(ctx, metav1.ListOptions{Limit: 500})
		if err != nil {
			continue
		}
		for _, svc := range list.Items {
			if strings.HasSuffix(svc.Name, "-operated") || strings.Contains(svc.Name, "operator") || strings.Contains(svc.Name, "alertmanager") ||
				strings.Contains(svc.Name, "exporter") || strings.Contains(svc.Name, "kube-state") {
				continue
			}
			for _, p := range promServices {
				if !strings.Contains(svc.Name, p.fragment) || !hasPort(&svc, p.port) {
					continue
				}
				out = append(out, fmt.Sprintf("http://%s.%s.svc:%d", svc.Name, svc.Namespace, p.port))
				break
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func hasPort(svc *corev1.Service, port int32) bool {
	for _, p := range svc.Spec.Ports {
		if p.Port == port {
			return true
		}
	}
	return false
}
