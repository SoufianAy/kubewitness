# Changelog

All notable changes are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[Semantic Versioning](https://semver.org/). While on `0.x`, minor versions may
contain breaking changes; they are marked **Breaking**.

## [Unreleased]

### Added

- MCP server over stdio and streamable HTTP (bearer token required off loopback).
- Read-only guard under every Kubernetes client: blocks mutations, Secrets,
  exec, attach, port-forward and proxy.
- Tools: `cluster_info`, `list_resources`, `get_resource`, `list_events`, `get_pod_logs`.
- Redaction of credentials and noise, output budget, namespace scope.
- JSON Lines audit log of every tool call.
- Least-privilege ClusterRole and ServiceAccount manifests.
- Deployment manifest for running kubewitness in the cluster over HTTP.
- Reproducible kind-based e2e environment with pinned Kubernetes 1.35-1.37
  node images, a full profile with common platform add-ons, and an e2e CI
  matrix over all supported versions.
