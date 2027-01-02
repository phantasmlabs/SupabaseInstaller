"""Build a Manager-only upgrade kit from a clean commit and verified offline inputs."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

sys.path.insert(0, str(Path(__file__).resolve().parent))
import full
from full import ROOT, installer
import runtime_catalog
import standard_envoy
import supabase_sql


def revision():
    commit = subprocess.check_output(["git", "rev-parse", "--verify", "HEAD"], cwd=ROOT, text=True).strip()
    subprocess.run(["git", "diff", "--exit-code", "--quiet", commit, "--"], cwd=ROOT, check=True)
    return commit


def unpack_source(commit, target):
    target.mkdir()
    # Only committed source enters either binary. Never copy a local .env,
    # embedded website from another release, runtime directory or operator state.
    with subprocess.Popen(["git", "archive", commit, "apps", "internal", "scripts", "deploy",
            "go.mod", "go.sum", "package.json", "package-lock.json", "docs/operations"],
            cwd=ROOT, stdout=subprocess.PIPE) as archive:
        subprocess.run(["tar", "--no-same-owner", "-xf", "-"], cwd=target, stdin=archive.stdout, check=True)
        if archive.wait():
            raise ValueError("Could not read release source")
    deps = next((p / "node_modules" for p in (ROOT, *ROOT.parents) if (p / "node_modules/.bin/vite").is_file()), None)
    if not deps:
        raise ValueError("Install locked web dependencies before the offline build")
    (target / "node_modules").symlink_to(deps, target_is_directory=True)


def inputs(source):
    manifest, digest = runtime_catalog.catalog()
    sql = json.loads((supabase_sql.DIRECTORY / supabase_sql.MANIFEST).read_bytes())
    if sql["ref"] != manifest["selected"] or sql["sha256"] != manifest["releases"][sql["ref"]]["sha256"]:
        raise ValueError("Expected the selected official SQL release")
    standard_envoy.official()
    payload = set(supabase_sql.sources()) | {standard_envoy.BASE}
    files = {}
    for name, original in installer.release_files().items():
        if original.resolve(strict=True) != original or not original.is_file():
            raise ValueError("Unsafe release input")
        # The settings module is renamed in the archive, not in the Git tree.
        path = source / (original.relative_to(ROOT) if original == installer.SHARED_FIELDS else name)
        if original in payload:
            path.parent.mkdir(exist_ok=True, parents=True)
            with path.open("xb") as out:
                out.write(original.read_bytes())
        elif original.read_bytes() != path.read_bytes():
            raise ValueError("Input differs from commit: " + name)
        files[name] = path
    # Check the actual bytes that will ship, including dynamically loaded
    # worker modules and the reviewed official Envoy and SQL payloads.
    subprocess.run([sys.executable, "-IB", "-c", """
