#!/usr/bin/env python3
"""Build or verify an offline K3s bundle without network access or executing its contents."""
import argparse
from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import platform
import re
import shutil
import stat
import subprocess
import sys
import tarfile

ARCHES = {"amd64": ("k3s", 62), "arm64": ("k3s-arm64", 183)}
VERSION = re.compile(r"v1\.[0-9]{1,3}\.[0-9]{1,3}\+k3s[0-9]{1,3}")
DIGEST = re.compile(r"[0-9a-f]{64}")
MANIFEST = "manifest.json"
LIMIT = 1024 * 1024


def require(condition, message):
    if not condition:
        raise ValueError(message)


@contextmanager
def regular(path):
    # Never follow a payload symlink or block on a FIFO.
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as stream:
        info = os.fstat(fd)
        require(stat.S_ISREG(info.st_mode) and info.st_nlink == 1 and info.st_size > 0,
                f"expected non-empty private regular file: {path.name}")
        yield stream


def small(path):
    with regular(path) as stream:
        data = stream.read(LIMIT + 1)
    require(len(data) <= LIMIT, f"file too large: {path.name}")
    return data


def transfer(source, target=None):
    digest = hashlib.sha256()
    with regular(source) as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(chunk)
            if target is not None:
                target.write(chunk)
    return digest.hexdigest()


def assets(arch):
    return {"k3s", "install.sh", f"k3s-airgap-images-{arch}.tar.zst"}


def check_formats(directory, arch):
    with regular(directory / "k3s") as binary:
        header = binary.read(20)
        require(len(header) == 20 and header[:6] == b"\x7fELF\x02\x01"
                and int.from_bytes(header[18:20], "little") == ARCHES[arch][1],
                "K3s binary architecture mismatch")
    with regular(directory / f"k3s-airgap-images-{arch}.tar.zst") as images:
        require(images.read(4) == b"\x28\xb5\x2f\xfd", "expected Zstandard image archive")


def check_workloads(path, arch):
    # Inspect only Docker save metadata. Never extract layers onto the host.
    with regular(path) as stream, tarfile.open(fileobj=stream, mode="r:") as archive:
        files = {}
        for item in archive:
            name = PurePosixPath(item.name)
            require(not name.is_absolute() and ".." not in name.parts
                    and (item.isfile() or item.isdir()), "unsafe image archive entry")
            if item.isfile():
                require(str(name) not in files, "duplicate image archive member")
                files[str(name)] = item

        def metadata(name):
            require(isinstance(name, str) and name in files and files[name].size <= LIMIT,
                    "missing or oversized Docker metadata")
            with archive.extractfile(files[name]) as content:
                return json.load(content)

        images = metadata("manifest.json")
        require(isinstance(images, list) and images, "expected Docker save manifest")
        for image in images:
            require(isinstance(image, dict) and isinstance(image.get("RepoTags"), list)
                    and image["RepoTags"] and all(isinstance(t, str) and t for t in image["RepoTags"]),
                    "save workload images by tag")
            config = metadata(image.get("Config"))
            require(isinstance(config, dict) and config.get("os") == "linux"
                    and config.get("architecture") == arch, "workload architecture mismatch")
            layers = image.get("Layers")
            require(isinstance(layers, list)
                    and all(isinstance(layer, str) and layer in files for layer in layers),
                    "missing workload layer")
        return {tag for image in images for tag in image["RepoTags"]}


def official_checksums(args):
    raw = small(args.source / f"sha256sum-{args.arch}.txt")
    if args.checksums_sha256 is not None:
        require(hashlib.sha256(raw).hexdigest() == args.checksums_sha256, "checksum list digest mismatch")
    hashes = {}
    for line in raw.decode("ascii").splitlines():
        match = re.fullmatch(r"([0-9a-f]{64})\s+\*?(?:\./)?([^/\s]+)", line)
        if match:
            digest, name = match.groups()
            require(name not in hashes, f"duplicate checksum for {name}")
            hashes[name] = digest
    return hashes


def encode(manifest):
    return (json.dumps(manifest, sort_keys=True, separators=(",", ":")) + "\n").encode()


