package logs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/SoufianAy/kubewitness/internal/backend"
	"github.com/SoufianAy/kubewitness/internal/config"
)

// Elastic searches container logs in Elasticsearch or OpenSearch.
type Elastic struct {
	base   string
	index  string
	fields config.ElasticFields
	http   *http.Client
	budget backend.Budget
}

// NewElastic builds a client from the configuration, behind the backend guard.
func NewElastic(c config.Elasticsearch) (*Elastic, error) {
	budget := backend.DefaultBudget()
	budget.MaxRange, _ = time.ParseDuration(c.Budget.MaxRange)
	budget.Timeout, _ = time.ParseDuration(c.Budget.Timeout)
	budget.MaxLines, budget.MaxConcurrent = c.Budget.MaxLines, c.Budget.MaxConcurrent
	rt, err := backend.Auth{Name: "elasticsearch", BearerTokenFile: c.TokenFile, Scheme: c.AuthScheme, CAFile: c.CAFile,
		Headers: c.Headers}.Transport()
	if err != nil {
		return nil, err
	}
	g, err := backend.NewGuard(backend.Elasticsearch, c.URL, budget, rt)
	if err != nil {
		return nil, err
	}
	return &Elastic{base: strings.TrimSuffix(c.URL, "/"), index: c.Index, fields: c.Fields, http: g.Client(), budget: budget}, nil
}

// Budget returns the limits queries must respect.
func (e *Elastic) Budget() backend.Budget { return e.budget }

// Index is the configured index pattern.
func (e *Elastic) Index() string { return e.index }

// Fields are the configured document fields.
func (e *Elastic) Fields() config.ElasticFields { return e.fields }

// Info returns the product and version, e.g. "Elasticsearch 8.15.0" or
// "OpenSearch 2.17.1". Users without the monitor privilege cannot read it;
// then a minimal search checks that the index answers.
func (e *Elastic) Info(ctx context.Context) (string, error) {
	var r struct {
		Version struct {
			Number       string `json:"number"`
			Distribution string `json:"distribution"`
		} `json:"version"`
	}
	if err := e.do(ctx, http.MethodGet, "/", nil, &r); err == nil && r.Version.Number != "" {
		if r.Version.Distribution == "opensearch" {
			return "OpenSearch " + r.Version.Number, nil
		}
		return "Elasticsearch " + r.Version.Number, nil
	}
	now := time.Now()
	if _, err := e.Search(ctx, Filter{}, now.Add(-time.Minute), now, 0); err != nil {
		return "", err
	}
	return "Elasticsearch-compatible (version not readable)", nil
}

// Filter selects log lines. Every field is optional; Query is a Lucene
// query string on top of the other filters.
type Filter struct {
	Namespace string
	// Pod is a pod name, or a prefix when it ends with "*" or "-.*".
	Pod       string
	Container string
	Contains  string
	Query     string
}

var podPrefix = regexp.MustCompile(`^(.*?)(\*|\.\*)$`)

// Body returns the search body of a filter, newest lines first.
func (e *Elastic) Body(f Filter, start, end time.Time, size int) map[string]any {
	filters := []any{map[string]any{"range": map[string]any{e.fields.Timestamp: map[string]any{
		"gte": start.UTC().Format(time.RFC3339Nano), "lte": end.UTC().Format(time.RFC3339Nano)}}}}
	term := func(field, value string) {
		filters = append(filters, map[string]any{"term": map[string]any{field: value}})
	}
	if f.Namespace != "" {
		term(e.fields.Namespace, f.Namespace)
	}
	if f.Pod != "" {
		if m := podPrefix.FindStringSubmatch(f.Pod); m != nil {
			filters = append(filters, map[string]any{"prefix": map[string]any{e.fields.Pod: m[1]}})
		} else {
			term(e.fields.Pod, f.Pod)
		}
	}
	if f.Container != "" {
		term(e.fields.Container, f.Container)
	}
	if f.Contains != "" {
		filters = append(filters, map[string]any{"match_phrase": map[string]any{e.fields.Message: f.Contains}})
	}
	boolQ := map[string]any{"filter": filters}
	if f.Query != "" {
		boolQ["must"] = []any{map[string]any{"query_string": map[string]any{
			"query": f.Query, "default_field": e.fields.Message, "allow_leading_wildcard": false}}}
	}
	return map[string]any{
		"size":             size,
		"track_total_hits": false,
		"sort":             []any{map[string]any{e.fields.Timestamp: map[string]any{"order": "desc"}}},
		"_source":          sourceFields(e.fields),
		"query":            map[string]any{"bool": boolQ},
	}
}

