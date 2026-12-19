# 4. Read-only by construction; Kubernetes RBAC is the authority

- Status: accepted
- Date: 2026-12-19

## Context

An agent acting on a cluster can be wrong, can be manipulated through prompt
injection (log lines, annotations and ConfigMaps are attacker-controllable
text), and usually runs with the credentials of a human who has far more
rights than an investigation needs.

Kubernetes RBAC is the only mechanism that is enforced by the API server
itself. Anything kubewitness enforces is, by definition, bypassable by
someone who has the same credentials and another client.

## Decision

Security works in layers. The outer layer is authoritative; inner layers are
defense in depth that protect users who run kubewitness with credentials that
are broader than they should be.

1. **Kubernetes RBAC (authoritative).** kubewitness ships a least-privilege
   `ClusterRole` (`deploy/rbac/`) without Secrets, `exec`, `attach`,
   `portforward` or `proxy`, and the documentation recommends a dedicated
   identity (ServiceAccount or a short-lived token) instead of the user's
   admin kubeconfig.
2. **Read-only guard (transport level).** Every client shares one
   `rest.Config` wrapped by an `http.RoundTripper` (`internal/kube/guard.go`)
   that rejects, before the request leaves the process:
   - every method except `GET` and `HEAD`, with an allowlist of three `POST`
     endpoints that only ask about the caller's own identity and rights
     (`selfsubjectreviews`, `selfsubjectaccessreviews`, `selfsubjectrulesreviews`);
   - the subresources `exec`, `attach`, `portforward`, `proxy` (some use `GET`
     with a protocol upgrade);
   - every request for core `secrets`, including list and get. Not even
     Secret metadata is read in this version.
   Because the guard sits below all clients, a new tool cannot accidentally
   write; it would have to remove the guard, which is a reviewed change to
   this ADR.
3. **Namespace scope (convenience, not security).** `--namespaces` limits
   tools to matching namespaces to keep agents focused. It is documented as
   *not* being a security boundary; RBAC is.

Tools return a clear, actionable message when the guard or RBAC blocks a
request, so agents do not retry or conclude that an object is missing.

### Write mode (future)

Writing is explicitly out of scope for now. A future write mode requires its
own ADR and at minimum:

- opt-in per tool, off by default, never a global switch;
- a separate identity for writes (impersonation or a second ServiceAccount),
  so read sessions keep a read-only token;
- server-side dry-run first and a human confirmation via MCP elicitation;
- every write in the audit log with the full request.

## Alternatives considered

- **Rely on RBAC only.** Correct in theory, but in practice people run agents
  with their admin context. The guard makes the safe path the default.
- **Read-only by tool selection only** (no write tools registered). Weaker:
  any future tool or library call could write; the guard makes it impossible.
- **Allow Secret metadata via `PartialObjectMetadata`.** Useful (does the
  Secret exist?), but needs a careful guard rule. Deferred; can be added by a
  new ADR.

## Consequences

- Some investigations need a human (reading a Secret, exec into a container).
  kubewitness says so explicitly instead of failing silently.
- The guard's path parsing is security-critical and must stay exhaustively
  tested (`guard_test.go`).
