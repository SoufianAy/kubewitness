# Roadmap

Rough order, not promises. Discussion happens in GitHub issues.

## v0.1: foundation and first diagnostics (first release)

- [x] stdio and streamable HTTP transports, bearer token for HTTP
- [x] read-only guard, Secrets and exec/attach/port-forward/proxy blocked
- [x] redaction and output budget
- [x] audit log
- [x] primitives: `cluster_info`, `list_resources`, `get_resource`, `list_events`, `get_pod_logs`
- [x] `diagnose_workload`: why is a Deployment/StatefulSet/DaemonSet/ReplicaSet/Job/CronJob/Pod not
      working? Correlates pod states, last exit codes, events, probes, owner chain, rollout revisions,
      ConfigMaps, PVCs, StorageClasses, ServiceAccount, Services and node conditions
- [x] `diagnose_service`: Service, selector, ready backends, EndpointSlices, target ports
- [x] `node_capacity`: allocatable vs. requested, live usage, taints, unschedulable pods
- [x] `check_access`: what this identity can read (SelfSubjectAccessReview/RulesReview), so agents
      know their blind spots
- [x] least-privilege ClusterRole
- [x] end-to-end tests against `kind` for every supported Kubernetes version in CI
- [x] deployment manifest for in-cluster HTTP mode
- [ ] first tagged release with binaries and container image

## v0.2: deeper diagnostics

Driven by feedback from agents investigating the e2e scenarios.

- [ ] `get_rollout_history`: ReplicaSet revisions with image and template diffs
- [ ] `diagnose_node`: kubelet events, pods evicted from the node, PID and disk pressure details
- [ ] security findings beyond literal credentials: privileged containers, `:latest` images,
      missing resource limits, pods running as root (reported, never fixed)
- [ ] Secret references: decide in an ADR whether kubewitness may check that a referenced Secret
      exists (metadata only, opt-in), since RBAC cannot grant "metadata without values"
- [ ] route client-go (klog) logging into the structured logger

## v0.3: more signals

- [ ] metrics-server: `top` for pods
- [ ] Prometheus: instant and range queries, firing alerts (optional, separate endpoint config)
- [ ] network view: Ingress/Gateway routes and NetworkPolicies affecting a pod
- [ ] GitOps and platform add-ons as opt-in toolsets (`--toolsets=core,argocd,certmanager`):
      Argo CD/Flux sync and health, cert-manager issuance
- [ ] Helm releases (read from release metadata without reading Secrets: needs an ADR)

## Later

- [ ] Helm chart for in-cluster deployment
- [ ] per-user identity in HTTP mode (OIDC pass-through or impersonation)
- [ ] OpenTelemetry traces
- [ ] `kubewitness-runner`: a separate binary (CronJob) that sends a fixed prompt to an
      OpenAI-compatible LLM endpoint (for example a self-hosted model), uses kubewitness over HTTP
      as its only tool set and publishes the report (file, Slack, Teams, ticket). kubewitness itself
      keeps making no LLM calls (ADR 0002)
- [ ] write mode: only behind its own ADR (see ADR 0004)
