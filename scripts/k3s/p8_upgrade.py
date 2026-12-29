"""Local-only P8 exercise of the K3s application release and dashboard commands."""
import argparse
import base64
import hashlib
import hmac
import json
import os
from pathlib import Path
import secrets
import subprocess
import sys
import tempfile
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
import keda
import metrics
import workloads

HERE = Path(__file__).resolve().parent
APP = ["--kubeconfig", "/p8up", "--namespace", "p8up", "--name", "shop"]
K3S = "rancher/k3s:v1.35.2-k3s1"
PG = "public.ecr.aws/supabase/postgres:17.6.1.156"
IMAGES = ["rancher/mirrored-coredns-coredns:1.14.1", "rancher/mirrored-pause:3.6",
          workloads.REST_IMAGE, workloads.FUNCTIONS_IMAGE, metrics.ENVOY, metrics.PROMETHEUS, *keda.IMAGES]


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def run(*args, data=None, timeout=300, reject=None):
    p = subprocess.run(args, input=data, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=timeout)
    if reject is not None:
        require(p.returncode != 0 and reject.encode() in p.stderr, "unexpected rejection")
    elif p.returncode:
        # Errors from creating a Secret can contain data. Do not include stdin or the raw output.
        raise RuntimeError(f"{Path(args[0]).name} {args[1]} failed ({p.returncode})")
    return p.stdout.decode().strip()


def docker(*args, **kw):
    return run("docker", *args, **kw)


def kubectl(*args, **kw):
    return docker("exec", "-i", "p8up-k3s", "kubectl", "-n", "p8up", *args, **kw)


def command(action, *args, **kw):
    return run("bash", str(HERE.parent / "install-supabase-node.sh"), "k3s", action, *args, **kw)


def configure(root):
    shim = root / "kubectl"
    shim.write_text("""#!/bin/sh
set -eu
test "$1" = --kubeconfig && test "$2" = /p8up || exit 2
shift 2
exec docker exec -i p8up-k3s kubectl "$@"
""")
    shim.chmod(0o700)
    os.environ["PATH"] = str(root) + os.pathsep + os.environ["PATH"]


def database(root, start):
    # The only credentials here are fresh, private to this ephemeral network.
    start("p8up-pg", "--memory=512m", "--cpus=1", "--user", "root", "--tmpfs", "/tmp:mode=1777",
          "--entrypoint", "/bin/sh", PG, "-ec", """
su-exec postgres initdb --auth=trust --no-locale -U postgres -D /tmp/db >/dev/null
echo 'hostssl postgres authenticator samenet scram-sha-256' >>/tmp/db/pg_hba.conf
while [ ! -s /tmp/server.key ]; do sleep 1; done
chmod 600 /tmp/server.key
chown postgres /tmp/server.*
exec su-exec postgres postgres -D /tmp/db -k /tmp -c listen_addresses=* -c ssl=on -c ssl_cert_file=/tmp/server.crt -c ssl_key_file=/tmp/server.key
""")
    ip = docker("inspect", "-f", '{{(index .NetworkSettings.Networks "p8up-net").IPAddress}}', "p8up-pg")
    crt, key = root/"server.crt", root/"server.key"
    run("openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1", "-subj", "/CN=p8up-pg",
        "-addext", "subjectAltName=IP:"+ip, "-out", str(crt), "-keyout", str(key))
    for src in (crt, key):
        docker("exec", "-i", "p8up-pg", "sh", "-ec", "cat >/tmp/new && mv /tmp/new /tmp/"+src.name, data=src.read_bytes())
    docker("exec", "p8up-pg", "sh", "-ec",
           "until pg_isready -h /tmp -U postgres; do sleep 1; done", timeout=30)
    password = secrets.token_hex(24)
    docker("exec", "-i", "p8up-pg", "psql", "-h", "/tmp", "-U", "postgres", "-v", "ON_ERROR_STOP=1",
           data=f"""CREATE ROLE anon;
CREATE ROLE authenticator LOGIN NOINHERIT PASSWORD '{password}';
GRANT anon TO authenticator;
CREATE TABLE quote(id int primary key, total int);
INSERT INTO quote VALUES (1,3897);
GRANT SELECT ON quote TO anon;
""".encode())
    secret = secrets.token_urlsafe(32)
    uri = f"postgresql://authenticator:{password}@{ip}:5432/postgres?sslmode=verify-full&sslrootcert=/etc/pg-ca.crt"
    kubectl("create", "-f", "-", data=json.dumps(dict(apiVersion="v1", kind="Secret",
            metadata=dict(name="p8up"), stringData={"PGRST_DB_URI": uri, "PGRST_JWT_SECRET": secret,
                                                      "pg-ca.crt": crt.read_text()})).encode())
    def encode(b):
        return base64.urlsafe_b64encode(b).rstrip(b"=")
    token = encode(b'{"alg":"HS256","typ":"JWT"}') + b"." + encode(json.dumps(
        dict(role="anon", iss="supabase-manager", exp=int(time.time())+1800)).encode())
    return token+b"."+encode(hmac.digest(secret.encode(), token, hashlib.sha256))


