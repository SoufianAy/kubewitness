package tools

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/SoufianAy/kubewitness/internal/logpattern"
	"github.com/SoufianAy/kubewitness/internal/logs"
	"github.com/SoufianAy/kubewitness/internal/metrics"
	"github.com/SoufianAy/kubewitness/internal/redact"
)

// ToolsetLogs needs a log backend.
const ToolsetLogs = "logs"

var errNoLogs = errors.New("no log backend is configured (backends.loki.url or backends.elasticsearch.url)")

type searchLogsIn struct {
	Query     string `json:"query,omitempty" jsonschema:"Loki: a LogQL query, e.g. {namespace=\"shop\", pod=~\"checkout-.*\"} |= \"timeout\". Elasticsearch: a Lucene query string on top of namespace/pod/container, e.g. timeout AND NOT healthz. Optional"`
	Namespace string `json:"namespace,omitempty" jsonschema:"namespace, used when query is empty"`
	Pod       string `json:"pod,omitempty" jsonschema:"pod name or regular expression, e.g. checkout-.*; used when query is empty"`
	Container string `json:"container,omitempty" jsonschema:"container name; used when query is empty"`
	Contains  string `json:"contains,omitempty" jsonschema:"only lines containing this text; used when query is empty"`
	Since     string `json:"since,omitempty" jsonschema:"time window ending now, e.g. 15m, 6h, 2d; default 1h"`
	Mode      string `json:"mode,omitempty" jsonschema:"patterns (default): lines grouped and counted; lines: the newest raw lines"`
	Limit     int64  `json:"limit,omitempty" jsonschema:"patterns: lines read (default and max: the log budget); lines: lines shown (default 100)"`
}

func registerSearchLogs(s *mcp.Server, d *Deps) {
	desc := "Search logs in Loki with LogQL, also for pods that no longer exist. By default the matching lines are grouped " +
		"into patterns with counts, pods and first and last occurrence; mode=lines returns the newest raw lines. " +
		"Metric queries (count_over_time, rate) are summarised per series. Without a query, give namespace and optionally " +
		"pod, container and contains. Query budgets apply (time range, lines)."
	if d.Elastic != nil {
		desc = "Search logs in Elasticsearch or OpenSearch, also for pods that no longer exist: give namespace and optionally " +
			"pod (name or prefix such as checkout-*), container, contains, and a Lucene query string. By default the matching " +
			"lines are grouped into patterns with counts, pods and first and last occurrence; mode=lines returns the newest raw " +
			"lines. Query budgets apply (time range, lines)."
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "search_logs",
		Description: desc,
		Annotations: readOnly("Search logs"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in searchLogsIn) (*mcp.CallToolResult, any, error) {
		if d.Elastic != nil {
			return d.searchElastic(ctx, in)
		}
		if d.Logs == nil {
			return nil, nil, errNoLogs
		}
		query, err := d.logQuery(in)
		if err != nil {
			return nil, nil, err
		}
		window, err := parseWindow(in.Since)
		if err != nil {
			return nil, nil, err
		}
		mode := orDefault(in.Mode, "patterns")
		maxLines := int64(d.Logs.Budget().MaxLines)
		var limit int64
		switch mode {
		case "patterns":
			limit = clamp(in.Limit, maxLines, maxLines)
		case "lines":
			limit = clamp(in.Limit, min(100, maxLines), maxLines)
		default:
			return nil, nil, fmt.Errorf("mode %q: want patterns or lines", in.Mode)
		}
		end := d.now()
		step := max(time.Minute, (window / 60).Round(time.Second))
		res, err := d.Logs.QueryRange(ctx, query, end.Add(-window), end, int(limit), step)
		if err != nil {
			return nil, nil, err
		}
		var b strings.Builder
		fmt.Fprintf(&b, "query: %s\nwindow: last %s\n", query, short(window))
		switch {
		case len(res.Series) > 0:
			renderLogSeries(&b, res.Series)
		case len(res.Entries) == 0:
			b.WriteString("\nNo matching lines. Check the labels with a broader selector, e.g. {" + d.Logs.NamespaceLabel + "=\"...\"}.\n")
		case mode == "lines":
			d.renderLogLines(&b, res.Entries)
		default:
			lines := make([]logpattern.Line, 0, len(res.Entries))
			for _, e := range res.Entries {
				lines = append(lines, logpattern.Line{Time: e.Time, Source: d.logSource(e.Labels), Text: redact.Text(e.Line)})
			}
			ps := logpattern.Group(lines)
			logpattern.Sort(ps)
			fmt.Fprintf(&b, "%d patterns in %d lines\n", len(ps), len(lines))
			b.WriteString(renderPatterns(ps, 25, end))
		}
		if int64(len(res.Entries)) >= limit {
			oldest := res.Entries[len(res.Entries)-1].Time
			for _, e := range res.Entries {
				if e.Time.Before(oldest) {
					oldest = e.Time
				}
			}
			fmt.Fprintf(&b, "\nnote: the line limit (%d) was reached; lines older than %s ago were not read. Narrow the query or the window.\n",
				limit, age(end.Sub(oldest)))
		}
		return d.text(redact.Text(b.String())), nil, nil
	})
}

