# Maintaining Replicove

Upstream vCluster behavior is concentrated in `internal/catalog` (pins and values) and `internal/runtime/helm` (install, observe, ownership, teardown). The generic capture/planner/workflow and public CRDs do not embed arbitrary upstream values. Existing captures retain their exact profile and runtime reference; an operator upgrade does not silently move a running replica to a new chart.

1. Run `python3 hack/check-vcluster-update.py` to compare the pinned release with the official upstream release. This is read-only. Then generate a [candidate comparison report](#candidate-comparison-report) for the exact candidate chart archive.
2. Review upstream release notes and the OSS chart/image. Add a new profile alongside the old one; preserve old cleanup adapters for outstanding finalizers.
3. Download the exact chart, verify its provenance and SHA-256, and update the relevant catalog entry and tool pins. Never use a floating chart tag or automatically trust a new hash from an unrelated mirror.
4. Run `make generate` to update CRDs and the native YAML installer from the same chart, then `make docs` to regenerate and check API/CLI references. Render every profile through `make test-contract`. Check supported Kubernetes API versions, namespaced RBAC, image pins, hooks, workload type, PVC retention and cleanup inventory.
5. Run `make check`, then the real kind workflows. Require actual installation, workload, operator restart, control-plane rescheduling, guest access, deletion and TTL results. Chart rendering alone does not qualify a release.
6. Review resource compatibility changes and keep migration/recovery notes. Only then change a default profile.

Kubernetes compatibility follows served APIs and tested minors. A host distribution name is not sufficient proof. The matrix currently targets Kubernetes 1.35/1.36 hosts and a pinned 1.36 guest; the chart contract also renders against 1.37. Record actual CI results separately. Cloud identity, CSI drivers, SCC/admission policy, CNI behavior, and Platform are additional adapter qualification dimensions.

Dependabot already groups Kubernetes/controller-runtime/Helm module updates and checks GitHub Actions and base images. These changes go through review and the same CI; dependency updates do not authorize automatic rollout.

## Several chart versions

`internal/catalog` holds one entry per profile: chart version, URL, SHA-256 and guest version. A replica records its profile's entry at creation and is always compared with the entry of that same profile, so adding an entry never changes existing replicas. Keep old entries while any request may still reference them; cleanup only needs the recorded release name. `hack/fetch-chart.sh` fetches every pinned archive, and `hack/check-vcluster-update.py` compares a candidate with the default entry (the unsuffixed constants and the first `expected=` line). Administrators can pass `--chart-path` once per archive; each install uses the archive matching its profile's SHA-256.

vCluster 0.37.8 renders the lab profile's control-plane Deployment with the `Recreate` strategy; 0.37.1 used a rolling update with one surge pod. The persistent profile's StatefulSet is unchanged. Replicove never upgrades a release in place: `Ensure` installs a missing release and otherwise only observes it. The strategy therefore only applies when an administrator runs `helm upgrade` on a release by hand; for a lab release that replaces the control-plane pod rather than starting a second one first.

## Candidate comparison report

`hack/check-vcluster-update.py` also compares the pinned vCluster chart with a candidate chart archive and writes a reviewable report. It renders local archives with `helm template` only. It has no cluster access, never downloads a chart, never changes the catalog or a profile, and never moves a running replica.

```sh
./hack/fetch-chart.sh   # verified pinned archive in .cache/
./hack/fetch-helm.sh    # checksum-verified Helm in .cache/e2e-tools/
curl --fail --location -o candidate.tgz https://charts.loft.sh/charts/vcluster-VERSION.tgz
python3 hack/check-vcluster-update.py --candidate-chart candidate.tgz --output-dir report/
```

Before it renders anything, the default pinned archive `.cache/vcluster-<pinned version>.tgz` must match the SHA-256 pinned in `hack/fetch-chart.sh` and `catalog.ChartSHA256`. Otherwise the helper exits with status 2 and writes nothing. It applies the same check to a `--pinned-chart` archive that declares the pinned version. The report records the SHA-256 of each archive. Review the candidate's provenance separately.

Paths given to `--pinned-chart`, `--candidate-chart`, `--output-dir`, `--values` and `--helm` may be relative; they are resolved against the current working directory before anything is rendered, so they also work when Helm runs inside its scratch directory. The script itself is located relative to the current directory like any other command. The default pinned archive `.cache/vcluster-<pinned version>.tgz` and the pin files `internal/catalog/catalog.go` and `hack/fetch-chart.sh` are always read from the repository root, which is the directory containing `hack/`, wherever the command is run from.

The helper writes `vcluster-report.json`, which is canonical, and `vcluster-report.md`, which is rendered from it, into `--output-dir`. A temporary Helm scratch directory inside the output directory is removed before exit. The report has these sections:

- schema and values: `values.schema.json` paths and `values.yaml` defaults that were added, removed or changed
- rendered resources: kinds and objects per profile, with changed field paths
- RBAC: added and removed rules and bindings. The report flags wildcard verbs, resources or API groups, and any new `bind`, `escalate` or `impersonate` verb. It also flags a new ClusterRole or ClusterRoleBinding, and any rule that newly reaches Secrets, either explicitly or through a wildcard.
- hooks, images and retention: hook annotations; container image references; values-level `retentionPolicy`; rendered `persistentVolumeClaimRetentionPolicy`, volume claim templates and `helm.sh/resource-policy`
- determinism: template calls to random, time or `lookup` functions. Each input is rendered twice. Fields that differ between the renders are replaced with `<nondeterministic>`, listed, and excluded from the comparison.

By default it renders the catalog `lab` and `persistent` values, with the runtime image tag set to each chart's own version. It uses Kubernetes 1.36.0, which matches `GuestVersion`, with release `report` in namespace `replica-lab`. Options:

| Option | Effect |
| --- | --- |
| `--pinned-chart PATH` | Use another pinned archive instead of `.cache/vcluster-<pinned version>.tgz` |
| `--profile lab\|persistent\|chart-defaults` | Repeat to choose profiles. `chart-defaults` renders upstream defaults, which Replicove does not use. |
| `--values FILE` | Render one custom values file instead of the profiles |
| `--kube-version VERSION` | Set `Capabilities.KubeVersion`. The default is `1.36.0`. |
| `--format json\|markdown\|both` | Choose the output files. The default is `both`. |
| `--helm PATH` | Choose the Helm binary. The default search order is `$HELM`, then `.cache/e2e-tools/helm`, then `PATH`. |
| `--resolve-digests` | Opt in to anonymous, read-only registry manifest `HEAD` requests for image tags. Without it, digests not present in the reference are `unresolved`. |

The same inputs and Helm version produce byte-identical files. `--resolve-digests` depends on registry state, so record it separately. Exit status is 0 when the report is written and 2 for a refused input. Refused inputs include a missing, truncated or corrupt archive (gzip checksum, tar headers, YAML or JSON members, unsafe or duplicate entry names, oversized contents), an unreadable file, a pinned archive that does not match the repository pin, and an output location that cannot be written. A refusal prints one `error:` line to stderr, nothing to stdout, and leaves no output directory behind; reports are written only after every input has loaded and both files are built, through temporary files that are renamed into place. When a render fails, the exit status is 3; the report is still written and lists the Helm error. Flags and differences do not change the exit status, because the report is for review. A report never qualifies a release: continue with the steps above.

The helper's tests run offline and stay outside `make check`. They use small fixture charts and pre-rendered manifests in `hack/testdata/vcluster-report/`. Run them with:

```sh
python3 -m unittest discover -s hack -p '*_test.py' -v
```

Tests that run Helm skip themselves when Helm is not found. Set `HELM=/path/to/helm` or run `./hack/fetch-helm.sh` to include them.

## Publish an alpha

1. Commit a new `Chart.yaml` version/appVersion and default image tag, update `docs/releases/alpha.md` and the relevant feature guides, then run `make generate` and `make docs`. Mark unreleased behavior clearly. Prepare the matching public quickstart/scenario version changes, but keep their qualification claims pending until the release assets and those exact commands are verified.
2. Merge after CI passes; wait for the exact merged `main` commit to pass all CI jobs too. The workflow enforces that commit gate.
3. Dispatch **Publish alpha release** from `main` with the new committed version, such as `v0.3.0-alpha.2`. It publishes only explicit alpha tags and refuses an existing operator tag or release. It never moves `latest`.
4. The workflow builds Linux amd64/arm64 images with source/version/revision labels and OCI SBOM/provenance metadata. It packages a digest-pinned chart and YAML plus four macOS/Linux CLI archives and checksums. The OCI chart is published at `ghcr.io/nimeshbuilds/charts/replicove`.
5. For the first publication of each GHCR package, set its visibility to **Public** in GitHub package settings. Repository visibility alone does not make a new package public. Anonymous verification waits for this setup and fails if access remains private.
6. Fresh runners pull without registry login and verify platforms, source commit and checksums. They exercise Helm installation with new/existing vClusters, native YAML, all three mirror upgrade paths, PostgreSQL, chaos and test recipes, and start both Linux arm64 binaries. Only then is the GitHub prerelease created with its test-run link.
7. Pin `examples/scenarios/catalog.json` to the public version, source commit, immutable image digest and verified CLI/chart/YAML asset checksums. Run all 16 documented variants through `examples/scenarios/run.sh`, including any strengthened feature assertions. Update matching quickstart commands, the validation record and sanitized evidence after those runs pass; build the docs strictly before publishing the collection. Source-built results do not substitute for this released-artifact run.

For local packaging, run `./hack/fetch-helm.sh` then `./hack/release-artifacts.sh vVERSION`. Output goes into a new, empty `dist/vVERSION/` directory. Set `RELEASE_IMAGE_DIGEST` to the verified published image digest when preparing distributable chart/YAML artifacts. The release workflow supplies it automatically.

If verification fails after publication, retain the failed run and rerun **failed jobs** after fixing the external issue. Do not replace an existing version tag. A source change requires a new version and a newly tested commit. OCI build metadata is not a separate signed release attestation; upstream runtime image digest locking remains tracked in issue #6.

For an operator chart upgrade, retain its system namespace and immutable encryption key. Test restoring the key and sealed records before changing storage implementation. Never delete state or force finalizers to make an upgrade appear successful.

## Mirror dependency upgrades

Keep snapshot APIs/controller versions in `charts/replicove/files/NOTICE.md`, vendored schema checksums, `mirrors.snapshotController.image`, and the mirror guide aligned. `TestMirrorDependencyContract` checks the exact upstream schemas, optional modes, and bounded source permissions. New drivers require real capture/restore/delete qualification rather than a chart-only test.

Preserve mirror infrastructure labels so broad source capture cannot select installation RBAC/controllers as application resources. Require the late-enable matrix from both pinned older Helm releases and native YAML, with a running guest and state-key preservation. When updating the matrix's starting versions, retain a pre-mirror release case while that upgrade remains documented and keep the fixture's digest/version pins together.

A vCluster upgrade must also qualify PVC snapshot dataSource translation, the explicit skip-translation annotation, guest object labels/UIDs, host egress selectors, and existing-runtime namespace separation. Run the complete mirror suite for data contents, guest-only writes, latest and saved resets, scheduling, leases, cancellation, existing-runtime access, TTL, restarts and upgrades. Do not remove old cleanup paths while outstanding mirrors use them.

Documentation CI generates every CRD field and discovers the complete CLI command tree from the current binary. It builds strictly and checks every local link/anchor. Feature changes must also update the guide, examples, status/evidence and release notes in the same change; automation cannot verify prose claims about cloud compatibility.
