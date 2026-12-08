"""Offline tests for hack/check-vcluster-update.py.

Run: python3 -m unittest discover -s hack -p '*_test.py' -v
Core tests need no helm. Tests marked "helm" skip when helm is absent.
No test opens a network connection or uses --resolve-digests.
"""
import contextlib
import gzip
import hashlib
import importlib.util
import io
import json
import os
import shutil
import socket
import subprocess
import sys
import tarfile
import tempfile
import unittest
from pathlib import Path
from unittest import mock

sys.dont_write_bytecode = True
HERE = Path(__file__).resolve().parent
SPEC = importlib.util.spec_from_file_location("check_vcluster_update", HERE / "check-vcluster-update.py")
cvu = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(cvu)

ROOT = HERE.parent
FIXTURES = HERE / "testdata" / "vcluster-report"
PINS = cvu.read_pins(ROOT)
_patches = []


def _no_network(*_args, **_kwargs):
    raise AssertionError("tests must not open network connections")


def setUpModule():
    for target in ("socket.socket.connect", "socket.create_connection", "socket.getaddrinfo"):
        patcher = mock.patch(target, _no_network)
        patcher.start()
        _patches.append(patcher)


def tearDownModule():
    while _patches:
        _patches.pop().stop()


def chart_tar(name, chart_yaml=None, overrides=None):
    """Deterministic tar of a fixture chart (fixed mtimes and owners). overrides maps a chart-relative
    path to bytes, or to None to drop the file."""
    source = FIXTURES / "charts" / name
    files = {p.relative_to(source).as_posix(): p.read_bytes() for p in sorted(source.rglob("*")) if p.is_file()}
    if chart_yaml is not None:
        files["Chart.yaml"] = chart_yaml.encode()
    for relative, data in (overrides or {}).items():
        if data is None:
            files.pop(relative, None)
        else:
            files[relative] = data
    buffer = io.BytesIO()
    with tarfile.open(fileobj=buffer, mode="w") as tar:
        for relative in sorted(files):
            info = tarfile.TarInfo("vcluster/" + relative)
            info.size, info.mtime, info.mode = len(files[relative]), 0, 0o644
            tar.addfile(info, io.BytesIO(files[relative]))
    return buffer.getvalue()


def gzip_bytes(raw):
    out = io.BytesIO()
    with gzip.GzipFile(fileobj=out, mode="wb", mtime=0, filename="") as gz:
        gz.write(raw)
    return out.getvalue()


def build_chart(name, destination, chart_yaml=None, overrides=None):
    archive = Path(destination) / f"{name}.tgz"
    archive.write_bytes(gzip_bytes(chart_tar(name, chart_yaml, overrides)))
    return archive


def rendered(name):
    return (FIXTURES / "rendered" / f"{name}.yaml").read_text()


def fixture_report(tmp, pinned="base", candidate="base", pinned_text=None, candidate_text=None,
                   candidate_second=None):
    old = cvu.load_chart(build_chart(pinned, tmp))
    new = cvu.load_chart(build_chart(candidate, tmp))
    old_text = pinned_text if pinned_text is not None else rendered(pinned)
    new_text = candidate_text if candidate_text is not None else rendered(candidate)
    renders = {"lab": {"pinned": [old_text, old_text],
                       "candidate": [new_text, candidate_second if candidate_second is not None else new_text]}}
    return cvu.build_report(
        old, new, renders, kube_version="1.36.0", profiles=("lab",),
        values_source={"source": "catalog"}, value_sets={"lab": cvu.catalog_values(PINS, "lab", "0.1.0")},
        helm_version_text="fixture", pin_check={"matchesRepositoryPin": False, "defaultPath": False})


def flags(report):
    return {(f["flag"], f.get("rule", {}).get("resource", f["object"])) for f in report["rbac"]["lab"]["flags"]}


class Workspace(unittest.TestCase):
    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.tmp = Path(self._tmp.name)

    def tearDown(self):
        self._tmp.cleanup()


class FixtureCases(Workspace):
    """The four required cases, against pre-rendered manifests: no helm needed."""

    def test_no_change(self):
        report = fixture_report(self.tmp)
        summary = report["summary"]
        self.assertTrue(summary["noChange"])
        self.assertEqual(summary["rbacFlags"], [])
        self.assertEqual(report["resources"]["lab"]["changedObjects"], {})
        self.assertEqual(report["images"]["lab"]["added"], [])
        for section in ("schema", "values", "resources", "rbac", "hooks", "images", "retention", "determinism"):
            self.assertIn(section, report)

    def test_added_rbac_rule(self):
        report = fixture_report(self.tmp, candidate="rbac-added")
        found = flags(report)
        self.assertIn(("new-secrets-access", "secrets"), found)
        self.assertIn(("added-bind-verb", "roles"), found)
        self.assertIn(("added-escalate-verb", "roles"), found)
        self.assertIn(("added-impersonate-verb", "serviceaccounts"), found)
        added = {(r["resource"], r["verb"]) for r in report["rbac"]["lab"]["addedRules"]}
        self.assertEqual(added, {("secrets", "get"), ("secrets", "list"), ("roles", "bind"), ("roles", "escalate"),
                                 ("serviceaccounts", "impersonate")})
        self.assertFalse(report["summary"]["noChange"])

    def test_new_image_reference(self):
        report = fixture_report(self.tmp, candidate="image-added")
        images = report["images"]["lab"]
        reference = "registry.k8s.io/example/init:1.0.0@sha256:" + "0123456789abcdef" * 4
        # The runtime tag follows the rendered chart version, as a new catalog profile would.
        self.assertEqual(images["added"], ["ghcr.io/loft-sh/vcluster-oss:0.2.0", reference])
        self.assertEqual(images["removed"], ["ghcr.io/loft-sh/vcluster-oss:0.1.0"])
        self.assertEqual(images["references"][reference]["digestSource"], "reference")
        self.assertEqual(images["references"]["ghcr.io/example/kubernetes:v1.36.0"]["digest"], "unresolved")
        self.assertIn("init.image", report["values"]["added"])
        self.assertIn("init", report["schema"]["addedPaths"])

    def test_removed_kind(self):
        report = fixture_report(self.tmp, candidate="kind-removed")
        self.assertEqual(report["resources"]["lab"]["removedKinds"], ["Service"])
        self.assertEqual(report["resources"]["lab"]["removedObjects"], ["Service/report"])
        self.assertEqual(report["summary"]["removedKinds"], ["Service"])


