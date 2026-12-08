#!/usr/bin/env python3
"""Read-only upstream check. Never changes the catalog or deploys a new version.

Without arguments, compare the pinned chart version with the latest upstream
release (the original discovery output). With --candidate-chart, write a
deterministic JSON and Markdown report comparing the pinned chart archive with
a local candidate archive: schema, values, rendered resources, RBAC, hooks,
images and retention. Comparison mode renders local archives with
`helm template` only; it has no cluster access and never fetches charts.
"""
import argparse
import copy
import gzip
import hashlib
import io
import json
import os
import re
import shutil
import subprocess
import sys
import tarfile
import urllib.error
import urllib.parse
import urllib.request
import zlib
from collections import Counter
from pathlib import Path, PurePosixPath

ROOT = Path(__file__).resolve().parents[1]
RELEASES_URL = "https://api.github.com/repos/loft-sh/vcluster/releases/latest"
USER_AGENT = "replicove-maintenance"
REPORT_VERSION = 1
REPORT_JSON = "vcluster-report.json"
REPORT_MARKDOWN = "vcluster-report.md"
SCRATCH_NAME = ".render-scratch"
DEFAULT_KUBE_VERSION = "1.36.0"
RELEASE_NAME = "report"
NAMESPACE = "replica-lab"
OWNER_UID = "report-uid"
PLACEHOLDER = "<nondeterministic>"
UNRESOLVED = "unresolved"
EXIT_INPUT_ERROR = 2
# Chart archives are tiny (the pinned one is about 80 KiB); these limits only stop decompression bombs.
MAX_UNPACKED_BYTES = 128 * 1024 * 1024
MAX_MEMBER_BYTES = 32 * 1024 * 1024
MAX_MEMBERS = 20000
EXIT_RENDER_ERROR = 3
PROFILES = ("lab", "persistent", "chart-defaults")
DEFAULT_PROFILES = ("lab", "persistent")
NONDETERMINISTIC_FUNCTIONS = ("randAlphaNum", "randAlpha", "randNumeric", "genCA", "genSelfSignedCert",
                              "genPrivateKey", "uuidv4", "now", "date", "lookup")
ESCALATION_VERBS = ("bind", "escalate", "impersonate")
ROLE_KINDS = ("Role", "ClusterRole")
BINDING_KINDS = ("RoleBinding", "ClusterRoleBinding")
CONTAINER_KEYS = ("containers", "initContainers", "ephemeralContainers")
MANIFEST_ACCEPT = ", ".join((
    "application/vnd.oci.image.index.v1+json",
    "application/vnd.docker.distribution.manifest.list.v2+json",
    "application/vnd.oci.image.manifest.v1+json",
    "application/vnd.docker.distribution.manifest.v2+json",
))


class InputError(Exception):
    """A refused or unreadable input. No report is written."""


# ---------------------------------------------------------------- discovery

def discovery(root=ROOT, opener=None):
    """The original no-argument behavior: identical output and exit code."""
    opener = opener or urllib.request.urlopen
    source = Path(root) / "internal/catalog/catalog.go"
    current = re.search(r'ChartVersion\s*=\s*"([^"]+)"', source.read_text()).group(1)
    request = urllib.request.Request(
        RELEASES_URL,
        headers={"Accept": "application/vnd.github+json", "User-Agent": USER_AGENT},
    )
    with opener(request, timeout=30) as response:
        release = json.load(response)
    latest = release["tag_name"].removeprefix("v")
    print(json.dumps({"pinned": current, "upstream": latest, "updateAvailable": current != latest,
                      "release": release["html_url"], "automaticallyApplied": False}, indent=2))
    return 0


# ---------------------------------------------------------------- pins and inputs

def sha256_bytes(data):
    return hashlib.sha256(data).hexdigest()


def read_input(path, what):
    """Read an input file; any OS or decoding problem is a refused input, never a traceback."""
    try:
        return Path(path).read_bytes()
    except OSError as err:
        raise InputError(f"cannot read {what} {Path(path).name}: {err.strerror or type(err).__name__}") from None


def read_text_input(path, what):
    try:
        return read_input(path, what).decode("utf-8")
    except UnicodeDecodeError:
        raise InputError(f"{what} {Path(path).name} is not valid UTF-8") from None


def absolute(path):
    """Absolute path against the current working directory, without resolving symlinks.

    Helm runs with its working directory set to the render scratch directory, so every path handed
    to it must be absolute. Call this before any rendering, and never after a chdir.
    """
    return Path(os.path.abspath(os.fspath(path)))


def read_pins(root=ROOT):
    root = Path(root)
    catalog = read_text_input(root / "internal/catalog/catalog.go", "catalog source")

    def const(name):
        match = re.search(r'\b%s\s*=\s*"([^"]*)"' % name, catalog)
        if not match:
            raise InputError(f"internal/catalog/catalog.go has no {name} constant")
        return match.group(1)

    fetch = read_text_input(root / "hack/fetch-chart.sh", "chart pin script")
    match = re.search(r"^expected=([0-9a-f]{64})\s*$", fetch, re.M)
    if not match:
        raise InputError("hack/fetch-chart.sh has no expected= SHA-256 pin")
    pins = {
        "chartVersion": const("ChartVersion"),
        "chartSHA256": const("ChartSHA256"),
        "fetchChartSHA256": match.group(1),
        "guestVersion": const("GuestVersion"),
        "ownerLabel": const("OwnerLabel"),
        "labProfile": const("Profile"),
        "persistentProfile": const("PersistentProfile"),
    }
    if pins["chartSHA256"] != pins["fetchChartSHA256"]:
        raise InputError("catalog ChartSHA256 and hack/fetch-chart.sh expected= disagree; fix the pins first")
    return pins


def catalog_values(pins, profile, chart_version):
    """Mirror of catalog.ValuesProfile. The runtime image tag follows the rendered chart's version."""
    if profile == "chart-defaults":
        return None
    persistent = profile == "persistent"
    owner = {pins["ownerLabel"]: OWNER_UID}
    return {
        "rbac": {
            "clusterRole": {"enabled": False},
            "enableVolumeSnapshotRules": {"enabled": False},
        },
        "controlPlane": {
            "distro": {"k8s": {"enabled": True, "image": {"tag": pins["guestVersion"]}}},
            "statefulSet": {
                "image": {"repository": "loft-sh/vcluster-oss", "tag": chart_version},
                "labels": dict(owner),
                "pods": {"labels": dict(owner)},
                "persistence": {"volumeClaim": {"enabled": persistent, "retentionPolicy": "Delete", "size": "1Gi"}},
            },
        },
    }


