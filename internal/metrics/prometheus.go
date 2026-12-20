// Package metrics is the client for Prometheus-compatible query APIs
// (Prometheus, Thanos Query, Mimir, VictoriaMetrics). Every request goes
// through the backend guard and its query budget (ADR 0012).
package metrics

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/SoufianAy/kubewitness/internal/backend"
	"github.com/SoufianAy/kubewitness/internal/config"
)

// Client queries one Prometheus-compatible backend.
type Client struct {
	base   string
	http   *http.Client
	budget backend.Budget
}

// maxResponseBytes bounds what kubewitness reads from a backend.
const maxResponseBytes = 16 << 20

// New builds a client from the configuration, behind the backend guard.
func New(c config.Prometheus) (*Client, error) {
	budget := backend.DefaultBudget()
	budget.MaxRange, _ = time.ParseDuration(c.Budget.MaxRange)
	budget.Timeout, _ = time.ParseDuration(c.Budget.Timeout)
	budget.MaxPoints, budget.MaxSeries, budget.MaxConcurrent = c.Budget.MaxPoints, c.Budget.MaxSeries, c.Budget.MaxConcurrent

	base := http.DefaultTransport.(*http.Transport).Clone()
	if c.CAFile != "" {
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("prometheus CA file: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("prometheus CA file %s holds no PEM certificate", c.CAFile)
		}
		base.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	auth := &authTransport{next: base, tokenFile: c.BearerTokenFile, headers: c.Headers}
	g, err := backend.NewGuard(backend.Prometheus, c.URL, budget, auth)
	if err != nil {
		return nil, err
	}
	return &Client{base: strings.TrimSuffix(c.URL, "/"), http: g.Client(), budget: budget}, nil
}

// Budget returns the limits queries must respect.
func (c *Client) Budget() backend.Budget { return c.budget }

// authTransport adds the bearer token, read per request so that rotated
// tokens (projected ServiceAccount tokens) keep working, and fixed headers.
type authTransport struct {
	next      http.RoundTripper
	tokenFile string
	headers   map[string]string
}

func (a *authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	for k, v := range a.headers {
		req.Header.Set(k, v)
	}
	if a.tokenFile != "" {
		b, err := os.ReadFile(a.tokenFile)
		if err != nil {
			return nil, fmt.Errorf("prometheus bearer token: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(b)))
	}
	return a.next.RoundTrip(req)
}

// Sample is one value of an instant query.
type Sample struct {
	Labels map[string]string
	Value  float64
}

// Series is one series of a range query.
type Series struct {
	Labels map[string]string
	Points []Point
}

// Point is one sample of a series.
type Point struct {
	T time.Time
	V float64
}

// Alert is an active alert as Prometheus reports it.
type Alert struct {
	Labels      map[string]string
	Annotations map[string]string
	State       string // firing or pending
	ActiveAt    time.Time
}

type apiResponse struct {
	Status    string          `json:"status"`
	Data      json.RawMessage `json:"data"`
	ErrorType string          `json:"errorType"`
	Error     string          `json:"error"`
	Warnings  []string        `json:"warnings"`
}

func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // drop the URL: the guard message already names the path
		}
		return fmt.Errorf("prometheus: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("prometheus: reading the response: %w", err)
	}
	if len(body) > maxResponseBytes {
		return fmt.Errorf("prometheus: response larger than %d MiB; narrow the query", maxResponseBytes>>20)
	}
	var r apiResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return fmt.Errorf("prometheus: unexpected response (HTTP %d): %s", resp.StatusCode, firstLine(string(body)))
	}
	if r.Status != "success" {
		return fmt.Errorf("prometheus: %s: %s", r.ErrorType, r.Error)
	}
	return json.Unmarshal(r.Data, out)
}

type sampleJSON struct {
	Metric map[string]string `json:"metric"`
	Value  [2]any            `json:"value"`
	Values [][2]any          `json:"values"`
}

