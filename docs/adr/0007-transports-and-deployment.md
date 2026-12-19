# 7. Transports, identity and deployment

- Status: accepted
- Date: 2026-12-19

## Context

kubewitness runs in two situations: on a workstation next to a coding agent,
and inside a cluster as a shared endpoint for agents of a team or a platform.

## Decision

**One process, one cluster.** A kubewitness process talks to exactly one
cluster context. Multiple clusters mean multiple server entries in the agent
config. This keeps the identity and the audit trail unambiguous.

**stdio (default)**: for local use. The agent starts kubewitness as a
subprocess. Identity comes from the kubeconfig (`--kubeconfig`, `--context`,
or the default loading rules). Logs and the audit log go to stderr; stdout
carries only the protocol.

**Streamable HTTP (`--transport=http`)**: for in-cluster use. Endpoint
`/mcp`, health check `/healthz`.

- Default bind is `127.0.0.1:8080`.
- Binding to a non-loopback address **without a bearer token is refused** at
  startup, because anyone reaching the port would act with kubewitness's
  identity. The token comes from `--http-token-file` or
  `KUBEWITNESS_HTTP_TOKEN` and is compared in constant time.
- In a cluster, identity is the pod's ServiceAccount bound to the shipped
  ClusterRole (`deploy/rbac/`).

**Distribution**: static binaries for Linux, macOS and Windows (amd64, arm64)
via GoReleaser, a multi-arch distroless image on `ghcr.io`, `go install`.
A Helm chart follows once the HTTP mode is used in practice.

## Alternatives considered

- **Per-user identity in HTTP mode** (OIDC token pass-through or
  impersonation) is the right end state for shared deployments, so RBAC
  applies per human. It needs its own ADR; until then a shared endpoint acts
  with one ServiceAccount and the audit log records the MCP client.
- **Multi-cluster in one process**: convenient, but makes it easy for an agent
  to look at the wrong cluster. Rejected.

## Consequences

- Teams sharing one HTTP endpoint share one cluster identity for now; this is
  documented.
- TLS termination for HTTP mode is left to the ingress or service mesh.