def _unpack(data, name):
    """Return {member name: bytes} for the regular files of a gzip-compressed tar, or raise InputError.

    The whole gzip stream is decompressed first, so its CRC and length are verified (tarfile's own
    "r:gz" mode stops at the tar end marker and never checks them). The tar must then end in zero
    padding only, because tarfile treats a corrupt header after the first member as the end of the
    archive and would silently return a partial chart.
    """
    try:
        with gzip.GzipFile(fileobj=io.BytesIO(data), mode="rb") as stream:
            raw = stream.read(MAX_UNPACKED_BYTES + 1)
    except (OSError, EOFError, zlib.error, ValueError) as err:
        raise InputError(f"{name} is not a valid gzip-compressed chart archive: {type(err).__name__}") from None
    if len(raw) > MAX_UNPACKED_BYTES:
        raise InputError(f"{name} unpacks to more than {MAX_UNPACKED_BYTES // (1024 * 1024)} MiB")
    files = {}
    try:
        with tarfile.open(fileobj=io.BytesIO(raw), mode="r:") as tar:
            members = tar.getmembers()
            if raw[tar.offset:].strip(b"\0"):
                raise InputError(f"{name} contains a corrupt or truncated tar header")
            if len(members) > MAX_MEMBERS:
                raise InputError(f"{name} has more than {MAX_MEMBERS} entries")
            for member in members:
                if not member.isfile():
                    continue  # directories and links are never extracted
                label = _member_label(name, member.name)
                if member.size > MAX_MEMBER_BYTES:
                    raise InputError(f"{name}: {label} is larger than {MAX_MEMBER_BYTES // (1024 * 1024)} MiB")
                if member.offset_data + member.size > len(raw):
                    raise InputError(f"{name}: {label} is truncated")
                if member.name in files:
                    raise InputError(f"{name}: duplicate entry {label}")
                files[member.name] = tar.extractfile(member).read()
    except InputError:
        raise
    except (tarfile.TarError, OSError, EOFError, ValueError, UnicodeError) as err:
        raise InputError(f"{name} is not a valid tar archive: {type(err).__name__}") from None
    return files


def _member_label(archive, member_name):
    """Validate an archive member path (nothing is extracted, but names reach error text and the report)."""
    safe = ascii(member_name)
    try:
        member_name.encode("utf-8")
    except UnicodeEncodeError:
        raise InputError(f"{archive}: entry name {safe} is not valid UTF-8") from None
    parts = PurePosixPath(member_name).parts
    if (not member_name or member_name.startswith("/") or ".." in parts or "\\" in member_name
            or any(ord(c) < 32 or ord(c) == 127 for c in member_name)):
        raise InputError(f"{archive}: unsafe entry name {safe}")
    return safe


def _mapping(value, label):
    if value is None:
        return {}
    if not isinstance(value, dict):
        raise InputError(f"{label} must be a YAML mapping")
    return value


def load_chart(path):
    """Read a chart archive in memory. Nothing is extracted to disk. Every failure is an InputError."""
    path = Path(path)
    data = read_input(path, "chart archive")
    name = path.name
    files = _unpack(data, name)
    roots = sorted({member.split("/", 1)[0] for member in files if "/" in member})
    roots = [r for r in roots if f"{r}/Chart.yaml" in files]
    if len(roots) != 1:
        raise InputError(f"{name} must contain exactly one top-level chart directory")
    top = roots[0]
    chart_yaml = _mapping(yaml_load(files[f"{top}/Chart.yaml"], f"{name}:Chart.yaml"), f"{name}:Chart.yaml")
    if not chart_yaml.get("version"):
        raise InputError(f"{name}:Chart.yaml has no version")
    values_raw = files.get(f"{top}/values.yaml", b"")
    values = _mapping(yaml_load(values_raw, f"{name}:values.yaml"), f"{name}:values.yaml")
    schema_raw = files.get(f"{top}/values.schema.json")
    schema = None
    if schema_raw is not None:
        try:
            schema = json.loads(schema_raw)
        except (ValueError, RecursionError) as err:  # JSONDecodeError and UnicodeDecodeError are ValueErrors
            raise InputError(f"cannot parse {name}:values.schema.json: {type(err).__name__}") from None
        if not isinstance(schema, dict):
            raise InputError(f"{name}:values.schema.json must be a JSON object")
    templates = {}
    subcharts = set()
    for member, content in files.items():
        relative = member[len(top) + 1:]
        if relative.startswith("templates/"):
            templates[relative] = content.decode("utf-8", "replace")
        elif relative.startswith("charts/"):
            subcharts.add(relative.split("/")[1])
    return {
        "file": name,
        "sha256": sha256_bytes(data),
        "name": str(chart_yaml.get("name", "")),
        "version": str(chart_yaml.get("version", "")),
        "appVersion": str(chart_yaml.get("appVersion", "")),
        "values": values,
        "valuesSha256": sha256_bytes(values_raw),
        "schema": schema,
        "schemaSha256": sha256_bytes(schema_raw) if schema_raw is not None else None,
        "templates": templates,
        "subcharts": sorted(subcharts),
    }


def yaml_load(raw, label):
    import yaml
    try:
        return yaml.safe_load(raw)
    except Exception as err:  # YAMLError, plus ValueError/OverflowError/RecursionError from constructors
        detail = " ".join(str(err).split())[:200] if isinstance(err, yaml.YAMLError) else type(err).__name__
        raise InputError(f"cannot parse {label}: {detail}") from None


def check_pinned_archive(path, pins, is_default):
    """Refuse a pinned archive whose bytes differ from the repository pins."""
    if not Path(path).is_file():
        if is_default:
            raise InputError(f"pinned chart .cache/{Path(path).name} is missing; run ./hack/fetch-chart.sh first")
        raise InputError(f"pinned chart {Path(path).name} does not exist")
    actual = sha256_bytes(read_input(path, "pinned chart"))
    expected = pins["fetchChartSHA256"]
    if actual != expected:
        if is_default:
            raise InputError(
                f"pinned chart checksum mismatch: .cache/{Path(path).name} is sha256 {actual}, but "
                f"hack/fetch-chart.sh and catalog ChartSHA256 pin {expected}. "
                "Remove the file and run ./hack/fetch-chart.sh; do not compare against an unverified archive.")
        return False
    return True


# ---------------------------------------------------------------- template scan and rendering

_ACTION = re.compile(r"\{\{(.*?)\}\}", re.S)
_STRING = re.compile(r'"(?:\\.|[^"\\])*"|`[^`]*`')
_FUNCTION = re.compile(r"(?<![\w.$])(" + "|".join(NONDETERMINISTIC_FUNCTIONS) + r")(?![\w-])")


