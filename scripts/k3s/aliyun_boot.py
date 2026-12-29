"""Private ECS bootstrap: only public keys and encrypted credentials cross invocation logs."""
import argparse
import base64
import concurrent.futures
import hashlib
import json
import os
from pathlib import Path
import shlex
import subprocess
import tarfile
import tempfile

import aliyun_delivery
import aliyun_host
import bundle
import supabase_sql
import ecs
import ess
import ess_identity
from ecs import matches, require

HERE = Path(__file__).resolve().parent
HEADER = """#!/bin/bash
set -euo pipefail
umask 077
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
"""
OAEP = "-pkeyopt rsa_padding_mode:oaep -pkeyopt rsa_oaep_md:sha256"


def sources():
    # Never include operator files, local tests, unrelated scripts or private keys in OSS.
    modules = """
        aliyun_host aliyun_runtime aliyun_preflight autoscale bundle capacity checkpoint compute compute_control compute_nodes
        core_failover core_fence core_pg db_promote ecs elastic elastic_host elastic_pg supabase_sql runtime_catalog runtime_image
        runtime_topology runtime_baseline
        elastic_services ess ess_budget project_ess_cloud ess_cycle ess_peak v3_ess_cycle ess_firewall ess_identity ess_identity_worker ess_stage keda
        metrics project_worker release scaling scaling_group topology v3 v3_apps v3_dual mixed_capacity v3_archive v3_audit
        v3_backup v3_evolve v3_expand v3_metrics v3_move v3_pool v3_profile v3_reads
        v3_control v3_joint_drill v3_joint v3_joint_cut v3_joint_assets v3_joint_objects storage_export v3_dispatcher v3_worker_limits v3_function_logs
        business_signals mixed_topology realtime_events realtime_member realtime_pair realtime_election standard_credentials v3_docker_drill v3_docker_runtime v3_docker_channel
        v3_recovery v3_relocate v3_resize v3_restore v3_route v3_sync workloads worker_bundle worker_space starter_evolve starter_controller
    """.split()
    other = ("sbi-drill@.service", "sbi-drill@.timer", "sbi-control@.service", "sbi-control@.timer", "v3_joint_storage.cjs", "bootstrap.sh", "ess-worker-hostname.sh", "sbi-v3-ha@.service",
             "sbi-v3-backup@.service", "sbi-starter-peer@.service", "aliyun-instance-identity.pem",
             "realtime_events.sql")
    return [HERE.parent / "install-supabase-node.sh", *(HERE / (m + ".py") for m in modules),
            *(HERE / name for name in other),
            supabase_sql.runtime_catalog.PATH, *supabase_sql.sources()]


def release_digest():
    supabase_sql.read()
    paths = sources() + [HERE / name for name in ("aliyun_auto.py", "aliyun_boot.py",
                         "aliyun_ess_stack.py", "aliyun_stack.py", "aliyun_inventory.py", "aliyun_delivery.py")]
    return hashlib.sha256("".join(bundle.transfer(path) for path in paths).encode()).hexdigest()


def runtime_cli(root):
    # Fetch once on the operator side. Private ECS nodes need no public route.
    import urllib.request
    import shutil
    archive = root / "aliyun-linux-3.6.8.tgz"
    if not archive.exists():
        url = "https://aliyuncli.alicdn.com/aliyun-cli-linux-3.6.8-amd64.tgz"
        with urllib.request.urlopen(url, timeout=90) as response, tempfile.NamedTemporaryFile(dir=root, delete=False) as tmp:
            shutil.copyfileobj(response, tmp)
        os.replace(tmp.name, archive)
    require(bundle.transfer(archive) == "a4d1b77f0417684a7e86a555ddc95951e1e87700069d79adc7027af865bde91a",
            "unexpected Aliyun CLI checksum")
    return archive


