"""Fixed, public inputs for an offline, disposable arm64 HA lab."""

import base64
import functools
import hashlib
import io
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import tarfile
import zipfile

HERE = Path(__file__).resolve().parent
DB = "public.ecr.aws/supabase/postgres:17.6.1.156"
ENVOY = "envoyproxy/envoy:v1.39.6"
REST = "postgrest/postgrest:v14.18"
AUTH = "supabase/gotrue:v2.199.0"
AUTH_ID = "sha256:85c8323c05854ba911a8b2968c513e7e1b4cf7ebf75a30124ae923e7127cf01f"

IMAGES = {
    DB: "sha256:ca7871b587ca2c401ac0f325df6249c9aa0d25647ded34631158efc51176767f",
    ENVOY: "sha256:1fde8efee875e4e4f6a39a90fe49d9338e1caacce5762034ef9fb4bbb9ad6aed",
    REST: "sha256:c7cd7e265a85b05248abf53f4473fcec7e327c282d0bd0cf60f1551996d09fcf",
}
INIT = {
    "roles.sql": "init-scripts/99-roles.sql",
    "privileges.sql": "migrations/99-privileges.sql",
    "realtime.sql": "migrations/99-realtime.sql",
    "webhooks.sql": "init-scripts/98-webhooks.sql",
    "jwt.sql": "init-scripts/99-jwt.sql",
    "_supabase.sql": "migrations/97-_supabase.sql",
    "logs.sql": "migrations/99-logs.sql",
    "pooler.sql": "migrations/99-pooler.sql",
}
NODES = ("pg-a", "pg-b", "pg-c")
DCS = ("dcs-a", "dcs-b", "dcs-c")
WRITERS = ("writer-a", "writer-b")
URL = re.compile(r"https://(?:dl-cdn\.alpinelinux\.org/alpine/v3\.23/(?:main|community)/aarch64/[a-zA-Z0-9_.+-]+\.apk|files\.pythonhosted\.org/packages/[a-f0-9/]+/[a-zA-Z0-9_.+-]+)")
LABEL = "io.supabase-installer.ha-test"
VOLUME_OWNER = LABEL + ".owner"


class Failure(RuntimeError):
    """Only fixed messages and public identifiers may be reported."""


def dependencies(cache, fetch=False):
    """Read the pinned bytes once. Never run package setup scripts on the host."""
    if fetch:
        cache.mkdir(parents=True, exist_ok=True, mode=0o700)
    packages = {}
    for dep in json.loads((HERE / "deps-aarch64.json").read_text()):
        url, size = dep["url"], dep["bytes"]
        if not URL.fullmatch(url) or not (0 < size < 12 << 20):
            raise Failure("invalid dependency lock")
        name = url.rsplit("/", 1)[-1]
        path = cache / name
        if not path.exists() and fetch:
            data = subprocess.run(["curl", "-q", "--proto", "=https", "-fsS", "--retry", "2",
                                   "--connect-timeout", "10", "--max-time", "90",
                                   "--max-filesize", str(size), url], check=True, stdout=subprocess.PIPE).stdout
        elif path.is_file() and not path.is_symlink() and path.stat().st_size == size:
            data = path.read_bytes()
        else:
            raise Failure("missing or invalid lab package: " + name)
        if len(data) != size or hashlib.sha256(data).hexdigest() != dep["sha256"]:
            raise Failure("lab dependency digest mismatch: " + name)
        if fetch and not path.exists():
            with path.open("xb") as f:
                f.write(data)
        packages[name] = data
    return packages


def inputs(packages):
    """Only copy the etcd3 client modules. No setup.py, pip or executable downloads in containers."""
    postgres, etcd = {}, {}
    for name, data in packages.items():
        if name.endswith(".apk"):
            dest = etcd if name.startswith("etcd-") else postgres
            dest["tmp/ha/" + name] = data
        elif name.startswith("patroni-"):
            with zipfile.ZipFile(io.BytesIO(data)) as wheel:
                for path in wheel.namelist():
                    if path.startswith("patroni/") and path.endswith((".py", ".yml")):
                        postgres["opt/lab/" + path] = wheel.read(path)
        elif name.startswith("python-etcd-"):
            with tarfile.open(fileobj=io.BytesIO(data)) as archive:
                for item in archive:
                    if item.isfile() and re.fullmatch(r"python-etcd-[0-9.]+/src/etcd/\w+\.py", item.name):
                        postgres["opt/lab/etcd/" + item.name.split("/")[-1]] = archive.extractfile(item).read()
    required = ["opt/lab/patroni/__main__.py", "opt/lab/etcd/__init__.py",
                "opt/lab/patroni/postgresql/available_parameters/0_postgres.yml"]
    if not etcd or any(key not in postgres for key in required):
        raise Failure("missing lab modules")
    return postgres, etcd