def scan_templates(templates):
    """Template files that call functions whose output can differ between renders or depends on a cluster."""
    hits = {}
    for name in sorted(templates):
        for action in _ACTION.findall(templates[name]):
            action = action.strip("- \t\n")
            if action.startswith("/*"):
                continue
            for function in _FUNCTION.findall(_STRING.sub('""', action)):
                hits.setdefault(name, set()).add(function)
    return {name: sorted(found) for name, found in sorted(hits.items())}


def find_helm(explicit, root=ROOT):
    candidates = [explicit, os.environ.get("HELM"), str(Path(root) / ".cache/e2e-tools/helm"), shutil.which("helm")]
    for candidate in candidates:
        if candidate and Path(candidate).is_file() and os.access(candidate, os.X_OK):
            return candidate
    raise InputError("helm not found; run ./hack/fetch-helm.sh or pass --helm PATH")


def helm_env(scratch):
    """Confine every Helm path to the scratch directory and route any network attempt to a closed port."""
    closed = "http://127.0.0.1:9"
    env = {
        "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
        "HOME": str(scratch / "home"),
        "TMPDIR": str(scratch),
        "HELM_CACHE_HOME": str(scratch / "cache"),
        "HELM_CONFIG_HOME": str(scratch / "config"),
        "HELM_DATA_HOME": str(scratch / "data"),
        "HELM_PLUGINS": str(scratch / "plugins"),
        "HELM_REGISTRY_CONFIG": str(scratch / "registry.json"),
        "HELM_REPOSITORY_CONFIG": str(scratch / "repositories.yaml"),
        "HELM_REPOSITORY_CACHE": str(scratch / "repository"),
        "KUBECONFIG": str(scratch / "no-kubeconfig"),
        "HTTP_PROXY": closed, "HTTPS_PROXY": closed, "http_proxy": closed, "https_proxy": closed,
        "NO_PROXY": "", "no_proxy": "",
    }
    return env


def helm_version(helm, scratch):
    result = subprocess.run([helm, "version", "--short"], env=helm_env(scratch), cwd=scratch,
                            capture_output=True, text=True, timeout=60)
    if result.returncode != 0:
        raise InputError(f"helm version failed: {result.stderr.strip()}")
    return result.stdout.strip()


def render(helm, chart_path, values, kube_version, scratch, label):
    """Client-side `helm template` of a local archive. Returns (manifest, error)."""
    command = [helm, "template", RELEASE_NAME, str(chart_path), "--namespace", NAMESPACE,
               "--kube-version", kube_version]
    if values is not None:
        values_file = scratch / f"values-{label}.json"
        values_file.write_text(json.dumps(values, sort_keys=True))
        command += ["--values", str(values_file)]
    result = subprocess.run(command, env=helm_env(scratch), cwd=scratch, capture_output=True, text=True,
                            timeout=300)
    if result.returncode != 0:
        error = result.stderr.strip().replace(str(scratch), "<scratch>")
        error = error.replace(str(Path(chart_path).parent), "<charts>")
        return None, error
    return result.stdout, None


# ---------------------------------------------------------------- manifests

def parse_manifest(text):
    import yaml
    objects = []
    for document in re.split(r"^---[ \t]*$", text, flags=re.M):
        source = re.search(r"^# Source: (.+)$", document, re.M)
        try:
            obj = yaml.safe_load(document)
        except Exception as err:  # YAMLError and constructor errors: helm output we cannot read is a refused input
            detail = " ".join(str(err).split())[:200] if isinstance(err, yaml.YAMLError) else type(err).__name__
            raise InputError(f"rendered manifest is not valid YAML: {detail}") from None
        if obj is None:
            continue
        if not isinstance(obj, dict):
            raise InputError("rendered manifest contains a non-object document")
        objects.append({"source": source.group(1).strip() if source else "", "object": obj})
    return objects


def object_id(obj):
    metadata = obj.get("metadata")
    metadata = metadata if isinstance(metadata, dict) else {}
    namespace = metadata.get("namespace")
    name = str(metadata.get("name", ""))
    kind = str(obj.get("kind", ""))
    return f"{kind}/{namespace}/{name}" if namespace and namespace != NAMESPACE else f"{kind}/{name}"


def index_objects(objects):
    index = {}
    for item in objects:
        key = object_id(item["object"])
        if key in index:
            key = f"{key}#{sum(1 for k in index if k.split('#')[0] == key) + 1}"
        index[key] = item
    return index


def path_text(path):
    text = ""
    for part in path:
        text += f"[{part}]" if isinstance(part, int) else (f".{part}" if text else str(part))
    return text


def leaf_differences(a, b, path=()):
    if isinstance(a, dict) and isinstance(b, dict):
        for key in sorted(set(a) | set(b), key=str):
            if key not in a or key not in b:
                yield path + (key,)
            else:
                yield from leaf_differences(a[key], b[key], path + (key,))
    elif isinstance(a, list) and isinstance(b, list) and len(a) == len(b):
        for i, (x, y) in enumerate(zip(a, b)):
            yield from leaf_differences(x, y, path + (i,))
    elif a != b:
        yield path


def set_path(obj, path, value):
    target = obj
    for part in path[:-1]:
        try:
            target = target[part]
        except (KeyError, IndexError, TypeError):
            return
    try:
        if isinstance(target, dict) and path[-1] not in target:
            return
        target[path[-1]] = value
    except (IndexError, TypeError):
        return


def normalize_renders(first, second):
    """Replace every field that differs between two renders of the same input with a placeholder."""
    a, b = index_objects(parse_manifest(first)), index_objects(parse_manifest(second))
    unstable_objects = sorted(set(a) ^ set(b))
    fields = []
    normalized = {}
    for key in sorted(set(a) & set(b)):
        item = copy.deepcopy(a[key])
        for path in leaf_differences(a[key]["object"], b[key]["object"]):
            fields.append({"object": key, "path": path_text(path)})
            set_path(item["object"], path, PLACEHOLDER)
        normalized[key] = item
    return normalized, fields, unstable_objects


# ---------------------------------------------------------------- schema and values

def flatten_values(values, path=""):
    out = {}
    if isinstance(values, dict) and values:
        for key in sorted(values, key=str):
            out.update(flatten_values(values[key], f"{path}.{key}" if path else str(key)))
    elif path:
        out[path] = values
    return out