def verify_payload(directory, digest):
    try:
        from oss2 import AuthV4
    except ImportError:
        raise ValueError("install oss2 with AuthV4 support before provisioning") from None
    require(matches(digest, "[0-9a-f]{64}"), "expected a trusted bundle digest")
    bundle.verify(argparse.Namespace(bundle=directory, digest=digest, arch="amd64"))
    require((directory / "workloads.tar").is_file(), "V3 workloads archive required")
    import elastic_pg, elastic_services, v3_metrics, v3_pool, workloads
    required = set(elastic_services.IMAGES.values()) | {elastic_pg.IMAGE, v3_pool.IMAGE,
                v3_metrics.PROMETHEUS, workloads.REST_IMAGE, workloads.FUNCTIONS_IMAGE}
    tags = bundle.check_workloads(directory / "workloads.tar", "amd64")
    missing = required - {tag.split("docker.io/", 1)[-1] if tag.startswith("docker.io/") else tag for tag in tags}
    require(not missing, "offline archive missing V3 images: " + ", ".join(sorted(missing)))


def package(root, directory, digest, *, controller=False):
    supabase_sql.read()
    verify_payload(directory, digest)
    archive = root / "payload.tar"
    marker = root / "payload.sha256"
    if marker.exists():
        require(marker.read_text().split() == [digest, bundle.transfer(archive)], "offline payload changed")
        return archive
    files = sources()
    with tempfile.NamedTemporaryFile(dir=root, delete=False) as tmp:
        with tarfile.open(fileobj=tmp, mode="w") as tar:
            if controller:
                with tarfile.open(runtime_cli(root), "r:gz") as cli:
                    binary = cli.getmember("aliyun")
                    require(binary.isfile(), "invalid CLI package")
                    info = tarfile.TarInfo("bin/aliyun")
                    info.size, info.mode = binary.size, 0o755
                    tar.addfile(info, cli.extractfile(binary))
            for path in files:
                require(path.is_file() and not path.is_symlink(), "untrusted installer source")
                tar.add(path, arcname=str(path.relative_to(HERE.parent.parent)), recursive=False)
            for name in sorted(bundle.assets("amd64") | {"workloads.tar", "manifest.json"}):
                tar.add(directory/name, arcname="offline/"+name, recursive=False)
    os.replace(tmp.name, archive)
    require(archive.stat().st_size < 5 * 1024**3, "offline archive exceeds single OSS upload limit")
    marker.write_text(digest + " " + bundle.transfer(archive))
    return archive


def probe(client, instance, name, fresh=False):
    ecs._instance_id(instance)
    require(matches(name, "[a-z][a-z0-9-]{1,19}"), "invalid project")
    check = """
for f in /opt/sbi /etc/rancher /var/lib/rancher /var/lib/supabase-manager-k3s /usr/local/bin/k3s \
         /etc/kubernetes /var/lib/kubelet /etc/sbi /var/lib/sbi /opt/supabase-manager; do
  test ! -e "$f" && test ! -L "$f" || exit 1
done
! command -v k3s >/dev/null || exit 1
python3 -I -B - <<'SBI_PREFLIGHT'
""" + (HERE / "aliyun_preflight.py").read_text() + """
SBI_PREFLIGHT
test -r /etc/os-release
. /etc/os-release
test "$ID" = ubuntu
""" if fresh else ""
    text = client.execute(instance, HEADER + """
test "$(id -u)" = 0 && test "$(uname -m)" = x86_64 || exit 1
test -d /run/systemd/system
for cmd in cloud-init python3 curl openssl ssh-keygen tar; do command -v "$cmd" >/dev/null; done
cloud-init status --wait >/dev/null
""" + f'test "$(cat /var/lib/cloud/data/instance-id)" = {instance}\n' + check + "hostname | tr A-Z a-z")
    require(matches(text, "[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?"), "unusable ECS hostname")
    return text


