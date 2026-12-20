# 19. OpenShift support

- Status: accepted
- Date: 2026-12-20

## Context

OpenShift is Kubernetes, so every kubewitness tool works there. But some
failures only exist on OpenShift and look like nothing on plain Kubernetes:
pods that are never created because no SecurityContextConstraint admits
them, Routes that a router rejects because another Route claimed the host,
DeploymentConfig rollouts that fail in a deployer pod, images that cannot be
pulled because an ImageStream tag was never built, and a degraded
ClusterOperator behind a cluster-wide outage. Many OpenShift users may list
their projects but neither namespaces nor pods cluster-wide.

## Decision

- **No separate toolset.** OpenShift resources extend the existing tools,
  detected through API discovery; on other clusters nothing changes.
  - `diagnose_route` follows `route.openshift.io` Routes: admission per
    router (HostAlreadyClaimed), target Services, weights and targetPort,
    TLS termination.
  - `diagnose_workload` accepts `DeploymentConfig` (`dc`): rollouts as
    ReplicationControllers with phase and reason, the deployer pod, the
    ImageChange trigger. Pods of a DeploymentConfig are grouped under it in
    `cluster_triage`.
  - SCC rejections in conditions and events become a finding naming the
    ServiceAccount, the reasons of the SCCs it may use and the namespace's
    UID range.
  - Pull failures of images from the internal registry check the
    ImageStream tag.
  - `cluster_triage` reports ClusterVersion (failing, update in progress)
    and ClusterOperators that are unavailable or degraded; `cluster_info`
    names the OpenShift version.
  - Without permission to list namespaces or pods cluster-wide, the triage
    uses the projects the user can see.
- **Read-only, as everywhere.** RBAC gains get/list/watch on the OpenShift
  groups used. Builds and BuildConfigs are readable through the primitives;
  build logs are not fetched (`builds/log` is a subresource we do not
  allow).
- **Testing.** Route, SecurityContextConstraints, ClusterVersion and
  ClusterOperator are CRDs from `openshift/api` (pinned commit) installed in
  kind for the full e2e profile; kubewitness writes the status a router and
  the cluster-version operator would. Project, DeploymentConfig and
  ImageStream are served by the OpenShift API server and are covered by
  unit tests with fakes. A test run against OpenShift Local (CRC) can be
  added as an optional profile.

## Consequences

- Prometheus on OpenShift (Thanos Querier) needs a bearer token of a
  ServiceAccount with `cluster-monitoring-view`; this is configuration, not
  code (`backends.prometheus.bearerTokenFile`).
- DeploymentConfig is deprecated since OpenShift 4.14; the tool says so.
