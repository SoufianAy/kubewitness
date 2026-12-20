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
		Backends: Backends{Prometheus: Prometheus{Budget: Budget{
			MaxRange: "168h", MaxPoints: 1000, MaxSeries: 500, Timeout: "30s", MaxConcurrent: 4,
		}}},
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
		if !strings.HasPrefix(p.URL, "http://") && !strings.HasPrefix(p.URL, "https://") {
			errs = append(errs, fmt.Errorf("backends.prometheus.url %q must start with http:// or https://", p.URL))
		}
		for _, d := range []struct{ key, v string }{{"maxRange", p.Budget.MaxRange}, {"timeout", p.Budget.Timeout}} {
			if v, err := time.ParseDuration(d.v); err != nil || v <= 0 {
				errs = append(errs, fmt.Errorf("backends.prometheus.budget.%s %q must be a positive duration such as 30s or 168h", d.key, d.v))
			}
		}
		if p.Budget.MaxPoints <= 0 || p.Budget.MaxSeries <= 0 || p.Budget.MaxConcurrent <= 0 {
			errs = append(errs, errors.New("backends.prometheus.budget limits must be positive"))
		}
	}
	if c.Audit.Log == "" {
		errs = append(errs, errors.New(`audit.log must be a path, "-" or "off"`))
	}
	return errors.Join(errs...)
}
