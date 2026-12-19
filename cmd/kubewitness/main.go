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

	"github.com/SoufianAy/kubewitness/internal/audit"
	"github.com/SoufianAy/kubewitness/internal/kube"
	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/server"
	"github.com/SoufianAy/kubewitness/internal/tools"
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
	fs := flag.NewFlagSet("kubewitness", flag.ContinueOnError)
	var (
		transport   = fs.String("transport", "stdio", "MCP transport: stdio or http")
		addr        = fs.String("listen", "127.0.0.1:8080", "listen address for --transport=http")
		tokenFile   = fs.String("http-token-file", "", "file holding the bearer token for --transport=http (or set KUBEWITNESS_HTTP_TOKEN)")
		kubeconfig  = fs.String("kubeconfig", "", "path to a kubeconfig (default: $KUBECONFIG, ~/.kube/config, then in-cluster)")
		kubeContext = fs.String("context", "", "kubeconfig context to use (default: current context)")
		namespaces  = fs.String("namespaces", "", "comma-separated namespace globs to scope tools to, e.g. 'app-*,monitoring'")
		auditPath   = fs.String("audit-log", "-", "audit log destination: a file path, '-' for stderr, or 'off'")
		maxOutput   = fs.Int("max-output-bytes", 64<<10, "maximum size of a single tool result")
		logLevel    = fs.String("log-level", "info", "log level: debug, info, warn, error")
		qps         = fs.Float64("kube-qps", 20, "Kubernetes API requests per second")
		burst       = fs.Int("kube-burst", 40, "Kubernetes API burst")
		showVersion = fs.Bool("version", false, "print the version and exit")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *showVersion {
		fmt.Println("kubewitness", version.String())
		return nil
	}

	// Logs always go to stderr: in stdio mode stdout carries the protocol.
	var level slog.Level
	if err := level.UnmarshalText([]byte(*logLevel)); err != nil {
		return fmt.Errorf("invalid --log-level: %w", err)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	pol := policy.Default()
	pol.MaxOutputBytes = *maxOutput
	pol.Namespaces = splitList(*namespaces)
	if err := pol.Validate(); err != nil {
		return err
	}

	auditW, closeAudit, err := openAudit(*auditPath)
	if err != nil {
		return err
	}
	defer closeAudit()

	clients, err := kube.New(kube.Options{
		Kubeconfig: *kubeconfig,
		Context:    *kubeContext,
		QPS:        float32(*qps),
		Burst:      *burst,
	})
	if err != nil {
		return err
	}
	logger.Info("kubewitness starting", "version", version.Version, "context", clients.ContextName,
		"server", clients.Server, "transport", *transport, "namespaces", pol.Namespaces)

	srv := server.New(&tools.Deps{Clients: clients, Policy: pol}, audit.New(auditW), logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch *transport {
	case "stdio":
		return server.RunStdio(ctx, srv)
	case "http":
		token, err := readToken(*tokenFile)
		if err != nil {
			return err
		}
		return server.RunHTTP(ctx, srv, server.HTTPOptions{Addr: *addr, Token: token}, logger)
	default:
		return fmt.Errorf("unknown --transport %q (want stdio or http)", *transport)
	}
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
		return "", fmt.Errorf("read --http-token-file: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}
