package server

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/SoufianAy/kubewitness/internal/kube"
	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/tools"
)

func TestRequireToken(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	h := requireToken("s3cret", ok)

	for header, want := range map[string]int{
		"":                 http.StatusUnauthorized,
		"Bearer wrong":     http.StatusUnauthorized,
		"s3cret":           http.StatusUnauthorized,
		"Bearer s3cret":    http.StatusTeapot,
		"Bearer s3cret ":   http.StatusUnauthorized,
		"Basic czNjcmV0Og": http.StatusUnauthorized,
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("Authorization %q: got %d, want %d", header, rec.Code, want)
		}
	}
}

func TestIsLoopback(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:8080": true,
		"[::1]:8080":     true,
		"localhost:8080": true,
		"0.0.0.0:8080":   false,
		":8080":          false,
		"10.0.0.5:8080":  false,
		"garbage":        false,
	} {
		if got := isLoopback(addr); got != want {
			t.Errorf("isLoopback(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestRunHTTPRefusesPublicBindWithoutToken(t *testing.T) {
	s := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "0"}, nil)
	err := RunHTTP(context.Background(), s, HTTPOptions{Addr: "0.0.0.0:0"}, slog.Default())
	if err == nil || !strings.Contains(err.Error(), "without a bearer token") {
		t.Fatalf("want refusal, got %v", err)
	}
}

// A server with a tool selection lists only those tools, and its
// instructions never point agents to a tool it does not expose.
func TestToolSelection(t *testing.T) {
	enabled := []string{"cluster_info", "diagnose_workload", "list_resources"}
	srv := New(&tools.Deps{Clients: &kube.Clients{}, Policy: policy.Default(), Tools: enabled}, nil, nil)

	ct, st := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ss.Close() }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()

	res, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, tool := range res.Tools {
		got = append(got, tool.Name)
	}
	slices.Sort(got)
	if want := []string{"cluster_info", "diagnose_workload", "list_resources"}; !slices.Equal(got, want) {
		t.Errorf("tools = %v, want %v", got, want)
	}
	instructions := cs.InitializeResult().Instructions
	for _, name := range tools.ToolNames() {
		if mentioned := strings.Contains(instructions, name); mentioned != slices.Contains(enabled, name) {
			t.Errorf("instructions mention %s: %v, enabled: %v\n%s", name, mentioned, !mentioned, instructions)
		}
	}
}