@functools.lru_cache(maxsize=1)
def official_assets():
    # Use the same verified bytes for SQL and pooler throughout a lab run.
    return json.loads(subprocess.check_output(
        ["go", "run", "./apps/provisioner/cmd/official-template", "-assets"], cwd=HERE.parents[1]))


def seed_files():
    sql = official_assets()["sql"]
    return {"docker-entrypoint-initdb.d/" + target: base64.b64decode(sql[source], validate=True)
            for source, target in INIT.items()}


def archive(files):
    out = io.BytesIO()
    with tarfile.open(fileobj=out, mode="w") as stream:
        for path, data in files.items():
            if not re.fullmatch(r"[a-zA-Z0-9._+/-]+", path) or set(path.split("/")) & {"", ".", ".."}:
                raise Failure("invalid lab input path")
            entry = tarfile.TarInfo(path)
            entry.size = len(data)
            entry.mode = 0o600 if path.endswith(("patroni.json", ".key")) else 0o644
            stream.addfile(entry, io.BytesIO(data))
    return out.getvalue()


def check_local_engine():
    endpoint = os.getenv("DOCKER_HOST")
    if not endpoint or os.getenv("DOCKER_CONTEXT"):
        endpoint = subprocess.check_output(
            ["docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}"],
            text=True, timeout=10, stderr=subprocess.DEVNULL).strip()
    if not endpoint.startswith("unix:///"):
        raise Failure("only a local Unix Docker socket is supported")