class RbacRules(Workspace):
    CLUSTER = """
---
# Source: vcluster/templates/clusterrole.yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: vc-report-cluster
rules:
  - apiGroups: ["*"]
    resources: ["*"]
    verbs: ["*"]
---
# Source: vcluster/templates/clusterrolebinding.yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: vc-report-cluster
subjects:
  - kind: ServiceAccount
    name: vc-report
    namespace: replica-lab
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: vc-report-cluster
"""

    def test_new_cluster_rbac_and_wildcards(self):
        report = fixture_report(self.tmp, candidate_text=rendered("base") + self.CLUSTER)
        names = {f["flag"] for f in report["rbac"]["lab"]["flags"]}
        self.assertTrue({"new-cluster-role", "new-cluster-role-binding", "wildcard-verb", "wildcard-resource",
                         "wildcard-api-group", "new-secrets-access"} <= names)
        self.assertEqual(report["rbac"]["lab"]["addedBindings"][0]["roleRef"], "ClusterRole/vc-report-cluster")

    def test_existing_wildcard_is_flagged_but_not_new(self):
        text = rendered("base") + self.CLUSTER
        report = fixture_report(self.tmp, pinned_text=text, candidate_text=text)
        entries = report["rbac"]["lab"]["flags"]
        self.assertTrue(entries)
        self.assertTrue(all(not f["newSincePinned"] for f in entries))
        self.assertNotIn("new-cluster-role", {f["flag"] for f in entries})
        self.assertNotIn("new-secrets-access", {f["flag"] for f in entries})

    def test_explicit_secret_rule_with_resource_names_is_flagged(self):
        text = rendered("base").replace('verbs: ["get", "list", "watch"]',
                                        'verbs: ["get", "list", "watch"]\n  - apiGroups: [""]\n'
                                        '    resources: ["secrets"]\n    resourceNames: ["vc-report"]\n'
                                        '    verbs: ["get"]', 1)
        report = fixture_report(self.tmp, candidate_text=text)
        secret = [f for f in report["rbac"]["lab"]["flags"] if f["flag"] == "new-secrets-access"]
        self.assertEqual(secret[0]["rule"]["resourceNames"], "vc-report")


class HooksRetentionDeterminism(Workspace):
    def test_added_hook(self):
        text = rendered("base").replace("  name: report\n  namespace: replica-lab\nspec:\n  selector:",
                                        "  name: report\n  namespace: replica-lab\n  annotations:\n"
                                        "    helm.sh/hook: pre-install\nspec:\n  selector:", 1)
        report = fixture_report(self.tmp, candidate_text=text)
        self.assertEqual(report["hooks"]["lab"]["added"], {"Service/report": {
            "hook": "pre-install", "weight": "", "deletePolicy": ""}})

    def test_retention_change_and_keep_policy(self):
        text = rendered("base").replace("whenDeleted: Delete", "whenDeleted: Retain").replace(
            "  name: vc-report\n  namespace: replica-lab\n\n",
            "  name: vc-report\n  namespace: replica-lab\n  annotations:\n    helm.sh/resource-policy: keep\n\n", 1)
        report = fixture_report(self.tmp, candidate_text=text)
        retention = report["retention"]["lab"]
        self.assertEqual(retention["changed"]["StatefulSet/report"]["to"]["persistentVolumeClaimRetentionPolicy"],
                         {"whenDeleted": "Retain"})
        self.assertEqual(retention["added"], {"ServiceAccount/vc-report": {"helmResourcePolicy": "keep"}})
        self.assertEqual(report["retention"]["values"]["chartDefaults"]["pinned"],
                         {"controlPlane.statefulSet.persistence.volumeClaim.retentionPolicy": "Retain"})
        self.assertEqual(report["retention"]["values"]["profileOverrides"]["lab"],
                         {"controlPlane.statefulSet.persistence.volumeClaim.retentionPolicy": "Delete"})

    def test_nondeterministic_fields_are_normalized_and_listed(self):
        secret = "---\napiVersion: v1\nkind: Secret\nmetadata:\n  name: report-token\nstringData:\n  token: %s\n"
        first = fixture_report(self.tmp, candidate_text=rendered("base") + secret % "aaaa",
                               candidate_second=rendered("base") + secret % "bbbb")
        second = fixture_report(self.tmp, candidate_text=rendered("base") + secret % "cccc",
                                candidate_second=rendered("base") + secret % "dddd")
        self.assertEqual(first["determinism"]["nondeterministicFields"],
                         [{"profile": "lab", "chart": "candidate", "object": "Secret/report-token",
                           "path": "stringData.token"}])
        self.assertEqual(cvu.dump_json(first), cvu.dump_json(second))
        self.assertEqual(cvu.render_markdown(first), cvu.render_markdown(second))

    def test_template_scan(self):
        found = cvu.scan_templates({
            "templates/a.yaml": '{{ randAlphaNum 8 }} {{ now | date "2006" }} {{ lookup "v1" "Service" "" "" }}',
            "templates/b.yaml": '{{ .Values.date }} {{ "now" }} {{- /* genCA */ -}} known {{ $now := 1 }}',
            "templates/c.yaml": "{{ genSelfSignedCert \"x\" nil nil 1 }} {{ uuidv4 }}",
        })
        self.assertEqual(found, {"templates/a.yaml": ["date", "lookup", "now", "randAlphaNum"],
                                 "templates/c.yaml": ["genSelfSignedCert", "uuidv4"]})


class Determinism(Workspace):
    def test_report_is_byte_identical_and_path_free(self):
        a = fixture_report(self.tmp, candidate="rbac-added")
        b = fixture_report(self.tmp, candidate="rbac-added")
        self.assertEqual(cvu.dump_json(a), cvu.dump_json(b))
        self.assertEqual(cvu.render_markdown(a), cvu.render_markdown(b))
        for text in (cvu.dump_json(a), cvu.render_markdown(a)):
            self.assertNotIn(str(self.tmp), text)
            self.assertNotIn(str(ROOT), text)
        self.assertEqual(json.loads(cvu.dump_json(a)), a)

    def test_markdown_has_every_section(self):
        markdown = cvu.render_markdown(fixture_report(self.tmp, candidate="image-added"))
        for heading in ("## Inputs", "## Summary", "## Schema", "## Values", "## Rendered resources", "## RBAC",
                        "## Hooks", "## Images", "## Retention", "## Determinism"):
            self.assertIn(heading + "\n", markdown)

    def test_archive_hashes_are_recorded(self):
        report = fixture_report(self.tmp, candidate="kind-removed")
        archive = build_chart("kind-removed", self.tmp)
        self.assertEqual(report["inputs"]["candidate"]["sha256"], hashlib.sha256(archive.read_bytes()).hexdigest())
        self.assertEqual(report["inputs"]["candidate"]["file"], "kind-removed.tgz")


