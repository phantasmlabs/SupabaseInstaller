"""Build a private, reusable K3s agent bundle from the pinned full release."""
from argparse import Namespace
import fcntl
import hashlib
import io
import json
import os
from pathlib import Path, PurePosixPath
import stat
import tarfile
import tempfile

import bundle
from bundle import require
import workloads

TAGS = frozenset((workloads.REST_IMAGE, workloads.FUNCTIONS_IMAGE))


def images(role):
    import elastic_pg, v3_pool, v3_metrics
    database = frozenset((elastic_pg.IMAGE, v3_pool.IMAGE, v3_metrics.IMAGE))
    return {"worker": TAGS, "standby": database, "mixed": database | TAGS,
            "witness": frozenset()}[role]


def select(role, tags):
    # Strict allowlist for both legacy and standard archives. Do not include
    # unrelated application or monitoring layers on a witness.
    reviewed={tag for pair in workloads.APP_PAIRS.values() for tag in pair} & tags if role in ("mixed","worker") else set()
    if role=="mixed" and "haproxy:3.0" not in tags:
        import elastic_services
        apps = {elastic_services.SOCIAL_AUTH, *elastic_services.IMAGES.values()}
        return images(role) | (apps & tags) | reviewed
    if role not in ("mixed", "witness") or "haproxy:3.0" not in tags:
        return images(role) | reviewed
    import standard_images
    import metrics
    optional = dict(entryVIP=True, entryHaVip=True, cachePublicTable=True)
    upgrades = (standard_images.SERVICE_BUILDS | {metrics.ENVOY}) & tags if role == "mixed" else frozenset()
    return upgrades | reviewed | standard_images.required_images({}, role) | (
        standard_images.entry_images(optional, role) & tags)


def _filter(source, output, expected, wanted):
    # Docker save can also contain an OCI index with *all* upstream images.
    # Preserve only the selected platform manifests in a standard mixed bundle.
    with bundle.regular(source) as stream, tarfile.open(fileobj=stream, mode="r:") as src:
        before = os.fstat(stream.fileno())
        members = {str(PurePosixPath(m.name)):m for m in src if m.isfile()}
        with src.extractfile(members["manifest.json"]) as document:
            images = json.load(document)
        selected, files, found = [], set(), set()
        for image in images:
            tags = {tag.removeprefix("docker.io/") for tag in image["RepoTags"]} & wanted
            if tags:
                require(found.isdisjoint(tags), "ambiguous worker image")
                found.update(tags)
                selected.append(dict(image, RepoTags=sorted(tags)))
                files.update([image["Config"], *image["Layers"]])
        require(found == wanted and "manifest.json" not in files, "missing worker images")
        descriptors = []
        if TAGS <= wanted and ("haproxy:3.0" in wanted or wanted-TAGS) and "oci-layout" in members:
            require(members["index.json"].size <= bundle.LIMIT,"oversized image index")
            with src.extractfile(members["index.json"]) as stream_index:
                index = json.load(stream_index)
            selected_names = set()
            for ref in index["manifests"]:
                name = ref["annotations"]["io.containerd.image.name"].removeprefix("docker.io/").removeprefix("library/")
                if name not in wanted:
                    continue
                require(name not in selected_names and ref["digest"].startswith("sha256:") and
                        bundle.DIGEST.fullmatch(ref["digest"][7:]),"invalid platform descriptor")
                selected_names.add(name)
                blob = "blobs/sha256/"+ref["digest"][7:]
                require(members[blob].size<=bundle.LIMIT,"oversized image manifest")
                with src.extractfile(members[blob]) as f:
                    raw = f.read()
                require(hashlib.sha256(raw).hexdigest()==ref["digest"][7:],"image manifest changed")
                manifest = json.loads(raw)
                item, = (i for i in selected if name in i["RepoTags"])
                require(["blobs/"+d["digest"].replace(":","/") for d in [manifest["config"],*manifest["layers"]]]
                        == [item["Config"],*item["Layers"]],"worker manifest mismatch")
                files.add(blob)
                descriptors.append(ref)
            require(selected_names==wanted,"missing worker platform manifest")
        with tarfile.open(output, "x:") as dest:
            if descriptors:
                for filename,data in (("index.json",dict(schemaVersion=2,manifests=descriptors)),
                                      ("oci-layout",dict(imageLayoutVersion="1.0.0"))):
                    raw = bundle.encode(data)
                    entry = tarfile.TarInfo(filename)
                    entry.size = len(raw)
                    dest.addfile(entry,io.BytesIO(raw))
            for name in sorted(files):
                member = members[name]
                # Do not propagate PAX overrides, ownership or arbitrary metadata.
                entry = tarfile.TarInfo(name)
                entry.size = member.size
                with src.extractfile(member) as content:
                    dest.addfile(entry, content)
            raw = bundle.encode(selected)
            entry = tarfile.TarInfo("manifest.json")
            entry.size = len(raw)
            dest.addfile(entry, io.BytesIO(raw))
        after = os.fstat(stream.fileno())
        require(before.st_ctime_ns == after.st_ctime_ns and os.path.samestat(after, source.lstat())
                and bundle.transfer(source) == expected, "workload archive changed during filtering")


