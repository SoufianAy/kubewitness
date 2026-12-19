# Contributing to kubewitness

Thanks for your interest! Bug reports, ideas and pull requests are welcome.

## Before you start

- For anything bigger than a small fix, open an issue first so we can agree
  on the approach.
- Read the [architecture overview](docs/architecture.md) and the
  [ADRs](docs/adr/). Changes to the security model (read-only guard,
  redaction, audit log) need a new ADR.
- kubewitness is read-only by design. Pull requests that add mutating
  operations will not be merged without an accepted ADR (see ADR 0004).

## Development setup

Requirements: Go (version in `go.mod`), `make`, optionally
[golangci-lint](https://golangci-lint.run/) v2 and a
[kind](https://kind.sigs.k8s.io/) cluster for manual testing.

```bash
make test     # go test -race ./...
make lint     # golangci-lint run
make build    # bin/kubewitness
```

End-to-end tests run against a local kind cluster; see
[docs/testing.md](docs/testing.md):

```bash
make e2e      # create cluster, deploy, test
make e2e-down
```

Try it against a cluster over stdio with any MCP client, or with the
[MCP Inspector](https://github.com/modelcontextprotocol/inspector):

```bash
npx @modelcontextprotocol/inspector bin/kubewitness \
  --kubeconfig .e2e/kubewitness-e2e-1-37/kubewitness.kubeconfig
```

## Workflow

We use trunk-based development with short-lived branches
([ADR 0009](docs/adr/0009-git-workflow-and-releases.md)).

1. Fork and create a branch: `feat/<topic>`, `fix/<topic>`, `docs/<topic>`, ...
2. Make focused commits using [Conventional Commits](https://www.conventionalcommits.org/):
   `feat(tools): add diagnose_workload`, `fix(guard): block legacy proxy path`.
3. Sign off every commit (`git commit -s`), certifying the
   [Developer Certificate of Origin](https://developercertificate.org/).
4. Make sure `make test lint` passes and add tests for new behaviour.
5. Open a pull request. Its title must be a Conventional Commit; it becomes
   the squash-merge commit on `main`.

## Code guidelines

- `gofmt`/`goimports`, idiomatic Go, small packages under `internal/`.
- Every tool: typed input struct with `jsonschema` descriptions, a
  description that says when to use it, compact text output, an actionable
  error message, and a test through the MCP client (`internal/tools/tools_test.go`).
- Every output path goes through `internal/redact` and the output budget.
- No new direct dependency without a reason in the PR description.
- Keep secrets, kubeconfigs and real cluster data out of tests and issues.

## Reporting security issues

Please do not open public issues for vulnerabilities. See [SECURITY.md](SECURITY.md).

## Code of conduct

This project follows the [Code of Conduct](CODE_OF_CONDUCT.md).
