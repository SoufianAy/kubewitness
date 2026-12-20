// Package traces is the client for trace backends. Every request goes
// through the backend guard and its query budget (ADR 0012).
package traces

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/SoufianAy/kubewitness/internal/backend"
	"github.com/SoufianAy/kubewitness/internal/config"
)

// Tempo queries one Tempo API.
type Tempo struct {
	base   string
	http   *http.Client
	budget backend.Budget
}

const maxResponseBytes = 32 << 20

// NewTempo builds a client from the configuration, behind the backend guard.
func NewTempo(c config.Tempo) (*Tempo, error) {
	budget := backend.DefaultBudget()
	budget.MaxRange, _ = time.ParseDuration(c.Budget.MaxRange)
	budget.Timeout, _ = time.ParseDuration(c.Budget.Timeout)
	budget.MaxTraces, budget.MaxConcurrent = c.Budget.MaxTraces, c.Budget.MaxConcurrent
	rt, err := backend.Auth{Name: "tempo", BearerTokenFile: c.BearerTokenFile, CAFile: c.CAFile, Headers: c.Headers}.Transport()
	if err != nil {
		return nil, err
	}
	g, err := backend.NewGuard(backend.Tempo, c.URL, budget, rt)
	if err != nil {
		return nil, err
	}
	return &Tempo{base: strings.TrimSuffix(c.URL, "/"), http: g.Client(), budget: budget}, nil
}

// Budget returns the limits queries must respect.
func (t *Tempo) Budget() backend.Budget { return t.budget }

// BuildInfo returns the backend's version, for cluster_info.
func (t *Tempo) BuildInfo(ctx context.Context) (string, error) {
	var r struct {
		Version string `json:"version"`
	}
	if err := t.get(ctx, "/api/status/buildinfo", nil, &r); err != nil {
		return "", err
	}
	return r.Version, nil
}

// Summary is one search result.
type Summary struct {
	TraceID      string
	RootService  string
	RootName     string
	Start        time.Time
	Duration     time.Duration
	MatchedSpans int
	// Errors is the number of matched spans with an error status, when the
	// backend reports it.
	Errors int
}

// Search runs a TraceQL search over [start, end].
func (t *Tempo) Search(ctx context.Context, traceql string, start, end time.Time, limit int) ([]Summary, error) {
	q := url.Values{
		"q":     {traceql},
		"start": {strconv.FormatInt(start.Unix(), 10)},
		"end":   {strconv.FormatInt(end.Unix(), 10)},
		"limit": {strconv.Itoa(limit)},
		"spss":  {"20"},
	}
	var r struct {
		Traces []struct {
			TraceID           string `json:"traceID"`
			RootServiceName   string `json:"rootServiceName"`
			RootTraceName     string `json:"rootTraceName"`
			StartTimeUnixNano string `json:"startTimeUnixNano"`
			DurationMs        int64  `json:"durationMs"`
			SpanSets          []struct {
				Matched int `json:"matched"`
				Spans   []struct {
					Attributes []attribute `json:"attributes"`
				} `json:"spans"`
			} `json:"spanSets"`
			SpanSet *struct {
				Matched int `json:"matched"`
			} `json:"spanSet"`
		} `json:"traces"`
	}
	if err := t.get(ctx, "/api/search", q, &r); err != nil {
		return nil, err
	}
	out := make([]Summary, 0, len(r.Traces))
	for _, tr := range r.Traces {
		ns, _ := strconv.ParseInt(tr.StartTimeUnixNano, 10, 64)
		s := Summary{TraceID: tr.TraceID, RootService: tr.RootServiceName, RootName: tr.RootTraceName,
			Start: time.Unix(0, ns), Duration: time.Duration(tr.DurationMs) * time.Millisecond}
		for _, set := range tr.SpanSets {
			s.MatchedSpans += set.Matched
			for _, sp := range set.Spans {
				for _, a := range sp.Attributes {
					if a.Key == "status" && a.Value.String() == "error" {
						s.Errors++
					}
				}
			}
		}
		if len(tr.SpanSets) == 0 && tr.SpanSet != nil {
			s.MatchedSpans = tr.SpanSet.Matched
		}
		out = append(out, s)
	}
	return out, nil
}

// Span is one span of a trace.
type Span struct {
	ID, ParentID string
	Service      string
	Name         string
	Kind         string
	Start, End   time.Time
	Error        bool
	StatusMsg    string
	Attributes   map[string]string
	Events       []Event
}

// Duration of the span.
func (s *Span) Duration() time.Duration { return s.End.Sub(s.Start) }

// Event is a span event, e.g. an exception.
type Event struct {
	Name       string
	Attributes map[string]string
}

var traceIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{1,32}$`)

// Trace fetches a trace by ID.
func (t *Tempo) Trace(ctx context.Context, id string) ([]*Span, error) {
	if !traceIDPattern.MatchString(id) {
		return nil, fmt.Errorf("trace ID %q: want up to 32 hex characters", id)
	}
	var raw json.RawMessage
	if err := t.get(ctx, "/api/v2/traces/"+id, nil, &raw); err != nil {
		var se *statusError
		if !errors.As(err, &se) || se.code != http.StatusNotFound {
			return nil, err
		}
		// Tempo before 2.5 only has the v1 endpoint.
		if err := t.get(ctx, "/api/traces/"+id, nil, &raw); err != nil {
			return nil, err
		}
	}
	return ParseOTLP(raw)
}

// ParseOTLP reads spans from OTLP JSON as Tempo returns it: either
// {"batches": [...]}, {"resourceSpans": [...]} or {"trace": {...}}.
func ParseOTLP(raw []byte) ([]*Span, error) {
	var doc struct {
		Trace         *otlpTrace     `json:"trace"`
		Batches       []resourceSpan `json:"batches"`
		ResourceSpans []resourceSpan `json:"resourceSpans"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("tempo: malformed trace: %w", err)
	}
	rs := append(doc.Batches, doc.ResourceSpans...)
	if doc.Trace != nil {
		rs = append(rs, doc.Trace.Batches...)
		rs = append(rs, doc.Trace.ResourceSpans...)
	}
	var out []*Span
	for _, r := range rs {
		res := attrMap(r.Resource.Attributes)
		service := res["service.name"]
		scopes := append(r.ScopeSpans, r.InstrumentationLibrarySpans...)
		for _, sc := range scopes {
			for _, s := range sc.Spans {
				span := &Span{
					ID: spanID(s.SpanID), ParentID: spanID(s.ParentSpanID), Service: service, Name: s.Name,
					Kind: strings.TrimPrefix(fmt.Sprint(s.Kind), "SPAN_KIND_"), Start: nanos(s.StartTimeUnixNano), End: nanos(s.EndTimeUnixNano),
					StatusMsg: s.Status.Message, Attributes: attrMap(s.Attributes),
				}
				code := fmt.Sprint(s.Status.Code)
				span.Error = code == "STATUS_CODE_ERROR" || code == "2"
				for k, v := range res {
					if strings.HasPrefix(k, "k8s.") {
						span.Attributes[k] = v
					}
				}
				for _, e := range s.Events {
					span.Events = append(span.Events, Event{Name: e.Name, Attributes: attrMap(e.Attributes)})
				}
				out = append(out, span)
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("tempo: the trace has no spans")
	}
	return out, nil
}

type otlpTrace struct {
	Batches       []resourceSpan `json:"batches"`
	ResourceSpans []resourceSpan `json:"resourceSpans"`
}

type resourceSpan struct {
	Resource struct {
		Attributes []attribute `json:"attributes"`
	} `json:"resource"`
	ScopeSpans                  []scopeSpan `json:"scopeSpans"`
	InstrumentationLibrarySpans []scopeSpan `json:"instrumentationLibrarySpans"`
}

type scopeSpan struct {
	Spans []struct {
		SpanID            string      `json:"spanId"`
		ParentSpanID      string      `json:"parentSpanId"`
		Name              string      `json:"name"`
		Kind              any         `json:"kind"`
		StartTimeUnixNano any         `json:"startTimeUnixNano"`
		EndTimeUnixNano   any         `json:"endTimeUnixNano"`
		Attributes        []attribute `json:"attributes"`
		Status            struct {
			Code    any    `json:"code"`
			Message string `json:"message"`
		} `json:"status"`
		Events []struct {
			Name       string      `json:"name"`
			Attributes []attribute `json:"attributes"`
		} `json:"events"`
	} `json:"spans"`
}

type attribute struct {
	Key   string   `json:"key"`
	Value anyValue `json:"value"`
}

type anyValue struct {
	StringValue *string  `json:"stringValue"`
	IntValue    any      `json:"intValue"`
	DoubleValue *float64 `json:"doubleValue"`
	BoolValue   *bool    `json:"boolValue"`
}

func (v anyValue) String() string {
	switch {
	case v.StringValue != nil:
		return *v.StringValue
	case v.IntValue != nil:
		return fmt.Sprint(v.IntValue)
	case v.DoubleValue != nil:
		return strconv.FormatFloat(*v.DoubleValue, 'f', -1, 64)
	case v.BoolValue != nil:
		return strconv.FormatBool(*v.BoolValue)
	}
	return ""
}

func attrMap(attrs []attribute) map[string]string {
	m := make(map[string]string, len(attrs))
	for _, a := range attrs {
		m[a.Key] = a.Value.String()
	}
	return m
}

// spanID normalises span IDs to hex: OTLP JSON uses hex, Tempo's v1 API
// returns base64.
func spanID(s string) string {
	if s == "" {
		return ""
	}
	if len(s) == 16 {
		if _, err := hex.DecodeString(s); err == nil {
			return strings.ToLower(s)
		}
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return hex.EncodeToString(b)
	}
	return s
}

func nanos(v any) time.Time {
	switch x := v.(type) {
	case string:
		n, _ := strconv.ParseInt(x, 10, 64)
		return time.Unix(0, n)
	case float64:
		return time.Unix(0, int64(x))
	}
	return time.Time{}
}

type statusError struct {
	code int
	msg  string
}

func (e *statusError) Error() string { return fmt.Sprintf("tempo: HTTP %d: %s", e.code, e.msg) }

func (t *Tempo) get(ctx context.Context, path string, q url.Values, out any) error {
	u := t.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := t.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("tempo: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("tempo: reading the response: %w", err)
	}
	if len(body) > maxResponseBytes {
		return fmt.Errorf("tempo: response larger than %d MiB", maxResponseBytes>>20)
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 300 {
			msg = msg[:300] + "..."
		}
		return &statusError{code: resp.StatusCode, msg: msg}
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("tempo: unexpected response: %w", err)
	}
	return nil
}
