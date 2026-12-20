package tools

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/SoufianAy/kubewitness/internal/logpattern"
	"github.com/SoufianAy/kubewitness/internal/redact"
)

type logPatternsIn struct {
	Kind      string `json:"kind" jsonschema:"Deployment, StatefulSet, DaemonSet, ReplicaSet, Job, CronJob or Pod"`
	Name      string `json:"name" jsonschema:"name of the workload"`
	Namespace string `json:"namespace" jsonschema:"namespace of the workload"`
	Container string `json:"container,omitempty" jsonschema:"only this container; default all containers"`
	Since     string `json:"since,omitempty" jsonschema:"time window ending now, e.g. 15m or 2h; default 1h"`
	TailLines int64  `json:"tailLines,omitempty" jsonschema:"lines read per container instance; default 500"`
	Limit     int64  `json:"limit,omitempty" jsonschema:"patterns shown; default 25, max 100"`
}

const (
	// maxLogPods bounds the pods whose logs one call reads.
	maxLogPods = 10
)

func registerLogPatterns(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "log_patterns",
		Description: "Read the logs of all pods of a workload and group the lines into patterns: numbers, IDs, IPs and times are " +
			"masked, equal messages are counted together, with the pods they come from, first and last occurrence and one " +
			"example. Errors come first. Includes the previous instance of restarted containers, where crashes are. " +
			"Use it to see what a workload is complaining about across replicas; use get_pod_logs for the raw lines of one pod.",
		Annotations: readOnly("Log patterns"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in logPatternsIn) (*mcp.CallToolResult, any, error) {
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
		t := &target{kind: kind, name: in.Name, ns: in.Namespace, owners: map[types.UID]bool{}, events: map[string]bool{}}
		if err := d.loadTarget(ctx, t, newReport()); err != nil {
			return nil, nil, explain(err)
		}
		pods, err := d.workloadPods(ctx, t)
		if err != nil {
			return nil, nil, explain(err)
		}
		tail := clamp(in.TailLines, 500, d.Policy.MaxLogLines)
		res := d.collectLogs(ctx, pods, in.Container, window, tail)
		var b strings.Builder
		fmt.Fprintf(&b, "%s %s/%s: ", kind, in.Namespace, in.Name)
		if len(pods) == 0 {
			b.WriteString("no pods, so no logs. Use diagnose_workload to see why.\n")
			return d.text(b.String()), nil, nil
		}
		ps := logpattern.Group(res.lines)
		logpattern.Sort(ps)
		fmt.Fprintf(&b, "%d patterns in %d lines from %d of %d pods (last %s, up to %d lines per container instance)\n",
			len(ps), len(res.lines), res.podsRead, len(pods), short(window), tail)
		b.WriteString(renderPatterns(ps, int(clamp(in.Limit, 25, 100)), d.now()))
		for _, n := range res.notes {
			b.WriteString("note: " + n + "\n")
		}
		return d.text(redact.Text(b.String())), nil, nil
	})
}

type collectedLogs struct {
	lines    []logpattern.Line
	podsRead int
	notes    []string
}

