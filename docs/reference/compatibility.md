# Compatibility and limits

Replicove compatibility depends on Kubernetes APIs, vCluster profile, storage, admission policy, networking, and workload dependencies. A distribution label alone cannot establish compatibility.

## Runtime profiles

| Profile | vCluster chart | Guest Kubernetes | Control-plane storage | Intended use |
| --- | --- | --- | --- | --- |
| `vcluster-0.37.1-persistent` | 0.37.1 | v1.36.0 | StatefulSet, fresh 1 GiB PVC, Delete retention | Default alpha workflow; survives control-plane pod rescheduling |
| `vcluster-0.37.1-lab` | 0.37.1 | v1.36.0 | Deployment and emptyDir | Disposable runtime testing; rescheduling can lose guest state |
| `vcluster-0.37.8-persistent` | 0.37.8 | v1.36.0 | StatefulSet, fresh 1 GiB PVC, Delete retention | Opt-in; contract- and API-tested only, no live validation yet |
| `vcluster-0.37.8-lab` | 0.37.8 | v1.36.0 | Deployment (Recreate strategy) and emptyDir | Opt-in; contract- and API-tested only, no live validation yet |

The 0.37.1 profiles remain the defaults (the CLI `--profile` default is `vcluster-0.37.1-persistent`). The 0.37.8 profiles have passed chart render/RBAC contract tests and envtest API integration tests; their live end-to-end run is pending on hosted CI, and no live validation of 0.37.8 is claimed. A replica keeps the profile and chart it recorded at creation; an operator that knows both versions keeps reconciling 0.37.1 replicas on 0.37.1.

The 0.37.1 chart archive SHA-256 is `afb57fb5f2e3088519ffa9112fa0bfc3543bc3465f86f7e7e655ba30aea0d969`; the 0.37.8 archive SHA-256 is `c61e7d6c148a2a8aa405e48275dd60a302912c251273aa022621dcf2ef323a96`. Runtime catalog provenance is recorded in [upstream notes](../upstream.md) and [`internal/catalog`](../../internal/catalog/). Images are not all digest-locked; that work remains tracked in [issue #6](https://github.com/nimeshbuilds/replicove/issues/6).

vCluster 0.37.1 permits one runtime per host namespace. New managed requests wait for capacity when another managed reservation/runtime occupies the destination; waiting consumes the original TTL. Use another administrator-granted destination or an explicitly supported existing target. A [pool](../guides/pools.md) renders separate managed destinations and host quotas; it does not remove the one-runtime constraint. Managed mirror resets retire their old runtime before provisioning a replacement and therefore have downtime. Replicove never removes unrelated runtimes to make room.

## What has been tested

| Dimension | Evidence |
| --- | --- |
| Host Kubernetes 1.35.8 | Full portable kind workflow |
| Host Kubernetes 1.36.4 | Full portable kind workflow and workload fixtures |
| Host Kubernetes 1.37 | Chart rendering/contract checks only; not live host qualification |
| Guest Kubernetes v1.36.0 | Pinned guest used in the live workflows |
| cert-manager, Spark, Trino, admission policy | Small functional fixtures; no production-scale certification |
| EKS, AKS, GKE, OpenShift, RKE2 | No vendor-specific certification yet |

Exact revisions, CI runs, and scope are linked on [project status](../project-status.md) and [validation](../validation.md). A green chart render does not prove scheduler, CNI, CSI, identity, or admission behavior on a real distribution.

## Supported portable capabilities

- Administrator-bounded source namespaces, kinds, selected secrets, and Helm releases.
- Dependency planning, namespace/StorageClass mapping, merge patches and Helm overrides.
- Plan approval, readiness checks, explicit refresh and drift reporting.
- New pinned vClusters or explicitly registered existing guests.
- Short-lived guest roles, exact-session Secret permissions, and an optional local CLI tunnel.
- TTL, durable ownership records, access revocation and verified supported cleanup.

## Additional adapters and interfaces

Version v0.3.0-alpha.1 introduced local preflight/provenance, test recipes, pool/admission, PostgreSQL 17, six bounded chaos types, stdio MCP and a local dashboard. The [validation record](../validation.md) identifies their source tests and fixture limits. Historical host-version results above must not be extended beyond their matching runs.

- PostgreSQL uses a single-database logical snapshot, new managed target, approved masks/explicit table filters and enforced host policy. No mirror combination, existing-target use, in-place refresh, arbitrary extension qualification, automatic tenant extraction or general anonymization claim.
- Network/Job chaos requires managed runtimes with enforced host policies and rejects overlapping allow rules, including mirror/ready-database policies. PodDelete/ScaleZero permit other eligible owned targets. No privileged host/node fault presets.
- Test recipes repeat desired setup against current source capture. Their local commands are trusted; reports do not recreate historical source state.
- MCP is namespace-scoped stdio using caller Kubernetes authority. The dashboard is loopback-only and read-only. No remote certificate/CA service or shared authenticated UI.

## Current boundaries

- No atomic/full-cluster clone or external backend recreation. Optional CSI mirrors require matching drivers, qualified snapshot support, Delete classes, and enforced host NetworkPolicies; consistency is per volume. See [mirror compatibility](../guides/mirrors.md).
- No IRSA/EKS Pod Identity/Azure/GCP identity adapter certification.
- No qualified vCluster Platform provisioning; configured requests block explicitly.
- No arbitrary privileged/host-network/host-path workload replication or system namespace mapping.
- No inference of application-specific string references; use explicit overrides.
- No guest Helm release reconstruction in Helm storage, lifecycle-hook execution, or recovered upstream signature claim.
- No per-user ownership authentication inside a shared destination grant; authorization is delegated by namespace.
- No independent kernel, worker-node, network, or cloud-account isolation from the host through the current profiles.
- No production support policy for releases, container images or CLI binaries; no performance SLO or broad operator certification.

## Bounded requests

| Limit | API/default behavior |
| --- | --- |
| Replica TTL | 5 minutes–168 hours, whole minutes/hours; grant default maximum 24 hours |
| Source namespaces | 1–32 in a grant |
| Planned object limit | Grant default 500, maximum 2,000 |
| Protected capture size | Grant default 524,288 bytes, maximum 716,800 bytes; decoded state also bounded |
| Access duration | 600–3,600 seconds; grant/default session limit 900 seconds |
| Access subjects | At most 32 per grant |

The [API reference](api.md) contains exact field defaults, enums, patterns, and validation rules. Semantic checks can impose additional restrictions beyond schema validation; use the feature guides as well as `kubectl explain`.

## Adding a Kubernetes/vCluster version

Add a new exact runtime profile, preserve old cleanup support, inspect upstream changes, and pass local/chart/API plus live cluster/workload tests before changing defaults. Follow [maintenance](../maintaining-replicove.md). Automatic floating updates would make existing captures and cleanup ambiguous, so they are deliberately not the current model.