// logQuery builds the LogQL query and checks it against the namespace scope:
// every stream selector must name one namespace inside the scope.
func (d *Deps) logQuery(in searchLogsIn) (string, error) {
	query := strings.TrimSpace(in.Query)
	if query == "" {
		if in.Namespace == "" {
			return "", errors.New("give a LogQL query or at least a namespace")
		}
		matchers := []string{fmt.Sprintf("%s=%s", d.Logs.NamespaceLabel, strconv.Quote(in.Namespace))}
		if in.Pod != "" {
			op := "="
			if strings.ContainsAny(in.Pod, `.*+?[]()|\`) {
				op = "=~"
				if _, err := regexp.Compile(in.Pod); err != nil {
					return "", fmt.Errorf("pod %q is not a valid regular expression: %w", in.Pod, err)
				}
			}
			matchers = append(matchers, fmt.Sprintf("%s%s%s", d.Logs.PodLabel, op, strconv.Quote(in.Pod)))
		}
		if in.Container != "" {
			matchers = append(matchers, fmt.Sprintf("%s=%s", d.Logs.ContainerLabel, strconv.Quote(in.Container)))
		}
		query = "{" + strings.Join(matchers, ", ") + "}"
		if in.Contains != "" {
			query += " |= " + strconv.Quote(in.Contains)
		}
	} else if in.Namespace != "" || in.Pod != "" || in.Container != "" || in.Contains != "" {
		return "", errors.New("give either query or namespace/pod/container/contains, not both")
	}

	selectors, err := logs.Selectors(query)
	if err != nil {
		return "", fmt.Errorf("query: %w", err)
	}
	for _, sel := range selectors {
		matchers, err := logs.ParseSelector(sel)
		if err != nil {
			return "", fmt.Errorf("query: %w", err)
		}
		if !d.Policy.Scoped() {
			continue
		}
		ns := ""
		for _, m := range matchers {
			if m.Label == d.Logs.NamespaceLabel && m.Op == "=" {
				ns = m.Value
			}
		}
		if ns == "" {
			return "", fmt.Errorf("a namespace scope is configured: every stream selector needs %s=\"<namespace>\" (got {%s})",
				d.Logs.NamespaceLabel, sel)
		}
		if err := d.Policy.CheckNamespace(ns); err != nil {
			return "", err
		}
	}
	return query, nil
}

func (d *Deps) logSource(labels map[string]string) string {
	for _, l := range []string{d.Logs.PodLabel, "pod", "k8s_pod_name", "instance", "job"} {
		if v := labels[l]; v != "" {
			if c := labels[d.Logs.ContainerLabel]; c != "" && l == d.Logs.PodLabel {
				return v + "/" + c
			}
			return v
		}
	}
	return labelString(labels)
}

func (d *Deps) renderLogLines(b *strings.Builder, entries []logs.Entry) {
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Time.After(entries[j].Time) })
	fmt.Fprintf(b, "%d lines, newest first\n\n", len(entries))
	for _, e := range entries {
		fmt.Fprintf(b, "%s %s: %s\n", e.Time.UTC().Format("2006-01-02T15:04:05.000Z"), d.logSource(e.Labels), oneLine(e.Line, 500))
	}
}

func renderLogSeries(b *strings.Builder, series []logs.Series) {
	type row struct {
		labels string
		st     stats
	}
	var rows []row
	for _, s := range series {
		ms := metrics.Series{Labels: s.Labels}
		for _, p := range s.Points {
			ms.Points = append(ms.Points, metrics.Point{T: p.T, V: p.V})
		}
		if st, ok := summarize([]metrics.Series{ms}); ok {
			rows = append(rows, row{labelString(s.Labels), st})
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].st.max > rows[j].st.max })
	fmt.Fprintf(b, "%d series, highest maximum first\n", len(rows))
	for i, r := range rows {
		if i == 50 {
			fmt.Fprintf(b, "(%d more; aggregate with sum by (...) or topk)\n", len(rows)-50)
			break
		}
		fmt.Fprintf(b, "%s now %s, avg %s, max %s, %s\n", r.labels, number(r.st.now), number(r.st.avg), number(r.st.max), r.st.trend)
	}
}

// searchElastic is search_logs against Elasticsearch or OpenSearch. The
// namespace filter is always a term filter, so the scope cannot be escaped
// through the query string.
func (d *Deps) searchElastic(ctx context.Context, in searchLogsIn) (*mcp.CallToolResult, any, error) {
	if in.Namespace == "" && (d.Policy.Scoped() || strings.TrimSpace(in.Query) == "") {
		return nil, nil, errors.New("give a namespace (and optionally pod, container, contains, query)")
	}
	if in.Namespace != "" {
		if err := d.Policy.CheckNamespace(in.Namespace); err != nil {
			return nil, nil, err
		}
	}
	window, err := parseWindow(in.Since)
	if err != nil {
		return nil, nil, err
	}
	mode := orDefault(in.Mode, "patterns")
	maxLines := int64(d.Elastic.Budget().MaxLines)
	var limit int64
	switch mode {
	case "patterns":
		limit = clamp(in.Limit, maxLines, maxLines)
	case "lines":
		limit = clamp(in.Limit, min(100, maxLines), maxLines)
	default:
		return nil, nil, fmt.Errorf("mode %q: want patterns or lines", in.Mode)
	}
	f := logs.Filter{Namespace: in.Namespace, Pod: in.Pod, Container: in.Container, Contains: in.Contains, Query: strings.TrimSpace(in.Query)}
	end := d.now()
	entries, err := d.Elastic.Search(ctx, f, end.Add(-window), end, int(limit))
	if err != nil {
		return nil, nil, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "index: %s\nfilter: %s\nwindow: last %s\n", d.Elastic.Index(), describeFilter(f), short(window))
	switch {
	case len(entries) == 0:
		fl := d.Elastic.Fields()
		fmt.Fprintf(&b, "\nNo matching lines. Check the index pattern and the field names (namespace field %s, pod field %s) "+
			"with a broader filter.\n", fl.Namespace, fl.Pod)
	case mode == "lines":
		fmt.Fprintf(&b, "%d lines, newest first\n\n", len(entries))
		for _, e := range entries {
			fmt.Fprintf(&b, "%s %s: %s\n", e.Time.UTC().Format("2006-01-02T15:04:05.000Z"), elasticSource(e.Labels), oneLine(e.Line, 500))
		}
	default:
		lines := make([]logpattern.Line, 0, len(entries))
		for _, e := range entries {
			lines = append(lines, logpattern.Line{Time: e.Time, Source: elasticSource(e.Labels), Text: redact.Text(e.Line)})
		}
		ps := logpattern.Group(lines)
		logpattern.Sort(ps)
		fmt.Fprintf(&b, "%d patterns in %d lines\n", len(ps), len(lines))
		b.WriteString(renderPatterns(ps, 25, end))
	}
	if int64(len(entries)) >= limit && len(entries) > 0 {
		fmt.Fprintf(&b, "\nnote: the line limit (%d) was reached; lines older than %s ago were not read. Narrow the filter or the window.\n",
			limit, age(end.Sub(entries[len(entries)-1].Time)))
	}
	return d.text(redact.Text(b.String())), nil, nil
}

func describeFilter(f logs.Filter) string {
	var parts []string
	for _, kv := range [][2]string{{"namespace", f.Namespace}, {"pod", f.Pod}, {"container", f.Container}, {"contains", f.Contains}, {"query", f.Query}} {
		if kv[1] != "" {
			parts = append(parts, kv[0]+"="+strconv.Quote(kv[1]))
		}
	}
	return orDefault(strings.Join(parts, " "), "none")
}

func elasticSource(l map[string]string) string {
	switch {
	case l["pod"] != "" && l["container"] != "":
		return l["pod"] + "/" + l["container"]
	case l["pod"] != "":
		return l["pod"]
	}
	return orDefault(l["namespace"], "?")
}
