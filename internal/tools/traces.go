package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/SoufianAy/kubewitness/internal/redact"
	"github.com/SoufianAy/kubewitness/internal/traces"
)

// ToolsetTraces needs a trace backend.
const ToolsetTraces = "traces"

var errNoTraces = errors.New("no trace backend is configured (backends.tempo.url or backends.jaeger.url)")

type findTracesIn struct {
	Service     string `json:"service,omitempty" jsonschema:"service name (resource attribute service.name)"`
	Operation   string `json:"operation,omitempty" jsonschema:"only spans of this operation (span name), e.g. GET /pay"`
	Query       string `json:"query,omitempty" jsonschema:"Tempo only: TraceQL instead of service/operation/errorsOnly/minDuration, e.g. { span.http.route = \"/pay\" && status = error }"`
	ErrorsOnly  bool   `json:"errorsOnly,omitempty" jsonschema:"only traces with a failing span of the service"`
	MinDuration string `json:"minDuration,omitempty" jsonschema:"only traces with a span of the service slower than this, e.g. 500ms"`
	Since       string `json:"since,omitempty" jsonschema:"time window ending now, e.g. 15m or 6h; default 1h"`
	Limit       int64  `json:"limit,omitempty" jsonschema:"traces shown; default 20"`
}

func registerFindTraces(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "find_traces",
		Description: "Find traces in Tempo or Jaeger: the slowest or failing requests of a service in a time window, slowest " +
			"first, with root service and operation, duration, start and matching spans. Give a service (plus operation, " +
			"errorsOnly or minDuration), or with Tempo a TraceQL query. Follow up with get_trace for one trace.",
		Annotations: readOnly("Find traces"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in findTracesIn) (*mcp.CallToolResult, any, error) {
		if d.Traces == nil {
			return nil, nil, errNoTraces
		}
		tq, err := traceQuery(in)
		if err != nil {
			return nil, nil, err
		}
		query, err := d.Traces.Describe(tq)
		if err != nil {
			return nil, nil, err
		}
		window, err := parseWindow(in.Since)
		if err != nil {
			return nil, nil, err
		}
		maxTraces := int64(d.Traces.Budget().MaxTraces)
		limit := clamp(in.Limit, min(20, maxTraces), maxTraces)
		end := d.now()
		// Ask for the budget's worth and sort by duration: backends return
		// matches in no particular order.
		found, err := d.Traces.Search(ctx, tq, end.Add(-window), end, int(maxTraces))
		if err != nil {
			return nil, nil, err
		}
		sort.SliceStable(found, func(i, j int) bool { return found[i].Duration > found[j].Duration })
		var b strings.Builder
		fmt.Fprintf(&b, "%s query: %s\nwindow: last %s\n%d traces", d.Traces.Kind(), query, short(window), len(found))
		if int64(len(found)) >= maxTraces {
			b.WriteString(" (the search limit was reached; there may be more, narrow the query)")
		}
		b.WriteString(", slowest first\n\n")
		for i, t := range found {
			if int64(i) == limit {
				fmt.Fprintf(&b, "(%d more)\n", len(found)-int(limit))
				break
			}
			fmt.Fprintf(&b, "%s %8s  %s: %s, %s ago", t.TraceID, roundDuration(t.Duration), orDefault(t.RootService, "<root not found>"),
				orDefault(t.RootName, "?"), age(end.Sub(t.Start)))
			if t.MatchedSpans > 0 {
				fmt.Fprintf(&b, ", %d matching spans", t.MatchedSpans)
			}
			b.WriteString("\n")
		}
		if len(found) == 0 {
			b.WriteString("No traces match. Check the service name with a broader query, e.g. {} in a short window.\n")
		}
		return d.text(redact.Text(b.String())), nil, nil
	})
}