def flatten_schema(schema):
    if not isinstance(schema, dict):
        return {}
    definitions = {}
    for key in ("$defs", "definitions"):
        table = schema.get(key)
        for name, node in (table.items() if isinstance(table, dict) else ()):
            definitions[f"#/{key}/{name}"] = node
    out = {}

    def resolve(node, stack):
        ref = node.get("$ref")
        if not ref:
            return node, stack
        if ref in stack or ref not in definitions:
            return None, stack
        merged = dict(definitions[ref])
        merged.update({k: v for k, v in node.items() if k != "$ref"})
        return resolve(merged, stack + (ref,))

    def describe(node):
        description = {}
        if "type" in node:
            description["type"] = node["type"]
        if "enum" in node:
            description["enum"] = node["enum"]
        return description

    def walk(node, path, stack, record):
        if not isinstance(node, dict):
            return
        resolved, stack = resolve(node, stack)
        if resolved is None:
            if path and record:
                out.setdefault(path, {"ref": node.get("$ref", "")})
            return
        if path and record:
            out.setdefault(path, {}).update(describe(resolved))
        properties = resolved.get("properties")
        for key, child in sorted(properties.items(), key=lambda kv: str(kv[0])) if isinstance(properties, dict) else ():
            walk(child, f"{path}.{key}" if path else str(key), stack, True)
        if isinstance(resolved.get("items"), dict):
            walk(resolved["items"], f"{path}[]", stack, True)
        if isinstance(resolved.get("additionalProperties"), dict):
            walk(resolved["additionalProperties"], f"{path}.*" if path else "*", stack, True)
        for combinator in ("allOf", "anyOf", "oneOf"):
            options = resolved.get(combinator)
            for sub in options if isinstance(options, list) else ():
                walk(sub, path, stack, False)

    walk(schema, "", (), True)
    return out


def diff_maps(old, new):
    added = {k: new[k] for k in sorted(set(new) - set(old))}
    removed = {k: old[k] for k in sorted(set(old) - set(new))}
    changed = {k: {"from": old[k], "to": new[k]} for k in sorted(set(old) & set(new)) if old[k] != new[k]}
    return added, removed, changed


def schema_section(pinned, candidate):
    old, new = flatten_schema(pinned["schema"]), flatten_schema(candidate["schema"])
    added, removed, changed = diff_maps(old, new)
    return {
        "pinnedSha256": pinned["schemaSha256"],
        "candidateSha256": candidate["schemaSha256"],
        "pinnedPaths": len(old),
        "candidatePaths": len(new),
        "addedPaths": added,
        "removedPaths": removed,
        "changedPaths": changed,
    }


def values_section(pinned, candidate):
    added, removed, changed = diff_maps(flatten_values(pinned["values"]), flatten_values(candidate["values"]))
    return {
        "pinnedSha256": pinned["valuesSha256"],
        "candidateSha256": candidate["valuesSha256"],
        "added": added,
        "removed": removed,
        "changed": changed,
    }


# ---------------------------------------------------------------- per-profile sections

def resources_section(old, new):
    old_kinds = Counter(item["object"].get("kind", "") for item in old.values())
    new_kinds = Counter(item["object"].get("kind", "") for item in new.values())
    changed = {}
    for key in sorted(set(old) & set(new)):
        paths = [path_text(p) for p in leaf_differences(old[key]["object"], new[key]["object"])]
        if paths:
            changed[key] = paths
    return {
        "pinnedKinds": dict(sorted(old_kinds.items())),
        "candidateKinds": dict(sorted(new_kinds.items())),
        "addedKinds": sorted(set(new_kinds) - set(old_kinds)),
        "removedKinds": sorted(set(old_kinds) - set(new_kinds)),
        "addedObjects": sorted(set(new) - set(old)),
        "removedObjects": sorted(set(old) - set(new)),
        "changedObjects": changed,
    }


def rule_atoms(objects):
    atoms = set()
    for key, item in objects.items():
        obj = item["object"]
        if obj.get("kind") not in ROLE_KINDS:
            continue
        for rule in obj.get("rules") or []:
            names = ",".join(sorted(str(n) for n in rule.get("resourceNames") or []))
            for verb in rule.get("verbs") or []:
                for url in rule.get("nonResourceURLs") or []:
                    atoms.add((key, "nonResourceURL", str(url), str(verb), ""))
                if not rule.get("resources"):
                    continue
                for group in rule.get("apiGroups") or ["<none>"]:
                    for resource in rule["resources"]:
                        atoms.add((key, str(group), str(resource), str(verb), names))
        if obj.get("aggregationRule"):
            atoms.add((key, "aggregationRule", json.dumps(obj["aggregationRule"], sort_keys=True), "*", ""))
    return atoms


def atom_dict(atom):
    role, group, resource, verb, names = atom
    out = {"role": role, "apiGroup": group, "resource": resource, "verb": verb}
    if names:
        out["resourceNames"] = names
    return out


def binding_atoms(objects):
    atoms = set()
    for key, item in objects.items():
        obj = item["object"]
        if obj.get("kind") not in BINDING_KINDS:
            continue
        ref = obj.get("roleRef") or {}
        role_ref = f"{ref.get('kind', '')}/{ref.get('name', '')}"
        for subject in obj.get("subjects") or [{}]:
            who = "/".join(str(subject.get(k, "")) for k in ("kind", "namespace", "name"))
            atoms.add((key, role_ref, who))
    return atoms


def reaches_secrets(atom):
    _, group, resource, _, _ = atom
    return group in ("", "*") and (resource == "secrets" or resource.startswith("secrets/") or resource == "*")


def rbac_section(profile, old, new):
    old_atoms, new_atoms = rule_atoms(old), rule_atoms(new)
    flags = []

    def flag(name, obj, atom=None, new_since_pinned=True):
        entry = {"profile": profile, "flag": name, "object": obj, "newSincePinned": new_since_pinned}
        if atom:
            entry["rule"] = atom_dict(atom)
        flags.append(entry)

    for atom in sorted(new_atoms):
        _, group, resource, verb, _ = atom
        added = atom not in old_atoms
        if group == "aggregationRule":
            flag("aggregation-rule", atom[0], atom, added)
            continue
        if verb == "*":
            flag("wildcard-verb", atom[0], atom, added)
        if "*" in resource:
            flag("wildcard-resource", atom[0], atom, added)
        if group == "*":
            flag("wildcard-api-group", atom[0], atom, added)
        if added and verb in ESCALATION_VERBS:
            flag(f"added-{verb}-verb", atom[0], atom)
        if added and reaches_secrets(atom):
            flag("new-secrets-access", atom[0], atom)
    for key in sorted(set(new) - set(old)):
        kind = new[key]["object"].get("kind")
        if kind == "ClusterRole":
            flag("new-cluster-role", key)
        elif kind == "ClusterRoleBinding":
            flag("new-cluster-role-binding", key)
    old_bindings, new_bindings = binding_atoms(old), binding_atoms(new)
    return {
        "pinnedRules": len(old_atoms),
        "candidateRules": len(new_atoms),
        "addedRules": [atom_dict(a) for a in sorted(new_atoms - old_atoms)],
        "removedRules": [atom_dict(a) for a in sorted(old_atoms - new_atoms)],
        "addedBindings": [{"binding": b, "roleRef": r, "subject": s} for b, r, s in sorted(new_bindings - old_bindings)],
        "removedBindings": [{"binding": b, "roleRef": r, "subject": s} for b, r, s in sorted(old_bindings - new_bindings)],
        "flags": sorted(flags, key=lambda f: json.dumps(f, sort_keys=True)),
    }


