package backend

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ErrBudget is returned when a query exceeds its budget. The message says
// which limit and how to narrow the query, so an agent can retry sensibly.
var ErrBudget = errors.New("query budget exceeded")

// Budget bounds what a single backend query may cost.
type Budget struct {
	// MaxRange is the longest time range a query may cover.
	MaxRange time.Duration
	// MaxPoints is the most samples per series a range query may return
	// (range / step).
	MaxPoints int
	// MaxSeries caps the limit parameter of series and label queries.
	MaxSeries int
	// MaxLines caps the limit parameter of log queries.
	MaxLines int
	// MaxTraces caps the limit parameter of trace searches.
	MaxTraces int
	// Timeout bounds one request, including reading the response.
	Timeout time.Duration
	// MaxConcurrent is the most requests in flight to one backend; more wait.
	MaxConcurrent int
}

// DefaultBudget is deliberately small: agents should ask narrow questions,
// and a budget error tells them how to.
func DefaultBudget() Budget {
	return Budget{
		MaxRange:  7 * 24 * time.Hour,
		MaxPoints: 1000,
		MaxSeries: 500,
		MaxLines:  1000,
		MaxTraces: 50,
		Timeout:   30 * time.Second,
		// Agents rarely need more; it protects backends from fan-out.
		MaxConcurrent: 4,
	}
}

// Validate checks that every limit is set.
func (b Budget) Validate() error {
	if b.MaxRange <= 0 || b.MaxPoints <= 0 || b.MaxSeries <= 0 || b.MaxLines <= 0 || b.MaxTraces <= 0 || b.Timeout <= 0 || b.MaxConcurrent <= 0 {
		return errors.New("every query budget limit must be positive")
	}
	return nil
}

func budgetErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrBudget, fmt.Sprintf(format, args...))
}

// check applies the budget to one request's parameters.
func (b Budget) check(kind Kind, rel string, q url.Values) error {
	switch kind {
	case Prometheus:
		switch {
		case rel == "/api/v1/query_range":
			start, end, err := b.timeRange(q, parsePromTime, true)
			if err != nil {
				return err
			}
			step, err := parseStep(q.Get("step"))
			if err != nil {
				return budgetErr("step: %v", err)
			}
			if points := end.Sub(start) / step; int64(points) > int64(b.MaxPoints) {
				return budgetErr("%d points per series exceed the maximum of %d; raise step to at least %s or narrow start/end",
					points, b.MaxPoints, (end.Sub(start)/time.Duration(b.MaxPoints)).Round(time.Second)+time.Second)
			}
		case rel == "/api/v1/query_exemplars":
			if _, _, err := b.timeRange(q, parsePromTime, true); err != nil {
				return err
			}
		case rel == "/api/v1/series" || rel == "/api/v1/labels" || strings.HasPrefix(rel, "/api/v1/label/"):
			if _, _, err := b.timeRange(q, parsePromTime, false); err != nil {
				return err
			}
			return b.limit(q, b.MaxSeries, "series")
		}
	case Loki:
		switch rel {
		case "/loki/api/v1/query_range", "/loki/api/v1/patterns":
			if _, _, err := b.timeRange(q, parseLokiTime, true); err != nil {
				return err
			}
			if rel == "/loki/api/v1/query_range" {
				return b.limit(q, b.MaxLines, "log lines")
			}
		case "/loki/api/v1/query":
			return b.limit(q, b.MaxLines, "log lines")
		case "/loki/api/v1/series", "/loki/api/v1/labels", "/loki/api/v1/index/stats":
			_, _, err := b.timeRange(q, parseLokiTime, false)
			return err
		}
	case Tempo:
		if strings.HasPrefix(rel, "/api/search") || strings.HasPrefix(rel, "/api/v2/search") {
			if _, _, err := b.timeRange(q, parseUnixSeconds, false); err != nil {
				return err
			}
			if rel == "/api/search" {
				return b.limit(q, b.MaxTraces, "traces")
			}
		}
	}
	return nil
}

