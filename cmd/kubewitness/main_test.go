package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLoadConfigPrecedence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`apiVersion: kubewitness.io/v1alpha1
kind: Config
scope:
  namespaces: [from-file]
toolsets: [core]
autoDiscovery: true
limits:
  maxOutputBytes: 4096
logLevel: debug
`), 0o600); err != nil {
		t.Fatal(err)
	}

	c, _, err := loadConfig([]string{"--config", path, "--namespaces", "a,b", "--disable-tools", "get_pod_logs"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.Scope.Namespaces, []string{"a", "b"}) {
		t.Errorf("flag must override the file: %v", c.Scope.Namespaces)
	}
	if !slices.Equal(c.Toolsets, []string{"core"}) || c.Limits.MaxOutputBytes != 4096 || c.LogLevel != "debug" || !c.AutoDiscovery {
		t.Errorf("file values lost: %+v", c)
	}
	if !slices.Equal(c.Tools.Disable, []string{"get_pod_logs"}) {
		t.Errorf("disable-tools: %v", c.Tools.Disable)
	}
	if c.Server.Transport != "stdio" || c.Kubernetes.QPS != 20 {
		t.Errorf("defaults lost: %+v", c)
	}
}

func TestLoadConfigErrors(t *testing.T) {
	for args, want := range map[string][]string{
		"no such file":         {"--config", "/nonexistent/kubewitness.yaml"},
		"want stdio or http":   {"--transport", "grpc"},
		"unexpected arguments": {"extra"},
	} {
		if _, _, err := loadConfig(want); err == nil || !strings.Contains(err.Error(), args) {
			t.Errorf("%v: want error %q, got %v", want, args, err)
		}
	}
}

func TestPrometheusFlag(t *testing.T) {
	c, _, err := loadConfig([]string{"--prometheus-url", "http://prom:9090"})
	if err != nil {
		t.Fatal(err)
	}
	if c.Backends.Prometheus.URL != "http://prom:9090" || c.Backends.Prometheus.Budget.MaxPoints != 1000 {
		t.Errorf("prometheus flag: %+v", c.Backends.Prometheus)
	}
	if _, _, err := loadConfig([]string{"--prometheus-url", "prom:9090"}); err == nil || !strings.Contains(err.Error(), "http://") {
		t.Errorf("invalid URL accepted: %v", err)
	}
}
