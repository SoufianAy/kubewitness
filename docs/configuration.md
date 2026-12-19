# Configuration

kubewitness reads its settings from three layers, each overriding the one
before:

1. built-in defaults,
2. a configuration file given with `--config` (YAML),
3. flags given on the command line.

A flag that is not given does not touch the value from the file. Everything
is validated at startup: unknown keys, toolsets or tool names stop kubewitness
with an error instead of being ignored, so a typo can never expose or hide a
tool unnoticed.

## File format

A complete example with all defaults is in
[`deploy/config/kubewitness.yaml`](../deploy/config/kubewitness.yaml).

```yaml
apiVersion: kubewitness.io/v1alpha1
kind: Config

kubernetes:
  kubeconfig: ""        # default: $KUBECONFIG, ~/.kube/config, then in-cluster
  context: ""           # default: current context
  qps: 20
  burst: 40

scope:
  namespaces: [app-*, monitoring]   # globs; focuses agents, not a security boundary

limits:
  maxOutputBytes: 65536   # per tool result, at least 1024
  maxLogLines: 2000       # upper bound for get_pod_logs

toolsets: [core, diagnose]   # empty or missing: all toolsets

tools:
  enable: []     # single tools on top of the toolsets
  disable: []    # tools to hide; wins over toolsets and enable

audit:
  log: "-"       # file path, "-" for stderr, or "off"

server:
  transport: stdio          # stdio or http
  listen: 127.0.0.1:8080
  httpTokenFile: ""         # or KUBEWITNESS_HTTP_TOKEN

logLevel: info
```

`apiVersion` and `kind` are required, so the format can evolve without
guessing what a file means.

## Toolsets

| Toolset | Tools |
|---|---|
| `core` | `cluster_info`, `check_access`, `list_resources`, `get_resource`, `list_events`, `get_pod_logs` |
| `diagnose` | `cluster_triage`, `diagnose_workload`, `diagnose_service`, `node_capacity`, `get_rollout_history` |

`metrics`, `logs`, `traces` and `gitops` are reserved for later versions (see
the [roadmap](roadmap.md)); naming one today is an error.

Why select tools at all:

- **Tokens.** Every exposed tool costs context for its description in every
  session. A diagnosis-only agent does not need the primitives.
- **Surface.** A tool that is not registered cannot be called, whatever the
  agent is told. For example, disable `get_pod_logs` when log contents are
  more sensitive than object metadata in your environment.
- **Focus.** Server instructions only mention enabled tools, so agents are
  never pointed to a tool that does not exist. `cluster_info` lists the
  enabled tools when the configuration restricts them.

Diagnose findings may still suggest a disabled tool as the next step (for
example "read the crash with get_pod_logs"); the agent then tells the user
instead of calling it.

## Flags

| Flag | Config key | Default |
|---|---|---|
| `--config` | | none |
| `--kubeconfig` | `kubernetes.kubeconfig` | default loading rules |
| `--context` | `kubernetes.context` | current context |
| `--kube-qps`, `--kube-burst` | `kubernetes.qps`, `kubernetes.burst` | `20`, `40` |
| `--namespaces` | `scope.namespaces` | all (comma-separated globs) |
| `--max-output-bytes` | `limits.maxOutputBytes` | `65536` |
| | `limits.maxLogLines` | `2000` |
| `--toolsets` | `toolsets` | all |
| `--enable-tools` | `tools.enable` | none |
| `--disable-tools` | `tools.disable` | none |
| `--audit-log` | `audit.log` | `-` (stderr) |
| `--transport` | `server.transport` | `stdio` |
| `--listen` | `server.listen` | `127.0.0.1:8080` |
| `--http-token-file` | `server.httpTokenFile` | `KUBEWITNESS_HTTP_TOKEN` |
| `--log-level` | `logLevel` | `info` |
| `--version` | | |

## In a cluster: ConfigMap

Mount the file from a ConfigMap and point `--config` at it. The token stays
in a Secret; the file only names its path.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: kubewitness
  namespace: kubewitness
data:
  kubewitness.yaml: |
    apiVersion: kubewitness.io/v1alpha1
    kind: Config
    scope:
      namespaces: [app-*]
    toolsets: [diagnose]
    tools:
      enable: [cluster_info]
    server:
      transport: http
      listen: 0.0.0.0:8080
      httpTokenFile: /var/run/kubewitness/token
```

In the Deployment:

```yaml
        args: ["--config=/etc/kubewitness/config/kubewitness.yaml"]
        volumeMounts:
          - {name: config, mountPath: /etc/kubewitness/config, readOnly: true}
      volumes:
        - name: config
          configMap: {name: kubewitness}
```

kubewitness reads the file once at startup; restart the pod after changing
it. The Helm chart (`charts/kubewitness`) renders this ConfigMap from its
`config` values and restarts the pod on changes.