class Helpers(unittest.TestCase):
    def test_image_parsing(self):
        cases = {
            "ghcr.io/loft-sh/vcluster-oss:0.37.1": ("ghcr.io", "loft-sh/vcluster-oss", "0.37.1", None),
            "alpine:3.20": ("docker.io", "library/alpine", "3.20", None),
            "localhost:5000/a/b@sha256:" + "a" * 64: ("localhost:5000", "a/b", None, "sha256:" + "a" * 64),
            "registry.k8s.io/etcd:3.6.8-0@sha256:" + "b" * 64: ("registry.k8s.io", "etcd", "3.6.8-0", "sha256:" + "b" * 64),
        }
        for reference, expected in cases.items():
            parsed = cvu.parse_image(reference)
            self.assertEqual((parsed["registry"], parsed["repository"], parsed["tag"], parsed["digest"]), expected)

    def test_schema_flattening_follows_refs(self):
        flat = cvu.flatten_schema(json.loads((FIXTURES / "charts/base/values.schema.json").read_text()))
        self.assertEqual(flat["controlPlane"], {"type": "object"})
        self.assertIn("controlPlane.statefulSet", flat)
        recursive = {"$defs": {"A": {"type": "object", "properties": {"a": {"$ref": "#/$defs/A"}}}},
                     "properties": {"root": {"$ref": "#/$defs/A"}}}
        self.assertEqual(cvu.flatten_schema(recursive), {"root": {"type": "object"}, "root.a": {"ref": "#/$defs/A"}})

    def test_repository_pins_agree(self):
        self.assertEqual(PINS["chartSHA256"], PINS["fetchChartSHA256"])
        self.assertIn(f"vcluster-{PINS['chartVersion']}.tgz", (ROOT / "Makefile").read_text())
        self.assertEqual(PINS["guestVersion"], "v" + cvu.DEFAULT_KUBE_VERSION)

    def test_catalog_values_mirror_go_source(self):
        """Drift guard: the Python mirror of catalog.ValuesProfile uses the same literals."""
        source = (ROOT / "internal/catalog/catalog.go").read_text()
        for literal in ('"clusterRole":               map[string]any{"enabled": false}',
                        '"enableVolumeSnapshotRules": map[string]any{"enabled": false}',
                        '"k8s": map[string]any{"enabled": true, "image": map[string]any{"tag": GuestVersion}}',
                        '"image":       map[string]any{"repository": "loft-sh/vcluster-oss", "tag": ChartVersion}',
                        '"retentionPolicy": "Delete", "size": "1Gi"', '"enabled": persistent'):
            self.assertIn(literal, source)
        values = cvu.catalog_values(PINS, "persistent", "9.9.9")
        volume = values["controlPlane"]["statefulSet"]["persistence"]["volumeClaim"]
        self.assertEqual(volume, {"enabled": True, "retentionPolicy": "Delete", "size": "1Gi"})
        self.assertFalse(cvu.catalog_values(PINS, "lab", "9.9.9")["controlPlane"]["statefulSet"]["persistence"]
                         ["volumeClaim"]["enabled"])
        self.assertIsNone(cvu.catalog_values(PINS, "chart-defaults", "9.9.9"))

    def test_resolver_is_opt_in(self):
        resolver = mock.Mock(side_effect=AssertionError("resolver must not run"))
        with tempfile.TemporaryDirectory() as tmp:
            report = fixture_report(Path(tmp), candidate="image-added")
        self.assertEqual(report["inputs"]["digestResolution"], "offline")
        resolver.assert_not_called()
        failing = cvu.resolve_all({"ghcr.io/x/y:1"}, resolver=mock.Mock(side_effect=OSError("down")))
        self.assertEqual(failing, {"ghcr.io/x/y:1": ("unresolved", "error: OSError")})


class FakeRoot(Workspace):
    """A minimal repository layout so pin checks can be tested without touching the real .cache."""

    def make_root(self, chart_bytes, version="0.37.1", catalog_sha=None, fetch_sha=None):
        root = self.tmp / "root"
        (root / "internal/catalog").mkdir(parents=True)
        (root / "hack").mkdir()
        digest = hashlib.sha256(chart_bytes).hexdigest() if chart_bytes is not None else "0" * 64
        catalog = (ROOT / "internal/catalog/catalog.go").read_text()
        catalog = catalog.replace(f'"{PINS["chartVersion"]}"', f'"{version}"')
        catalog = catalog.replace(PINS["chartSHA256"], catalog_sha or digest)
        (root / "internal/catalog/catalog.go").write_text(catalog)
        fetch = (ROOT / "hack/fetch-chart.sh").read_text().replace(PINS["fetchChartSHA256"], fetch_sha or digest)
        (root / "hack/fetch-chart.sh").write_text(fetch)
        if chart_bytes is not None:
            (root / ".cache").mkdir()
            (root / ".cache" / f"vcluster-{version}.tgz").write_bytes(chart_bytes)
        return root

    def run_main(self, argv, root):
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            code = cvu.main(argv, root=root)
        return code, out.getvalue(), err.getvalue()


