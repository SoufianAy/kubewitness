# 16. Platform, GitOps and security tools

- Status: accepted
- Date: 2026-12-20

## Context

Many incidents are not inside a workload but in the platform around it: an
Argo CD Application that cannot sync, a Flux Kustomization stuck on a broken
revision, a certificate that is not renewed, an Ingress pointing at a Service
without ready pods, a NetworkPolicy that silently drops traffic. The
information is in the cluster, spread over custom resources and their
conditions. Agents can read it with `get_resource`, but they need to know
which objects form the chain and how to interpret the conditions.

## Decision

- **Three toolsets.** `gitops` (`gitops_status`), `platform`
  (`diagnose_certificate`, `diagnose_route`, `network_policies`) and
  `security` (`security_findings`). They are enabled by default; tools for
  add-ons that are not installed say so instead of failing.
- **Kubernetes API only.** GitOps state comes from Argo CD Applications and
  Flux Kustomizations, HelmReleases and sources; certificates from
  cert-manager Certificates, CertificateRequests, Issuers, Orders and
  Challenges; routes from Ingresses, IngressClasses, Gateways and HTTPRoutes.
  kubewitness does not call the Argo CD or Flux APIs, Git servers, ACME
  servers or the certificate endpoints. Custom resources are read through the
  dynamic client and the shared, guarded `rest.Config`.
- **No Secret reads.** A TLS secret is checked through the cert-manager
  Certificate that writes it, never by reading the Secret. The guard is not
  changed.
- **RBAC.** The shipped ClusterRole and the Helm chart grant get, list and
  watch on the CRD groups of Argo CD, Flux, cert-manager and Gateway API.
  Rules for groups that are not installed are harmless.
- **Scope.** GitOps objects are shown when they live in or deploy into a
  namespace of the scope (Argo CD destination, Flux `targetNamespace`).
  Certificates and routes follow the namespace of the object.
- **NetworkPolicies are evaluated as written**, following the Kubernetes
  semantics (isolation per direction, peers, named ports, `ipBlock` with the
  pod IP). Whether the network plugin enforces them is not visible from the
  API, and the tool says so.
- **Security findings are reported, never fixed.** They cover running pods
  only (not templates of scaled-down workloads), grouped by rule and
  workload, `kube-*` namespaces excluded by default. Informational rules
  (writable root filesystem, privilege escalation not disabled) are hidden
  unless asked for, so the default output stays short.

## Consequences

- Helm releases stay out: Helm stores release data in Secrets, which the
  guard refuses. A later ADR can decide whether a narrow exception is worth
  it.
- Other GitOps or certificate controllers (for example Rancher Fleet or
  external issuers) are not interpreted; external issuers are named and
  their CertificateRequest conditions shown.
- `security_findings` is not a replacement for admission policies or a
  scanner such as Trivy; it covers the settings visible in the pod spec.
