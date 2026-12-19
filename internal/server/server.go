// Package server wires the MCP server: tools, audit middleware and the
// stdio and HTTP transports.
package server

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/SoufianAy/kubewitness/internal/audit"
	"github.com/SoufianAy/kubewitness/internal/tools"
	"github.com/SoufianAy/kubewitness/internal/version"
)

const instructions = `kubewitness gives read-only access to one Kubernetes cluster for analysis and troubleshooting.
Call cluster_info first to see the cluster, your identity and the limits that apply.
For "what is wrong?" without a specific target call cluster_triage first.
For a broken workload call diagnose_workload first: it returns findings with evidence in one call.
Use diagnose_service for connection problems, node_capacity for Pending pods and capacity,
get_rollout_history to see what changed before a workload broke,
and check_access when something looks empty (it may be hidden by RBAC).
For anything else: list_resources to find unhealthy objects, get_resource for spec and status,
list_events for an object, and get_pod_logs for crash details.
kubewitness cannot change anything, read Secrets, or exec into containers. Propose fixes as text for a human to apply.`

// New builds an MCP server with all tools registered.
func New(deps *tools.Deps, auditLog *audit.Logger, logger *slog.Logger) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{
		Name:       "kubewitness",
		Title:      "kubewitness: read-only Kubernetes investigation",
		Version:    version.Version,
		WebsiteURL: "https://github.com/SoufianAy/kubewitness",
	}, &mcp.ServerOptions{
		Instructions: instructions,
		Logger:       logger,
		Capabilities: &mcp.ServerCapabilities{},
	})
	s.AddReceivingMiddleware(auditLog.Middleware())
	tools.Register(s, deps)
	return s
}

// RunStdio serves one client over stdin/stdout until ctx is done.
func RunStdio(ctx context.Context, s *mcp.Server) error {
	return s.Run(ctx, &mcp.StdioTransport{})
}

// HTTPOptions configure the streamable HTTP transport.
type HTTPOptions struct {
	Addr string
	// Token, if set, must be sent as "Authorization: Bearer <token>".
	Token string
}

// RunHTTP serves MCP over streamable HTTP at /mcp until ctx is done.
// Binding to a non-loopback address without a token is refused: anyone who
// can reach the port would act with kubewitness's cluster identity.
func RunHTTP(ctx context.Context, s *mcp.Server, opts HTTPOptions, logger *slog.Logger) error {
	if opts.Token == "" && !isLoopback(opts.Addr) {
		return fmt.Errorf("refusing to listen on %s without a bearer token: set --http-token-file or KUBEWITNESS_HTTP_TOKEN, or bind to 127.0.0.1", opts.Addr)
	}

	mux := http.NewServeMux()
	mux.Handle("/mcp", requireToken(opts.Token, mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return s },
		&mcp.StreamableHTTPOptions{Logger: logger, SessionTimeout: 30 * time.Minute},
	)))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})

	srv := &http.Server{Addr: opts.Addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	logger.Info("listening", "addr", opts.Addr, "endpoint", "/mcp", "auth", opts.Token != "")

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

func requireToken(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := []byte(r.Header.Get("Authorization"))
		if subtle.ConstantTimeCompare(got, want) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="kubewitness"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
