// Package config reads the kubewitness configuration file. The file holds
// the same settings as the flags plus the tool selection; flags given on the
// command line override it. See docs/configuration.md.
package config

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

// APIVersion and Kind identify the file format, so it can evolve.
const (
	APIVersion = "kubewitness.io/v1alpha1"
	Kind       = "Config"
)

// Config is the whole configuration. Field names are the YAML keys.
type Config struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`

	Kubernetes Kubernetes `json:"kubernetes"`
	Scope      Scope      `json:"scope"`
	Limits     Limits     `json:"limits"`
	Toolsets   []string   `json:"toolsets,omitempty"`
	Tools      Tools      `json:"tools"`
	Audit      Audit      `json:"audit"`
	Server     Server     `json:"server"`
	Backends   Backends   `json:"backends"`
	LogLevel   string     `json:"logLevel"`
}

// Backends are the observability systems kubewitness may query. Every
// backend is optional; its toolset is only available when it is configured.
type Backends struct {
	Prometheus Prometheus `json:"prometheus"`
	Loki       Loki       `json:"loki"`
	Tempo      Tempo      `json:"tempo"`
}

// Tempo is a Tempo query API.
type Tempo struct {
	URL             string            `json:"url,omitempty"`
	BearerTokenFile string            `json:"bearerTokenFile,omitempty"`
	CAFile          string            `json:"caFile,omitempty"`
	Headers         map[string]string `json:"headers,omitempty"`
	Budget          TracesBudget      `json:"budget"`
}

// TracesBudget bounds trace queries (ADR 0012).
type TracesBudget struct {
	MaxRange      string `json:"maxRange"`
	MaxTraces     int    `json:"maxTraces"`
	Timeout       string `json:"timeout"`
	MaxConcurrent int    `json:"maxConcurrent"`
}

// Loki is a Loki query API, directly or behind a gateway.
type Loki struct {
	URL             string            `json:"url,omitempty"`
	BearerTokenFile string            `json:"bearerTokenFile,omitempty"`
	CAFile          string            `json:"caFile,omitempty"`
	Headers         map[string]string `json:"headers,omitempty"`
	// NamespaceLabel is the stream label that holds the Kubernetes
	// namespace; it scopes queries. Default "namespace".
	NamespaceLabel string `json:"namespaceLabel"`
	// PodLabel and ContainerLabel are used to build queries for a workload.
	PodLabel       string     `json:"podLabel"`
	ContainerLabel string     `json:"containerLabel"`
	Budget         LogsBudget `json:"budget"`
}

// LogsBudget bounds log queries (ADR 0012).
type LogsBudget struct {
	MaxRange      string `json:"maxRange"`
	MaxLines      int    `json:"maxLines"`
	Timeout       string `json:"timeout"`
	MaxConcurrent int    `json:"maxConcurrent"`
}

// Prometheus is a Prometheus-compatible query API: Prometheus, Thanos Query,
// Mimir, VictoriaMetrics.
type Prometheus struct {
	// URL is the base URL of the query API, e.g.
	// http://prometheus.monitoring.svc:9090 or https://mimir.example/prometheus.
	URL string `json:"url,omitempty"`
	// BearerTokenFile is read on every request, so rotated tokens work.
	BearerTokenFile string `json:"bearerTokenFile,omitempty"`
	// CAFile verifies the server certificate in addition to the system roots.
	CAFile string `json:"caFile,omitempty"`
	// Headers are sent with every request, e.g. X-Scope-OrgID for Mimir.
	Headers map[string]string `json:"headers,omitempty"`
	Budget  Budget            `json:"budget"`
}

// Budget bounds backend queries (ADR 0012). Durations use Go syntax: 30s, 168h.
type Budget struct {
	MaxRange      string `json:"maxRange"`
	MaxPoints     int    `json:"maxPoints"`
	MaxSeries     int    `json:"maxSeries"`
	Timeout       string `json:"timeout"`
	MaxConcurrent int    `json:"maxConcurrent"`
}

// Kubernetes selects the cluster and the client rate limits.
type Kubernetes struct {
	Kubeconfig string  `json:"kubeconfig,omitempty"`
	Context    string  `json:"context,omitempty"`
	QPS        float64 `json:"qps"`
	Burst      int     `json:"burst"`
}

// Scope limits tools to namespaces. It focuses agents; RBAC is the boundary.
type Scope struct {
	Namespaces []string `json:"namespaces,omitempty"`
}

// Limits bound what a single tool call returns.
type Limits struct {
	MaxOutputBytes int   `json:"maxOutputBytes"`
	MaxLogLines    int64 `json:"maxLogLines"`
}

// Tools adds or removes single tools on top of the toolsets.
type Tools struct {
	Enable  []string `json:"enable,omitempty"`
	Disable []string `json:"disable,omitempty"`
}

// Audit configures the audit log.
type Audit struct {
	// Log is a file path, "-" for stderr, or "off".
	Log string `json:"log"`
}

// Server configures the MCP transport.
type Server struct {
	Transport     string `json:"transport"`
	Listen        string `json:"listen"`
	HTTPTokenFile string `json:"httpTokenFile,omitempty"`
}

// Default returns the configuration used without a file and flags.
func Default() Config {
	return Config{
		APIVersion: APIVersion,
		Kind:       Kind,
		Kubernetes: Kubernetes{QPS: 20, Burst: 40},
		Limits:     Limits{MaxOutputBytes: 64 << 10, MaxLogLines: 2000},
		Audit:      Audit{Log: "-"},
		Server:     Server{Transport: "stdio", Listen: "127.0.0.1:8080"},
		Backends: Backends{
			Prometheus: Prometheus{Budget: Budget{MaxRange: "168h", MaxPoints: 1000, MaxSeries: 500, Timeout: "30s", MaxConcurrent: 4}},
			Loki: Loki{NamespaceLabel: "namespace", PodLabel: "pod", ContainerLabel: "container",
				Budget: LogsBudget{MaxRange: "168h", MaxLines: 1000, Timeout: "30s", MaxConcurrent: 4}},
			Tempo: Tempo{Budget: TracesBudget{MaxRange: "168h", MaxTraces: 50, Timeout: "30s", MaxConcurrent: 4}},
		},
		LogLevel: "info",
	}
}

// Load reads a configuration file on top of the defaults. Unknown keys are
// errors, so a typo cannot silently fall back to a default.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path) //nolint:gosec // the operator chooses the file
	if err != nil {
		return Config{}, fmt.Errorf("reading configuration: %w", err)
	}
	return Parse(data)
}

// Parse decodes a configuration document on top of the defaults.
func Parse(data []byte) (Config, error) {
	c := Default()
	c.APIVersion, c.Kind = "", "" // the file must name its format
	if err := yaml.UnmarshalStrict(data, &c); err != nil {
		return Config{}, fmt.Errorf("invalid configuration: %w", err)
	}
	if c.APIVersion != APIVersion || c.Kind != Kind {
		return Config{}, fmt.Errorf("invalid configuration: want apiVersion %s and kind %s, got %q and %q",
			APIVersion, Kind, c.APIVersion, c.Kind)
	}
	return c, c.Validate()
}

// Validate checks values that do not depend on other packages.
func (c Config) Validate() error {
	var errs []error
	if c.Kubernetes.QPS <= 0 || c.Kubernetes.Burst <= 0 {
		errs = append(errs, errors.New("kubernetes.qps and kubernetes.burst must be positive"))
	}
	if c.Limits.MaxOutputBytes < 1024 {
		errs = append(errs, errors.New("limits.maxOutputBytes must be at least 1024"))
	}
	if c.Limits.MaxLogLines < 1 {
		errs = append(errs, errors.New("limits.maxLogLines must be positive"))
	}
	switch c.Server.Transport {
	case "stdio", "http":
	default:
		errs = append(errs, fmt.Errorf("server.transport %q: want stdio or http", c.Server.Transport))
	}
	if p := c.Backends.Prometheus; p.URL != "" {
		errs = append(errs, validateBackend("prometheus", p.URL, p.Budget.MaxRange, p.Budget.Timeout,
			p.Budget.MaxPoints, p.Budget.MaxSeries, p.Budget.MaxConcurrent)...)
	}
	if l := c.Backends.Loki; l.URL != "" {
		errs = append(errs, validateBackend("loki", l.URL, l.Budget.MaxRange, l.Budget.Timeout, l.Budget.MaxLines, l.Budget.MaxConcurrent)...)
		if l.NamespaceLabel == "" || l.PodLabel == "" || l.ContainerLabel == "" {
			errs = append(errs, errors.New("backends.loki namespaceLabel, podLabel and containerLabel must not be empty"))
		}
	}
	if t := c.Backends.Tempo; t.URL != "" {
		errs = append(errs, validateBackend("tempo", t.URL, t.Budget.MaxRange, t.Budget.Timeout, t.Budget.MaxTraces, t.Budget.MaxConcurrent)...)
	}
	if c.Audit.Log == "" {
		errs = append(errs, errors.New(`audit.log must be a path, "-" or "off"`))
	}
	return errors.Join(errs...)
}

func validateBackend(name, url, maxRange, timeout string, limits ...int) []error {
	var errs []error
	if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
		errs = append(errs, fmt.Errorf("backends.%s.url %q must start with http:// or https://", name, url))
	}
	for _, d := range []struct{ key, v string }{{"maxRange", maxRange}, {"timeout", timeout}} {
		if v, err := time.ParseDuration(d.v); err != nil || v <= 0 {
			errs = append(errs, fmt.Errorf("backends.%s.budget.%s %q must be a positive duration such as 30s or 168h", name, d.key, d.v))
		}
	}
	for _, l := range limits {
		if l <= 0 {
			errs = append(errs, fmt.Errorf("backends.%s.budget limits must be positive", name))
			break
		}
	}
	return errs
}