func traceQuery(in findTracesIn) (traces.Query, error) {
	if q := strings.TrimSpace(in.Query); q != "" {
		if in.Service != "" || in.Operation != "" || in.ErrorsOnly || in.MinDuration != "" {
			return traces.Query{}, errors.New("give either query or service/operation/errorsOnly/minDuration, not both")
		}
		return traces.Query{Raw: q}, nil
	}
	if in.Service == "" {
		return traces.Query{}, errors.New("give a service or a TraceQL query")
	}
	q := traces.Query{Service: in.Service, Operation: in.Operation, ErrorsOnly: in.ErrorsOnly}
	if in.MinDuration != "" {
		dur, err := time.ParseDuration(in.MinDuration)
		if err != nil || dur <= 0 {
			return traces.Query{}, fmt.Errorf("minDuration %q: want a duration such as 500ms or 2s", in.MinDuration)
		}
		q.MinDuration = dur
	}
	return q, nil
}

type getTraceIn struct {
	TraceID string `json:"traceId" jsonschema:"trace ID (hex), e.g. from find_traces"`
}

// maxTreeSpans bounds the span tree in get_trace output.
const maxTreeSpans = 40

// spanAttributes are shown for failing spans and on the critical path.
var spanAttributes = []string{
	"http.request.method", "http.method", "http.route", "url.path", "http.target", "http.response.status_code", "http.status_code",
	"rpc.service", "rpc.method", "rpc.grpc.status_code", "db.system", "db.operation", "db.statement", "db.query.text",
	"messaging.system", "messaging.destination.name", "server.address", "net.peer.name", "peer.service", "error.type",
	"k8s.namespace.name", "k8s.pod.name",
}

func registerGetTrace(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "get_trace",
		Description: "One trace from Tempo or Jaeger, reduced to what explains it: the failing spans (deepest first, with status message, " +
			"exception and key attributes), the critical path with the time each step adds, time per service, and a compact " +
			"span tree. Credentials in attributes are redacted.",
		Annotations: readOnly("Get trace"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in getTraceIn) (*mcp.CallToolResult, any, error) {
		if d.Traces == nil {
			return nil, nil, errNoTraces
		}
		spans, err := d.Traces.Trace(ctx, strings.TrimSpace(in.TraceID))
		if err != nil {
			return nil, nil, err
		}
		return d.text(redact.Text(renderTrace(in.TraceID, traces.Build(spans)))), nil, nil
	})
}

