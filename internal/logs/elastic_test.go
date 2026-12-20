package logs

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/SoufianAy/kubewitness/internal/config"
)

func fakeElastic(t *testing.T, info string, bodies *[]map[string]any) *Elastic {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "ApiKey abc==" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/":
			if info == "" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"type":"security_exception","reason":"action [cluster:monitor/main] is unauthorized"}}`))
				return
			}
			_, _ = w.Write([]byte(info))
		case "/logs-*/_search":
			raw, _ := io.ReadAll(r.Body)
			var b map[string]any
			_ = json.Unmarshal(raw, &b)
			*bodies = append(*bodies, b)
			_, _ = w.Write([]byte(`{"hits":{"hits":[
				{"_source":{"@timestamp":"2026-12-20T10:00:02Z","message":"FATAL: db down","kubernetes":{"namespace":"shop","pod":{"name":"checkout-1"},"container":{"name":"app"}}}},
				{"_source":{"@timestamp":"2026-12-20T10:00:01.5Z","message":["GET / 200"],"kubernetes.namespace":"shop","kubernetes.pod.name":"cart-1"}}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	c := config.Default().Backends.Elasticsearch
	c.URL = srv.URL
	c.AuthScheme = "ApiKey"
	c.TokenFile = t.TempDir() + "/key"
	if err := writeFile(c.TokenFile, "abc==\n"); err != nil {
		t.Fatal(err)
	}
	e, err := NewElastic(c)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestElasticSearch(t *testing.T) {
	var bodies []map[string]any
	e := fakeElastic(t, `{"version":{"number":"2.17.1","distribution":"opensearch"}}`, &bodies)
	ctx := context.Background()
	if v, err := e.Info(ctx); err != nil || v != "OpenSearch 2.17.1" {
		t.Errorf("info %q, %v", v, err)
	}
	end := time.Date(2026, 12, 20, 10, 0, 5, 0, time.UTC)
	got, err := e.Search(ctx, Filter{Namespace: "shop", Pod: "checkout-.*", Contains: "db", Query: "FATAL"}, end.Add(-time.Hour), end, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Line != "FATAL: db down" || got[0].Labels["pod"] != "checkout-1" || got[0].Labels["container"] != "app" ||
		got[1].Line != "GET / 200" || got[1].Labels["pod"] != "cart-1" || !got[1].Time.Equal(end.Add(-3500*time.Millisecond)) {
		t.Errorf("entries: %+v", got)
	}
	b, _ := json.Marshal(bodies[0])
	for _, want := range []string{
		`"size":50`, `"track_total_hits":false`,
		`{"range":{"@timestamp":{"gte":"2026-12-20T09:00:05Z","lte":"2026-12-20T10:00:05Z"}}}`,
		`{"term":{"kubernetes.namespace":"shop"}}`, `{"prefix":{"kubernetes.pod.name":"checkout-"}}`,
		`{"match_phrase":{"message":"db"}}`, `"query_string":{"allow_leading_wildcard":false,"default_field":"message","query":"FATAL"}`,
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("body misses %s:\n%s", want, b)
		}
	}
}

func TestElasticInfoWithoutMonitorPrivilege(t *testing.T) {
	var bodies []map[string]any
	e := fakeElastic(t, "", &bodies)
	if v, err := e.Info(context.Background()); err != nil || !strings.Contains(v, "version not readable") {
		t.Errorf("info %q, %v", v, err)
	}
	if len(bodies) != 1 || bodies[0]["size"] != float64(0) {
		t.Errorf("fallback search: %v", bodies)
	}
}

func TestField(t *testing.T) {
	doc := map[string]any{"a": map[string]any{"b.c": "flat-in-nested", "x": map[string]any{"y": 3}}, "k.v": "flat", "n": nil}
	for name, want := range map[string]string{"a.b.c": "flat-in-nested", "a.x.y": "3", "k.v": "flat", "k.v.keyword": "flat", "missing": "", "n": ""} {
		if got := field(doc, name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}

func writeFile(path, content string) error { return os.WriteFile(path, []byte(content), 0o600) }
