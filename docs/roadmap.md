# Roadmap

Rough order, not promises. Discussion happens in GitHub issues.

## v0.1: foundation (current)

- [x] stdio and streamable HTTP transports, bearer token for HTTP
- [x] read-only guard, Secrets and exec/attach/port-forward/proxy blocked
- [x] redaction and output budget
- [x] audit log
- [x] primitives: `cluster_info`, `list_resources`, `get_resource`, `list_events`, `get_pod_logs`
- [x] least-privilege ClusterRole
- [x] end-to-end tests against `kind` for every supported Kubernetes version in CI
- [x] deployment manifest for in-cluster HTTP mode
- [ ] first tagged release with binaries and container image

## v0.2: diagnostics

- [ ] `diagnose_workload`: why is a Deployment/StatefulSet/DaemonSet/Job not ready?
      Correlates pod states, events, probes, owner chain, recent rollouts, PVCs, node conditions.
- [ ] `diagnose_node`: pressure conditions, taints, allocatable vs. requested, kubelet events
- [ ] `check_access`: what can this identity do in a namespace (SelfSubjectRulesReview),
      so agents know their blind spots
- [ ] `get_rollout_history`: ReplicaSet revisions with image and template diffs
- [ ] route client-go (klog) logging into the structured logger

## v0.3: more signals

- [ ] metrics-server: `top` for pods and nodes
- [ ] Prometheus: instant and range queries, firing alerts (optional, separate endpoint config)
- [ ] network view: Services, endpoints and EndpointSlices, Ingress/Gateway routes, NetworkPolicies affecting a pod
- [ ] Helm releases (read from release metadata without reading Secrets: needs an ADR)

## Later

- [ ] Helm chart for in-cluster deployment
- [ ] per-user identity in HTTP mode (OIDC pass-through or impersonation)
- [ ] OpenTelemetry traces
- [ ] write mode: only behind its own ADR (see ADR 0004)