def _build(source, root, doc, wanted):
    dest = root / "offline"
    dest.mkdir(mode=0o700)
    files = doc["files"].copy()
    for name in bundle.assets(doc["arch"]):
        with (dest / name).open("xb") as target:
            require(bundle.transfer(source / name, target) == files[name], "K3s asset changed")
    if wanted:
        _filter(source / "workloads.tar", dest / "workloads.tar", files["workloads.tar"], wanted)
        files["workloads.tar"] = bundle.transfer(dest / "workloads.tar")
    else:
        files.pop("workloads.tar")
    raw = bundle.encode(dict(doc, files=files))
    (dest / bundle.MANIFEST).write_bytes(raw)
    (root / "digest").write_text(hashlib.sha256(raw).hexdigest(), encoding="ascii")


def _checked(root, doc, wanted):
    dest = root / "offline"
    require(not root.is_symlink(), "unexpected worker cache link")
    digest = bundle.small(root / "digest").decode("ascii")
    args = Namespace(bundle=dest, digest=digest, arch=doc["arch"])
    derived = bundle.manifest(args)
    require(derived["version"] == doc["version"] and
            all(derived["files"][k] == doc["files"][k] for k in bundle.assets(args.arch)),
            "worker runtime mismatch")
    bundle.verify(args)
    actual = bundle.check_workloads(dest / "workloads.tar", args.arch) if "workloads.tar" in derived["files"] else set()
    require(actual == wanted,
            "worker cache contains unexpected images")
    return dest, digest


def prepare(source: Path, digest: str, cache: Path, arch="amd64", role="worker"):
    """Return (offline directory, pinned digest). Cache must be service-private."""
    args = Namespace(bundle=source, digest=digest, arch=arch)
    doc = bundle.manifest(args)
    require("workloads.tar" in doc["files"], "missing workload archive")
    wanted = images(role)
    # Standard releases carry ingress images in the pinned workloads archive.
    # Legacy releases (including pause-only witnesses) keep their old layout.
    if role in ("mixed", "witness","worker"):
        wanted = select(role, {tag.removeprefix("docker.io/") for tag in
                               bundle.check_workloads(source / "workloads.tar", arch)})
    key = hashlib.sha256(bundle.encode([2, digest, sorted(wanted)])).hexdigest()
    cache.mkdir(mode=0o700, exist_ok=True)
    root = cache / key
    fd = os.open(cache, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        info = os.fstat(fd)
        require(info.st_uid == os.geteuid() and stat.S_IMODE(info.st_mode) == 0o700,
                "worker cache must be private")
        fcntl.flock(fd, fcntl.LOCK_EX)
        if root.exists():
            return _checked(root, doc, wanted)
        # Validate every Docker metadata path before selecting anything. The copy
        # pass verifies the pinned hashes of all assets, including excluded layers.
        if wanted and role not in ("mixed", "witness"):
            bundle.check_workloads(source / "workloads.tar", arch)
        with tempfile.TemporaryDirectory(dir=cache) as tmp:
            stage = Path(tmp)
            _build(source, stage, doc, wanted)
            _, derived = _checked(stage, doc, wanted)
            stage.rename(root)
            return root / "offline", derived
    finally:
        os.close(fd)