class Docker:
    """Every mutation targets a newly allocated container ID or a verified, owned object."""
    def __init__(self, run_id, extra_images=None):
        if not isinstance(run_id, str) or not re.fullmatch(r"sbi-ha-(?:[a-f0-9]{24}|[a-f0-9]{32})", run_id):
            raise Failure("invalid lab identity")
        self.name = run_id
        self.images = {**(extra_images or {}), **IMAGES}
        self.net = None
        self.containers = {}
        self.volumes = []
        self.label = LABEL + "=" + run_id
        # Docker volume create may return a pre-existing volume. A retried
        # reservation has the same scope but must never adopt a previous disk.
        self.volume_owner = secrets.token_hex(16)

    def command(self, *args, timeout=35, payload=None, env=None, optional=False):
        cmd = ["docker", *args]
        try:
            p = subprocess.run(cmd, input=payload, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                               env={**os.environ, **(env or {})}, timeout=timeout)
        except subprocess.TimeoutExpired:
            if optional:
                return None
            raise Failure("Docker timeout during " + args[0]) from None
        if p.returncode:
            if optional:
                return None
            raise Failure("Docker rejected " + " ".join(args[:2]))
        return p.stdout.decode("utf-8", "replace").strip()

    def verify(self):
        check_local_engine()
        for ref, digest in self.images.items():
            actual = self.command("image", "inspect", "--format", "{{.Id}} {{.Architecture}}", ref)
            if actual != digest + " arm64":
                raise Failure("the cached arm64 digest must match " + ref)

    def network(self):
        self.net = self.command("network", "create", "--internal", "--label", self.label, self.name)
        if not re.fullmatch("[0-9a-f]{64}", self.net):
            raise Failure("invalid network ID")
        if self.command("network", "inspect", "--format", '{{.Internal}} {{index .Labels "' + LABEL + '"}}', self.net) != "true " + self.name:
            raise Failure("network ownership mismatch")

    def volume(self, role):
        if not re.fullmatch("[a-z0-9-]+", role):
            raise Failure("invalid volume role")
        name = self.name + "-" + role
        if name in self.volumes or self.command("volume", "inspect", name, optional=True) is not None:
            raise Failure("refuse to reuse a volume")
        created = self.command("volume", "create", "--label", self.label,
                               "--label", VOLUME_OWNER + "=" + self.volume_owner, name)
        if created != name or not self.owned_volume(name):
            raise Failure("volume ownership mismatch")
        self.volumes.append(name)
        return name

    def owned_volume(self, name):
        labels = '{{index .Labels "' + LABEL + '"}} {{index .Labels "' + VOLUME_OWNER + '"}}'
        return name.startswith(self.name + "-") and self.command(
            "volume", "inspect", "--format", labels, name, optional=True) == self.name + " " + self.volume_owner

    def create(self, role, script, files=None, mounts=(), env=None, image=DB, memory=384, offline=False, entry="/bin/sh",
               aliases=()):
        if role in self.containers or not re.fullmatch("[a-z0-9-]+", role):
            raise Failure("duplicate or invalid container")
        args = ["create", "--pull=never", "--restart=no", "--name", self.name + "-" + role, "--label", self.label,
                "--memory", str(memory) + "m", "--pids-limit=192", "--log-opt", "max-size=2m", "--log-opt", "max-file=2"]
        # These roles use the PostgreSQL base image for its utilities only.
        # The lab checks each etcd endpoint directly, not with pg_isready.
        if image == DB and role in (*DCS, "probe"):
            args += ["--no-healthcheck"]
        if offline:
            args += ["--network", "none"]
        elif self.net:
            args += ["--network", self.net, "--network-alias", role]
        else:
            raise Failure("missing private network")
        for alias in aliases:
            if offline or not re.fullmatch("[a-z0-9-]+", alias):
                raise Failure("invalid private service alias")
            args += ["--network-alias", alias]
        for volume, path, readonly in mounts:
            if volume not in self.volumes or not self.owned_volume(volume):
                raise Failure("unowned volume")
            args += ["--mount", "type=volume,src=" + volume + ",dst=" + path + (",readonly" if readonly else "")]
        for key in env or {}:
            args += ["--env", key]
        args += ["--entrypoint", entry, self.images[image]]
        args += ["-ec", script] if entry == "/bin/sh" else script
        ident = self.command(*args, env=env)
        if not re.fullmatch("[0-9a-f]{64}", ident):
            raise Failure("invalid container ID")
        self.containers[role] = ident
        if files:
            self.command("cp", "-", ident + ":/", payload=archive(files))
        self.act("start", role)
        return ident

    def act(self, action, *roles):
        if action not in {"start", "stop", "kill", "pause", "unpause"}:
            raise Failure("unrecognized action")
        return self.command(action, *(self.containers[role] for role in roles), timeout=55)

    def state(self, role):
        return self.command("inspect", "--format", "{{.State.Status}}", self.containers[role])

    def run(self, role, *argv, **kwargs):
        try:
            return self.command("exec", "-i", self.containers[role], *argv, **kwargs)
        except Failure as err:
            raise Failure("command failed inside " + role + ": " + str(err)) from None

    def isolate(self, role):
        """Detach only one of this run's database members or its DCS link from its sole private network."""
        if role not in (*NODES, "dcs-link-a") or role not in self.containers or not self.net:
            raise Failure("invalid partition target")
        ident = self.containers[role]
        if self.command("network", "inspect", "--format", '{{.Internal}} {{index .Labels "' + LABEL + '"}}',
                        self.net) != "true " + self.name:
            raise Failure("partition network ownership mismatch")
        networks = "{{range .NetworkSettings.Networks}}{{.NetworkID}}{{end}}"
        if self.command("inspect", "--format", networks, ident) != self.net:
            raise Failure("partition requires exactly the lab network")
        self.command("network", "disconnect", self.net, ident)
        if self.command("inspect", "--format", networks, ident) != "":
            raise Failure("failed to disconnect the test database")

    def discard(self, role):
        self.command("container", "rm", "-f", "-v", self.containers[role])
        del self.containers[role]

    def cleanup(self):
        # Join only IDs returned by docker create in this process. No name
        # matching, project discovery, pruning or host-path deletion.
        errors = []
        if self.containers:
            if self.command("container", "rm", "-f", "-v", *self.containers.values(), timeout=90, optional=True) is None:
                errors.append("containers")
        for volume in self.volumes:
            if not self.owned_volume(volume) or self.command("volume", "rm", volume, optional=True) is None:
                errors.append("volume")
        if self.net:
            if not re.fullmatch("[0-9a-f]{64}", self.net) or self.command("network", "rm", self.net, optional=True) is None:
                errors.append("network")
        if errors:
            raise Failure("inspect remaining test resources for " + self.name + ": " + ", ".join(errors))
