# 18. Service mesh diagnosis from Istio resources

- Status: accepted
- Date: 2026-12-20

## Context

In clusters with Istio, many outages are mesh configuration: a
VirtualService routes to a subset no pod carries (503 NR or UH), STRICT
mTLS meets clients without a sidecar (connection reset), a DestinationRule
disables TLS towards a STRICT server, an AuthorizationPolicy denies
everything (403). The plain Kubernetes view (Service, endpoints, pods) looks
healthy in all of these cases. Istio offers richer debug data through
istiod's debug endpoints and each proxy's admin API (`istioctl
proxy-config`, `istioctl analyze`).

## Decision

- **`diagnose_mesh`** (toolset `platform`) diagnoses one Service or
  workload: mesh membership (sidecar injection or ambient), sidecar
  readiness, effective mTLS mode, DestinationRules with their subsets,
  VirtualServices that route to the host, AuthorizationPolicies that apply,
  and, with Prometheus, response codes and Envoy response flags from
  `istio_requests_total`.
- **Read only from the Kubernetes API.** The tool reads Istio's CRDs
  (`networking.istio.io`, `security.istio.io`), namespaces, pods and the
  istiod Deployment. It does not call istiod's debug endpoints, the proxies'
  admin port (15000) or `pods/exec`, and it does not port-forward: those
  would need verbs outside ADR 0004 and expose secrets (proxy config dumps
  contain certificates).
- **Istio's own resolution rules, simplified.** mTLS follows workload,
  namespace, then mesh-wide PeerAuthentication in `istio-system`; short
  hosts are expanded relative to the namespace of the resource. Port-level
  mTLS, `exportTo`, Sidecar resources and multiple revisions are named but
  not evaluated. Findings say what is likely, the configuration is shown as
  evidence.
- **Telemetry through the existing Prometheus backend.** The query uses
  client-side (`reporter="source"`) metrics, because a failing upstream
  often never sees the request.
- **RBAC.** The shipped ClusterRole gets get/list/watch on the Istio
  networking and security resources, no other verbs.
- Linkerd and Cilium service mesh can follow as separate decisions.

## Consequences

- Problems that only show in the computed Envoy configuration (conflicting
  VirtualServices merged by istiod, EnvoyFilters) are not detected; the
  output says which resources were considered.
- Ambient mode is detected and reported, but waypoint-specific checks are
  limited to naming the waypoint.
