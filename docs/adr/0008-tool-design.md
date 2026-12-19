# 8. Tool design

- Status: accepted
- Date: 2026-12-19

## Context

Tool names, descriptions, inputs and outputs are what an agent sees. They
decide whether it investigates efficiently or burns its context window.

## Decision

**Two layers of tools.**

1. *Primitives* that work for every resource type including CRDs:
   `cluster_info`, `list_resources`, `get_resource`, `list_events`,
   `get_pod_logs`. They make kubewitness useful on any cluster from day one.
2. *Diagnostics* (roadmap): opinionated tools that answer a question, e.g.
   `diagnose_workload` ("why is this not ready?") correlating pod states,
   events, owner chain, probes, node conditions, PVC binding and recent
   rollouts into findings with evidence. They run deterministic checks; the
   agent does the reasoning on top.

**Conventions.**

- Names are `snake_case` verbs: `list_*`, `get_*`, `diagnose_*`.
- Descriptions say when to use the tool and what it does not do. The server
  `instructions` describe the typical investigation flow.
- Inputs are typed Go structs; the JSON Schema is inferred and validated by
  the SDK. Resource types are accepted as `kubectl` would (`po`, `deploy`,
  `deployments.apps`, `Deployment`, CRD plural names).
- Outputs are **compact text** (tables, YAML, log lines), not raw JSON: fewer
  tokens, easier for models to read. Structured output may be added per tool
  when a client benefits from it.
- Errors are tool errors with an actionable message (which parameter, which
  scope, what to try instead), never stack traces.
- Every tool is annotated `readOnlyHint: true`.
- Every tool has a test through a real MCP client over in-memory transports
  against fake Kubernetes clients (`internal/tools/tools_test.go`).

## Consequences

- Adding a tool means: handler, description, test, README table entry.
- Output format changes are user-visible and go into the changelog.