def publish(root, version, previous=None, reject=None):
    fn = root / version / "quote"
    fn.mkdir(parents=True, exist_ok=True)
    status = 503 if version == "broken" else 200
    (fn/"index.ts").write_text('Deno.serve(() => new Response("'+version+'",{status:'+str(status)+'}))')
    args = ["--release", previous] if previous else []
    return command("rollback" if previous else "deploy", *APP, "--pool", "4", "--secret", "p8up",
                   "--functions-dir", str(fn.parent), *args, reject=reject)


def probe(token, version, count=1):
    def address(role):
        value = kubectl("get", "service/shop-"+role, "-o", "jsonpath={.spec.clusterIP}")
        return value
    script = """
read -r token
get() { wget -T 4 -S -O - --header="Authorization: Bearer $token" "$1" 2>/tmp/p8up-http; }
i=0
while [ "$i" -lt "$4" ]; do
  get "http://$1:3000/quote?id=eq.1" || exit 2
  echo
  if [ "$3" = broken ]; then
    if get "http://$2:9000/quote"; then exit 3; fi
    grep -q ' 503 ' /tmp/p8up-http || exit 4
    echo broken
  else
    get "http://$2:9000/quote" || exit 5
    echo
  fi
  i=$((i+1))
done
"""
    out = docker("exec", "-i", "p8up-k3s", "sh", "-ec", script, "verify", address("rest"),
                 address("functions"), version, str(count), data=token+b"\n").splitlines()
    require(len(out) == count*2, "missing probe response")
    for i in range(count):
        require(json.loads(out[2*i]) == [{"id":1, "total":3897}], "REST data changed")
        require(out[2*i+1] == version, "function version mismatch")


def drill(root, token, result):
    def step(version, previous=None):
        start = time.monotonic()
        digest = publish(root, version, previous)
        probe(token, version, 3)
        if previous:
            require(digest == previous, "rollback digest mismatch")
        result["steps"].append(dict(version=version, digest=digest, rollback=bool(previous),
                                    elapsedSeconds=round(time.monotonic()-start, 3),
                                    functionHTTP=503 if version == "broken" else 200, verifiedPairs=3))
        print("verified", version, flush=True)
        return digest
    first = step("v1")
    second = step("v2")
    require(first != second, "unchanged release")
    publish(root, "v2", first, reject="release digest mismatch")
    probe(token, "v2")
    result["wrongDigestRejected"] = True
    step("v1", first)
    step("broken")
    step("v1", first)
    result["businessFailureRecoverySeconds"] = result["steps"][-1]["elapsedSeconds"]
    require(docker("exec", "p8up-pg", "psql", "-h", "/tmp", "-U", "postgres", "-Atc",
                   "SELECT count(*)>0 AND bool_and(ssl) FROM pg_stat_ssl JOIN pg_stat_activity USING(pid) "
                   "WHERE usename='authenticator'") == "t", "no TLS-backed REST session")
    result["restTLS"] = True
    command("autoscale", "enable", *APP, "--pool", "4", "--budget", "40", "--rest-max", "4",
            "--rest-rps", "250", "--functions-max", "4", "--functions-rps", "40", "--stabilization", "30")
    publish(root, "v2", reject="disable K3s autoscaling")
    result["autoscaleReleaseFence"] = True
    for _ in range(6):
        probe(token, "v1", 24)
        command("dashboard", *APP, "--output", str(root))
        snapshot = json.loads((root/"status.json").read_text())
        if (len(snapshot["services"]) == 2 and all(s["managed"] and s["ready"] >= 1 and (s["rps"] or 0)>0
                                                 for s in snapshot["services"])):
            break
        time.sleep(3)
    else:
        raise RuntimeError("missing dashboard traffic")
    require(snapshot.get("connections") == dict(pool=4, required=40, budget=40)
            and [n["name"] for n in snapshot["nodes"]] == ["p8up-k3s"], "dashboard topology or budget")
    result["dashboard"] = snapshot
    command("autoscale", "disable", *APP)
    step("v2", second)
    step("v1", first)


