"""Size a verified SSH worker bundle on the controller; only stat filesystems remotely."""
import ctypes as C
import gzip
import json
import os
from pathlib import Path
import tarfile

MiB = 1 << 20
GiB = 1 << 30
OPT = "/opt"
STATE = "/var/lib/supabase-manager-k3s"
DATA = "/var/lib/rancher/k3s"
BIN = "/usr/local/bin"
PATHS = (OPT, STATE, DATA, BIN)
ZSTD = b"\x28\xb5\x2f\xfd"
CHUNK = 256 * 1024
LIMIT = 64 * GiB

# Paths may be created during installation. Probe the nearest existing parent
# and return no mount names or arbitrary text from the remote host.
_PROBE = """python3 -IB - <<'SPACE'
import os,json
result = {}
for path in %r:
    p=path
    while not os.path.exists(p):
        p=os.path.dirname(p)
    v=os.statvfs(p)
    result[path]=[os.stat(p).st_dev, 0 if v.f_flag & os.ST_RDONLY else v.f_bavail*v.f_frsize]
print(json.dumps(result))
SPACE
"""
PROBE = _PROBE % (PATHS,)


class SpaceError(ValueError):
    pass


class _Buffer(C.Structure):
    _fields_ = [("ptr", C.c_void_p), ("size", C.c_size_t), ("pos", C.c_size_t)]


def _zstd(source):
    """Stream via Ubuntu's libzstd; do not trust frame sizes or extract on disk."""
    for name in ("libzstd.so.1", "libzstd.dylib", "/opt/homebrew/lib/libzstd.dylib"):
        try:
            lib = C.CDLL(name)
            break
        except OSError:
            continue
    else:
        raise SpaceError("Install libzstd on the Manager host to size worker images.")
    lib.ZSTD_createDStream.restype = C.c_void_p
    ctx = C.c_void_p(lib.ZSTD_createDStream())
    if not ctx:
        raise SpaceError("Cannot allocate a worker image sizing buffer.")
    try:
        lib.ZSTD_decompressStream.restype = C.c_size_t
        output = C.create_string_buffer(CHUNK)
        remaining = lib.ZSTD_initDStream(ctx)
        while True:
            block = source.read(CHUNK)
            if not block:
                if remaining:
                    raise SpaceError("Worker image is truncated. Verify the offline bundle.")
                return
            inp = _Buffer(C.cast(C.c_char_p(block), C.c_void_p), len(block), 0)
            while inp.pos < inp.size:
                out = _Buffer(C.addressof(output), CHUNK, 0)
                remaining = lib.ZSTD_decompressStream(ctx, C.byref(out), C.byref(inp))
                if lib.ZSTD_isError(C.c_size_t(remaining)):
                    raise SpaceError("Invalid worker image. Verify the offline bundle.")
                if out.pos:
                    yield output.raw[:out.pos]
    finally:
        lib.ZSTD_freeDStream(ctx)


class _Reader:
    def __init__(self, chunks):
        self.chunks = chunks
        self.buf = bytearray()
        self.size = 0

    def read(self, n):
        while len(self.buf) < n:
            block = next(self.chunks, None)
            if block is None:
                break
            self.size += len(block)
            if self.size > LIMIT:
                raise SpaceError("Worker image exceeds the sizing limit.")
            self.buf.extend(block)
        result = bytes(self.buf[:n])
        del self.buf[:n]
        return result


def _layers(path, zstd):
    """Count stored blobs plus expanded snapshots once per physical tar member."""
    content = expanded = 0
    with path.open("rb") as source:
        stream = _Reader(_zstd(source)) if zstd else source
        with tarfile.open(fileobj=stream, mode="r|", bufsize=CHUNK) as tar:
            for member in tar:
                if not member.isfile():
                    continue
                content += member.size
                with tar.extractfile(member) as file:
                    header = file.peek(4)[:4]
                    if header.startswith(b"\x1f\x8b"):
                        reader = gzip.GzipFile(fileobj=file)
                    elif header == ZSTD:
                        reader = _Reader(_zstd(file))
                    else:
                        reader = None
                    if reader:
                        while True:
                            block = reader.read(CHUNK)
                            if not block:
                                break
                            expanded += len(block)
                            if expanded > LIMIT:
                                raise SpaceError("Worker layers exceed the sizing limit.")
                    else:
                        expanded += member.size
                if max(content, expanded) > LIMIT:
                    raise SpaceError("Worker layers exceed the sizing limit.")
        if zstd:
            while stream.read(CHUNK):
                pass
    if not content:
        raise SpaceError("No worker image layers found.")
    return content, expanded


