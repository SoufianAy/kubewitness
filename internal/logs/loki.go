// Package logs is the client for log backends. Every request goes through
// the backend guard and its query budget (ADR 0012).
package logs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/SoufianAy/kubewitness/internal/backend"
	"github.com/SoufianAy/kubewitness/internal/config"
)

// Loki queries one Loki API.
type Loki struct {
	base   string
	http   *http.Client
	budget backend.Budget
	// Labels used to build and scope queries.
	NamespaceLabel, PodLabel, ContainerLabel string
}

const maxResponseBytes = 32 << 20

// NewLoki builds a client from the configuration, behind the backend guard.
func NewLoki(c config.Loki) (*Loki, error) {
	budget := backend.DefaultBudget()
	budget.MaxRange, _ = time.ParseDuration(c.Budget.MaxRange)
	budget.Timeout, _ = time.ParseDuration(c.Budget.Timeout)
	budget.MaxLines, budget.MaxConcurrent = c.Budget.MaxLines, c.Budget.MaxConcurrent
	rt, err := backend.Auth{Name: "loki", BearerTokenFile: c.BearerTokenFile, CAFile: c.CAFile, Headers: c.Headers}.Transport()
	if err != nil {
		return nil, err
	}
	g, err := backend.NewGuard(backend.Loki, c.URL, budget, rt)
	if err != nil {
		return nil, err
	}
	return &Loki{base: strings.TrimSuffix(c.URL, "/"), http: g.Client(), budget: budget,
		NamespaceLabel: c.NamespaceLabel, PodLabel: c.PodLabel, ContainerLabel: c.ContainerLabel}, nil
}

// Budget returns the limits queries must respect.
func (l *Loki) Budget() backend.Budget { return l.budget }

// Entry is one log line of a stream.
type Entry struct {
	Labels map[string]string
	Time   time.Time
	Line   string
}

// Series is one series of a metric query (count_over_time and similar).
type Series struct {
	Labels map[string]string
	Points []Point
}

// Point is one sample.
type Point struct {
	T time.Time
	V float64
}

// Result is what a range query returned: log entries or metric series.
type Result struct {
	Entries []Entry
	Series  []Series
}

// QueryRange runs a LogQL query over [start, end], newest lines first.
func (l *Loki) QueryRange(ctx context.Context, logql string, start, end time.Time, limit int, step time.Duration) (*Result, error) {
	q := url.Values{
		"query":     {logql},
		"start":     {strconv.FormatInt(start.UnixNano(), 10)},
		"end":       {strconv.FormatInt(end.UnixNano(), 10)},
		"limit":     {strconv.Itoa(limit)},
		"direction": {"backward"},
	}
	if step > 0 {
		q.Set("step", strconv.FormatFloat(step.Seconds(), 'f', -1, 64))
	}
	var data struct {
		ResultType string          `json:"resultType"`
		Result     json.RawMessage `json:"result"`
	}
	if err := l.get(ctx, "/loki/api/v1/query_range", q, &data); err != nil {
		return nil, err
	}
	switch data.ResultType {
	case "streams":
		var streams []struct {
			Stream map[string]string `json:"stream"`
			Values [][2]string       `json:"values"`
		}
		if err := json.Unmarshal(data.Result, &streams); err != nil {
			return nil, fmt.Errorf("loki: malformed streams: %w", err)
		}
		res := &Result{}
		for _, s := range streams {
			for _, v := range s.Values {
				ns, err := strconv.ParseInt(v[0], 10, 64)
				if err != nil {
					return nil, fmt.Errorf("loki: malformed timestamp %q", v[0])
				}
				res.Entries = append(res.Entries, Entry{Labels: s.Stream, Time: time.Unix(0, ns), Line: v[1]})
			}
		}
		return res, nil
	case "matrix":
		var matrix []struct {
			Metric map[string]string `json:"metric"`
			Values [][2]any          `json:"values"`
		}
		if err := json.Unmarshal(data.Result, &matrix); err != nil {
			return nil, fmt.Errorf("loki: malformed matrix: %w", err)
		}
		res := &Result{}
		for _, m := range matrix {
			s := Series{Labels: m.Metric}
			for _, v := range m.Values {
				ts, _ := v[0].(float64)
				str, _ := v[1].(string)
				f, err := strconv.ParseFloat(str, 64)
				if err != nil {
					return nil, fmt.Errorf("loki: malformed sample %q", str)
				}
				sec, frac := math.Modf(ts)
				s.Points = append(s.Points, Point{T: time.Unix(int64(sec), int64(frac*1e9)), V: f})
			}
			res.Series = append(res.Series, s)
		}
		return res, nil
	}
	return nil, fmt.Errorf("loki: unexpected result type %q", data.ResultType)
}

