package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseFullExample(t *testing.T) {
	c, err := Parse([]byte(`
apiVersion: kubewitness.io/v1alpha1
kind: Config
kubernetes:
  context: staging
  qps: 10
  burst: 20
scope:
  namespaces: ["app-*", monitoring]
limits:
  maxOutputBytes: 32768
  maxLogLines: 500
toolsets: [core, diagnose]
tools:
  disable: [get_pod_logs]
audit:
  log: /var/log/kubewitness/audit.jsonl
server:
  transport: http
  listen: 0.0.0.0:8080
  httpTokenFile: /etc/kubewitness/token
logLevel: debug
backends:
  prometheus:
    url: https://mimir.example/prometheus
    bearerTokenFile: /etc/kubewitness/prometheus/token
    headers: {X-Scope-OrgID: team-a}
    budget:
      maxRange: 24h
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Kubernetes.Context != "staging" || c.Kubernetes.QPS != 10 || c.Limits.MaxLogLines != 500 ||
		len(c.Scope.Namespaces) != 2 || c.Tools.Disable[0] != "get_pod_logs" || c.Server.Transport != "http" || c.LogLevel != "debug" ||
		c.Backends.Prometheus.Headers["X-Scope-OrgID"] != "team-a" || c.Backends.Prometheus.Budget.MaxRange != "24h" ||
		c.Backends.Prometheus.Budget.MaxPoints != 1000 {
		t.Errorf("unexpected configuration: %+v", c)
	}
}

func TestParseKeepsDefaults(t *testing.T) {
	c, err := Parse([]byte("apiVersion: kubewitness.io/v1alpha1\nkind: Config\nscope:\n  namespaces: [shop]\n"))
	if err != nil {
		t.Fatal(err)
	}
	d := Default()
	if c.Limits != d.Limits || c.Server != d.Server || c.Audit != d.Audit || c.Kubernetes != d.Kubernetes {
		t.Errorf("defaults lost: %+v", c)
	}
}

func TestParseErrors(t *testing.T) {
	head := "apiVersion: kubewitness.io/v1alpha1\nkind: Config\n"
	for doc, want := range map[string]string{
		"kind: Config\n":                                        "want apiVersion",
		head + "toolset: [core]\n":                              "unknown field",
		head + "limits:\n  maxOutputByte: 1\n":                  "unknown field",
		head + "limits:\n  maxOutputBytes: 10\n":                "at least 1024",
		head + "backends:\n  prometheus:\n    url: prom:9090\n": "must start with http",
		head + "backends:\n  prometheus:\n    url: http://p\n    budget:\n      maxRange: 7d\n":    "positive duration",
		head + "backends:\n  prometheus:\n    url: http://p\n    budget:\n      maxSeries: 0\n":    "limits must be positive",
		head + "backends:\n  loki:\n    url: http://l\n    budget:\n      maxLines: -1\n":          "limits must be positive",
		head + "backends:\n  loki:\n    url: http://l\n    namespaceLabel: \"\"\n":                 "must not be empty",
		head + "backends:\n  tempo:\n    url: tempo:3200\n":                                        "must start with http",
		head + "backends:\n  prometheus:\n    url: http://p\n    token: x\n":                       "unknown field",
		head + "backends:\n  tempo:\n    url: http://t\n  jaeger:\n    url: http://j\n":            "one trace backend",
		head + "backends:\n  loki:\n    url: http://l\n  elasticsearch:\n    url: http://e\n":      "one log backend",
		head + "backends:\n  elasticsearch:\n    url: http://e\n    index: \"logs-*/_doc\"\n":      "index",
		head + "backends:\n  elasticsearch:\n    url: http://e\n    index: \"_all\"\n":             "index",
		head + "backends:\n  elasticsearch:\n    url: http://e\n    fields:\n      pod: \"a b\"\n": "not a field name",
		head + "backends:\n  elasticsearch:\n    url: http://e\n    authScheme: Digest\n":          "authScheme",
		head + "server:\n  transport: grpc\n":                                                      "want stdio or http",
		head + "kubernetes:\n  qps: 0\n":                                                           "must be positive",
		head + "audit:\n  log: \"\"\n":                                                             "audit.log",
		"{{":                                                                                       "invalid configuration",
	} {
		_, err := Parse([]byte(doc))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: want error containing %q, got %v", doc, want, err)
		}
	}
}

func TestLoadExampleFile(t *testing.T) {
	path := filepath.Join("..", "..", "deploy", "config", "kubewitness.yaml")
	if _, err := os.Stat(path); err != nil {
		t.Skip("example not present")
	}
	if _, err := Load(path); err != nil {
		t.Fatalf("example configuration is invalid: %v", err)
	}
}

func TestElasticsearchDefaults(t *testing.T) {
	c, err := Parse([]byte("apiVersion: kubewitness.io/v1alpha1\nkind: Config\nbackends:\n  elasticsearch:\n    url: https://es:9200\n    index: logs-*,logstash-*\n  jaeger:\n    url: http://jaeger:16686\n"))
	if err != nil {
		t.Fatal(err)
	}
	e := c.Backends.Elasticsearch
	if e.Fields.Pod != "kubernetes.pod.name" || e.AuthScheme != "Bearer" || e.Budget.MaxLines != 1000 || c.Backends.Jaeger.Budget.MaxTraces != 50 {
		t.Errorf("defaults: %+v / %+v", e, c.Backends.Jaeger)
	}
}
