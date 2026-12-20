package traces

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/SoufianAy/kubewitness/internal/backend"
	"github.com/SoufianAy/kubewitness/internal/config"
)

// Jaeger queries the API v3 of Jaeger Query (Jaeger 1.35 and later, and
// Jaeger v2, which removed the older internal API). Traces come back as
// OTLP JSON, the same format Tempo returns.
type Jaeger struct {
	base   string
	http   *http.Client
	budget backend.Budget
}

// NewJaeger builds a client from the configuration, behind the backend guard.
func NewJaeger(c config.Tempo) (*Jaeger, error) {
	budget := backend.DefaultBudget()
	budget.MaxRange, _ = time.ParseDuration(c.Budget.MaxRange)
	budget.Timeout, _ = time.ParseDuration(c.Budget.Timeout)
	budget.MaxTraces, budget.MaxConcurrent = c.Budget.MaxTraces, c.Budget.MaxConcurrent
	rt, err := backend.Auth{Name: "jaeger", BearerTokenFile: c.BearerTokenFile, CAFile: c.CAFile, Headers: c.Headers}.Transport()
	if err != nil {
		return nil, err
	}
	g, err := backend.NewGuard(backend.Jaeger, c.URL, budget, rt)
	if err != nil {
		return nil, err
	}
	return &Jaeger{base: strings.TrimSuffix(c.URL, "/"), http: g.Client(), budget: budget}, nil
}

// Kind names the backend for output.
func (j *Jaeger) Kind() string { return "Jaeger" }

// Budget returns the limits queries must respect.
func (j *Jaeger) Budget() backend.Budget { return j.budget }

// BuildInfo checks that the API answers. Jaeger Query does not report its
// version, so the number of known services stands in for it.
func (j *Jaeger) BuildInfo(ctx context.Context) (string, error) {
	var r struct {
		Services []string `json:"services"`
	}
	if err := getJSON(ctx, j.http, "jaeger", j.base, "/api/v3/services", nil, &r); err != nil {
		return "", err
	}
	return fmt.Sprintf("(%d services)", len(r.Services)), nil
}

var errNoRawQuery = errors.New("jaeger has no query language: give service with operation, errorsOnly or minDuration")

// Describe returns the search a query runs as, readably.
func (j *Jaeger) Describe(q Query) (string, error) {
	if err := jaegerCheck(q); err != nil {
		return "", err
	}
	parts := []string{"service " + strconv.Quote(q.Service)}
	if q.Operation != "" {
		parts = append(parts, "operation "+strconv.Quote(q.Operation))
	}
	if q.ErrorsOnly {
		parts = append(parts, "errors only")
	}
	if q.MinDuration > 0 {
		parts = append(parts, "slower than "+q.MinDuration.String())
	}
	return strings.Join(parts, ", "), nil
}

func jaegerCheck(q Query) error {
	if q.Raw != "" {
		return errNoRawQuery
	}
	if q.Service == "" {
		return errors.New("give a service")
	}
	return nil
}

// Search finds traces of a service over [start, end]. Jaeger returns whole
// traces, so the summary is computed here.
func (j *Jaeger) Search(ctx context.Context, query Query, start, end time.Time, limit int) ([]Summary, error) {
	if err := jaegerCheck(query); err != nil {
		return nil, err
	}
	v := url.Values{
		"query.service_name":   {query.Service},
		"query.start_time_min": {start.UTC().Format(time.RFC3339Nano)},
		"query.start_time_max": {end.UTC().Format(time.RFC3339Nano)},
		"query.search_depth":   {strconv.Itoa(limit)},
	}
	if query.Operation != "" {
		v.Set("query.operation_name", query.Operation)
	}
	if query.ErrorsOnly {
		v.Set("query.attributes", `{"error":"true"}`)
	}
	if query.MinDuration > 0 {
		v.Set("query.duration_min", query.MinDuration.String())
	}
	body, err := getRaw(ctx, j.http, "jaeger", j.base, "/api/v3/traces", v)
	var se *statusError
	if errors.As(err, &se) && se.code == http.StatusNotFound {
		return nil, nil // Jaeger answers 404 when nothing matches.
	}
	if err != nil {
		return nil, err
	}
	spans, err := parseJaegerResults(body)
	if err != nil {
		return nil, err
	}
	byTrace := map[string][]*Span{}
	var order []string
	for _, s := range spans {
		if _, ok := byTrace[s.TraceID]; !ok {
			order = append(order, s.TraceID)
		}
		byTrace[s.TraceID] = append(byTrace[s.TraceID], s)
	}
	out := make([]Summary, 0, len(order))
	for _, id := range order {
		tree := Build(byTrace[id])
		s := Summary{TraceID: id, Start: tree.Start, Duration: tree.Duration()}
		if root := tree.Root(); root != nil {
			s.RootService, s.RootName = root.Service, root.Name
		}
		for _, sp := range byTrace[id] {
			if sp.Service == query.Service && (query.Operation == "" || sp.Name == query.Operation) {
				s.MatchedSpans++
				if sp.Error {
					s.Errors++
				}
			}
		}
		out = append(out, s)
	}
	return out, nil
}

// Trace fetches a trace by ID.
func (j *Jaeger) Trace(ctx context.Context, id string) ([]*Span, error) {
	if !traceIDPattern.MatchString(id) {
		return nil, fmt.Errorf("trace ID %q: want up to 32 hex characters", id)
	}
	// Jaeger expects the full 32-digit form.
	id = strings.Repeat("0", 32-len(id)) + strings.ToLower(id)
	body, err := getRaw(ctx, j.http, "jaeger", j.base, "/api/v3/traces/"+id, nil)
	if err != nil {
		return nil, err
	}
	return parseJaegerResults(body)
}

// parseJaegerResults reads one or more {"result": {...}} documents, as the
// streaming endpoints may return several chunks.
func parseJaegerResults(body []byte) ([]*Span, error) {
	dec := json.NewDecoder(strings.NewReader(string(body)))
	var out []*Span
	for dec.More() {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, fmt.Errorf("jaeger: unexpected response: %w", err)
		}
		spans, err := ParseOTLP(raw)
		if err != nil {
			return nil, fmt.Errorf("jaeger: %w", err)
		}
		out = append(out, spans...)
	}
	return out, nil
}
