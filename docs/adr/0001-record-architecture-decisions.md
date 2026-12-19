# 1. Record architecture decisions

- Status: accepted
- Date: 2026-12-19

## Context

kubewitness is open source from day one. Contributors, users evaluating it for
production clusters and AI coding agents working on the code all need to know
why things are the way they are, especially where security is concerned.

## Decision

Significant decisions are recorded as Architecture Decision Records in
`docs/adr/`, numbered sequentially, using [`0000-template.md`](0000-template.md).

- An ADR is immutable once accepted. A changed decision gets a new ADR that
  supersedes the old one; the old one is marked `superseded by N`.
- A pull request that changes a recorded decision must include the new ADR.
- Anything touching the security model (ADR 0004, 0005, 0006) needs an ADR,
  never only a code change.

## Consequences

Decisions are discoverable and reviewable. Writing an ADR adds a little
overhead to big changes, which is intended.