def hook_entries(objects):
    hooks = {}
    for key, item in objects.items():
        annotations = (item["object"].get("metadata") or {}).get("annotations") or {}
        if "helm.sh/hook" in annotations:
            hooks[key] = {
                "hook": str(annotations["helm.sh/hook"]),
                "weight": str(annotations.get("helm.sh/hook-weight", "")),
                "deletePolicy": str(annotations.get("helm.sh/hook-delete-policy", "")),
            }
    return hooks


def hooks_section(old, new):
    old_hooks, new_hooks = hook_entries(old), hook_entries(new)
    added, removed, changed = diff_maps(old_hooks, new_hooks)
    return {"pinned": dict(sorted(old_hooks.items())), "candidate": dict(sorted(new_hooks.items())),
            "added": added, "removed": removed, "changed": changed}


def parse_image(reference):
    name, digest = (reference.split("@", 1) + [None])[:2] if "@" in reference else (reference, None)
    tag = None
    if ":" in name.rsplit("/", 1)[-1]:
        name, tag = name.rsplit(":", 1)
    parts = name.split("/")
    if len(parts) > 1 and ("." in parts[0] or ":" in parts[0] or parts[0] == "localhost"):
        registry, repository = parts[0], "/".join(parts[1:])
    else:
        registry, repository = "docker.io", name if "/" in name else f"library/{name}"
    return {"registry": registry, "repository": repository, "tag": tag, "digest": digest}


def image_usage(objects):
    usage = {}

    def walk(node, key, path):
        if isinstance(node, dict):
            if isinstance(node.get("image"), str) and any(part in CONTAINER_KEYS for part in path if isinstance(part, str)):
                usage.setdefault(node["image"], set()).add(f"{key}:{node.get('name', '')}")
            for child_key, child in node.items():
                walk(child, key, path + (child_key,))
        elif isinstance(node, list):
            for child in node:
                walk(child, key, path)

    for key, item in objects.items():
        walk(item["object"], key, ())
    return usage


def images_section(old, new, digests):
    old_usage, new_usage = image_usage(old), image_usage(new)
    entries = {}
    for reference in sorted(set(old_usage) | set(new_usage)):
        parsed = parse_image(reference)
        if parsed["digest"]:
            digest, source = parsed["digest"], "reference"
        elif reference in digests:
            digest, source = digests[reference]
        else:
            digest, source = UNRESOLVED, "offline"
        entries[reference] = {
            "registry": parsed["registry"], "repository": parsed["repository"], "tag": parsed["tag"],
            "digest": digest, "digestSource": source,
            "pinnedUsedBy": sorted(old_usage.get(reference, ())),
            "candidateUsedBy": sorted(new_usage.get(reference, ())),
        }
    return {"references": entries, "added": sorted(set(new_usage) - set(old_usage)),
            "removed": sorted(set(old_usage) - set(new_usage))}


def retention_entries(objects):
    entries = {}
    for key, item in objects.items():
        obj = item["object"]
        annotations = (obj.get("metadata") or {}).get("annotations") or {}
        spec = obj.get("spec") if isinstance(obj.get("spec"), dict) else {}
        entry = {}
        if obj.get("kind") == "StatefulSet":
            entry["persistentVolumeClaimRetentionPolicy"] = spec.get("persistentVolumeClaimRetentionPolicy")
            entry["volumeClaimTemplates"] = sorted(str((t.get("metadata") or {}).get("name", ""))
                                                   for t in spec.get("volumeClaimTemplates") or [])
        if obj.get("kind") == "PersistentVolumeClaim":
            entry["persistentVolumeClaim"] = True
        if "helm.sh/resource-policy" in annotations:
            entry["helmResourcePolicy"] = str(annotations["helm.sh/resource-policy"])
        if entry:
            entries[key] = entry
    return entries


def retention_section(old, new):
    old_entries, new_entries = retention_entries(old), retention_entries(new)
    added, removed, changed = diff_maps(old_entries, new_entries)
    return {"pinned": dict(sorted(old_entries.items())), "candidate": dict(sorted(new_entries.items())),
            "added": added, "removed": removed, "changed": changed}


def retention_values(pinned, candidate, value_sets):
    def pick(values):
        return {k: v for k, v in flatten_values(values or {}).items() if "retention" in k.rsplit(".", 1)[-1].lower()}

    added, removed, changed = diff_maps(pick(pinned["values"]), pick(candidate["values"]))
    return {
        "chartDefaults": {"pinned": pick(pinned["values"]), "candidate": pick(candidate["values"]),
                          "added": added, "removed": removed, "changed": changed},
        "profileOverrides": {profile: pick(values) for profile, values in sorted(value_sets.items())},
    }


# ---------------------------------------------------------------- report

def build_report(pinned, candidate, renders, *, kube_version, profiles, values_source, value_sets,
                 helm_version_text, pin_check, digests=None, digest_mode="offline"):
    """renders: {profile: {"pinned": [manifest, manifest] | error str, "candidate": ...}}."""
    digests = digests or {}
    report = {
        "reportVersion": REPORT_VERSION,
        "tool": "hack/check-vcluster-update.py",
        "automaticallyApplied": False,
        "inputs": {
            "pinned": {k: pinned[k] for k in ("file", "name", "version", "appVersion", "sha256")} | pin_check,
            "candidate": {k: candidate[k] for k in ("file", "name", "version", "appVersion", "sha256")},
            "kubeVersion": kube_version,
            "profiles": list(profiles),
            "values": values_source,
            "helm": helm_version_text,
            "release": {"name": RELEASE_NAME, "namespace": NAMESPACE},
            "digestResolution": digest_mode,
            "subcharts": {"pinned": pinned["subcharts"], "candidate": candidate["subcharts"]},
        },
        "schema": schema_section(pinned, candidate),
        "values": values_section(pinned, candidate),
        "resources": {}, "rbac": {}, "hooks": {}, "images": {}, "retention": {},
        "determinism": {
            "templateFunctions": {"pinned": scan_templates(pinned["templates"]),
                                  "candidate": scan_templates(candidate["templates"])},
            "rendersPerInput": 2,
            "nondeterministicFields": [],
            "unstableObjects": [],
            "placeholder": PLACEHOLDER,
            "notes": [
                "helm template runs client-side: lookup returns an empty result, so cluster-dependent branches "
                "are not exercised.",
                "Fields that differ between the two renders are excluded from the comparison.",
            ],
        },
        "renderErrors": [],
    }
    for profile in profiles:
        sides = {}
        for side in ("pinned", "candidate"):
            outcome = renders[profile][side]
            if isinstance(outcome, str):
                report["renderErrors"].append({"profile": profile, "chart": side, "error": outcome})
                continue
            objects, fields, unstable = normalize_renders(*outcome)
            sides[side] = objects
            for field in fields:
                report["determinism"]["nondeterministicFields"].append({"profile": profile, "chart": side} | field)
            for key in unstable:
                report["determinism"]["unstableObjects"].append({"profile": profile, "chart": side, "object": key})
        if len(sides) != 2:
            continue
        old, new = sides["pinned"], sides["candidate"]
        report["resources"][profile] = resources_section(old, new)
        report["rbac"][profile] = rbac_section(profile, old, new)
        report["hooks"][profile] = hooks_section(old, new)
        report["images"][profile] = images_section(old, new, digests)
        report["retention"][profile] = retention_section(old, new)
    report["retention"]["values"] = retention_values(pinned, candidate, value_sets)
    report["summary"] = summarize(report)
    return report


