# 3. Go, the official MCP Go SDK and client-go

- Status: accepted
- Date: 2026-12-19

## Context

kubewitness must be easy to install on a workstation and in a cluster, talk to
any Kubernetes API including CRDs, and be trustworthy for security-conscious
users who want to audit its code and dependencies.

## Decision

- **Language: Go.** Kubernetes and most of its ecosystem are written in Go, so
  contributors from that community can read and extend the code. Go produces a
  single static binary that runs without a runtime, fits a distroless image and
  cross-compiles trivially.
- **MCP: `github.com/modelcontextprotocol/go-sdk`**, the official SDK
  maintained with Google. Typed tool handlers infer JSON Schemas from Go
  structs and validate input before our code runs.
- **Kubernetes: `k8s.io/client-go`**: the typed client for core APIs (logs,
  events, auth reviews) and the dynamic client plus a discovery-backed
  RESTMapper for every other resource, so CRDs work without code changes.
- **Dependencies are kept minimal.** New direct dependencies need a reason in
  the pull request. No CLI framework: the standard `flag` package is enough.
- Layout: `cmd/kubewitness` for the binary, everything else under `internal/`
  (no public Go API is promised).

## Alternatives considered

- **TypeScript / Python**: faster prototyping and larger MCP communities, but
  a runtime to install, weaker fit for in-cluster deployment, and the
  Kubernetes client libraries lag behind client-go.
- **Shelling out to `kubectl`**: simple, but couples us to a binary on the
  host, makes the read-only guarantee depend on argument parsing, and costs a
  process per call.

## Consequences

- Contributors need Go (version from `go.mod`).
- client-go is a large dependency; binary size (~50 MB) is accepted.
