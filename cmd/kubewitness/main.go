// Command kubewitness is a read-only MCP server that lets AI agents analyse
// and troubleshoot a Kubernetes cluster.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/SoufianAy/kubewitness/internal/audit"
	"github.com/SoufianAy/kubewitness/internal/config"
	"github.com/SoufianAy/kubewitness/internal/kube"
	"github.com/SoufianAy/kubewitness/internal/logs"
	"github.com/SoufianAy/kubewitness/internal/metrics"
	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/server"
	"github.com/SoufianAy/kubewitness/internal/tools"
	"github.com/SoufianAy/kubewitness/internal/traces"
	"github.com/SoufianAy/kubewitness/internal/version"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "kubewitness:", err)
		}
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) > 0 && args[0] == "bundle" {
		return runBundle(args[1:])
	}
	return runServer(args, nil)
}

func runServer(args []string, bundle *bundleTarget) error {
	c, showVersion, err := loadConfig(args)
	if err != nil {
		return err
	}
	if showVersion {
		fmt.Println("kubewitness", version.String())
		return nil
	}

	// Logs always go to stderr: in stdio mode stdout carries the protocol.
	var level slog.Level
	if err := level.UnmarshalText([]byte(c.LogLevel)); err != nil {
		return fmt.Errorf("invalid log level: %w", err)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	pol := policy.Default()
	pol.MaxOutputBytes = c.Limits.MaxOutputBytes
	pol.MaxLogLines = c.Limits.MaxLogLines
	pol.Namespaces = c.Scope.Namespaces
	if bundle != nil {
		pol.MaxOutputBytes = min(pol.MaxOutputBytes, 64<<10)
	}
	if err := pol.Validate(); err != nil {
		return err
	}
	sel := tools.Selection{Toolsets: c.Toolsets, Enable: c.Tools.Enable, Disable: c.Tools.Disable,
		Unavailable: map[string]string{}, Scoped: pol.Scoped()}
	var prom *metrics.Client
	if c.Backends.Prometheus.URL != "" {
		if prom, err = metrics.New(c.Backends.Prometheus); err != nil {
			return err
		}
	} else {
		sel.Unavailable[tools.ToolsetMetrics] = "a metrics backend (backends.prometheus.url or --prometheus-url)"
	}
	var loki *logs.Loki
	var elastic *logs.Elastic
	switch {
	case c.Backends.Loki.URL != "":
		if loki, err = logs.NewLoki(c.Backends.Loki); err != nil {
			return err
		}
	case c.Backends.Elasticsearch.URL != "":
		if elastic, err = logs.NewElastic(c.Backends.Elasticsearch); err != nil {
			return err
		}
	default:
		sel.Unavailable[tools.ToolsetLogs] = "a log backend (backends.loki.url, backends.elasticsearch.url, --loki-url or --elasticsearch-url)"
	}
	// An interface, so a missing backend stays a nil interface.
	var tracer traces.Backend
	switch {
	case c.Backends.Tempo.URL != "":
		if tracer, err = traces.NewTempo(c.Backends.Tempo); err != nil {
			return err
		}
	case c.Backends.Jaeger.URL != "":
		if tracer, err = traces.NewJaeger(c.Backends.Jaeger); err != nil {
			return err
		}
	default:
		sel.Unavailable[tools.ToolsetTraces] = "a trace backend (backends.tempo.url, backends.jaeger.url, --tempo-url or --jaeger-url)"
	}
	enabled, err := sel.Resolve()
	if err != nil {
		return err
	}

	auditW, closeAudit, err := openAudit(c.Audit.Log)
	if err != nil {
		return err
	}
	defer closeAudit()

	clients, err := kube.New(kube.Options{
		Kubeconfig: c.Kubernetes.Kubeconfig,
		Context:    c.Kubernetes.Context,
		QPS:        float32(c.Kubernetes.QPS),
		Burst:      c.Kubernetes.Burst,
	})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if c.AutoDiscovery {
		discoveryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		groups, err := clients.APIGroups(discoveryCtx)
		cancel()
		if err != nil {
			// A discovery failure says nothing about which integrations exist.
			logger.Warn("tool discovery could not list Kubernetes API groups; keeping configured tools")
		} else {
			filtered := tools.FilterDiscovered(enabled, sel.Enable, groups)
			if len(filtered) == 0 {
				logger.Warn("tool discovery would hide every selected tool; keeping configured tools")
			} else {
				enabled = filtered
			}
		}
	}
	logger.Info("kubewitness starting", "version", version.Version, "context", clients.ContextName,
		"server", clients.Server, "transport", c.Server.Transport, "namespaces", pol.Namespaces, "tools", enabled,
		"prometheus", c.Backends.Prometheus.URL, "loki", c.Backends.Loki.URL, "tempo", c.Backends.Tempo.URL, "jaeger", c.Backends.Jaeger.URL, "elasticsearch", c.Backends.Elasticsearch.URL)

	deps := &tools.Deps{Clients: clients, Policy: pol, Tools: enabled, Metrics: prom, Logs: loki, Elastic: elastic, Traces: tracer}
	end := time.Now().UTC()
	if bundle != nil {
		deps.Now = func() time.Time { return end }
	}
	srv := server.New(deps, audit.New(auditW), logger)
	if bundle != nil {
		return collectBundle(ctx, srv, *bundle, end, os.Stdout)
	}

	switch c.Server.Transport {
	case "stdio":
		return server.RunStdio(ctx, srv)
	default: // "http"; validated by the config package
		token, err := readToken(c.Server.HTTPTokenFile)
		if err != nil {
			return err
		}
		return server.RunHTTP(ctx, srv, server.HTTPOptions{Addr: c.Server.Listen, Token: token}, logger)
	}
}

// loadConfig builds the configuration: defaults, then the file given with
// --config, then every flag set on the command line.
func loadConfig(args []string) (config.Config, bool, error) {
	d := config.Default()
	fs := flag.NewFlagSet("kubewitness", flag.ContinueOnError)
	var (
		configPath  = fs.String("config", "", "configuration file (YAML, see docs/configuration.md); flags override it")
		transport   = fs.String("transport", d.Server.Transport, "MCP transport: stdio or http")
		addr        = fs.String("listen", d.Server.Listen, "listen address for --transport=http")
		tokenFile   = fs.String("http-token-file", "", "file holding the bearer token for --transport=http (or set KUBEWITNESS_HTTP_TOKEN)")
		kubeconfig  = fs.String("kubeconfig", "", "path to a kubeconfig (default: $KUBECONFIG, ~/.kube/config, then in-cluster)")
		kubeContext = fs.String("context", "", "kubeconfig context to use (default: current context)")
		namespaces  = fs.String("namespaces", "", "comma-separated namespace globs to scope tools to, e.g. 'app-*,monitoring'")
		toolsets    = fs.String("toolsets", "", "comma-separated toolsets to enable (default: all): "+strings.Join(tools.ToolsetNames(), ", "))
		enable      = fs.String("enable-tools", "", "comma-separated tools to enable on top of the toolsets")
		disable     = fs.String("disable-tools", "", "comma-separated tools to disable, e.g. 'get_pod_logs'")
		lokiURL     = fs.String("loki-url", "", "Loki query API, e.g. http://loki-gateway.monitoring.svc; enables the logs toolset")
		tempoURL    = fs.String("tempo-url", "", "Tempo query API, e.g. http://tempo.monitoring.svc:3200; enables the traces toolset")
		esURL       = fs.String("elasticsearch-url", "", "Elasticsearch or OpenSearch URL holding container logs; enables the logs toolset (index and fields in the config file)")
		jaegerURL   = fs.String("jaeger-url", "", "Jaeger Query API, e.g. http://jaeger-query.tracing.svc:16686; enables the traces toolset")
		promURL     = fs.String("prometheus-url", "", "Prometheus-compatible query API, e.g. http://prometheus.monitoring.svc:9090; enables the metrics toolset")
		auditPath   = fs.String("audit-log", d.Audit.Log, "audit log destination: a file path, '-' for stderr, or 'off'")
		maxOutput   = fs.Int("max-output-bytes", d.Limits.MaxOutputBytes, "maximum size of a single tool result")
		logLevel    = fs.String("log-level", d.LogLevel, "log level: debug, info, warn, error")
		qps         = fs.Float64("kube-qps", d.Kubernetes.QPS, "Kubernetes API requests per second")
		burst       = fs.Int("kube-burst", d.Kubernetes.Burst, "Kubernetes API burst")
		showVersion = fs.Bool("version", false, "print the version and exit")
	)
	if err := fs.Parse(args); err != nil {
		return d, false, err
	}
	if *showVersion {
		return d, true, nil
	}
	if fs.NArg() > 0 {
		return d, false, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}

	c := d
	if *configPath != "" {
		var err error
		if c, err = config.Load(*configPath); err != nil {
			return c, false, err
		}
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "transport":
			c.Server.Transport = *transport
		case "listen":
			c.Server.Listen = *addr
		case "http-token-file":
			c.Server.HTTPTokenFile = *tokenFile
		case "kubeconfig":
			c.Kubernetes.Kubeconfig = *kubeconfig
		case "context":
			c.Kubernetes.Context = *kubeContext
		case "namespaces":
			c.Scope.Namespaces = splitList(*namespaces)
		case "toolsets":
			c.Toolsets = splitList(*toolsets)
		case "enable-tools":
			c.Tools.Enable = splitList(*enable)
		case "disable-tools":
			c.Tools.Disable = splitList(*disable)
		case "prometheus-url":
			c.Backends.Prometheus.URL = *promURL
		case "loki-url":
			c.Backends.Loki.URL = *lokiURL
		case "tempo-url":
			c.Backends.Tempo.URL = *tempoURL
		case "elasticsearch-url":
			c.Backends.Elasticsearch.URL = *esURL
		case "jaeger-url":
			c.Backends.Jaeger.URL = *jaegerURL
		case "audit-log":
			c.Audit.Log = *auditPath
		case "max-output-bytes":
			c.Limits.MaxOutputBytes = *maxOutput
		case "log-level":
			c.LogLevel = *logLevel
		case "kube-qps":
			c.Kubernetes.QPS = *qps
		case "kube-burst":
			c.Kubernetes.Burst = *burst
		}
	})
	return c, false, c.Validate()
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func openAudit(path string) (io.Writer, func(), error) {
	switch path {
	case "off", "":
		return nil, func() {}, nil
	case "-":
		return os.Stderr, func() {}, nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("open audit log: %w", err)
	}
	return f, func() { _ = f.Close() }, nil
}

func readToken(path string) (string, error) {
	if path == "" {
		return strings.TrimSpace(os.Getenv("KUBEWITNESS_HTTP_TOKEN")), nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read the HTTP token file: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}
