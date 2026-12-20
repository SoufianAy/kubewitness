package backend

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestAuthSchemes(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Get("Authorization") }))
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("user:pass\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for scheme, want := range map[string]string{
		"":       "Bearer user:pass",
		"Bearer": "Bearer user:pass",
		"ApiKey": "ApiKey user:pass",
		"Basic":  "Basic dXNlcjpwYXNz",
	} {
		rt, err := Auth{Name: "x", BearerTokenFile: file, Scheme: scheme}.Transport()
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
		resp, err := (&http.Client{Transport: rt}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if got != want {
			t.Errorf("scheme %q: Authorization %q, want %q", scheme, got, want)
		}
	}
}
