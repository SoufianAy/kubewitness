package logs

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/SoufianAy/kubewitness/internal/backend"
	"github.com/SoufianAy/kubewitness/internal/config"
)

func TestSelectors(t *testing.T) {
	for q, want := range map[string][]string{
		`{namespace="shop"} |= "x"`: {`namespace="shop"`},
		`sum by (pod) (count_over_time({namespace="a", pod=~"b.*"} |= "}" [5m])) / sum(count_over_time({namespace="c"}[5m]))`: {
			`namespace="a", pod=~"b.*"`, `namespace="c"`},
		`{namespace="shop"} | line_format "{{.msg}}"`: {`namespace="shop"`},
		"{namespace=`shop`} | line_format `{{.msg}}`": {"namespace=`shop`"},
		`{namespace="sh\"}op"}`:                       {`namespace="sh\"}op"`},
	} {
		got, err := Selectors(q)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("Selectors(%q) = %q, %v; want %q", q, got, err, want)
		}
	}
	for _, q := range []string{`rate(x[5m])`, `{namespace="a"`, `{a="b"} |= "unterminated`, `{a={b}}`, `}`} {
		if _, err := Selectors(q); err == nil {
			t.Errorf("Selectors(%q) accepted", q)
		}
	}
}

func TestParseSelector(t *testing.T) {
	got, err := ParseSelector(` namespace="shop", pod=~"checkout-.*" ,container!="istio-proxy",app!~` + "`a|b`")
	want := []Matcher{{"namespace", "=", "shop"}, {"pod", "=~", "checkout-.*"}, {"container", "!=", "istio-proxy"}, {"app", "!~", "a|b"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("ParseSelector = %+v, %v", got, err)
	}
	if got, _ := ParseSelector(`namespace="a\"b"`); got[0].Value != `a"b` {
		t.Errorf("escape not decoded: %+v", got)
	}
	for _, s := range []string{`namespace`, `namespace=shop`, `=“x”`, `a="b`} {
		if _, err := ParseSelector(s); err == nil {
			t.Errorf("ParseSelector(%q) accepted", s)
		}
	}
}

func newLoki(t *testing.T, h http.HandlerFunc) *Loki {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := config.Default().Backends.Loki
	c.URL = srv.URL
	c.Headers = map[string]string{"X-Scope-OrgID": "tenant"}
	l, err := NewLoki(c)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestQueryRange(t *testing.T) {
	var seen []string
	l := newLoki(t, func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Query().Get("limit")+"|"+r.URL.Query().Get("direction")+"|"+r.Header.Get("X-Scope-OrgID"))
		var data any
		if strings.Contains(r.URL.Query().Get("query"), "count_over_time") {
			data = map[string]any{"resultType": "matrix", "result": []any{map[string]any{"metric": map[string]string{"pod": "a"},
				"values": []any{[]any{1700000000.0, "3"}}}}}
		} else {
			data = map[string]any{"resultType": "streams", "result": []any{map[string]any{"stream": map[string]string{"pod": "a"},
				"values": [][2]string{{"1700000000000000001", "line one"}, {"1700000000000000000", "line zero"}}}}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": data})
	})
	end := time.Unix(1700000060, 0)
	res, err := l.QueryRange(context.Background(), `{pod="a"}`, end.Add(-time.Minute), end, 100, 0)
	if err != nil || len(res.Entries) != 2 || res.Entries[0].Line != "line one" || res.Entries[0].Time.UnixNano() != 1700000000000000001 {
		t.Fatalf("streams: %+v, %v", res, err)
	}
	res, err = l.QueryRange(context.Background(), `count_over_time({pod="a"}[1m])`, end.Add(-time.Minute), end, 100, time.Minute)
	if err != nil || len(res.Series) != 1 || res.Series[0].Points[0].V != 3 {
		t.Fatalf("matrix: %+v, %v", res, err)
	}
	if seen[0] != "100|backward|tenant" {
		t.Errorf("request parameters: %v", seen)
	}
	if _, err := l.QueryRange(context.Background(), `{pod="a"}`, end.Add(-time.Minute), end, 5000, 0); !errors.Is(err, backend.ErrBudget) {
		t.Errorf("limit above the budget: %v", err)
	}
}

func TestErrors(t *testing.T) {
	l := newLoki(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "parse error at line 1, col 5: syntax error", http.StatusBadRequest)
	})
	end := time.Now()
	_, err := l.QueryRange(context.Background(), `{`, end.Add(-time.Minute), end, 10, 0)
	if err == nil || !strings.Contains(err.Error(), "HTTP 400: parse error at line 1") {
		t.Errorf("error not surfaced: %v", err)
	}
}