// collectLogs reads the logs of up to maxLogPods pods, unhealthy pods first,
// including the previous instance of restarted containers.
func (d *Deps) collectLogs(ctx context.Context, pods []corev1.Pod, container string, window time.Duration, tail int64) collectedLogs {
	var out collectedLogs
	pods = slices.Clone(pods)
	slices.SortStableFunc(pods, func(a, b corev1.Pod) int {
		ha, hb := podHealthy(&a), podHealthy(&b)
		switch {
		case ha == hb:
			return strings.Compare(a.Name, b.Name)
		case !ha:
			return -1
		}
		return 1
	})
	if len(pods) > maxLogPods {
		out.notes = append(out.notes, fmt.Sprintf("read %d of %d pods (unhealthy first)", maxLogPods, len(pods)))
		pods = pods[:maxLogPods]
	}
	since := int64(window.Seconds())
	found := false
	for i := range pods {
		p := &pods[i]
		read := false
		statuses := append(slices.Clone(p.Status.InitContainerStatuses), p.Status.ContainerStatuses...)
		for _, cs := range statuses {
			if container != "" && cs.Name != container {
				continue
			}
			found = true
			instances := []bool{false}
			if cs.RestartCount > 0 {
				instances = append(instances, true)
			}
			for _, previous := range instances {
				opts := &corev1.PodLogOptions{Container: cs.Name, Previous: previous, Timestamps: true, TailLines: &tail}
				if !previous {
					opts.SinceSeconds = &since
				}
				raw, err := d.Clients.Typed.CoreV1().Pods(p.Namespace).GetLogs(p.Name, opts).DoRaw(ctx)
				if err != nil || bytes.HasPrefix(raw, []byte("unable to retrieve container logs")) {
					if err != nil && !previous {
						out.notes = append(out.notes, fmt.Sprintf("%s/%s: %s", p.Name, cs.Name, oneLine(explain(err).Error(), 160)))
					}
					continue
				}
				read = true
				source := p.Name
				if len(p.Spec.Containers)+len(p.Spec.InitContainers) > 1 {
					source += "/" + cs.Name
				}
				if previous {
					source += " (previous)"
				}
				out.lines = append(out.lines, parseLogLines(raw, source, d.now().Add(-window), previous)...)
			}
		}
		if read {
			out.podsRead++
		}
	}
	if container != "" && !found && len(pods) > 0 {
		out.notes = append(out.notes, fmt.Sprintf("no container %q in the pods", container))
	}
	return out
}

// parseLogLines splits kubelet output with timestamps. Lines of a previous
// instance are kept even when older than the window: they are the crash.
func parseLogLines(raw []byte, source string, notBefore time.Time, keepOld bool) []logpattern.Line {
	var out []logpattern.Line
	for _, l := range strings.Split(string(raw), "\n") {
		if l == "" {
			continue
		}
		var ts time.Time
		if stamp, rest, ok := strings.Cut(l, " "); ok {
			if t, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
				ts, l = t, rest
			}
		}
		if !keepOld && !ts.IsZero() && ts.Before(notBefore) {
			continue
		}
		out = append(out, logpattern.Line{Time: ts, Source: source, Text: redact.Text(l)})
	}
	return out
}

// renderPatterns prints patterns most important first.
func renderPatterns(ps []*logpattern.Pattern, limit int, now time.Time) string {
	var b strings.Builder
	for i, p := range ps {
		if i == limit {
			rest := 0
			for _, q := range ps[limit:] {
				rest += q.Count
			}
			fmt.Fprintf(&b, "(%d more patterns with %d lines; raise limit or filter by container)\n", len(ps)-limit, rest)
			break
		}
		fmt.Fprintf(&b, "\n[%s] x%d", p.Level, p.Count)
		if len(p.Sources) > 0 {
			fmt.Fprintf(&b, " in %s", sourceList(p.Sources))
		}
		if !p.First.IsZero() {
			if p.Count == 1 || p.First.Equal(p.Last) {
				fmt.Fprintf(&b, ", %s ago", age(now.Sub(p.Last)))
			} else {
				fmt.Fprintf(&b, ", first %s ago, last %s ago", age(now.Sub(p.First)), age(now.Sub(p.Last)))
			}
		}
		fmt.Fprintf(&b, ": %s\n", p.Template)
		if p.Example != "" && p.Example != p.Template {
			fmt.Fprintf(&b, "  e.g. %s\n", oneLine(p.Example, 300))
		}
	}
	return b.String()
}

// sourceList names the pods of a pattern; sources are "pod", "pod/container"
// and "... (previous)".
func sourceList(sources map[string]int) string {
	pods := map[string]bool{}
	previous := false
	for s := range sources {
		name, prev := strings.CutSuffix(s, " (previous)")
		previous = previous || prev
		name, _, _ = strings.Cut(name, "/")
		pods[name] = true
	}
	names := sortedKeys(pods)
	var s string
	switch {
	case len(names) == 1:
		s = names[0]
	case len(names) > 3:
		s = fmt.Sprintf("%d pods (%s, ...)", len(names), strings.Join(names[:3], ", "))
	default:
		s = fmt.Sprintf("%d pods (%s)", len(names), strings.Join(names, ", "))
	}
	if previous {
		s += " incl. previous instances"
	}
	return s
}