import sys
sys.path.insert(0, "scripts/k3s")
import standard_envoy, supabase_sql
import envoy_release, project_runtime, runtime_topology, runtime_baseline
standard_envoy.official()
supabase_sql.read()
"""], cwd=source, check=True)
    for module in ("host", "upgrade", "units", "layout", "compose", "source", "recovery", "history", "standard", "preserve","worker","control","trust","fleet","fleet_peer"):
        name = "scripts/k3s/installer_"+module+".py"
        files[name] = source/name
    for module in ("worker_guard","worker_inventory","worker_ledger","worker_legacy_receipts","worker_change","worker_services","worker_realtime","worker_executor","worker_gateway","worker_release","worker_placement","worker_topology"):
        name = "scripts/k3s/"+module+".py"
        files[name] = source/name
    lock = "scripts/k3s/standard_airgap/sources.lock"
    files[lock] = source/lock
    return files, digest, sql["ref"]


def build(arch, output):
    commit = revision()
    dest = output.resolve(strict=True)
    name = f"sbi-upgrade-{commit[:12]}-linux-{arch}.tar"
    tar, check = dest / name, dest / (name + ".sha256")
    if any(p.exists() or p.is_symlink() for p in (tar, check)):
        raise FileExistsError(name)
    with tempfile.TemporaryDirectory(dir=dest) as workdir:
        work = Path(workdir)
        source = work / "src"
        unpack_source(commit, source)
        files, digest, release = inputs(source)
        checks = {n: full.bundle.transfer(p) for n, p in files.items()}
        files["bin/manager"] = full.build_manager(work, arch, source)
        env = dict(os.environ, GOOS="linux", GOARCH=arch, CGO_ENABLED="0",
                   GOFLAGS="", GOWORK="off", GOPROXY="off")
        # The optional adapter is a separate scratch image context. An
        # Installer-only switch never applies an APIService or HPA change.
        for path, package in (("bin/provisioner","./apps/provisioner/cmd/provisioner"),
                              ("metrics-adapter/adapter","./apps/metrics-adapter")):
            binary = work / Path(path).name
            subprocess.run(["go", "build", "-trimpath", "-mod=readonly", "-buildvcs=false",
                            "-ldflags=-s -w", "-o", binary, package], env=env, cwd=source, check=True)
            with binary.open("rb") as stream:
                header = stream.read(20)
            if header[:6] != b"\x7fELF\x02\x01" or header[18:20] != {"amd64": b">\0", "arm64": b"\xb7\0"}[arch]:
                raise ValueError("Wrong architecture for "+path)
            files[path] = binary
        files["metrics-adapter/Dockerfile"] = source / "apps/metrics-adapter/Dockerfile"
        files["UPGRADE.md"] = source / "docs/operations/installer-upgrade.md"
        for guide in ("installer-upgrade","project-worker","cluster-observability","cluster-rollout","mixed-replicas","stage4-gateway",
                      "v3-docker-drill","v3-joint-drill","v3-joint-recovery"):
            rel="docs/operations/"+guide+".md"
            files[rel] = source / rel
        metadata = dict(commit=commit, platform="linux/" + arch, catalogSHA256=digest,
                        selectedRelease=release, sourceSchema=64, managerSchema=68, runtimeUpgrade=False, inventoryProtocol=2, controlledServices=1, realtimeRecovery=1, workerRelease=1,
                        projectControl=1,adapterSHA256=full.bundle.transfer(files["metrics-adapter/adapter"]))
        files["release.json"] = work / "release.json"
        files["release.json"].write_bytes(full.bundle.encode(metadata))
        if revision() != commit:
            raise ValueError("Checkout changed during build")
        full.write_archive(work / name, files, checks)
        verify_kit(work / name, work / "verify")
        sha = full.bundle.transfer(work / name)
        (work / check.name).write_text(sha + "  " + name + "\n")
        os.link(work / name, tar)
        os.link(work / check.name, check)
        print(sha, tar, flush=True)


def verify_kit(archive, directory):
    directory.mkdir()
    subprocess.run(["tar", "--no-same-owner", "-xf", archive], cwd=directory, check=True)
    metadata=json.loads((directory/"release.json").read_bytes())
    adapter=directory/"metrics-adapter/adapter"
    if not os.access(adapter,os.X_OK) or full.bundle.transfer(adapter)!=metadata["adapterSHA256"]:
        raise ValueError("Incomplete metering image context")
    for line in (directory / "SHA256SUMS").read_text().splitlines():
        digest, name = line.split("  ", 1)
        if hashlib.sha256((directory / name).read_bytes()).hexdigest() != digest:
            raise ValueError("Release validation failed: " + name)
    subprocess.run([sys.executable, "-IB", "-c", """
import sys
sys.path.insert(0, "scripts/k3s")
import project_worker, project_servers, project_services, project_health, project_node_guard, project_control, installer_control, installer_trust, installer_fleet, installer_fleet_peer
import installer_upgrade, installer_standard, installer_compose, installer_units, standard_config
import installer_source, installer_recovery, installer_history, installer_worker, worker_guard, worker_inventory
import worker_topology, worker_placement, worker_ledger, worker_legacy_receipts, worker_change, worker_services, worker_realtime, worker_executor, worker_gateway, worker_release
import v3_manager_backup, v3_manager_joint, v3_control, v3_joint_drill, demand_adapter, demand_upgrade, realtime_pair
import v3_manager_settings
if v3_manager_settings.source.name != "v3_fields.py":
    raise ValueError("Missing packaged V3 settings module")
import v3_docker_drill, v3_docker_runtime, v3_docker_channel
import standard_envoy, supabase_sql, public_entry, mixed_topology, realtime_member, realtime_election
standard_envoy.official()
supabase_sql.read()
"""], cwd=directory, check=True)
    for script in ("installer_upgrade", "installer_worker", "worker_gateway", "demand_adapter", "demand_upgrade", "realtime_pair", "realtime_events",
                   "manager_watch", "mixed_capacity", "v3_isolation", "standard_envoy"):
        subprocess.run([sys.executable, "-IB", f"scripts/k3s/{script}.py", "--help"],
                       cwd=directory, check=True, stdout=subprocess.DEVNULL)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--arch", choices=("amd64", "arm64"), required=True)
    parser.add_argument("output", type=Path, help="Existing directory for the archive and its checksum")
    opts = parser.parse_args()
    build(opts.arch, opts.output)
