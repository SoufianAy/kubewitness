# 10. Reproducible test environment and Kubernetes compatibility

- Status: accepted
- Date: 2026-12-19

## Context

kubewitness talks to real API servers whose behaviour changes between
Kubernetes versions (field selectors, event APIs, self-review endpoints,
discovery). Unit tests with fake clients cannot catch that. Users need to know
which versions are supported, and the answer must be backed by tests, not
by hope.

Real clusters also run more than plain Kubernetes: monitoring, GitOps and
certificate management bring CRDs, webhooks and many pods, which is exactly
what agents investigate.

## Decision

**Compatibility policy.** kubewitness supports the **three newest Kubernetes
minor versions for which kind publishes node images**. A version leaves the
matrix when a newer one enters. The supported list is
`K8S_VERSIONS` in [`test/e2e/versions.env`](../../test/e2e/versions.env)
and is documented in the README.

**One pinned source of truth.** `test/e2e/versions.env` pins the kind
version, one node image per Kubernetes version (tag **and** digest, from the
kind release notes) and every add-on chart version. CI reads its matrix from
the same file. Bumps happen in pull requests.

**One cluster definition.** [`test/e2e/kind/cluster.yaml`](../../test/e2e/kind/cluster.yaml)
(one control plane, one worker) serves all versions; the version is selected
by passing the pinned node image. No per-version copies that drift apart.

**Two profiles.**

| Profile | Contents | Where |
|---|---|---|
| `minimal` | Kubernetes, kubewitness RBAC, broken test workloads | every PR and push, all versions |
| `full` | + metrics-server, cert-manager, Argo CD, kube-prometheus-stack | weekly and on demand in CI, default version; locally |

**Deterministic scenarios.** `test/e2e/fixtures/` contains workloads that fail
in known ways (crash loop, image pull, unschedulable, not ready, unbound PVC)
plus a healthy reference, with fake credentials planted to test redaction.
`hack/e2e.sh` waits until every scenario shows its failure before tests run.

**Realistic identities.** E2E tests run kubewitness over stdio with the
shipped ServiceAccount (least privilege), with cluster-admin (to prove the
read-only guard holds when RBAC would allow everything), and as a pod over
HTTP with a bearer token.

**State stays local.** Kubeconfigs, tokens and cluster state live in `.e2e/`
(gitignored). The developer's `~/.kube/config` is never modified.

## Alternatives considered

- **One kind config file per version**: duplicates everything but the image;
  rejected in favour of image pinning in `versions.env`.
- **Full profile on every PR**: too slow and flaky for a PR gate (Prometheus
  alone needs minutes); a weekly run catches chart drift instead.
- **Real cloud clusters (EKS/GKE/AKS)**: closer to production, but costly and
  needs credentials in CI. May be added for releases later.

## Consequences

- When kind ships a new node image, updating `versions.env` is enough to move
  the matrix; the README compatibility table must be updated in the same PR.
- E2E failures in one version do not cancel others (`fail-fast: false`), so
  a PR shows exactly which versions break.
