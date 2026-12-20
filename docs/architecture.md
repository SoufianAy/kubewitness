# Architecture

kubewitness is a single Go binary that speaks the Model Context Protocol to an
AI agent and read-only Kubernetes API to one cluster. Decisions and their
reasons are in [`docs/adr/`](adr/).

```
 Agent (Claude Code, Codex, Cursor, ...)
        │  MCP: stdio (local) or streamable HTTP + bearer token (in-cluster)
        ▼
┌──────────────────────────── kubewitness ─────────────────────────────┐
│ internal/server   MCP server, instructions, transports               │
│   └─ audit middleware ── internal/audit ──► JSONL (stderr or file)   │
│ internal/tools    primitives: cluster_info, list_resources,          │
│                   get_resource, list_events, get_pod_logs            │
│                   diagnostics: diagnose_workload, diagnose_service,  │
│                   node_capacity, check_access, cluster_triage,       │
│                   get_rollout_history                                │
│   ├─ internal/policy   namespace scope, output budget                │
│   └─ internal/redact   credentials + noise removed from every output │
│ internal/kube     typed + dynamic clients, discovery RESTMapper      │
│   └─ read-only guard (http.RoundTripper under every client)          │
└──────────────────────────────────┬───────────────────────────────────┘
                                   │ GET / HEAD + 3 self-review POSTs
                                   ▼
                     Kubernetes API server ── RBAC decides
```

## Request flow

1. The agent calls a tool, e.g. `list_resources {resource: "po", namespace: "shop"}`.
2. The SDK validates the arguments against the schema inferred from the Go struct.
3. The audit middleware notes start time, tool and (redacted) arguments.
4. The tool resolves `po` to `v1/pods` via discovery, checks the namespace
   scope, and calls the dynamic client.
5. The read-only guard inspects method and path. Mutations, Secrets and
   streaming subresources fail here and never reach the network.
6. The API server applies RBAC.
7. The tool condenses the result to text, redacts it, applies the output budget.
8. The audit middleware writes one JSON line with outcome and duration.

## Packages

| Package | Responsibility | Security-relevant |
|---|---|---|
| `cmd/kubewitness` | flags, wiring, signal handling | |
| `internal/config` | configuration file, defaults, validation | |
| `internal/server` | MCP server, stdio/HTTP transports, bearer auth | yes |
| `internal/tools` | tool catalog, toolsets, tool handlers | yes (which tools exist) |
| `internal/backend` | guard and query budgets for HTTP backends (Prometheus, Loki, Elasticsearch/OpenSearch, Tempo, Jaeger) | yes |
| `internal/metrics` | Prometheus-compatible query client on top of the backend guard | yes |
| `internal/logs` | Loki and Elasticsearch/OpenSearch clients on top of the backend guard, LogQL selector parsing for the scope | yes |
| `internal/logpattern` | groups log lines into patterns | |
| `internal/traces` | Tempo and Jaeger clients behind one interface, on top of the backend guard, OTLP parsing, critical path | yes |
| `internal/kube` | client construction, resource resolution, **read-only guard** | yes |
| `internal/redact` | credential and noise removal | yes |
| `internal/policy` | namespace scope, truncation | |
| `internal/audit` | audit log middleware | yes |
| `internal/version` | build metadata | |

Changes to security-relevant packages need tests for the new behaviour and, if
they change a guarantee, an ADR.

## Testing

- Unit tests per package (`go test ./...`).
- `internal/tools/tools_test.go` runs the real MCP server against a real MCP
  client over in-memory transports, backed by fake Kubernetes clients.
- `internal/kube/guard_test.go` covers allowed and blocked API paths.
- `test/e2e/` runs the real binary against kind clusters for every supported
  Kubernetes version, see [testing](testing.md).
