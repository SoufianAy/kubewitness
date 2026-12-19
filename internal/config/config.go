// Package config reads the kubewitness configuration file. The file holds
// the same settings as the flags plus the tool selection; flags given on the
// command line override it. See docs/configuration.md.
package config

import (
	"errors"
	"fmt"
	"os"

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
	LogLevel   string     `json:"logLevel"`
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
		LogLevel:   "info",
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
	if c.Audit.Log == "" {
		errs = append(errs, errors.New(`audit.log must be a path, "-" or "off"`))
	}
	return errors.Join(errs...)
}
