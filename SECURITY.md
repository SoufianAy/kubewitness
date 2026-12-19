# Security policy

kubewitness gives AI agents access to Kubernetes clusters, so security issues
are taken seriously.

## Reporting a vulnerability

Please **do not** open a public issue. Report privately through
[GitHub Security Advisories](https://github.com/SoufianAy/kubewitness/security/advisories/new).

Include what you found, how to reproduce it and the impact you expect. You
will get an acknowledgement within a few days. Fixes are released as soon as
possible and credited unless you prefer otherwise.

## Supported versions

Until v1.0 only the latest release receives security fixes.

## What counts as a vulnerability

Especially welcome are reports about:

- any way to make kubewitness send a mutating request, read a Secret, or open
  `exec`/`attach`/`port-forward`/`proxy` (read-only guard bypass);
- the HTTP transport accepting requests without a valid token;
- credentials that pass through redaction in a common format;
- audit log entries that can be suppressed or forged by a client.

## Known limitations (not vulnerabilities)

The [threat model](docs/threat-model.md) covers these in detail.

- **RBAC is authoritative.** kubewitness can only see what its identity is
  allowed to see; it cannot restrict an identity beyond the guard's rules.
  `--namespaces` is a focusing aid, not a security boundary.
- **Redaction is best effort.** Unusual secret formats in logs or objects may
  pass. Do not rely on redaction alone; keep secrets out of env values and
  ConfigMaps.
- **Prompt injection.** Logs, annotations, events and ConfigMaps can contain
  text written by attackers. Agents should treat everything kubewitness
  returns as untrusted data. kubewitness being read-only limits the damage.