def summarize(report):
    profiles = [p for p in report["inputs"]["profiles"] if p in report["resources"]]
    union = lambda section, key: sorted({x for p in profiles for x in report[section][p][key]})
    flags = [f for p in profiles for f in report["rbac"][p]["flags"]]
    return {
        "rbacFlags": sorted({f["flag"] for f in flags}),
        "rbacFlagCount": len(flags),
        "addedKinds": union("resources", "addedKinds"),
        "removedKinds": union("resources", "removedKinds"),
        "addedImages": union("images", "added"),
        "removedImages": union("images", "removed"),
        "hookChanges": sum(len(report["hooks"][p][k]) for p in profiles for k in ("added", "removed", "changed")),
        "retentionChanges": sum(len(report["retention"][p][k]) for p in profiles for k in ("added", "removed", "changed"))
        + sum(len(report["retention"]["values"]["chartDefaults"][k]) for k in ("added", "removed", "changed")),
        "schemaChanges": {k: len(report["schema"][f"{k}Paths"]) for k in ("added", "removed", "changed")},
        "valuesChanges": {k: len(report["values"][k]) for k in ("added", "removed", "changed")},
        "nondeterministicFields": len(report["determinism"]["nondeterministicFields"]),
        "renderErrors": len(report["renderErrors"]),
        "noChange": not (flags or any(report["resources"][p][k] for p in profiles
                                      for k in ("addedObjects", "removedObjects", "changedObjects"))
                         or report["schema"]["addedPaths"] or report["schema"]["removedPaths"]
                         or report["schema"]["changedPaths"] or report["values"]["added"]
                         or report["values"]["removed"] or report["values"]["changed"]
                         or report["renderErrors"]),
    }


def dump_json(report):
    return json.dumps(report, indent=2, sort_keys=True, ensure_ascii=False, default=str) + "\n"


def _code(value):
    text = value if isinstance(value, str) else json.dumps(value, sort_keys=True, ensure_ascii=False, default=str)
    text = text.replace("\n", " ").replace("|", "\\|")
    return f"`{text}`" if "`" not in text else text


def _items(lines, title, values):
    lines.append(f"- {title}: " + (", ".join(_code(v) for v in values) if values else "none"))


