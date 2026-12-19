# 5. Redaction and output budget

- Status: accepted
- Date: 2026-12-19

## Context

Everything a tool returns ends up in an LLM context window and usually in a
model provider's logs. Kubernetes objects and logs regularly contain
credentials in places RBAC does not protect: plain env values, ConfigMaps,
`last-applied-configuration` annotations, connection strings in log lines.

Raw API objects are also large. `managedFields` alone can double an object,
and an unfiltered `list` of pods in a busy namespace exceeds a context window.

## Decision

Every tool output passes through `internal/redact` and the output budget of
`internal/policy` before it is returned.

**Redaction** (best effort, documented as such):

- remove `metadata.managedFields` and `kubectl.kubernetes.io/last-applied-configuration`;
- replace `data`/`stringData` of any embedded Secret;
- replace ConfigMap values and plain `env[].value` whose key looks sensitive
  (password, secret, token, api key, credential, ...); `valueFrom` references
  stay visible because they help diagnosis;
- scan every string (objects, events, logs, audit arguments) for credential
  patterns: PEM private keys, JWTs, bearer/basic auth, AWS access key IDs,
  GitHub tokens, `user:password@` in URLs, sensitive `key=value` pairs.
  Quoted values keep their quotes so JSON stays valid.

**Output budget:**

- each result is capped (`--max-output-bytes`, default 64 KiB) and cut at a
  line boundary with a notice that tells the agent how to narrow the query;
- list tools return one summary line per object instead of objects;
- logs default to 200 lines, capped at 2000.

## Alternatives considered

- **No redaction, rely on RBAC.** RBAC cannot protect a password in an env
  value of a Deployment the agent is allowed to read.
- **Allowlist output fields.** Safer but loses the information needed for
  unknown CRDs; may be added per kind later.

## Consequences

- Redaction will have false positives (a harmless `token_ttl=300`) and false
  negatives (an unusual secret format). False positives are accepted;
  false negatives are fixed as bugs with a test case.
- Users must be told plainly that redaction is not a guarantee (README,
  SECURITY.md).
