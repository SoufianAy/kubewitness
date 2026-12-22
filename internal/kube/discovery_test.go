package kube

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
)

type discoveryTransport func(*http.Request) (*http.Response, error)

func (f discoveryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestAPIGroups(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		wantError  bool
	}{
		{"served groups", `{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":"argoproj.io"}]}`, http.StatusOK, false},
		{"incomplete response", `{"kind":"APIGroupList","apiVersion":"v1"}`, http.StatusOK, true},
		{"forbidden", `{"kind":"Status","apiVersion":"v1","reason":"Forbidden","code":403}`, http.StatusForbidden, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			httpClient := &http.Client{Transport: discoveryTransport(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.Path != "/apis" || req.Header.Get("Accept") != "application/json" {
					return nil, fmt.Errorf("unexpected discovery request %s %s", req.Method, req.URL.Path)
				}
				return &http.Response{
					StatusCode: tc.status,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}, nil
			})}
			client, err := discovery.NewDiscoveryClientForConfigAndClient(&rest.Config{Host: "https://cluster.invalid"}, httpClient)
			if err != nil {
				t.Fatal(err)
			}
			groups, err := (&Clients{Discovery: client}).APIGroups(t.Context())
			if (err != nil) != tc.wantError {
				t.Fatalf("got groups %v and error %v, want error %v", groups, err, tc.wantError)
			}
			if !tc.wantError && (len(groups) != 1 || !groups["argoproj.io"]) {
				t.Fatalf("unexpected groups %v", groups)
			}
		})
	}
}