// Ready checks that the backend answers a cheap query, for cluster_info.
func (l *Loki) Ready(ctx context.Context) error {
	var labels []string
	end := time.Now()
	q := url.Values{"start": {strconv.FormatInt(end.Add(-time.Hour).UnixNano(), 10)}, "end": {strconv.FormatInt(end.UnixNano(), 10)}}
	return l.get(ctx, "/loki/api/v1/labels", q, &labels)
}

func (l *Loki) get(ctx context.Context, path string, q url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.base+path+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := l.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("loki: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("loki: reading the response: %w", err)
	}
	if len(body) > maxResponseBytes {
		return fmt.Errorf("loki: response larger than %d MiB; narrow the query", maxResponseBytes>>20)
	}
	if resp.StatusCode != http.StatusOK {
		// Loki answers errors as plain text.
		msg := strings.TrimSpace(string(body))
		var e struct{ Error, Message string }
		if json.Unmarshal(body, &e) == nil && (e.Error != "" || e.Message != "") {
			msg = e.Error + e.Message
		}
		if len(msg) > 300 {
			msg = msg[:300] + "..."
		}
		return fmt.Errorf("loki: HTTP %d: %s", resp.StatusCode, msg)
	}
	var r struct {
		Status string          `json:"status"`
		Data   json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &r); err != nil || r.Status != "success" {
		return fmt.Errorf("loki: unexpected response: %.200s", body)
	}
	return json.Unmarshal(r.Data, out)
}

// Selectors returns every stream selector of a LogQL query, the parts
// between { and } outside of strings. A metric query can hold several, e.g.
// sum(count_over_time({app="a"}[5m])) / sum(count_over_time({app="b"}[5m])).
func Selectors(logql string) ([]string, error) {
	var out []string
	inQuote, start := byte(0), -1
	for i := 0; i < len(logql); i++ {
		c := logql[i]
		switch {
		case inQuote == '"' && c == '\\':
			i++
		case inQuote != 0:
			if c == inQuote {
				inQuote = 0
			}
		case c == '"' || c == '`':
			inQuote = c
		case c == '{':
			if start >= 0 {
				return nil, errors.New("nested { in the query")
			}
			start = i
		case c == '}':
			if start < 0 {
				return nil, errors.New("unbalanced } in the query")
			}
			out = append(out, logql[start+1:i])
			start = -1
		}
	}
	if inQuote != 0 || start >= 0 {
		return nil, errors.New("unterminated string or stream selector in the query")
	}
	if len(out) == 0 {
		return nil, errors.New("the query has no stream selector {...}")
	}
	return out, nil
}

// Matcher is one label matcher of a stream selector.
type Matcher struct {
	Label, Op, Value string
}

// ParseSelector splits a stream selector into matchers.
func ParseSelector(sel string) ([]Matcher, error) {
	var out []Matcher
	s := strings.TrimSpace(sel)
	for s != "" {
		i := strings.IndexAny(s, "=!")
		if i <= 0 {
			return nil, fmt.Errorf("cannot parse matcher %q", s)
		}
		label := strings.TrimSpace(s[:i])
		rest := s[i:]
		var op string
		for _, candidate := range []string{"=~", "!~", "!=", "="} {
			if strings.HasPrefix(rest, candidate) {
				op = candidate
				break
			}
		}
		if op == "" {
			return nil, fmt.Errorf("cannot parse matcher %q", s)
		}
		rest = strings.TrimSpace(rest[len(op):])
		if rest == "" || (rest[0] != '"' && rest[0] != '`') {
			return nil, fmt.Errorf("matcher %s%s needs a quoted value", label, op)
		}
		var value string
		var end int
		if rest[0] == '`' {
			j := strings.IndexByte(rest[1:], '`')
			if j < 0 {
				return nil, errors.New("unterminated raw string in the stream selector")
			}
			value, end = rest[1:j+1], j+2
		} else {
			j := 1
			for ; j < len(rest) && rest[j] != '"'; j++ {
				if rest[j] == '\\' {
					j++
				}
			}
			if j >= len(rest) {
				return nil, errors.New("unterminated string in the stream selector")
			}
			v, err := strconv.Unquote(rest[:j+1])
			if err != nil {
				return nil, fmt.Errorf("bad string %s: %w", rest[:j+1], err)
			}
			value, end = v, j+1
		}
		out = append(out, Matcher{Label: label, Op: op, Value: value})
		s = strings.TrimSpace(rest[end:])
		s = strings.TrimSpace(strings.TrimPrefix(s, ","))
	}
	return out, nil
}
