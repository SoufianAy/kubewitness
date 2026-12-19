# 2. Scope: an MCP server for investigation, without a GUI

- Status: accepted
- Date: 2026-12-19

## Context

AI agents (Claude Code, Codex, Cursor, others) are increasingly used to analyse
and troubleshoot Kubernetes clusters. Giving them `kubectl` and a kubeconfig is
the common shortcut, and it is risky: the agent acts with full user rights, can
read Secrets, exec into containers and change workloads, and nothing records
what it looked at.

Several Kubernetes MCP servers exist already (for example
`containers/kubernetes-mcp-server`, `mcp-kubernetes-ro`, `kubeview-mcp`,
`mcp-server-kubernetes`, and the analyzers of `k8sgpt`). Most are either broad
`kubectl` wrappers with an optional read-only switch, or read-only listings
without a security story beyond "use read-only credentials".

## Decision

kubewitness is a **Model Context Protocol server and nothing else**: no GUI, no
web dashboard, no own LLM calls. The agent is the user interface.

Its purpose is **investigation**: analysing state and finding causes of
problems. Operating the cluster (applying fixes) is out of scope until a
separate ADR defines a write mode (see ADR 0004).

kubewitness differentiates itself through:

1. **Safe by construction**: a transport-level read-only guard, Secrets never
   read, no exec/attach/port-forward/proxy, regardless of how much RBAC allows
   (ADR 0004).
2. **RBAC transparency**: Kubernetes RBAC is the authority. kubewitness tells
   the agent which identity it uses and what it cannot see, so a 403 is not
   mistaken for "the object does not exist".
3. **Accountability**: an audit log of every tool call (ADR 0006), so a human
   can review what an agent looked at, e.g. in a customer cluster.
4. **Context-efficient output**: compact, redacted, budgeted text built for LLM
   context windows rather than raw API JSON (ADR 0005, ADR 0008).
5. **Diagnostic tools** (roadmap): tools that correlate pod status, events, owner
   chain, nodes, rollouts and probes into findings with evidence, instead of
   leaving all correlation to the model.

## Alternatives considered

- **Contribute to an existing server.** Viable for single features, but the
  guarantees above are architectural (a guard below every client, redaction
  on every output path) and hard to retrofit into a write-capable tool.
- **CLI or GUI with built-in LLM.** Duplicates what agents already do well and
  ties the project to one model vendor.

## Consequences

- The project stays small and focused; feature requests that need mutation or
  a UI are declined or deferred to an ADR.
- Usefulness depends on the quality of tool descriptions and outputs, so these
  are treated as product surface and covered by tests.
