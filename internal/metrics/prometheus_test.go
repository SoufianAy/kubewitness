package metrics

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SoufianAy/kubewitness/internal/backend"
	"github.com/SoufianAy/kubewitness/internal/config"
)

func newClient(t *testing.T, h http.HandlerFunc, mod func(*config.Prometheus)) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := config.Default().Backends.Prometheus
	c.URL = srv.URL
	if mod != nil {
		mod(&c)
	}
	client, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func reply(w http.ResponseWriter, data any) {
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": data})
}

func TestAuthAndHeaders(t *testing.T) {
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("first\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var seen []string
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization")+"|"+r.Header.Get("X-Scope-OrgID"))
		reply(w, map[string]any{"version": "2.55.0"})
	}, func(p *config.Prometheus) {
		p.BearerTokenFile = token
		p.Headers = map[string]string{"X-Scope-OrgID": "team-a"}
	})
	if v, err := c.BuildInfo(context.Background()); err != nil || v != "2.55.0" {
		t.Fatalf("BuildInfo = %q, %v", v, err)
	}
	// A rotated token is picked up without a restart.
	if err := os.WriteFile(token, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BuildInfo(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"Bearer first|team-a", "Bearer second|team-a"}; strings.Join(seen, ",") != strings.Join(want, ",") {
		t.Errorf("headers = %v, want %v", seen, want)
	}
}

func TestQueries(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/query":
			reply(w, map[string]any{"resultType": "vector", "result": []any{
				map[string]any{"metric": map[string]string{"job": "a"}, "value": []any{1.5, "NaN"}},
				map[string]any{"metric": map[string]string{"job": "b"}, "value": []any{1.5, "2.5"}},
			}})
		case "/api/v1/query_range":
			reply(w, map[string]any{"resultType": "matrix", "result": []any{
				map[string]any{"metric": map[string]string{"job": "a"}, "values": []any{[]any{1700000000.5, "1"}, []any{1700000060.5, "+Inf"}}},
			}})
		default:
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "error", "errorType": "bad_data", "error": "parse error at char 3"})
		}
	}, nil)
	ctx := context.Background()
	s, err := c.Query(ctx, "up", time.Time{})
	if err != nil || len(s) != 2 || s[1].Value != 2.5 || s[1].Labels["job"] != "b" {
		t.Fatalf("Query = %+v, %v", s, err)
	}
	end := time.Unix(1700000060, 0)
	m, err := c.QueryRange(ctx, "up", end.Add(-time.Minute), end, time.Minute)
	if err != nil || len(m) != 1 || len(m[0].Points) != 2 || m[0].Points[0].T.UnixMilli() != 1700000000500 {
		t.Fatalf("QueryRange = %+v, %v", m, err)
	}
	if _, err := c.Alerts(ctx); err == nil || !strings.Contains(err.Error(), "bad_data: parse error at char 3") {
		t.Errorf("API error not surfaced: %v", err)
	}
}

func TestBudgetApplies(t *testing.T) {
	called := false
	c := newClient(t, func(w http.ResponseWriter, _ *http.Request) { called = true; reply(w, nil) }, func(p *config.Prometheus) { p.Budget.MaxRange = "1h" })
	end := time.Now()
	_, err := c.QueryRange(context.Background(), "up", end.Add(-2*time.Hour), end, time.Minute)
	if !errors.Is(err, backend.ErrBudget) || called {
		t.Errorf("range beyond the budget: err %v, reached the backend %v", err, called)
	}
	if c.Budget().MaxRange != time.Hour {
		t.Errorf("budget not taken from the config: %v", c.Budget())
	}
}

func TestCAFile(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reply(w, map[string]any{"version": "x"}) }))
	defer srv.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pemCert(srv.Certificate().Raw), 0o600); err != nil {
		t.Fatal(err)
	}
	c := config.Default().Backends.Prometheus
	c.URL = srv.URL
	untrusted, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := untrusted.BuildInfo(context.Background()); err == nil {
		t.Error("self-signed certificate accepted without caFile")
	}
	c.CAFile = ca
	trusted, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := trusted.BuildInfo(context.Background()); err != nil {
		t.Errorf("caFile not used: %v", err)
	}
	c.CAFile = filepath.Join(t.TempDir(), "missing.pem")
	if _, err := New(c); err == nil {
		t.Error("missing caFile accepted")
	}
}

func pemCert(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}