def render_markdown(report):
    """A pure function of the JSON report."""
    inputs, summary = report["inputs"], report["summary"]
    lines = ["# vCluster chart comparison report", "",
             "Generated by `hack/check-vcluster-update.py`. Read-only: nothing was applied to a catalog, "
             "cluster or replica.", "", "## Inputs", "",
             "| Chart | File | Version | App version | SHA-256 |", "| --- | --- | --- | --- | --- |"]
    for side in ("pinned", "candidate"):
        c = inputs[side]
        lines.append(f"| {side} | {_code(c['file'])} | {_code(c['version'])} | {_code(c['appVersion'])} | {_code(c['sha256'])} |")
    lines += ["", f"- Pinned archive matches repository pin: {_code(inputs['pinned'].get('matchesRepositoryPin'))}",
              f"- Kubernetes version: {_code(inputs['kubeVersion'])}",
              f"- Profiles: {', '.join(_code(p) for p in inputs['profiles'])}",
              f"- Values: {_code(inputs['values'])}",
              f"- Helm: {_code(inputs['helm'])}",
              f"- Release: {_code(inputs['release'])}",
              f"- Digest resolution: {_code(inputs['digestResolution'])}", "", "## Summary", ""]
    for key in sorted(summary):
        lines.append(f"- {key}: {_code(summary[key])}")
    if report["renderErrors"]:
        lines += ["", "### Render errors", ""]
        for error in report["renderErrors"]:
            lines.append(f"- {error['profile']} / {error['chart']}: {_code(error['error'])}")

    schema = report["schema"]
    lines += ["", "## Schema", "",
              f"- values.schema.json SHA-256: pinned {_code(schema['pinnedSha256'])}, candidate {_code(schema['candidateSha256'])}",
              f"- Paths: pinned {schema['pinnedPaths']}, candidate {schema['candidatePaths']}"]
    for label, key in (("Added", "addedPaths"), ("Removed", "removedPaths")):
        lines.append(f"- {label} paths ({len(schema[key])}):")
        lines += [f"  - {_code(p)} {_code(v)}" for p, v in schema[key].items()]
    lines.append(f"- Changed paths ({len(schema['changedPaths'])}):")
    lines += [f"  - {_code(p)}: {_code(c['from'])} -> {_code(c['to'])}" for p, c in schema["changedPaths"].items()]

    values = report["values"]
    lines += ["", "## Values", "",
              f"- values.yaml SHA-256: pinned {_code(values['pinnedSha256'])}, candidate {_code(values['candidateSha256'])}"]
    for label in ("added", "removed"):
        lines.append(f"- {label.capitalize()} defaults ({len(values[label])}):")
        lines += [f"  - {_code(p)} = {_code(v)}" for p, v in values[label].items()]
    lines.append(f"- Changed defaults ({len(values['changed'])}):")
    lines += [f"  - {_code(p)}: {_code(c['from'])} -> {_code(c['to'])}" for p, c in values["changed"].items()]

    lines += ["", "## Rendered resources", ""]
    for profile, section in report["resources"].items():
        lines += [f"### Profile {_code(profile)}", "", "| Kind | Pinned | Candidate |", "| --- | --- | --- |"]
        for kind in sorted(set(section["pinnedKinds"]) | set(section["candidateKinds"])):
            lines.append(f"| {kind} | {section['pinnedKinds'].get(kind, 0)} | {section['candidateKinds'].get(kind, 0)} |")
        lines.append("")
        for key in ("addedKinds", "removedKinds", "addedObjects", "removedObjects"):
            _items(lines, key, section[key])
        lines.append(f"- changedObjects ({len(section['changedObjects'])}):")
        lines += [f"  - {_code(o)}: {', '.join(_code(p) for p in paths)}" for o, paths in section["changedObjects"].items()]
        lines.append("")

    lines += ["## RBAC", ""]
    for profile, section in report["rbac"].items():
        lines += [f"### Profile {_code(profile)}", "",
                  f"- Rules (role, group, resource, verb): pinned {section['pinnedRules']}, candidate {section['candidateRules']}"]
        lines.append(f"- Flags ({len(section['flags'])}):")
        lines += [f"  - **{f['flag']}** {_code(f['object'])}" + (f" {_code(f['rule'])}" if "rule" in f else "")
                  + ("" if f["newSincePinned"] else " (already in pinned)") for f in section["flags"]]
        for key in ("addedRules", "removedRules", "addedBindings", "removedBindings"):
            lines.append(f"- {key} ({len(section[key])}):")
            lines += [f"  - {_code(r)}" for r in section[key]]
        lines.append("")

    lines += ["## Hooks", ""]
    for profile, section in report["hooks"].items():
        lines += [f"### Profile {_code(profile)}", ""]
        lines.append(f"- Pinned hooks: {_code(section['pinned']) if section['pinned'] else 'none'}")
        lines.append(f"- Candidate hooks: {_code(section['candidate']) if section['candidate'] else 'none'}")
        for key in ("added", "removed", "changed"):
            _items(lines, key, sorted(section[key]))
        lines.append("")

    lines += ["## Images", ""]
    for profile, section in report["images"].items():
        lines += [f"### Profile {_code(profile)}", "", "| Reference | Digest | Source | Pinned | Candidate |",
                  "| --- | --- | --- | --- | --- |"]
        for reference, entry in section["references"].items():
            lines.append(f"| {_code(reference)} | {_code(entry['digest'])} | {entry['digestSource']} | "
                         f"{'yes' if entry['pinnedUsedBy'] else 'no'} | {'yes' if entry['candidateUsedBy'] else 'no'} |")
        lines.append("")
        _items(lines, "added", section["added"])
        _items(lines, "removed", section["removed"])
        lines.append("")

    lines += ["## Retention", ""]
    retention = report["retention"]
    for profile in [p for p in retention if p != "values"]:
        section = retention[profile]
        lines += [f"### Profile {_code(profile)}", ""]
        for side in ("pinned", "candidate"):
            lines.append(f"- {side}:")
            lines += [f"  - {_code(o)}: {_code(e)}" for o, e in section[side].items()]
        for key in ("added", "removed", "changed"):
            _items(lines, key, sorted(section[key]))
        lines.append("")
    chart_defaults = retention["values"]["chartDefaults"]
    lines += ["### Values", "", f"- Chart defaults, pinned: {_code(chart_defaults['pinned'])}",
              f"- Chart defaults, candidate: {_code(chart_defaults['candidate'])}"]
    for key in ("added", "removed", "changed"):
        _items(lines, f"chart default {key}", sorted(chart_defaults[key]))
    for profile, overrides in retention["values"]["profileOverrides"].items():
        lines.append(f"- Profile {_code(profile)} overrides: {_code(overrides)}")

    determinism = report["determinism"]
    lines += ["", "## Determinism", "",
              f"- Each chart and profile was rendered {determinism['rendersPerInput']} times; differing fields are "
              f"replaced with {_code(determinism['placeholder'])} and excluded from comparison.",
              f"- Template functions, pinned: {_code(determinism['templateFunctions']['pinned'])}",
              f"- Template functions, candidate: {_code(determinism['templateFunctions']['candidate'])}",
              *[f"- {note}" for note in determinism["notes"]],
              f"- Nondeterministic fields ({len(determinism['nondeterministicFields'])}):"]
    lines += [f"  - {_code(f)}" for f in determinism["nondeterministicFields"]]
    _items(lines, "Unstable objects", [f"{u['profile']}/{u['chart']}: {u['object']}" for u in determinism["unstableObjects"]])
    return "\n".join(lines) + "\n"


# ---------------------------------------------------------------- optional digest resolution

def _bearer_token(challenge, repository, opener):
    params = dict(re.findall(r'(\w+)="([^"]*)"', challenge))
    if not challenge.lower().startswith("bearer") or "realm" not in params:
        raise ValueError("unsupported registry authentication challenge")
    query = {"scope": f"repository:{repository}:pull"}
    if params.get("service"):
        query["service"] = params["service"]
    url = params["realm"] + "?" + urllib.parse.urlencode(query)
    with opener(urllib.request.Request(url, headers={"User-Agent": USER_AGENT}), timeout=30) as response:
        body = json.load(response)
    return body.get("token") or body.get("access_token")


def resolve_digest(reference, opener=None):
    """Anonymous, read-only manifest HEAD. Never logs in, pulls blobs or writes."""
    opener = opener or urllib.request.urlopen
    parsed = parse_image(reference)
    host = "registry-1.docker.io" if parsed["registry"] == "docker.io" else parsed["registry"]
    url = f"https://{host}/v2/{parsed['repository']}/manifests/{parsed['tag'] or 'latest'}"
    headers = {"Accept": MANIFEST_ACCEPT, "User-Agent": USER_AGENT}
    try:
        response = opener(urllib.request.Request(url, headers=headers, method="HEAD"), timeout=30)
    except urllib.error.HTTPError as err:
        if err.code != 401:
            raise
        token = _bearer_token(err.headers.get("WWW-Authenticate", ""), parsed["repository"], opener)
        headers["Authorization"] = f"Bearer {token}"
        response = opener(urllib.request.Request(url, headers=headers, method="HEAD"), timeout=30)
    with response:
        digest = response.headers.get("Docker-Content-Digest", "")
    if not re.fullmatch(r"sha256:[0-9a-f]{64}", digest):
        raise ValueError("registry returned no sha256 digest")
    return digest


def resolve_all(references, resolver=resolve_digest):
    out = {}
    for reference in sorted(references):
        if parse_image(reference)["digest"]:
            continue
        try:
            out[reference] = (resolver(reference), "registry")
        except Exception as err:  # report, never abort
            out[reference] = (UNRESOLVED, f"error: {type(err).__name__}")
    return out


# ---------------------------------------------------------------- command line