class PinnedChecksum(FakeRoot):
    def test_default_pinned_archive_with_wrong_checksum_is_refused(self):
        candidate = build_chart("base", self.tmp)
        root = self.make_root(candidate.read_bytes(), fetch_sha="1" * 64, catalog_sha="1" * 64)
        output = self.tmp / "out"
        code, stdout, stderr = self.run_main(["--candidate-chart", str(candidate), "--output-dir", str(output)], root)
        self.assertEqual(code, cvu.EXIT_INPUT_ERROR)
        self.assertIn("pinned chart checksum mismatch", stderr)
        self.assertIn("1" * 64, stderr)
        self.assertEqual(stdout, "")
        self.assertFalse(output.exists())

    def test_missing_default_archive_is_refused(self):
        candidate = build_chart("base", self.tmp)
        root = self.make_root(None)
        code, _, stderr = self.run_main(["--candidate-chart", str(candidate), "--output-dir", str(self.tmp / "o")], root)
        self.assertEqual(code, cvu.EXIT_INPUT_ERROR)
        self.assertIn("run ./hack/fetch-chart.sh", stderr)

    def test_disagreeing_repository_pins_are_refused(self):
        candidate = build_chart("base", self.tmp)
        root = self.make_root(candidate.read_bytes(), catalog_sha="2" * 64)
        code, _, stderr = self.run_main(["--candidate-chart", str(candidate), "--output-dir", str(self.tmp / "o")], root)
        self.assertEqual(code, cvu.EXIT_INPUT_ERROR)
        self.assertIn("disagree", stderr)

    def test_explicit_archive_claiming_the_pinned_version_must_match(self):
        impostor = build_chart("base", self.tmp, chart_yaml=f"apiVersion: v2\nname: vcluster\nversion: {PINS['chartVersion']}\n")
        candidate = build_chart("rbac-added", self.tmp)
        code, _, stderr = self.run_main(["--pinned-chart", str(impostor), "--candidate-chart", str(candidate),
                                         "--output-dir", str(self.tmp / "o")], ROOT)
        self.assertEqual(code, cvu.EXIT_INPUT_ERROR)
        self.assertIn("claims pinned version", stderr)


class Discovery(FakeRoot):
    RELEASE = {"tag_name": "v0.38.0", "html_url": "https://github.com/loft-sh/vcluster/releases/tag/v0.38.0"}

    def fake_urlopen(self, payload, seen):
        def opener(request, timeout):
            seen.append((request.full_url, dict(request.header_items()), timeout))
            return io.BytesIO(json.dumps(payload).encode())
        return opener

    def test_no_arguments_keeps_the_original_output_and_exit_code(self):
        seen = []
        with mock.patch("urllib.request.urlopen", self.fake_urlopen(self.RELEASE, seen)):
            code, stdout, stderr = self.run_main([], ROOT)
        self.assertEqual(code, 0)
        self.assertEqual(stderr, "")
        self.assertEqual(stdout, '{\n  "pinned": "%s",\n  "upstream": "0.38.0",\n  "updateAvailable": true,\n'
                                 '  "release": "https://github.com/loft-sh/vcluster/releases/tag/v0.38.0",\n'
                                 '  "automaticallyApplied": false\n}\n' % PINS["chartVersion"])
        self.assertEqual(seen, [("https://api.github.com/repos/loft-sh/vcluster/releases/latest",
                                 {"Accept": "application/vnd.github+json", "User-agent": "replicove-maintenance"}, 30)])

    def test_no_update_available(self):
        release = {"tag_name": "v" + PINS["chartVersion"], "html_url": "https://example.invalid/r"}
        with mock.patch("urllib.request.urlopen", self.fake_urlopen(release, [])):
            code, stdout, _ = self.run_main([], ROOT)
        self.assertEqual(code, 0)
        self.assertFalse(json.loads(stdout)["updateAvailable"])


def helm_or_skip(test):
    try:
        return cvu.find_helm(None, ROOT)
    except cvu.InputError:
        test.skipTest("helm not found: run ./hack/fetch-helm.sh or set HELM=/path/to/helm")


class HelmRendering(FakeRoot):
    """Real `helm template` on the tiny fixture charts. Skipped without helm."""

    def setUp(self):
        super().setUp()
        self.helm = helm_or_skip(self)

    def run_report(self, pinned, candidate, output, extra=()):
        return self.run_main(["--pinned-chart", str(pinned), "--candidate-chart", str(candidate),
                              "--output-dir", str(output), "--helm", self.helm, *extra], ROOT)

    def test_prerendered_fixtures_match_helm(self):
        scratch = self.tmp / "scratch"
        scratch.mkdir()
        for name in ("base", "rbac-added", "image-added", "kind-removed"):
            archive = build_chart(name, self.tmp)
            values = cvu.catalog_values(PINS, "lab", cvu.load_chart(archive)["version"])
            manifest, error = cvu.render(self.helm, archive, values, "1.36.0", scratch, name)
            self.assertIsNone(error)
            self.assertEqual(manifest, rendered(name), name)

    def test_four_cases_end_to_end_are_byte_identical(self):
        pinned = build_chart("base", self.tmp)
        expectations = {
            "base": lambda r: self.assertTrue(r["summary"]["noChange"]),
            "rbac-added": lambda r: self.assertIn("added-escalate-verb", r["summary"]["rbacFlags"]),
            "image-added": lambda r: self.assertIn("registry.k8s.io/example/init:1.0.0@sha256:" + "0123456789abcdef" * 4,
                                                   r["summary"]["addedImages"]),
            "kind-removed": lambda r: self.assertEqual(r["summary"]["removedKinds"], ["Service"]),
        }
        for name, check in expectations.items():
            with self.subTest(case=name):
                candidate = build_chart(name, self.tmp) if name != "base" else pinned
                outputs = []
                for run in ("first", "second"):
                    output = self.tmp / f"{name}-{run}"
                    code, _, stderr = self.run_report(pinned, candidate, output)
                    self.assertEqual(code, 0, stderr)
                    outputs.append({f: (output / f).read_bytes() for f in (cvu.REPORT_JSON, cvu.REPORT_MARKDOWN)})
                    self.assertEqual(sorted(p.name for p in output.iterdir()), [cvu.REPORT_JSON, cvu.REPORT_MARKDOWN])
                self.assertEqual(outputs[0], outputs[1])
                report = json.loads(outputs[0][cvu.REPORT_JSON])
                self.assertEqual(report["inputs"]["profiles"], ["lab", "persistent"])
                self.assertEqual(report["retention"]["persistent"]["candidate"]["StatefulSet/report"]
                                 ["volumeClaimTemplates"], ["data"])
                check(report)

    def test_random_template_values_are_normalized(self):
        pinned, candidate = build_chart("base", self.tmp), build_chart("random", self.tmp)
        outputs = []
        for run in ("first", "second"):
            output = self.tmp / f"random-{run}"
            code, _, stderr = self.run_report(pinned, candidate, output, ("--profile", "lab"))
            self.assertEqual(code, 0, stderr)
            outputs.append((output / cvu.REPORT_JSON).read_bytes() + (output / cvu.REPORT_MARKDOWN).read_bytes())
        self.assertEqual(outputs[0], outputs[1])
        report = json.loads((self.tmp / "random-first" / cvu.REPORT_JSON).read_text())
        self.assertEqual(report["determinism"]["templateFunctions"]["candidate"], {"templates/secret.yaml": ["randAlphaNum"]})
        self.assertIn({"profile": "lab", "chart": "candidate", "object": "Secret/report-token", "path": "stringData.token"},
                      report["determinism"]["nondeterministicFields"])

    def test_render_failure_is_reported(self):
        broken = self.tmp / "broken"
        (broken / "templates").mkdir(parents=True)
        (broken / "Chart.yaml").write_text("apiVersion: v2\nname: vcluster\nversion: 0.3.0\n")
        (broken / "templates/x.yaml").write_text('{{ fail "fixture failure" }}\n')
        archive = self.tmp / "broken.tgz"
        with tarfile.open(archive, "w:gz") as tar:
            tar.add(broken, arcname="vcluster")
        code, _, _ = self.run_report(build_chart("base", self.tmp), archive, self.tmp / "broken-out", ("--profile", "lab"))
        self.assertEqual(code, cvu.EXIT_RENDER_ERROR)
        report = json.loads((self.tmp / "broken-out" / cvu.REPORT_JSON).read_text())
        self.assertIn("fixture failure", report["renderErrors"][0]["error"])
        self.assertNotIn(str(self.tmp), json.dumps(report))