def pack(args):
    require(VERSION.fullmatch(args.version), "expected an exact release tag like v1.33.3+k3s1")
    require(not args.source.is_symlink(), "source directory cannot be a symlink")
    hashes = official_checksums(args)
    inputs = {}
    for name in assets(args.arch):
        source = ARCHES[args.arch][0] if name == "k3s" else name
        expected = args.installer_sha256 if name == "install.sh" else hashes.get(source)
        require(expected and DIGEST.fullmatch(expected), f"missing or invalid checksum for {source}")
        inputs[name] = args.source / source, expected
    if args.workloads:
        inputs["workloads.tar"] = args.workloads, None
    args.bundle.mkdir(mode=0o700)
    try:
        files = {}
        for name, (source, expected) in sorted(inputs.items()):
            with (args.bundle / name).open("xb") as output:
                digest = transfer(source, output)
            require(expected is None or digest == expected, f"digest mismatch for {source.name}")
            files[name] = digest
        check_formats(args.bundle, args.arch)
        if args.workloads:
            check_workloads(args.bundle / "workloads.tar", args.arch)
        raw = encode({"schema": 1, "arch": args.arch, "version": args.version, "files": files})
        with (args.bundle / MANIFEST).open("xb") as out:
            out.write(raw)
        return hashlib.sha256(raw).hexdigest()
    except BaseException:
        shutil.rmtree(args.bundle)
        raise


def manifest(args):
    arch = args.arch or {"x86_64": "amd64", "aarch64": "arm64"}.get(platform.machine(), platform.machine())
    require(arch in ARCHES, "unsupported target architecture")
    require(not args.bundle.is_symlink(), "bundle directory cannot be a symlink")
    raw = small(args.bundle / MANIFEST)
    require(hashlib.sha256(raw).hexdigest() == args.digest, "manifest digest mismatch")
    doc = json.loads(raw)
    require(isinstance(doc, dict) and set(doc) == {"schema", "version", "arch", "files"}
            and raw == encode(doc) and type(doc["schema"]) is int and doc["schema"] == 1
            and isinstance(doc["version"], str) and VERSION.fullmatch(doc["version"]),
            "invalid K3s manifest")
    require(doc["arch"] == arch, "bundle architecture mismatch")
    files = doc["files"]
    allowed = assets(arch)
    require(isinstance(files, dict) and set(files) in (allowed, allowed | {"workloads.tar"})
            and set(os.listdir(args.bundle)) == set(files) | {MANIFEST}, "unexpected bundle contents")
    require(all(isinstance(value, str) and DIGEST.fullmatch(value) for value in files.values()),
            "invalid payload digest")
    return doc


def verify(args):
    doc = manifest(args)
    arch, files = doc["arch"], doc["files"]
    for name, digest in files.items():
        require(transfer(args.bundle / name) == digest, f"digest mismatch for {name}")
    check_formats(args.bundle, arch)
    if "workloads.tar" in files:
        check_workloads(args.bundle / "workloads.tar", arch)
    return doc["version"]


def snapshot(args):
    # Validate the pinned allowlist before reading any payload. Hash the
    # private copy that will actually be executed, never trust source metadata.
    doc = manifest(args)
    dest = args.snapshot
    dest.mkdir(mode=0o700)
    try:
        sources = [args.bundle / name for name in doc["files"]]
        for path in sources:
            with regular(path):
                pass
        # Use native sparse/reflink support where available. A swapped symlink
        # is copied as a link and rejected by verify() before any execution.
        subprocess.run(["/bin/cp", "-P", *[str(p.absolute()) for p in sources], str(dest.absolute())],
                       check=True)
        with (dest / MANIFEST).open("xb") as out:
            out.write(encode(doc))
        return verify(argparse.Namespace(bundle=dest, arch=args.arch, digest=args.digest))
    except BaseException:
        shutil.rmtree(dest)
        raise


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    sub = parser.add_subparsers(required=True)
    build = sub.add_parser("pack", allow_abbrev=False)
    build.set_defaults(run=pack)
    build.add_argument("--source", type=Path, required=True, help="trusted release assets and install.sh")
    build.add_argument("--version", required=True, help="release tag of the supplied assets")
    build.add_argument("--arch", required=True, choices=ARCHES)
    build.add_argument("--installer-sha256", required=True)
    build.add_argument("--checksums-sha256", help="independently pinned official checksum list digest")
    build.add_argument("--workloads", type=Path, help="uncompressed docker image save file")
    check = sub.add_parser("verify", allow_abbrev=False)
    check.set_defaults(run=verify)
    check.add_argument("--snapshot", type=Path, help="create and verify a new private bootstrap copy")
    check.add_argument("--digest", required=True, help="trusted SHA-256 from pack")
    check.add_argument("--arch", choices=ARCHES, help="defaults to local CPU")
    for command in (build, check):
        command.add_argument("--bundle", required=True, type=Path)
    args = parser.parse_args()
    try:
        print(snapshot(args) if getattr(args, "snapshot", None) else args.run(args))
    except (OSError, ValueError, tarfile.TarError, RecursionError, subprocess.CalledProcessError) as exc:
        sys.exit(f"K3s bundle: {exc}")


if __name__ == "__main__":
    main()
