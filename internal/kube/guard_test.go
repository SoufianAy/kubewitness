package kube

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCheckRequest(t *testing.T) {
	tests := []struct {
		method, path string
		allowed      bool
	}{
		{"GET", "/api/v1/namespaces/default/pods", true},
		{"GET", "/api/v1/namespaces/default/pods/web-1/log", true},
		{"GET", "/apis/apps/v1/deployments", true},
		{"GET", "/version", true},
		{"HEAD", "/api/v1/nodes", true},
		{"POST", "/apis/authorization.k8s.io/v1/selfsubjectrulesreviews", true},
		{"POST", "/apis/authentication.k8s.io/v1/selfsubjectreviews", true},

		{"POST", "/api/v1/namespaces/default/pods", false},
		{"PUT", "/apis/apps/v1/namespaces/default/deployments/web", false},
		{"PATCH", "/apis/apps/v1/namespaces/default/deployments/web", false},
		{"DELETE", "/api/v1/namespaces/default/pods/web-1", false},
		{"POST", "/api/v1/namespaces/default/serviceaccounts/default/token", false},
		{"GET", "/api/v1/namespaces/default/pods/web-1/exec", false},
		{"GET", "/api/v1/namespaces/default/pods/web-1/attach", false},
		{"GET", "/api/v1/namespaces/default/pods/web-1/portforward", false},
		{"GET", "/api/v1/namespaces/default/services/web/proxy/admin", false},
		{"GET", "/api/v1/nodes/node-1/proxy/metrics", false},
		{"GET", "/api/v1/secrets", false},
		{"GET", "/api/v1/namespaces/default/secrets", false},
		{"GET", "/api/v1/namespaces/default/secrets/db", false},
		{"GET", "/api/v1/proxy/namespaces/default/pods/web-1", false},

		// Non-canonical spellings are refused, whatever they resolve to.
		{"GET", "/api/v1//namespaces/default/secrets", false},
		{"GET", "/api/v1/namespaces/default/pods/../secrets", false},
		{"GET", "/api/v1/namespaces/default/pods/web-1/./exec", false},
		{"GET", "api/v1/pods", false},
		{"GET", "/api/v1/pods/", true},

		// Objects that merely share a name with a blocked word stay readable.
		{"GET", "/api/v1/namespaces/proxy/pods/exec", true},
		{"GET", "/api/v1/namespaces/secrets/configmaps", true},
		{"GET", "/apis/example.com/v1/secrets", true},
	}
	for _, tt := range tests {
		err := checkRequest(tt.method, tt.path)
		if tt.allowed && err != nil {
			t.Errorf("%s %s: want allowed, got %v", tt.method, tt.path, err)
		}
		if !tt.allowed && !errors.Is(err, ErrBlocked) {
			t.Errorf("%s %s: want ErrBlocked, got %v", tt.method, tt.path, err)
		}
	}
}

func TestGuardNeverForwardsBlockedRequests(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		hits++
	}))
	defer srv.Close()

	client := &http.Client{Transport: WrapReadOnly(http.DefaultTransport)}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodDelete, srv.URL+"/api/v1/namespaces/default/pods/x", nil)
	resp, err := client.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrBlocked) {
		t.Fatalf("want ErrBlocked, got %v", err)
	}
	if hits != 0 {
		t.Fatalf("blocked request reached the server")
	}

	req, _ = http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/api/v1/namespaces/default/pods", nil)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("GET should pass: %v", err)
	}
	_ = resp.Body.Close()
	if hits != 1 {
		t.Fatalf("want 1 hit, got %d", hits)
	}
}