def stage(client, ident, name, url, sha, digest):
    host = probe(client, ident, name)
    # One immutable bootstrap directory per ECS. Never replace an existing installation.
    owner = name + "-" + ident + "-" + sha
    cmd = HEADER + f"""
exec 9>/run/sbi-install.lock
flock -n 9
if test ! -e /opt/sbi && test ! -L /opt/sbi; then
  test ! -e /etc/rancher/k3s
  test ! -e /var/lib/rancher/k3s
  d=$(mktemp -d /opt/.sbi.XXXXXXXX)
  trap 'rm -rf -- "$d"' EXIT
  curl -q -fsS --proto '=https' --max-time 600 {shlex.quote(url)} -o "$d/payload"
  echo "{sha}  $d/payload" | sha256sum -c --status
  mkdir "$d/tree"
  tar -xf "$d/payload" --no-same-owner -C "$d/tree"
  python3 -I -B "$d/tree/scripts/k3s/bundle.py" verify --bundle "$d/tree/offline" --digest {digest} >/dev/null
  echo {owner} > "$d/tree/.owner"
  mv -T "$d/tree" /opt/sbi
fi
test ! -L /opt/sbi
test "$(cat /opt/sbi/.owner)" = {owner}
cd /opt/sbi
if test ! -f .delivery; then
  openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:3072 -out .delivery.tmp 2>/dev/null
  mv .delivery.tmp .delivery
fi
openssl pkey -in .delivery -pubout -outform DER | base64 -w0
"""
    public = client.execute(ident, cmd, timeout=900)
    require(matches(public, r"[A-Za-z0-9+/]{500,700}={0,2}"), "invalid host delivery key")
    return host, public


def seal(public, secret):
    with tempfile.NamedTemporaryFile() as key:
        key.write(base64.b64decode(public, validate=True))
        key.flush()
        raw = subprocess.check_output(["openssl", "pkeyutl", "-encrypt", "-pubin", "-keyform", "DER",
                                       "-inkey", key.name, *OAEP.split()], input=secret.encode())
    return base64.b64encode(raw).decode()


def decrypt(cipher):
    require(matches(cipher, r"[A-Za-z0-9+/]{512}"), "invalid encrypted delivery")
    return f"printf %s {cipher} | base64 -d | openssl pkeyutl -decrypt -inkey /opt/sbi/.delivery {OAEP}"


def join(client, anchor, target, public, ip, role, digest):
    # The agent receives only its own token. Even the local CLI never sees a plaintext join token.
    token = "token" if role == "join-server" else "agent-token"
    encrypted = client.execute(anchor, HEADER + f"""
pub=$(mktemp)
trap 'rm -f "$pub"' EXIT
printf %s {public} | base64 -d > "$pub"
openssl pkeyutl -encrypt -pubin -keyform DER -inkey "$pub" {OAEP} \
 -in /var/lib/rancher/k3s/server/{token} | base64 -w0
""")
    client.execute(target, HEADER + f"""
cd /opt/sbi
tmp=$(mktemp)
trap 'rm -f "$tmp"' EXIT
{decrypt(encrypted)} > "$tmp"
bash scripts/k3s/bootstrap.sh {role} --bundle /opt/sbi/offline --digest {digest} \
 --server https://{ip}:6443 --token-file "$tmp" >/dev/null
""", timeout=900)


def configure(p, client, anchor, public, key):
    path = "/etc/sbi/aliyun/" + p["name"]
    cmd = HEADER + f"""
install -d -m700 {path} {path}/s3
cd {path}
store() {{
  local tmp
  tmp=$(mktemp)
  cat > "$tmp"
  test -s "$tmp"
  if test -e "s3/$1"; then cmp -s "$tmp" "s3/$1"; rm "$tmp"; else mv "$tmp" "s3/$1"; fi
}}
"""
    values = dict(GLOBAL_S3_ENDPOINT="https://s3.oss-"+p["region"]+"-internal.aliyuncs.com",
                  GLOBAL_S3_BUCKET=p["bucket"], REGION=p["region"],
                  AWS_ACCESS_KEY_ID=key["AccessKeyId"], AWS_SECRET_ACCESS_KEY=key["AccessKeySecret"])
    for name, value in values.items():
        cmd += decrypt(seal(public, value)) + " | store " + name + "\n"
    cmd += """
if test ! -f worker; then ssh-keygen -q -t rsa -b 3072 -N '' -C sbi -f worker; fi
ssh-keygen -y -f worker | cut -d' ' -f1-2
"""
    worker = client.execute(anchor, cmd)
    require(matches(worker, r"ssh-rsa [A-Za-z0-9+/]+={0,2}"), "invalid ESS key")
    return worker


