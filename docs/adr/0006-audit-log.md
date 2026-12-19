# 6. Audit log of every tool call

- Status: accepted
- Date: 2026-12-19

## Context

When an agent investigates a production or customer cluster, someone must be
able to answer afterwards: what did it look at, when, and with which result?
The Kubernetes audit log records API requests, but it is often not available
to the person running the agent, and it does not show the agent's intent
(tool and arguments).

## Decision

kubewitness writes one JSON line per `tools/call` through MCP receiving
middleware (`internal/audit`):

```json
{"time":"...","session":"...","client":"claude-code","tool":"get_pod_logs",
 "arguments":{"namespace":"shop","name":"web-1"},"duration_ms":42,
 "outcome":"ok|tool_error|protocol_error","error":"..."}
```

- Destination: `--audit-log` takes a file path (created `0600`, appended),
  `-` for stderr (default), or `off`.
- Arguments are redacted like any output (ADR 0005).
- Results are **not** logged: they can be large and sensitive. The log is a
  record of access, not a copy of data.
- The field names are a public contract; changes are breaking changes.

## Alternatives considered

- **OpenTelemetry traces.** Useful later for in-cluster deployments, but
  requires a collector; a local file works everywhere.
- **Logging results.** Would turn the audit log into a second, unredacted
  copy of cluster data.

## Consequences

- Users get accountability without infrastructure.
- Shipping logs to a SIEM is the user's job (file or stderr in a pod).