def snapshot(directory, skip=()):
    state = {}
    for base, dirs, files in os.walk(directory):
        dirs[:] = [d for d in dirs if os.path.join(base, d) not in skip]
        for name in files + dirs:
            path = os.path.join(base, name)
            try:
                stat = os.lstat(path)
            except FileNotFoundError:
                continue
            state[os.path.relpath(path, directory)] = (stat.st_size, stat.st_mtime_ns, stat.st_mode)
    return state


class NoWritesOutsideOutput(FakeRoot):
    def test_only_the_output_directory_changes(self):
        helm = helm_or_skip(self)
        sandbox = self.tmp / "sandbox"
        (sandbox / "inputs").mkdir(parents=True)
        (sandbox / "tmp").mkdir()
        (sandbox / "canary.txt").write_text("unchanged\n")
        pinned_bytes = build_chart("base", self.tmp).read_bytes()
        root = self.make_root(pinned_bytes, version="0.1.0")
        candidate = build_chart("rbac-added", sandbox / "inputs")
        output = sandbox / "out"
        home = Path.home()
        helm_homes = [home / ".cache/helm", home / ".config/helm", home / ".local/share/helm"]
        before = {"sandbox": snapshot(sandbox), "root": snapshot(root), "repo": snapshot(ROOT, {str(ROOT / ".git")}),
                  "helm": [p.exists() for p in helm_homes]}
        with mock.patch.dict(os.environ, {"TMPDIR": str(sandbox / "tmp"), "HELM": helm}):
            code, _, stderr = self.run_main(["--candidate-chart", str(candidate), "--output-dir", str(output)], root)
        self.assertEqual(code, 0, stderr)
        after = {"sandbox": snapshot(sandbox), "root": snapshot(root), "repo": snapshot(ROOT, {str(ROOT / ".git")}),
                 "helm": [p.exists() for p in helm_homes]}
        changed = {k for k in set(before["sandbox"]) | set(after["sandbox"])
                   if before["sandbox"].get(k) != after["sandbox"].get(k)}
        self.assertEqual(changed, {"out", "out/" + cvu.REPORT_JSON, "out/" + cvu.REPORT_MARKDOWN})
        self.assertEqual(before["root"], after["root"])
        self.assertEqual(before["repo"], after["repo"])
        self.assertEqual(before["helm"], after["helm"])
        self.assertEqual(list((sandbox / "tmp").iterdir()), [])
        self.assertFalse((output / cvu.SCRATCH_NAME).exists())
        report = json.loads((output / cvu.REPORT_JSON).read_text())
        self.assertEqual(report["inputs"]["pinned"]["matchesRepositoryPin"], True)
        self.assertEqual(report["inputs"]["pinned"]["defaultPath"], True)


FAKE_HELM = """#!/bin/sh
case "$1" in
  version) echo "fake-helm v0.0.0" ;;
  template) %s ;;
esac
"""


def fake_helm(directory, emit):
    """A stand-in `helm` so render-path tests need no real helm. emit is a shell command for `template`."""
    path = Path(directory) / "fake-helm"
    path.write_text(FAKE_HELM % emit)
    path.chmod(0o755)
    return str(path)


def sweep_offsets(size):
    """A fixed, random-free set of byte offsets: the head, the tail, and every 7th byte between."""
    return sorted(set(range(0, 32)) | set(range(size - 32, size)) | set(range(0, size, 7)))