def install(p, outputs, client, key, archive, digest):
    hosts = ["data-a", *[n for n in p["nodes"] if n != "data-a"]]
    ids = {n:ecs._instance_id(outputs[n.title().replace("-", "")+"Id"]) for n in hosts}
    require(len(set(ids.values())) == len(ids) and (not p["existing"] or
            (ids["data-a"] == p["instanceId"] and outputs["DataAIp"] == p["existing"]["privateIp"])),
            "stack node identity mismatch")
    ip = ess_identity.private(outputs["DataAIp"])
    sha = bundle.transfer(archive)
    url = aliyun_delivery.upload(p, key, archive)
    def prepare(n):
        return stage(client, ids[n], p["name"], url, sha, digest)
    with concurrent.futures.ThreadPoolExecutor(max_workers=5) as pool:
        prepared = dict(zip(hosts, pool.map(prepare, hosts)))
    names = {n:prepared[n][0] for n in hosts}
    require(len(set(names.values())) == len(hosts), "duplicate hostnames")
    anchor = ids["data-a"]
    cluster = client.execute(anchor, HEADER + f"""
cd /opt/sbi
bash scripts/k3s/bootstrap.sh init --bundle /opt/sbi/offline --digest {digest} >/dev/null
k3s kubectl get ns kube-system -o jsonpath='{{.metadata.uid}}'
""", timeout=900)
    require(matches(cluster, r"[a-f0-9-]{36}"), "invalid K3s cluster identity")
    for host in hosts[1:]:
        role = "join-server" if host in ("data-b","data-c") else "join-agent"
        join(client, anchor, ids[host], prepared[host][1], ip, role, digest)
    worker = configure(p, client, anchor, prepared["data-a"][1], key)
    require(client.execute(anchor, aliyun_host.script(p, names, cluster), timeout=2400) == "installed",
            "V3 installation not confirmed")
    return cluster, worker


def check_group(p, outputs, run):
    spec = {k:p[k] for k in ("profile", "region", "zone", "instanceType", "imageId",
                              "securityGroupId", "vSwitchId")}
    spec.update(currency="CNY", systemDiskGiB=p["diskGiB"], maxHourlyCents=p["hourlyCents"],
                keyPairName=outputs["KeyPairName"])
    group = dict(groupId=outputs["ScalingGroupId"], configurationId=outputs["ScalingConfigurationId"],
                 ruleAri=outputs["ScalingRuleAri"])
    adapter = ess.ESS(spec, p["cluster"], group, run)
    adapter.identity_anchor = p["anchorIp"]
    g = adapter.check_group()
    require(g["MaxSize"] == p["maxWorkers"] and g["TotalCapacity"] == 0 and not adapter.members()
            and adapter.preflight() <= p["hourlyCents"], "unexpected ESS capacity or price")

    return spec, group


def connect_controller(p, outputs, client, digest, checked):
    spec, group = checked
    config = dict(name=p["name"], mode=p["mode"], cluster=p["cluster"], anchorIp=p["anchorIp"],
                  maxWorkers=p["maxWorkers"], digest=digest, role=outputs["RoleName"],
                  ecs=dict(spec, profile="sbi-"+p["name"]+"-ess"), ess=group)
    cmd = HEADER + shlex.join(["/usr/bin/python3", "-I", "-B", "/opt/sbi/scripts/k3s/aliyun_runtime.py",
                               json.dumps(config)]) + " 2>/dev/null\n"
    require(client.execute(p["controllerInstanceId"], cmd, timeout=900) == "verified",
            "instance role or ESS verification failed")
