# 11. Configuration file and toolsets

- Status: accepted
- Date: 2026-12-19

## Context

kubewitness is configured by flags. That works for a local stdio setup but
not for what comes next: backends for metrics, logs and traces need
addresses, credentials and per-backend limits, and an in-cluster deployment
wants its settings in a ConfigMap rather than a long argument list.

Agents also pay for every exposed tool: its name, description and schema sit
in the context of every session. With more toolsets this grows, and some
deployments do not want certain tools at all (for example log contents).

## Decision

- **YAML configuration file** (`--config`) with `apiVersion:
  kubewitness.io/v1alpha1` and `kind: Config`. It holds every flag setting
  plus the tool selection. Precedence: defaults, then the file, then flags
  that are set on the command line. Parsing is strict: unknown keys,
  toolsets or tool names are startup errors, never silently ignored.
- **Toolsets** group tools: `core` (primitives and `check_access`) and
  `diagnose` (the diagnose tools, `cluster_triage`, `get_rollout_history`).
  Later versions add `metrics`, `logs`, `traces`, `gitops` (and, see ADR 0016,
  `platform` and `security`); these names are
  reserved and give a clear "not available in this version" error. Default:
  all toolsets of the running version.
- **Single tools** can be added (`tools.enable`) or removed
  (`tools.disable`); disable wins. Tools that are not selected are not
  registered, so they cannot be called. Server instructions are generated
  from the enabled tools only.
- Optional `autoDiscovery` narrows the resolved selection at startup
  using the served Kubernetes API groups. The group list is a presence
  signal for Istio, cert-manager, Argo CD and Flux. Explicit enables bypass
  discovery while disables still win. A failed discovery request or an
  empty result after filtering preserves the configured tool list and is
  logged. The default is off.
- Flags stay for simple setups: `--toolsets`, `--enable-tools`,
  `--disable-tools` mirror the file.
- The file is read once at startup. Reloading at runtime is not supported;
  restart to apply changes.

## Alternatives considered

- **A CRD with a controller.** Fits multi-tenant profiles (different tool
  sets per team), but needs a controller, write access to its own status and
  cluster-admin to install. Reconsidered only when profiles are needed.
- **Environment variables only.** Unwieldy for lists and nested backend
  settings.
- **Hiding tools by instructions only.** The tool would still be callable.

## Consequences

- Toolsets are part of the public interface: moving a tool between
  toolsets is a breaking change and goes into the changelog.
- Per-toolset limits (query budgets for backends) get their own section in
  the file when the first backend toolset ships.
- The configuration format is `v1alpha1` until v1.0; incompatible changes
  bump the version and are called out in the changelog.
