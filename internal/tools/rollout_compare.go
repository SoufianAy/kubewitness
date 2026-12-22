package tools

import (
	"context"
	"fmt"
	"math"
	"sort"
	"time"
)

func (d *Deps) compareRollout(ctx context.Context, in rolloutHistoryIn, revs []revisionInfo) (*report, error) {
	if len(revs) < 2 {
		return nil, fmt.Errorf("at least two retained revisions are needed for comparison")
	}
	sort.Slice(revs, func(i, j int) bool { return revs[i].number > revs[j].number })
	current := revs[0]
	var baseline *revisionInfo
	for i := 1; i < len(revs); i++ {
		r := &revs[i]
		if (in.BaselineRevision != 0 && r.number == in.BaselineRevision) ||
			(in.BaselineRevision == 0 && r.ready) {
			baseline = r
			break
		}
	}
	r := newReport()
	r.header = fmt.Sprintf("Rollout comparison for %s/%s, current revision %d (%s):", in.Namespace, in.Name, current.number, current.name)
	if baseline == nil {
		r.section("Not checked", "a healthy baseline was not available in retained revision status; pass baselineRevision from a known good rollout")
		return r, nil
	}
	basis := "ready ReplicaSet"
	if in.BaselineRevision != 0 {
		basis = "operator-selected baseline"
	}
	r.section("Baseline", fmt.Sprintf("revision %d (%s), %s", baseline.number, baseline.name, basis))
	changes := templateDiff(baseline.template, current.template)
	if len(changes) == 0 {
		changes = []string{"no observed template changes"}
	}
	r.section("Template changes", changes...)
	if d.Metrics == nil {
		r.section("Not checked", "HTTP error rate and latency: no metrics backend configured")
		return r, nil
	}
	boundary := current.created.Time
	if boundary.IsZero() || baseline.created.IsZero() || !boundary.After(baseline.created.Time) {
		r.section("Not checked", "HTTP telemetry: revision creation times do not identify a usable transition")
		return r, nil
	}
	// Leave room for rolling transitions and compare equal windows on each side.
	const settle = 2 * time.Minute
	window := min(15*time.Minute, d.Metrics.Budget().MaxRange, d.now().Sub(boundary)-settle,
		boundary.Sub(baseline.created.Time)-settle).Truncate(time.Minute)
	if window < 5*time.Minute {
		r.section("Not checked", "HTTP telemetry: fewer than five comparable minutes on one side of the revision")
		return r, nil
	}
	r.section("HTTP telemetry (Istio / Prometheus, workload-wide)",
		d.rolloutTraffic(ctx, in, "Before", boundary.Add(-settle), window),
		d.rolloutTraffic(ctx, in, "After", boundary.Add(settle+window), window),
		"Windows are aligned to revision creation. The traffic can include overlapping revisions and does not establish causality.")
	return r, nil
}

func (d *Deps) rolloutTraffic(ctx context.Context, in rolloutHistoryIn, title string, end time.Time, window time.Duration) string {
	sel := fmt.Sprintf(`reporter="destination",destination_workload_namespace=%q,destination_workload=%q`, in.Namespace, in.Name)
	rangeSelector := fmt.Sprintf("[%dm]", int(window/time.Minute))
	total, ok := d.rolloutSample(ctx, fmt.Sprintf(`sum(increase(istio_requests_total{%s}%s))`, sel, rangeSelector), end)
	start := end.Add(-window).UTC().Format(time.RFC3339)
	finish := end.UTC().Format(time.RFC3339)
	if !ok || total < 1 {
		return fmt.Sprintf("%s %s to %s: no usable request count", title, start, finish)
	}
	errs, ok := d.rolloutSample(ctx, fmt.Sprintf(`sum(increase(istio_requests_total{%s,response_code=~"5.."}%s)) or vector(0)`, sel, rangeSelector), end)
	errorRate := "unavailable"
	if ok && errs >= 0 && errs <= total {
		errorRate = fmt.Sprintf("%.1f%%", errs/total*100)
	}
	p95, ok := d.rolloutSample(ctx, fmt.Sprintf(`histogram_quantile(0.95,sum by(le)(rate(istio_request_duration_milliseconds_bucket{%s}%s)))`, sel, rangeSelector), end)
	latency := "unavailable"
	if ok && p95 >= 0 {
		latency = fmt.Sprintf("%.0fms", p95)
	}
	return fmt.Sprintf("%s %s to %s: %.0f requests, HTTP 5xx %s, p95 latency %s", title, start, finish, total, errorRate, latency)
}

func (d *Deps) rolloutSample(ctx context.Context, query string, at time.Time) (float64, bool) {
	samples, err := d.Metrics.Query(ctx, query, at)
	if err != nil || len(samples) != 1 || math.IsNaN(samples[0].Value) || math.IsInf(samples[0].Value, 0) {
		return 0, false
	}
	return samples[0].Value, true
}