class CorruptInputs(FakeRoot):
    """F-1: a corrupt archive on either --pinned-chart or --candidate-chart is a refused input.

    Every case asserts the same contract: exit 2, a one-line `error:` message (never a traceback and
    never the catch-all backstop, which would hide an unguarded site), empty stdout, and no output
    directory. These tests need no helm: a corrupt archive is refused before helm is looked up.
    """

    def setUp(self):
        super().setUp()
        self.good = build_chart("base", self.tmp)
        self.root = self.make_root(self.good.read_bytes(), version="0.1.0")
        self.output = self.tmp / "nested" / "out"

    def run_cli(self, side, archive, extra=()):
        other = str(self.good)
        flags = (["--pinned-chart", str(archive), "--candidate-chart", other] if side == "pinned"
                 else ["--pinned-chart", other, "--candidate-chart", str(archive)])
        return self.run_main([*flags, "--output-dir", str(self.output), *extra], self.root)

    def assert_refused(self, result, label=""):
        code, stdout, stderr = result
        self.assertEqual(code, cvu.EXIT_INPUT_ERROR, f"{label}: {stderr!r}")
        self.assertEqual(stdout, "", label)
        self.assertTrue(stderr.startswith("error: "), f"{label}: {stderr!r}")
        self.assertEqual(stderr.count("\n"), 1, f"{label}: {stderr!r}")
        self.assertNotIn("Traceback", stderr, label)
        self.assertNotIn("could not process the inputs", stderr, f"{label}: unguarded site: {stderr!r}")
        self.assertFalse(self.output.exists(), label)
        self.assertFalse(self.output.parent.exists(), label)

    def corrupt(self, name, data):
        path = self.tmp / name
        path.write_bytes(data)
        return path

    def each_side(self):
        return ("pinned", "candidate")

    def test_truncated_archive(self):
        raw = self.good.read_bytes()
        for side in self.each_side():
            for keep in (0, 1, 10, len(raw) // 2, len(raw) - 8, len(raw) - 1):
                with self.subTest(side=side, kept=keep):
                    self.assert_refused(self.run_cli(side, self.corrupt("t.tgz", raw[:keep])), f"{side}:{keep}")

    def test_not_an_archive(self):
        for side in self.each_side():
            for name, data in (("text", b"not a chart\n"), ("empty", b""), ("junk-after-gzip", self.good.read_bytes() + b"junk")):
                with self.subTest(side=side, case=name):
                    self.assert_refused(self.run_cli(side, self.corrupt("t.tgz", data)), f"{side}:{name}")

    def test_missing_and_unreadable_paths(self):
        for side in self.each_side():
            with self.subTest(side=side, case="missing"):
                self.assert_refused(self.run_cli(side, self.tmp / "absent.tgz"), side)
            with self.subTest(side=side, case="directory"):
                self.assert_refused(self.run_cli(side, self.tmp), side)

    def test_byte_flipped_tar_inside_a_valid_gzip(self):
        """The gzip CRC is valid, so only the tar checks can notice. tarfile alone would drop the rest silently."""
        raw = chart_tar("base")
        members = tarfile.open(fileobj=io.BytesIO(raw)).getmembers()
        checksum_field = 148
        cases = {"first-header": members[0].offset + checksum_field,
                 "later-header": members[3].offset + checksum_field,
                 "last-header": members[-1].offset + checksum_field}
        for side in self.each_side():
            for label, offset in cases.items():
                flipped = bytearray(raw)
                flipped[offset] ^= 0x01
                with self.subTest(side=side, case=label):
                    self.assert_refused(self.run_cli(side, self.corrupt("t.tgz", gzip_bytes(bytes(flipped)))), f"{side}:{label}")
        with self.subTest(case="tar cut inside a member"):
            cut = raw[:members[1].offset_data + 3]
            self.assert_refused(self.run_cli("candidate", self.corrupt("t.tgz", gzip_bytes(cut))), "cut")

    def test_gzip_crc_is_enforced(self):
        """A flip that leaves the deflate stream decodable is caught by the CRC, not by luck in a later parser."""
        data = bytearray(self.good.read_bytes())
        data[-6] ^= 0x01  # CRC32 field of the gzip trailer
        for side in self.each_side():
            self.assert_refused(self.run_cli(side, self.corrupt("t.tgz", bytes(data))), side)

    def test_bad_schema_json(self):
        for label, schema in (("syntax", b'{"properties": {"a": '), ("flipped", b'{"properties" {}}'),
                              ("not-utf8", b'{"a": "\xff\xfe"}'), ("array", b"[1, 2]"), ("scalar", b"7"),
                              ("deep", b"[" * 100000 + b"]" * 100000)):
            archive = self.corrupt("t.tgz", gzip_bytes(chart_tar("base", overrides={"values.schema.json": schema})))
            for side in self.each_side():
                with self.subTest(side=side, case=label):
                    self.assert_refused(self.run_cli(side, archive), f"{side}:{label}")

    def test_bad_yaml_and_chart_metadata(self):
        cases = {
            "chart-yaml-syntax": {"Chart.yaml": b"version: [unclosed\n"},
            "chart-yaml-scalar": {"Chart.yaml": b"just a string\n"},
            "chart-yaml-list": {"Chart.yaml": b"- a\n- b\n"},
            "chart-yaml-no-version": {"Chart.yaml": b"name: vcluster\n"},
            "chart-yaml-not-utf8": {"Chart.yaml": b"version: \xff\xfe\n"},
            "values-syntax": {"values.yaml": b"a: [1, 2\n"},
            "values-list": {"values.yaml": b"- 1\n"},
            "values-bad-timestamp": {"values.yaml": b"a: 2024-13-45\n"},
            "values-unsafe-tag": {"values.yaml": b"a: !!python/object/apply:os.system ['true']\n"},
        }
        for label, overrides in cases.items():
            archive = self.corrupt("t.tgz", gzip_bytes(chart_tar("base", overrides=overrides)))
            for side in self.each_side():
                with self.subTest(side=side, case=label):
                    self.assert_refused(self.run_cli(side, archive), f"{side}:{label}")

    def test_unusable_layouts_and_member_names(self):
        def named(entries, size_hint=None):
            buffer = io.BytesIO()
            with tarfile.open(fileobj=buffer, mode="w") as tar:
                for name, data in entries:
                    info = tarfile.TarInfo(name)
                    info.size = len(data)
                    tar.addfile(info, io.BytesIO(data))
            return gzip_bytes(buffer.getvalue())

        chart = b"version: 1.0.0\n"
        cases = {
            "no-chart-yaml": named([("vcluster/values.yaml", b"a: 1\n")]),
            "two-charts": named([("a/Chart.yaml", chart), ("b/Chart.yaml", chart)]),
            "parent-traversal": named([("vcluster/Chart.yaml", chart), ("vcluster/../../evil", b"x")]),
            "absolute-path": named([("vcluster/Chart.yaml", chart), ("/etc/evil", b"x")]),
            "backslash": named([("vcluster/Chart.yaml", chart), ("vcluster\\evil", b"x")]),
            "control-character": named([("vcluster/Chart.yaml", chart), ("vcluster/a\x07b", b"x")]),
            "not-utf8-name": named([("vcluster/Chart.yaml", chart), ("vcluster/\udcff", b"x")]),
            "duplicate-entry": named([("vcluster/Chart.yaml", chart), ("vcluster/Chart.yaml", b"version: 2.0.0\n")]),
        }
        for label, data in cases.items():
            archive = self.corrupt("t.tgz", data)
            for side in self.each_side():
                with self.subTest(side=side, case=label):
                    self.assert_refused(self.run_cli(side, archive), f"{side}:{label}")

    def test_oversized_archive_is_refused(self):
        archive = self.corrupt("t.tgz", gzip_bytes(chart_tar("base", overrides={"templates/big.yaml": b"#" * 4096})))
        for limit in ("MAX_UNPACKED_BYTES", "MAX_MEMBER_BYTES", "MAX_MEMBERS"):
            with mock.patch.object(cvu, limit, 2048 if limit != "MAX_MEMBERS" else 3):
                for side in self.each_side():
                    with self.subTest(side=side, limit=limit):
                        self.assert_refused(self.run_cli(side, archive), f"{side}:{limit}")

    def test_unreadable_values_file_and_pins(self):
        self.assert_refused(self.run_main(["--candidate-chart", str(self.good), "--pinned-chart", str(self.good),
                                           "--output-dir", str(self.output), "--values", str(self.tmp / "none.yaml")], self.root),
                            "values file missing")
        bad = self.tmp / "values.yaml"
        bad.write_bytes(b"- not\n- a mapping\n")
        self.assert_refused(self.run_main(["--candidate-chart", str(self.good), "--pinned-chart", str(self.good),
                                           "--output-dir", str(self.output), "--values", str(bad)], self.root),
                            "values file list")
        (self.root / "internal/catalog/catalog.go").write_bytes(b"\xff\xfe")
        self.assert_refused(self.run_cli("candidate", self.good), "catalog source not UTF-8")

    SAME = ("name", "version", "appVersion", "values", "schema", "templates", "subcharts", "valuesSha256", "schemaSha256")

    def flipped(self, original, offset, mask):
        data = bytearray(original)
        data[offset] ^= mask
        return self.corrupt("t.tgz", bytes(data))

    def test_exhaustive_byte_flip_load_is_refused_or_identical(self):
        """Every byte of the fixture archive, two fixed masks, straight through load_chart (helm-free, ~2.7k flips).

        A flip must raise InputError. The only other acceptable outcome is a flip that changes no chart
        content (gzip flag, mtime, xfl, OS and padding bits that neither the CRC nor the tar covers); the
        loaded chart must then equal the unflipped one exactly. Anything else, including any other
        exception type, fails.
        """
        original = self.good.read_bytes()
        reference = cvu.load_chart(self.good)
        refused = survivors = 0
        for offset in range(len(original)):
            for mask in (0x01, 0xFF):
                path = self.flipped(original, offset, mask)
                try:
                    loaded = cvu.load_chart(path)
                except cvu.InputError:
                    refused += 1
                    continue
                survivors += 1
                for key in self.SAME:
                    self.assertEqual(loaded[key], reference[key], (offset, mask, key))
        self.assertEqual(refused + survivors, len(original) * 2)
        self.assertGreater(refused, survivors * 50)

    def test_byte_flip_sweep_through_the_command_line(self):
        """Fixed offsets (sweep_offsets: head, tail, every 7th byte), two fixed masks, both archive options.

        No randomness, no helm, no network. For a flip that load_chart refuses, the command must exit 2
        with empty stdout, a single `error:` line (not the catch-all backstop) and no output directory.
        A flip that leaves the chart content identical is skipped here, because only a run with helm can
        complete (the exhaustive test above proves its content is identical). On the pinned side such a
        survivor is still refused, as an archive that claims the repository's pinned version but is not
        the pinned file, so it is asserted too. (--pinned-chart PATH skips the checksum comparison only
        when the archive declares another version; a flipped copy of the pinned chart never does.)
        """
        original = self.good.read_bytes()
        failures, refused, impostors = [], 0, 0
        for offset in sweep_offsets(len(original)):
            for mask in (0x01, 0xFF):
                path = self.flipped(original, offset, mask)
                try:
                    cvu.load_chart(path)
                    loads = True
                except cvu.InputError:
                    loads = False
                for side in self.each_side():
                    if loads and side == "candidate":
                        continue
                    code, stdout, stderr = self.run_cli(side, path)
                    ok = (code == cvu.EXIT_INPUT_ERROR and stdout == "" and stderr.startswith("error: ")
                          and stderr.count("\n") == 1 and "Traceback" not in stderr
                          and "could not process" not in stderr
                          and (not loads or "claims pinned version" in stderr)
                          and not self.output.exists() and not self.output.parent.exists())
                    refused += ok and not loads
                    impostors += ok and loads
                    if not ok:
                        failures.append((side, offset, mask, code, stderr[:120]))
        self.assertEqual(failures, [])
        self.assertGreaterEqual(refused, 900)
        self.assertGreaterEqual(impostors, 1)

    def test_sweep_offsets_are_fixed(self):
        offsets = sweep_offsets(2000)
        self.assertEqual(offsets, sweep_offsets(2000))
        self.assertEqual((offsets[0], offsets[-1], len(offsets)), (0, 1999, 341))


class RenderPathRefusals(FakeRoot):
    """Refusals and failures after loading, using a fake helm so no real helm is needed."""

    def setUp(self):
        super().setUp()
        self.good = build_chart("base", self.tmp)
        self.root = self.make_root(self.good.read_bytes(), version="0.1.0")
        self.output = self.tmp / "nested" / "out"

    def cli(self, helm, extra=()):
        return self.run_main(["--pinned-chart", str(self.good), "--candidate-chart", str(self.good),
                              "--output-dir", str(self.output), "--helm", helm, *extra], self.root)

    def test_rendered_manifest_that_is_not_yaml_is_refused(self):
        for label, emit in (("syntax", "printf 'a: [unclosed\\n'"), ("scalar document", "printf -- '---\\njust text\\n'"),
                            ("bad timestamp", "printf 'kind: X\\nmetadata:\\n  name: a\\n  t: 2024-13-45\\n'")):
            with self.subTest(case=label):
                code, stdout, stderr = self.cli(fake_helm(self.tmp, emit))
                self.assertEqual((code, stdout), (cvu.EXIT_INPUT_ERROR, ""), stderr)
                self.assertTrue(stderr.startswith("error: rendered manifest"), stderr)
                self.assertNotIn("could not process", stderr)
                self.assertFalse(self.output.parent.exists())

    def test_existing_output_directory_is_left_empty_after_a_refusal(self):
        self.output.mkdir(parents=True)
        (self.output / "keep.txt").write_text("keep\n")
        before = snapshot(self.output)
        code, stdout, _ = self.cli(fake_helm(self.tmp, "printf 'a: [unclosed\\n'"))
        self.assertEqual((code, stdout), (cvu.EXIT_INPUT_ERROR, ""))
        self.assertEqual(snapshot(self.output), before)

    def test_helm_stand_in_produces_the_report_end_to_end(self):
        helm = fake_helm(self.tmp, f"cat {FIXTURES / 'rendered' / 'base.yaml'}")
        code, stdout, stderr = self.cli(helm)
        self.assertEqual((code, stderr), (0, ""), stderr)
        self.assertTrue(json.loads(stdout)["summary"]["noChange"])
        self.assertEqual(sorted(p.name for p in self.output.iterdir()), [cvu.REPORT_JSON, cvu.REPORT_MARKDOWN])

    def test_failed_write_leaves_no_partial_output(self):
        helm = fake_helm(self.tmp, f"cat {FIXTURES / 'rendered' / 'base.yaml'}")
        with mock.patch.object(cvu.os, "replace", side_effect=OSError(28, "No space left on device")):
            code, stdout, stderr = self.cli(helm)
        self.assertEqual((code, stdout), (cvu.EXIT_INPUT_ERROR, ""))
        self.assertIn("cannot write report", stderr)
        self.assertFalse(self.output.parent.exists())
        self.output.mkdir(parents=True)
        with mock.patch.object(cvu.os, "replace", side_effect=OSError(28, "No space left on device")):
            code, _, _ = self.cli(helm)
        self.assertEqual(code, cvu.EXIT_INPUT_ERROR)
        self.assertEqual(list(self.output.iterdir()), [])

    def test_report_text_is_built_before_any_file_is_written(self):
        helm = fake_helm(self.tmp, f"cat {FIXTURES / 'rendered' / 'base.yaml'}")
        with mock.patch.object(cvu, "render_markdown", side_effect=ValueError("boom")):
            code, stdout, stderr = self.cli(helm)
        self.assertEqual((code, stdout), (cvu.EXIT_INPUT_ERROR, ""))
        self.assertIn("could not process the inputs (ValueError: boom)", stderr)
        self.assertFalse(self.output.parent.exists())

    def test_unwritable_output_location_is_refused(self):
        blocker = self.tmp / "blocker"
        blocker.write_text("a file, not a directory\n")
        self.output = blocker / "out"
        code, stdout, stderr = self.cli(fake_helm(self.tmp, "true"))
        self.assertEqual((code, stdout), (cvu.EXIT_INPUT_ERROR, ""))
        self.assertTrue(stderr.startswith("error: cannot create output directory"), stderr)
        self.assertEqual(blocker.read_text(), "a file, not a directory\n")

    def test_mapping_dates_in_values_do_not_break_the_report(self):
        archive = build_chart("rbac-added", self.tmp, overrides={"values.yaml": b"released: 2026-12-04\n"})
        helm = fake_helm(self.tmp, f"cat {FIXTURES / 'rendered' / 'base.yaml'}")
        code, _, stderr = self.run_main(["--pinned-chart", str(self.good), "--candidate-chart", str(archive),
                                         "--output-dir", str(self.output), "--helm", helm], self.root)
        self.assertEqual((code, stderr), (0, ""))
        report = json.loads((self.output / cvu.REPORT_JSON).read_text())
        self.assertEqual(report["values"]["added"], {"released": "2026-12-04"})


DOCS_EXAMPLE = "python3 hack/check-vcluster-update.py --candidate-chart candidate.tgz --output-dir report/"


class RelativePaths(FakeRoot):
    """O-1: paths given relative to the working directory must work, because Helm runs in a scratch directory.

    The docs example is read from docs/maintaining-replicove.md and executed verbatim from a temporary
    working directory, so the documented command and the tested command cannot drift apart.
    """

    def setUp(self):
        super().setUp()
        self.pinned = build_chart("base", self.tmp)
        self.root = self.make_root(self.pinned.read_bytes(), version="0.1.0")
        (self.root / "hack" / "check-vcluster-update.py").write_bytes((HERE / "check-vcluster-update.py").read_bytes())
        (self.root / "candidate.tgz").write_bytes(build_chart("rbac-added", self.tmp).read_bytes())

    def run_shell(self, command, cwd=None, env_extra=None):
        env = dict(os.environ, HELM=self.helm, TMPDIR=str(self.tmp))
        env.update(env_extra or {})
        result = subprocess.run(["bash", "-c", command], cwd=cwd or self.root, env=env,
                                capture_output=True, text=True, timeout=300)
        return result.returncode, result.stdout, result.stderr

    def assert_report(self, code, stderr, directory):
        self.assertEqual(code, 0, stderr)
        self.assertEqual(stderr, "")
        self.assertEqual(sorted(p.name for p in directory.iterdir()), [cvu.REPORT_JSON, cvu.REPORT_MARKDOWN])
        report = json.loads((directory / cvu.REPORT_JSON).read_text())
        self.assertEqual(report["renderErrors"], [])

    def test_docs_example_is_quoted_exactly(self):
        docs = (ROOT / "docs/maintaining-replicove.md").read_text()
        self.assertEqual(docs.count(DOCS_EXAMPLE), 1)

    def test_exact_docs_example_from_the_repository_root(self):
        self.helm = helm_or_skip(self)
        code, _, stderr = self.run_shell(DOCS_EXAMPLE)
        self.assert_report(code, stderr, self.root / "report")

    def test_exact_docs_example_with_relative_script_path_from_a_subdirectory(self):
        self.helm = helm_or_skip(self)
        (self.root / "notes").mkdir()
        command = DOCS_EXAMPLE.replace("python3 hack/", "python3 ../hack/").replace(
            "--candidate-chart candidate.tgz", "--candidate-chart ../candidate.tgz")
        code, _, stderr = self.run_shell(command, cwd=self.root / "notes")
        self.assert_report(code, stderr, self.root / "notes" / "report")

    def test_relative_pinned_chart_values_and_helm(self):
        self.helm = helm_or_skip(self)
        values = self.root / "custom.yaml"
        values.write_text("rbac:\n  clusterRole:\n    enabled: false\n")
        os.symlink(self.helm, self.root / "helm-link")
        for label, extra, env_extra in (
            ("relative --pinned-chart", "--pinned-chart .cache/vcluster-0.1.0.tgz", None),
            ("relative --values", "--values custom.yaml", None),
            ("relative --helm", "--helm ./helm-link", None),
            ("relative $HELM", "", {"HELM": "./helm-link"}),
        ):
            with self.subTest(case=label):
                shutil.rmtree(self.root / "report", ignore_errors=True)
                code, _, stderr = self.run_shell(f"{DOCS_EXAMPLE} {extra}".strip(), env_extra=env_extra)
                self.assert_report(code, stderr, self.root / "report")


if __name__ == "__main__":
    unittest.main()
