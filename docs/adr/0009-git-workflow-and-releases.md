# 9. Git workflow, versioning and releases

- Status: accepted
- Date: 2026-12-19

## Context

The project is public from the first commit. History, review and releases
should be predictable for contributors and users alike.

## Decision

- **Trunk-based development.** `main` is always releasable and protected:
  changes land only through pull requests with green CI. Branches are short
  lived and named `<type>/<short-description>`, e.g. `feat/diagnose-workload`,
  `fix/guard-proxy-path`, `docs/rbac-guide`.
- **Conventional Commits** for commit messages and PR titles:
  `feat:`, `fix:`, `docs:`, `test:`, `refactor:`, `perf:`, `build:`, `ci:`,
  `chore:`; `!` or a `BREAKING CHANGE:` footer for breaking changes. Optional
  scope: `feat(tools): ...`, `fix(guard): ...`.
- **Squash merge.** One PR becomes one commit on `main` with the PR title as
  the subject. This keeps history readable and changelog generation reliable.
- **Developer Certificate of Origin.** Every commit carries a
  `Signed-off-by:` line (`git commit -s`). No CLA.
- **Semantic Versioning**, starting at `v0.1.0`. While `0.x`, minor versions
  may break; the changelog says so explicitly.
- **Releases** mark milestones, not every merge: changes collect on `main`
  and a release is cut when a roadmap version is complete or a user needs a
  fix. Releases are cut by pushing a signed tag `vX.Y.Z` on `main`. CI then
  runs GoReleaser (binaries, checksums, release notes from commits) and builds
  the multi-arch image to `ghcr.io/soufianay/kubewitness`. Tags are signed
  with the maintainer's SSH key. Before tagging, a release PR moves the
  `Unreleased` changelog section to the new version and bumps the image tag
  in `deploy/kubernetes/kubewitness.yaml`, the README and the chart's
  `version` and `appVersion`. The release workflow publishes the chart as a
  signed OCI artifact to `ghcr.io/soufianay/charts/kubewitness`.
- **Supply chain**: Dependabot for Go modules, GitHub Actions and base
  images, `govulncheck` in CI, least-privilege workflow permissions. Actions
  are pinned to commit SHAs (tag in a comment) and base images to digests.
  Releases are signed keylessly with Sigstore, so there is no signing key to
  leak or rotate: cosign signs the image by digest and `checksums.txt` as a
  bundle, with the release workflow as the certificate identity. Archives and
  the image carry SLSA build provenance (GitHub attestations) and SBOMs.
  `workflow_dispatch` on the release workflow is a dry run that builds
  everything but publishes and signs nothing.

## Consequences

- Contributors must follow the commit convention; the PR template reminds them.
- `CHANGELOG.md` is generated from commits at release time, with a manual
  edit for highlights.