def parser():
    p = argparse.ArgumentParser(
        prog="check-vcluster-update.py",
        description="Read-only vCluster upstream check. Without arguments, compare the pinned version with the "
                    "latest upstream release. With --candidate-chart, write a comparison report.")
    p.add_argument("--candidate-chart", required=True, help="local candidate chart archive (.tgz)")
    p.add_argument("--output-dir", required=True, help="directory for vcluster-report.json and vcluster-report.md")
    p.add_argument("--pinned-chart", help="pinned chart archive (default: .cache/vcluster-<pinned version>.tgz, "
                                          "checked against hack/fetch-chart.sh)")
    p.add_argument("--format", choices=("json", "markdown", "both"), default="both")
    p.add_argument("--profile", action="append", choices=PROFILES,
                   help="values to render (repeatable; default: lab and persistent catalog values)")
    p.add_argument("--values", help="render one custom values file instead of the catalog profiles")
    p.add_argument("--kube-version", default=DEFAULT_KUBE_VERSION, help="Capabilities.KubeVersion (default %(default)s)")
    p.add_argument("--helm", help="helm binary (default: $HELM, .cache/e2e-tools/helm, then PATH)")
    p.add_argument("--resolve-digests", action="store_true",
                   help="opt in to anonymous read-only registry manifest HEAD requests for image digests")
    return p


def compare(args, root=ROOT, resolver=resolve_digest):
    """Load every input, render, build both report texts, and only then write the output directory.

    A refused input (InputError) exits 2 before the output directory exists. If this call created the
    output directory, a later failure removes it again; reports are written through temporary files and
    renamed into place, so a reader never sees a partial report.
    """
    root = Path(root)
    if args.values and args.profile:
        raise InputError("--values and --profile are mutually exclusive")
    pins = read_pins(root)
    is_default = args.pinned_chart is None
    pinned_path = Path(args.pinned_chart) if args.pinned_chart else root / ".cache" / f"vcluster-{pins['chartVersion']}.tgz"
    pinned_path = absolute(pinned_path)
    matches = check_pinned_archive(pinned_path, pins, is_default)
    pinned = load_chart(pinned_path)
    if not matches and pinned["version"] == pins["chartVersion"]:
        raise InputError(f"{pinned_path.name} claims pinned version {pins['chartVersion']} but its sha256 "
                         f"{pinned['sha256']} differs from the repository pin {pins['fetchChartSHA256']}")
    candidate_path = absolute(args.candidate_chart)
    candidate = load_chart(candidate_path)

    if args.values:
        values_path = absolute(args.values)
        values_raw = read_input(values_path, "values file")
        custom = _mapping(yaml_load(values_raw, Path(args.values).name), f"values file {Path(args.values).name}")
        profiles = ("custom",)
        value_sets = {"custom": custom}
        values_source = {"source": "file", "file": Path(args.values).name, "sha256": sha256_bytes(values_raw)}
    else:
        profiles = tuple(dict.fromkeys(args.profile or DEFAULT_PROFILES))
        value_sets = {p: catalog_values(pins, p, pins["chartVersion"]) for p in profiles}
        values_source = {"source": "catalog", "imageTag": "rendered chart version",
                         "guestVersion": pins["guestVersion"]}

    helm = absolute(find_helm(args.helm, root))
    output = absolute(args.output_dir)
    created = []
    try:
        for directory in reversed([output, *output.parents]):
            if not directory.exists():
                directory.mkdir()
                created.append(directory)
    except OSError as err:
        _remove_created(created)
        raise InputError(f"cannot create output directory {output.name}: {err.strerror or type(err).__name__}") from None
    scratch = output / SCRATCH_NAME
    try:
        if scratch.exists():
            raise InputError(f"{scratch} already exists; remove it or choose another --output-dir")
        try:
            scratch.mkdir()
        except OSError as err:
            raise InputError(f"cannot write to output directory {output.name}: {err.strerror or type(err).__name__}") from None
        try:
            version_text = helm_version(helm, scratch)
            renders = {}
            for profile in profiles:
                renders[profile] = {}
                for side, chart, path in (("pinned", pinned, pinned_path), ("candidate", candidate, candidate_path)):
                    if profile == "custom":
                        values = value_sets["custom"]
                    else:
                        values = catalog_values(pins, profile, chart["version"])
                    outcomes = [render(helm, path, values, args.kube_version, scratch, f"{profile}-{side}-{i}") for i in (1, 2)]
                    errors = [e for _, e in outcomes if e]
                    renders[profile][side] = errors[0] if errors else [m for m, _ in outcomes]
        finally:
            shutil.rmtree(scratch, ignore_errors=True)

        digests = {}
        if args.resolve_digests:
            references = set()
            for sides in renders.values():
                for outcome in sides.values():
                    if not isinstance(outcome, str):
                        references |= set(image_usage(index_objects(parse_manifest(outcome[0]))))
            digests = resolve_all(references, resolver)
        report = build_report(pinned, candidate, renders, kube_version=args.kube_version, profiles=profiles,
                              values_source=values_source, value_sets=value_sets, helm_version_text=version_text,
                              pin_check={"matchesRepositoryPin": matches, "defaultPath": is_default},
                              digests=digests, digest_mode="registry-head" if args.resolve_digests else "offline")
        texts = {}
        if args.format in ("json", "both"):
            texts[REPORT_JSON] = dump_json(report)
        if args.format in ("markdown", "both"):
            texts[REPORT_MARKDOWN] = render_markdown(report)
        _write_atomically(output, texts)
    except BaseException:
        _remove_created(created)
        raise
    print(json.dumps({"report": sorted(texts), "summary": report["summary"]}, indent=2, sort_keys=True))
    return EXIT_RENDER_ERROR if report["renderErrors"] else 0


def _remove_created(created):
    for directory in reversed(created):  # only directories this run created, innermost first
        shutil.rmtree(directory, ignore_errors=True)


def _write_atomically(output, texts):
    staged = []
    try:
        for name, text in texts.items():
            temporary = output / f".{name}.tmp"
            temporary.write_text(text, encoding="utf-8", newline="\n")
            staged.append((temporary, output / name))
        for temporary, final in staged:
            os.replace(temporary, final)
    except OSError as err:
        for temporary, _ in staged:
            temporary.unlink(missing_ok=True)
        raise InputError(f"cannot write report to {output.name}: {err.strerror or type(err).__name__}") from None


def main(argv=None, root=ROOT):
    argv = sys.argv[1:] if argv is None else list(argv)
    if not argv:
        return discovery(root)
    args = parser().parse_args(argv)
    try:
        return compare(args, root)
    except InputError as err:
        print(f"error: {err}", file=sys.stderr)
        return EXIT_INPUT_ERROR
    except Exception as err:  # backstop: input with an unexpected shape must still be a refusal, not a traceback
        print(f"error: could not process the inputs ({type(err).__name__}: {' '.join(str(err).split())[:200]})",
              file=sys.stderr)
        return EXIT_INPUT_ERROR


if __name__ == "__main__":
    sys.exit(main())
