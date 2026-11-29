# Replicove SOC runbook

Replicove is a Go operator and CLI that reconstruct selected Kubernetes resources in a vCluster guest. Optional features include expiring guest access, CSI-backed mirrors, PostgreSQL copies and bounded chaos experiments. The project describes its release as an experimental portable alpha for trusted administrators and disposable environments. Use the [organization SOC playbook](https://github.com/nimeshbuilds/.github/blob/main/bot/soc.md) for case ownership. Send sensitive reports through the private channel in [SECURITY.md](../SECURITY.md).

## What responders must protect

| Boundary | What to verify in review |
| --- | --- |
| Request to source cluster | Source reads require both installer-supplied Kubernetes RBAC and an administrator-created `ReplicaGrant`. A selector on a request must never expand either permission. Secret copies require exact grants. Inspect the [policy implementation](../internal/policy/policy.go) and [grant model](../docs/guides/grants.md). |
| Requester to guest | MCP uses the configured caller's Kubernetes identity over stdio. Write tools require explicit enablement. Session roles and expiry must stay inside grant and replica limits. Check existing-object UID checks and the exact Secret named in session reader bindings. See the [MCP server](../internal/agentapi/server.go) and [credential RBAC](../internal/workflow/credential_rbac.go). |
| Guest to host | A guest shares host workers. Capture and ownership state and its encryption key belong in an administrator-only system namespace. Optional snapshot, database and experiment permissions need separate review. Inspect [mirror isolation](../internal/mirror/isolation.go), [database grants](../internal/database/policy.go) and [experiment validation](../internal/chaos/prepare.go). |
| Cleanup to data ownership | Names can be reused. Cleanup must verify recorded UIDs, revoke access, retain isolation until affected physical workloads stop and preserve unrelated resources. Use the [cleanup contract](../docs/guides/cleanup.md) to identify the expected terminal state for that policy. |

## Triage and containment

The triage bot records the release or commit, install method, enabled modules, resource kind, request UID, grant reference, plan revision, and relevant status condition. Ask the cluster owner for sanitized status or metadata-only plan output if deployment evidence is necessary. Keep credentials, copied data, encryption keys and raw captures out of case comments. Record whether a CNI or CSI guarantee was actually verified by that operator. [Evidence available from the CLI](../docs/guides/diagnostics.md)

Page the SOC lead and source or cluster owner promptly for evidence of an out-of-grant read, source modification, guest access after revocation, or cleanup affecting another owner's resources. A denied request or pending finalizer alone establishes neither access nor data loss. Ask the owner to restrict new requests through the affected identity or grant and confirm which sessions already exist. Preserve the encryption key and protected ownership inventory during containment. Removing them or forcing a finalizer can destroy the information needed for recovery.

## Patch, verification and handoff

Route policy and controller changes to the operator maintainer, host controls to the cluster administrator, and snapshot or database impacts to the data owner. In a clean checkout, start with focused package tests, for example `go test ./internal/policy ./internal/workflow ./internal/agentapi`. Include an allowed case and a denied case using synthetic Kubernetes objects. For API edits, run `make generate` and review both CRD copies. Run `make check` in a disposable build environment with its pinned dependencies. CI's local API-server tests and chart contracts cover different behavior from a deployed CNI or storage driver. [Build targets](../Makefile) · [CI suites](../.github/workflows/ci.yaml)

Close the code finding after independent review and regression evidence. Track operational recovery separately until the owner verifies session revocation, owned-resource disposition and preserved source data. For a published build, record the image digest, chart version, affected release and corrected release. The [release workflow](../.github/workflows/release.yaml) checks CI against the exact main commit.
