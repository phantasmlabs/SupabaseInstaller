"""Package the standard first-host installer from an explicit, credential-free allowlist."""
import argparse
import gzip
from pathlib import Path
import sys
import tarfile

K3S = Path(__file__).resolve().parents[1]
ROOT = K3S.parents[1]
sys.path.insert(0, str(K3S))
import aliyun_boot

# The local Docker lab embeds this file as source. Keep one copy in the
# repository, but make the installed V3 worker independent of the lab layout.
SHARED_FIELDS = ROOT / "deploy/local-workers/settings.py"
FIELDS_TARGET = "scripts/k3s/v3_fields.py"

MODULES = """
aliyun_auto aliyun_boot aliyun_console aliyun_delivery aliyun_ess_stack aliyun_inventory
aliyun_ops aliyun_permissions aliyun_single aliyun_stack cluster_join compute_reads demand_adapter demand_upgrade project_balance project_departure
project_drain project_ha project_lifecycle project_services project_network network_review project_node_guard project_retire project_scaling
project_runtime project_control envoy_release gateway_drain
project_servers business_signals manager_watch realtime_events realtime_pair project_health project_starter public_entry ssh_deploy standard_binding standard_cache standard_deploy
standard_config standard_entry standard_envoy standard_gateway standard_havip standard_havip_service standard_images
standard_host standard_manager_install standard_install standard_redis standard_vip v3_auth_gateway v3_auth_keys v3_dispatcher
v3_isolation v3_studio v3_analytics v3_joint_cut v3_manager_joint v3_function_logs v3_manager_backup v3_manager_settings v3_manager_snapshot v3_rotation
""".split()
TEMPLATES = """
sbi-standard-manager.service install-starter-ha.py sbi-project-servers.service sbi-project-guard.socket
sbi-project-guard@.service sbi-starter-guard.conf.example sbi-starter-ha@.service sbi-mixed-capacity@.service
""".split()


def sources():
    sources = set(aliyun_boot.sources()) | {ROOT / "internal/contracts/social-audit.sql"}
    # project_worker.complete uses the online physical backup helper.
    sources.add(ROOT / "scripts/migrate-ha-postgres.py")
    sources.add(K3S / "v3_manager_backup@.service")
    sources.add(K3S/"realtime_replay.mjs")
    sources.add(SHARED_FIELDS)
    sources.update(K3S / (module + ".py") for module in MODULES)
    sources.update(ROOT / "deploy" / name for name in TEMPLATES)
    return sources


def release_files():
    sql = aliyun_boot.supabase_sql
    sql.read()
    import standard_envoy
    files = sources()
    if standard_envoy.BASE.exists() or standard_envoy.BASE.is_symlink():
        standard_envoy.official()
        files.add(standard_envoy.BASE)
    payload = set(sql.sources())
    result = {(f"scripts/k3s/supabase-init/{path.name}" if path in payload
               else path.relative_to(ROOT).as_posix()): path for path in files}
    if FIELDS_TARGET in result:
        raise ValueError("Duplicate V3 settings module")
    result[FIELDS_TARGET] = result.pop(SHARED_FIELDS.relative_to(ROOT).as_posix())
    return result


def package(output):
    files = release_files()
    with output.open("xb") as target, gzip.GzipFile(filename="", fileobj=target, mode="wb", mtime=0) as stream:
        with tarfile.open(mode="w|", fileobj=stream) as archive:
            for name, path in sorted(files.items()):
                if path.resolve(strict=True) != path or not path.is_file():
                    raise ValueError("expected regular release inputs")
                info = tarfile.TarInfo(name)
                info.size = path.stat().st_size
                info.mode = 0o755 if path.suffix == ".sh" else 0o644
                with path.open("rb") as source:
                    archive.addfile(info, source)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path)
    package(parser.parse_args().output)