func renderTrace(id string, t *traces.Tree) string {
	var b strings.Builder
	services := map[string]bool{}
	for _, s := range t.Spans {
		services[s.Service] = true
	}
	root := t.Root()
	if root == nil {
		return fmt.Sprintf("trace %s: no root span found (%d spans)\n", id, len(t.Spans))
	}
	errs := t.Errors()
	fmt.Fprintf(&b, "trace %s: %s %s, %s, %d spans in %s", id, root.Service, root.Name, roundDuration(t.Duration()),
		len(t.Spans), plural(len(services), "service"))
	if len(errs) > 0 {
		fmt.Fprintf(&b, ", %d failing spans", len(errs))
	}
	b.WriteString("\n")
	if len(t.Roots) > 1 {
		fmt.Fprintf(&b, "note: %d spans have no parent in the trace (not ingested yet or dropped); the tree has several roots\n", len(t.Roots)-1)
	}

	if len(errs) > 0 {
		b.WriteString("\nFailing spans, deepest first (the first is usually the cause):\n")
		for i, s := range errs {
			if i == 5 {
				fmt.Fprintf(&b, "(%d more failing spans, see the tree)\n", len(errs)-5)
				break
			}
			fmt.Fprintf(&b, "- %s %s (%s)", s.Service, s.Name, roundDuration(s.Duration()))
			if s.StatusMsg != "" {
				fmt.Fprintf(&b, ": %s", oneLine(s.StatusMsg, 300))
			}
			b.WriteString("\n")
			for _, e := range s.Events {
				if e.Name == "exception" {
					fmt.Fprintf(&b, "    exception %s: %s\n", e.Attributes["exception.type"], oneLine(e.Attributes["exception.message"], 300))
				}
			}
			if a := attrLine(s); a != "" {
				fmt.Fprintf(&b, "    %s\n", a)
			}
		}
	}

	b.WriteString("\nCritical path (what the request waited for; self = time spent in the span itself):\n")
	for _, s := range t.CriticalPath() {
		fmt.Fprintf(&b, "- %s %s: %s, self %s%s\n", s.Service, s.Name, roundDuration(s.Duration()), roundDuration(t.SelfTime(s)), errMark(s))
	}

	st := t.ServiceTime()
	names := sortedKeys(st)
	sort.SliceStable(names, func(i, j int) bool { return st[names[i]] > st[names[j]] })
	b.WriteString("\nSelf time per service:")
	for i, n := range names {
		if i == 6 {
			break
		}
		fmt.Fprintf(&b, " %s %s", n, roundDuration(st[n]))
		if i < len(names)-1 && i < 5 {
			b.WriteString(",")
		}
	}
	b.WriteString("\n")

	b.WriteString("\nSpans (offset from the trace start, duration):\n")
	shown := 0
	var walk func(s *traces.Span, depth int)
	walk = func(s *traces.Span, depth int) {
		if shown == maxTreeSpans {
			return
		}
		shown++
		fmt.Fprintf(&b, "%s+%s %s %s %s%s\n", strings.Repeat("  ", depth), roundDuration(s.Start.Sub(t.Start)), roundDuration(s.Duration()),
			s.Service, s.Name, errMark(s))
		children := t.Children[s.ID]
		// Collapse long runs of siblings with the same name (N+1 queries).
		for i := 0; i < len(children); i++ {
			j := i
			for j+1 < len(children) && children[j+1].Name == children[i].Name && children[j+1].Service == children[i].Service {
				j++
			}
			if j-i >= 3 {
				total := time.Duration(0)
				failed := 0
				for _, c := range children[i : j+1] {
					total += c.Duration()
					if c.Error {
						failed++
					}
				}
				shown++
				fmt.Fprintf(&b, "%s%dx %s %s, %s in total", strings.Repeat("  ", depth+1), j-i+1, children[i].Service, children[i].Name, roundDuration(total))
				if failed > 0 {
					fmt.Fprintf(&b, ", %d failed", failed)
				}
				b.WriteString(" (repeated calls)\n")
				i = j
				continue
			}
			walk(children[i], depth+1)
		}
	}
	for _, r := range t.Roots {
		walk(r, 0)
	}
	if shown >= maxTreeSpans && len(t.Spans) > shown {
		fmt.Fprintf(&b, "(%d more spans not shown)\n", len(t.Spans)-shown)
	}
	return b.String()
}

func errMark(s *traces.Span) string {
	if s.Error {
		return " [error]"
	}
	return ""
}

func attrLine(s *traces.Span) string {
	var parts []string
	for _, k := range spanAttributes {
		if v, ok := s.Attributes[k]; ok && v != "" {
			parts = append(parts, k+"="+oneLine(v, 160))
		}
	}
	return strings.Join(slices.Compact(parts), " ")
}

// roundDuration keeps three significant digits: 1.23s, 45.6ms, 789µs.
func roundDuration(d time.Duration) string {
	switch {
	case d >= 10*time.Second:
		return d.Round(100 * time.Millisecond).String()
	case d >= time.Second:
		return d.Round(10 * time.Millisecond).String()
	case d >= 100*time.Millisecond:
		return d.Round(time.Millisecond).String()
	case d >= 10*time.Millisecond:
		return d.Round(100 * time.Microsecond).String()
	case d >= time.Millisecond:
		return d.Round(10 * time.Microsecond).String()
	}
	return d.Round(time.Microsecond).String()
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	if strings.HasSuffix(word, "y") {
		return fmt.Sprintf("%d %sies", n, strings.TrimSuffix(word, "y"))
	}
	return fmt.Sprintf("%d %ss", n, word)
}