def measure(directory, payload_bytes=None, *, database_bytes=0):
    """Budget the actual staging sequence, before cleanup, in bytes."""
    directory = Path(directory)
    doc = json.loads((directory/"manifest.json").read_text())
    core = directory/("k3s-airgap-images-" + doc["arch"] + ".tar.zst")
    apps = directory/"workloads.tar" if (directory/"workloads.tar").exists() else None
    binary = (directory/"k3s").stat().st_size
    archives = core.stat().st_size + (apps.stat().st_size if apps else 0)
    offline = archives + binary + (directory/"install.sh").stat().st_size + (directory/"manifest.json").stat().st_size
    payload = payload_bytes if payload_bytes is not None else offline + 8 * MiB
    if type(payload) is not int or payload < offline:
        raise SpaceError("Incomplete SSH worker payload.")
    try:
        layers = [_layers(core, True)]
        if apps:
            layers.append(_layers(apps, False))
    except (EOFError, OSError, tarfile.TarError) as exc:
        raise SpaceError("Cannot size offline image layers. Check the worker bundle.") from exc
    content, expanded = map(sum, zip(*layers))
    # Runtime estimate includes embedded K3s tools, snapshot metadata,
    # writable layers and startup logs. It is not a measured on-disk minimum.
    runtime = 4 * binary + content + expanded + (content + expanded + 9) // 10 + 256 * MiB
    extra = {}
    if database_bytes:
        # Account for a full base backup plus WAL and growth on the database mount.
        extra["/var/lib/sbi/elastic-pg"] = 2 * database_bytes + 2 * GiB
    return {
        "payloadBytes": payload, "contentBytes": content, "expandedBytes": expanded,
        "phases": {
            "transfer": {OPT: 2 * payload},
            "bootstrap": {OPT: payload, STATE: offline, BIN: binary},
            "import": {**extra, OPT: payload, STATE: offline - archives, DATA: archives + runtime, BIN: binary},
        },
    }


def probe(run, measurement):
    try:
        paths = tuple(dict.fromkeys((*PATHS, *(p for row in measurement["phases"].values() for p in row))))
        mounts = json.loads(run(_PROBE % (paths,)))
        if not isinstance(mounts, dict) or set(mounts) != set(paths):
            raise ValueError()
        groups = {}
        for path in paths:
            dev, free = mounts[path]
            if any(type(n) is not int or n < 0 or n > 2**64 for n in (dev, free)):
                raise ValueError()
            group = groups.setdefault(dev, dict(paths=[], availableBytes=free))
            group["paths"].append(path)
            group["availableBytes"] = min(group["availableBytes"], free)
    except (ValueError, KeyError, TypeError, OSError) as exc:
        raise SpaceError("Cannot check worker disk space. Verify access to /opt and /var/lib.") from exc

    warnings = []
    phases = measurement["phases"]
    for group in groups.values():
        peak, phase = max((sum(used.get(path, 0) for path in group["paths"]), name)
                          for name, used in phases.items())
        # Keep a small free-space floor even on a separate binary mount.
        floor = 512 * MiB if DATA in group["paths"] else 64 * MiB
        required = peak + floor
        group.update(peakBytes=peak, requiredBytes=required, phase=phase)
        free = group["availableBytes"]
        root = os.path.commonpath(group["paths"])
        if free < required:
            raise SpaceError(f"Worker {root} needs {(required + MiB - 1)//MiB} MiB free for {phase}; "
                             f"{free//MiB} MiB available. Free {(required - free + MiB - 1)//MiB} MiB and retry.")
        if free - required < max(floor, peak // 4):
            warnings.append(root)
    return dict(peakBytes=max(sum(row.values()) for row in phases.values()),
                warning=("Low worker disk headroom on " + ", ".join(warnings) + ". Monitor image and log growth."
                         if warnings else ""), filesystems=list(groups.values()))


def check(run, directory, payload_bytes=None):
    return probe(run, measure(directory, payload_bytes))