type resultJSON struct {
	ResultType string       `json:"resultType"`
	Result     []sampleJSON `json:"result"`
}

// Query runs an instant query at t (now when zero).
func (c *Client) Query(ctx context.Context, promql string, t time.Time) ([]Sample, error) {
	q := url.Values{"query": {promql}}
	if !t.IsZero() {
		q.Set("time", formatTime(t))
	}
	var r resultJSON
	if err := c.get(ctx, "/api/v1/query", q, &r); err != nil {
		return nil, err
	}
	switch r.ResultType {
	case "vector":
		out := make([]Sample, 0, len(r.Result))
		for _, s := range r.Result {
			v, err := value(s.Value)
			if err != nil {
				return nil, err
			}
			out = append(out, Sample{Labels: s.Metric, Value: v})
		}
		return out, nil
	case "scalar", "string":
		return nil, errors.New("prometheus: scalar results are not supported; wrap the expression in vector()")
	default:
		return nil, fmt.Errorf("prometheus: unexpected result type %q for an instant query", r.ResultType)
	}
}

// QueryRange runs a range query.
func (c *Client) QueryRange(ctx context.Context, promql string, start, end time.Time, step time.Duration) ([]Series, error) {
	q := url.Values{
		"query": {promql},
		"start": {formatTime(start)},
		"end":   {formatTime(end)},
		"step":  {strconv.FormatFloat(step.Seconds(), 'f', -1, 64)},
	}
	var r resultJSON
	if err := c.get(ctx, "/api/v1/query_range", q, &r); err != nil {
		return nil, err
	}
	if r.ResultType != "matrix" {
		return nil, fmt.Errorf("prometheus: unexpected result type %q for a range query", r.ResultType)
	}
	out := make([]Series, 0, len(r.Result))
	for _, s := range r.Result {
		series := Series{Labels: s.Metric}
		for _, p := range s.Values {
			v, err := value(p)
			if err != nil {
				return nil, err
			}
			ts, _ := p[0].(float64)
			series.Points = append(series.Points, Point{T: unix(ts), V: v})
		}
		out = append(out, series)
	}
	return out, nil
}

// Alerts returns firing and pending alerts.
func (c *Client) Alerts(ctx context.Context) ([]Alert, error) {
	var r struct {
		Alerts []struct {
			Labels      map[string]string `json:"labels"`
			Annotations map[string]string `json:"annotations"`
			State       string            `json:"state"`
			ActiveAt    time.Time         `json:"activeAt"`
		} `json:"alerts"`
	}
	if err := c.get(ctx, "/api/v1/alerts", nil, &r); err != nil {
		return nil, err
	}
	out := make([]Alert, 0, len(r.Alerts))
	for _, a := range r.Alerts {
		out = append(out, Alert{Labels: a.Labels, Annotations: a.Annotations, State: a.State, ActiveAt: a.ActiveAt})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ActiveAt.Before(out[j].ActiveAt) })
	return out, nil
}

// BuildInfo returns the backend's version, for cluster_info.
func (c *Client) BuildInfo(ctx context.Context) (string, error) {
	var r struct {
		Version string `json:"version"`
	}
	if err := c.get(ctx, "/api/v1/status/buildinfo", nil, &r); err != nil {
		return "", err
	}
	return r.Version, nil
}

func value(p [2]any) (float64, error) {
	s, ok := p[1].(string)
	if !ok {
		return 0, errors.New("prometheus: malformed sample")
	}
	switch s {
	case "NaN":
		return math.NaN(), nil
	case "+Inf":
		return math.Inf(1), nil
	case "-Inf":
		return math.Inf(-1), nil
	}
	return strconv.ParseFloat(s, 64)
}

func unix(f float64) time.Time {
	sec, frac := math.Modf(f)
	return time.Unix(int64(sec), int64(frac*1e9))
}

func formatTime(t time.Time) string {
	return strconv.FormatFloat(float64(t.UnixNano())/1e9, 'f', 3, 64)
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}