def exercise(root, manifest, result, keda_archive, *, lifecycle=None):
    network = docker("network", "create", "--internal", "p8up-net")
    containers = []
    def start(name, *args):
        cid = docker("run", "-d", "--name", name, "--network", "p8up-net", "--pull=never", *args)
        containers.append(cid)
        return cid
    try:
        gateway = docker("network", "inspect", "-f", "{{(index .IPAM.Config 0).Gateway}}", network)
        start("p8up-k3s", "--privileged", "--memory=3g", "--cpus=3", "--tmpfs", "/run", "--tmpfs",
              "/var/run", "--entrypoint", "/bin/sh", K3S, "-ec", """
ip route add default via "$1"
shift
exec /bin/k3s server --disable traefik --disable servicelb --disable metrics-server --disable local-storage \
 --disable-network-policy --node-name p8up-k3s "$@"
""", "boot", gateway, *(["--cluster-init", "--kubelet-arg=max-pods=10"] if lifecycle else []))
        archive = root/"images.tar"
        run("docker", "save", "-o", str(archive), *(IMAGES[:-len(keda.IMAGES)] if keda_archive else IMAGES))
        import p8_control
        p8_control.wait(lambda: p8_control.runtime_ready(containers[0]))
        for source in ([archive, keda_archive] if keda_archive else [archive]):
            with source.open("rb") as f:
                subprocess.run(["docker","exec","-i","p8up-k3s","ctr","images","import","-"],
                           stdin=f, stdout=subprocess.DEVNULL, timeout=240, check=True)
        kubectl("wait", "node/p8up-k3s", "--for=condition=Ready", "--timeout=90s")
        kubectl("create", "namespace", "p8up")
        if lifecycle:
            return lifecycle(root, manifest, database(root, start), start, containers, gateway, archive, result)
        print("installing KEDA",keda.VERSION,flush=True)
        command("keda", "install", "--manifest", str(manifest), "--kubeconfig", "/p8up")
        print("preparing isolated database",flush=True)
        token=database(root,start)
        if result.get("pressureOnly"):
            import keda_pressure
            keda_pressure.exercise(sys.modules[__name__],root,token,result)
        else:
            drill(root,token,result)
    finally:
        failures = []
        for cid in reversed(containers):
            if subprocess.call(["docker", "rm", "-fv", cid], stdout=subprocess.DEVNULL):
                failures.append(cid)
        if subprocess.call(["docker", "network", "rm", network], stdout=subprocess.DEVNULL):
            failures.append(network)
        result["cleanup"] = not failures
        require(not failures, "cleanup failed: "+", ".join(failures))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--pressure",action="store_true",help="Verify actual scaling, traffic and withdrawal of both KEDA HPAs")
    parser.add_argument("--report", type=Path, required=True)
    parser.add_argument("--keda-manifest", type=Path, required=True)
    parser.add_argument("--keda-archive", type=Path, help="Trusted single-platform offline OCI archive for KEDA")
    args = parser.parse_args()
    result = dict(status="failed", cleanup=False, steps=[], k3s=K3S, postgres=PG, keda=keda.VERSION,
                  scope="docker-single-server", started=int(time.time()))
    if args.pressure:
        result["pressureOnly"]=True
    args.report.parent.mkdir(parents=True, exist_ok=True)
    try:
        manifest = args.keda_manifest.resolve(strict=True)
        keda.render(manifest.read_bytes())
        images = IMAGES[:-len(keda.IMAGES)] if args.keda_archive else IMAGES
        docker("image", "inspect", "--format", "{{.Id}}", K3S, PG, *images)
        with tempfile.TemporaryDirectory(prefix="p8up-") as td:
            root = Path(td)
            configure(root)
            exercise(root, manifest, result, args.keda_archive)
        result["status"] = "passed"
    finally:
        result["finished"] = int(time.time())
        args.report.write_text(json.dumps(result, indent=2)+"\n")


if __name__ == "__main__":
    main()