// timeRange parses the start and end parameters and checks the range. With required, both
// must be given; otherwise a missing pair is fine (the backend's default),
// but a half-open range is refused because its span is unknown.
func (b Budget) timeRange(q url.Values, parse func(string) (time.Time, error), required bool) (time.Time, time.Time, error) {
	const startKey, endKey = "start", "end"
	s, e := q.Get(startKey), q.Get(endKey)
	if s == "" && e == "" && !required {
		return time.Time{}, time.Time{}, nil
	}
	if s == "" || e == "" {
		return time.Time{}, time.Time{}, budgetErr("both %s and %s are required", startKey, endKey)
	}
	start, err := parse(s)
	if err != nil {
		return time.Time{}, time.Time{}, budgetErr("%s: %v", startKey, err)
	}
	end, err := parse(e)
	if err != nil {
		return time.Time{}, time.Time{}, budgetErr("%s: %v", endKey, err)
	}
	if !end.After(start) {
		return time.Time{}, time.Time{}, budgetErr("%s must be after %s", endKey, startKey)
	}
	if end.Sub(start) > b.MaxRange {
		return time.Time{}, time.Time{}, budgetErr("time range %s exceeds the maximum of %s; narrow %s/%s",
			end.Sub(start).Round(time.Minute), b.MaxRange, startKey, endKey)
	}
	return start, end, nil
}

// limit requires a limit parameter within max, so no query can ask for an
// unbounded result.
func (b Budget) limit(q url.Values, maxLimit int, what string) error {
	v := q.Get("limit")
	if v == "" {
		return budgetErr("a limit parameter is required (at most %d %s)", maxLimit, what)
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return budgetErr("limit %q must be a positive integer", v)
	}
	if n > maxLimit {
		return budgetErr("limit %d exceeds the maximum of %d %s", n, maxLimit, what)
	}
	return nil
}

// parsePromTime accepts RFC 3339 or a Unix timestamp in seconds.
func parsePromTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return parseUnixSeconds(s)
}

// parseLokiTime accepts RFC 3339, Unix nanoseconds or Unix seconds.
func parseLokiTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 1e15 {
		return time.Unix(0, n), nil
	}
	return parseUnixSeconds(s)
}

func parseUnixSeconds(s string) (time.Time, error) {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 1e11 {
		return time.Time{}, fmt.Errorf("%q is not a timestamp", s)
	}
	sec, frac := math.Modf(f)
	return time.Unix(int64(sec), int64(frac*1e9)), nil
}

// parseStep accepts a duration ("30s", "5m", "1h", "1d") or seconds ("30").
func parseStep(s string) (time.Duration, error) {
	if s == "" {
		return 0, errors.New("required")
	}
	var d time.Duration
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		d = time.Duration(f * float64(time.Second))
	} else if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil {
			return 0, fmt.Errorf("%q is not a duration", s)
		}
		d = time.Duration(n) * 24 * time.Hour
	} else if d, err = time.ParseDuration(s); err != nil {
		return 0, fmt.Errorf("%q is not a duration", s)
	}
	if d < time.Second {
		return 0, fmt.Errorf("%q must be at least 1s", s)
	}
	return d, nil
}

// maxFormBytes bounds POST bodies; PromQL queries are small.
const maxFormBytes = 64 << 10

// readForm reads a form-encoded POST body for the budget check and puts an
// identical body back for the backend.
func readForm(req *http.Request) (url.Values, error) {
	if ct := req.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
		return nil, fmt.Errorf("%w: POST bodies must be form-encoded, not %q", ErrBlocked, ct)
	}
	if req.Body == nil {
		return url.Values{}, nil
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, maxFormBytes+1))
	_ = req.Body.Close()
	if err != nil {
		return nil, err
	}
	if len(body) > maxFormBytes {
		return nil, budgetErr("request body larger than %d bytes", maxFormBytes)
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid form body: %w", ErrBlocked, err)
	}
	req.Body = io.NopCloser(strings.NewReader(string(body)))
	req.ContentLength = int64(len(body))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(string(body))), nil }
	return form, nil
}
