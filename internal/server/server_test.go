package server

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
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