// sourceFields are the document fields to return; a .keyword sub-field
// is filtered on, but its parent field holds the value.
func sourceFields(f config.ElasticFields) []string {
	var out []string
	for _, v := range []string{f.Timestamp, f.Message, f.Namespace, f.Pod, f.Container} {
		out = append(out, strings.TrimSuffix(v, ".keyword"))
	}
	return out
}

// Search returns matching lines, newest first. Labels hold namespace, pod
// and container.
func (e *Elastic) Search(ctx context.Context, f Filter, start, end time.Time, size int) ([]Entry, error) {
	var r struct {
		Hits struct {
			Hits []struct {
				Source map[string]any `json:"_source"`
			} `json:"hits"`
		} `json:"hits"`
	}
	if err := e.do(ctx, http.MethodPost, "/"+e.index+"/_search", e.Body(f, start, end, size), &r); err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(r.Hits.Hits))
	for _, h := range r.Hits.Hits {
		ts, _ := time.Parse(time.RFC3339Nano, field(h.Source, e.fields.Timestamp))
		out = append(out, Entry{Time: ts, Line: field(h.Source, e.fields.Message), Labels: map[string]string{
			"namespace": field(h.Source, e.fields.Namespace),
			"pod":       field(h.Source, e.fields.Pod),
			"container": field(h.Source, e.fields.Container),
		}})
	}
	return out, nil
}

// field reads a dotted field from a document, whether it is stored nested
// ({"kubernetes": {"pod": {"name": ...}}}) or flat ({"kubernetes.pod.name": ...}).
func field(doc map[string]any, name string) string {
	name = strings.TrimSuffix(name, ".keyword")
	if v, ok := doc[name]; ok {
		return scalar(v)
	}
	for i := len(name) - 1; i > 0; i-- {
		if name[i] != '.' {
			continue
		}
		if sub, ok := doc[name[:i]].(map[string]any); ok {
			if s := field(sub, name[i+1:]); s != "" {
				return s
			}
		}
	}
	return ""
}

func scalar(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return ""
	case []any:
		if len(x) > 0 {
			return scalar(x[0])
		}
		return ""
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

const maxElasticResponse = 32 << 20

func (e *Elastic) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, e.base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("elasticsearch: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxElasticResponse+1))
	if err != nil {
		return fmt.Errorf("elasticsearch: reading the response: %w", err)
	}
	if len(data) > maxElasticResponse {
		return fmt.Errorf("elasticsearch: response larger than %d MiB", maxElasticResponse>>20)
	}
	if resp.StatusCode != http.StatusOK {
		var er struct {
			Error struct {
				Type   string `json:"type"`
				Reason string `json:"reason"`
			} `json:"error"`
		}
		msg := strings.TrimSpace(string(data))
		if json.Unmarshal(data, &er) == nil && er.Error.Reason != "" {
			msg = er.Error.Type + ": " + er.Error.Reason
		}
		if len(msg) > 300 {
			msg = msg[:300] + "..."
		}
		return fmt.Errorf("elasticsearch: HTTP %d: %s", resp.StatusCode, msg)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("elasticsearch: unexpected response: %w", err)
	}
	return nil
}
