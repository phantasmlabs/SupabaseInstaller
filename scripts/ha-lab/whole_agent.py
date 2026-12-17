"""Build the provisioner daemon for the three-node Docker lab only."""
import base64
import json
import os
from pathlib import Path
import subprocess
import tempfile

from dcs_tls import DCSTLS
from fixture import NODES, archive
from scenarios import require, wait

ROOT = Path(__file__).resolve().parents[2]
PROBE = "/tmp/agent-probe/"
DRIVER = [PROBE + "test", "-test.run=^TestWholeAgentPeer$", "-test.timeout=180s"]


def build_agent(root, work):
    # The lab never gets the host Docker socket. Only substitute host ownership
    # and container inspection, and use local SQL on each seat.
    # Pre-provision identity. Leave mTLS, grant delivery, history, gating and expiry intact.
    files = {}

    def adapt(path, before, after):
        source = root / "internal" / path
        target = work / source.name
        body = source.read_text()
        if body.count(before) != 1:
            raise RuntimeError("Agent fixture no longer matches " + path)
        target.write_text(body.replace(before, after))
        files[str(source)] = str(target)

    adapt("hapgprimary/gate_agent.go", "result, err = r.observePinnedLeader(ctx, q, run, database)",
          "result, err = jointObserve(ctx, previous)")
    adapt("nodeapi/ha_writer_ingress.go", "netip.AddrPortFrom(cfg.Database, 5432)",
          "netip.AddrPortFrom(netip.MustParseAddr(\"127.0.0.1\"), 5432)")
    ingress = work / "ha_writer_ingress.go"
    body = ingress.read_text()
    start = body.index("return haworkspace.WithDCS(")
    body = body[:start] + """if ctx.Err() != nil { return ctx.Err() }
        if err := observe(); err != nil { return err }
        current, err := readWriterConfig(dir)
        defer clear(current)
        if err != nil || sha256.Sum256(current) != hash { return hapgprimary.ErrWriterIngress }
        return nil
    }
    """ + body[body.index("p := &writerPin{", start):]
    # Remove setup needed only by the host-side locks.
    body = body[:body.index("_, op, proof := standbyPin(pin)")] + body[body.index("check := func(ctx context.Context"):]
    for pkg in ("haworkspace", "hatruststore", "hadcs"):
        body = body.replace('"supabase-manager/internal/' + pkg + '"', '')
    ingress.write_text(body)
    files[str(root / "internal/hapgprimary/joint_observe.go")] = str(Path(__file__).with_name("whole_observe.go.in"))
    overlay = work / "agent-overlay.json"
    overlay.write_text(json.dumps({"Replace": files}))
    binary = work / "joint-agent"
    subprocess.run(["go", "build", "-overlay", str(overlay), "-o", str(binary),
                    "./apps/provisioner/cmd/provisioner"], check=True, cwd=root,
                   env=dict(os.environ, GOOS="linux", GOARCH="arm64", CGO_ENABLED="0"))
    return binary.read_bytes()


class WholeAgents:
    """Start one pinned Agent process beside each already-running Patroni."""

    def __init__(self, lab):
        self.lab = lab
        self.d = lab.d
        self.pids = {}
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            self.binary = build_agent(ROOT, work)
            driver = work / "test"
            subprocess.run(["go", "test", "-tags=integration", "-c", "-o", str(driver),
                            "./internal/hapgprimary"], check=True, cwd=ROOT,
                           env=dict(os.environ, GOOS="linux", GOARCH="arm64", CGO_ENABLED="0"))
            self.d.run("probe", "mkdir", "-m", "700", PROBE)
            self.driver = driver.read_bytes()
            controller = work / "controller"
            subprocess.run(["go", "build", "-o", str(controller), "./apps/provisioner/cmd/provisioner"],
                           check=True, cwd=ROOT, env=dict(os.environ, GOOS="linux", GOARCH="arm64", CGO_ENABLED="0"))
            self.copy("probe", {"tmp/agent-probe/test": self.driver, "tmp/controller": controller.read_bytes()})
            self.d.run("probe", "chmod", "700", DRIVER[0])

    def copy(self, role, files):
        self.d.command("cp", "-", self.d.containers[role] + ":/", payload=archive(files))

    def peer(self, phase, data):
        response = self.d.run("probe", "sh", "-c", 'env "$@" || echo FAILED', "sh",
                              "SBI_WHOLE_AGENT=" + phase, *DRIVER, payload=json.dumps(data).encode())
        require(response == "PASS", "Agent probe " + phase + " " + response[:230])

    def term(self, role):
        k = base64.b64encode(("/service/" + self.d.name + "/leader").encode()).decode()
        reply = json.loads(DCSTLS.request(self.d, "dcs-b", "v3/kv/range", {"key": k}))
        row, = reply["kvs"]
        require(base64.b64decode(row["value"]) == role.encode(), "wrong DCS owner")
        state = self.lab.sql(role, """SELECT system_identifier,left(pg_walfile_name(pg_current_wal_lsn()),8)
            FROM pg_control_system() WHERE NOT pg_is_in_recovery() AND EXISTS
            (SELECT FROM pg_stat_replication WHERE state='streaming' AND sync_state='sync')""")
        require(state, "no synchronous writer")
        system, timeline = state.split("|")
        return dict(Scope=self.d.name, SystemID=system, Seat=role[-1].upper(), Cluster=int(reply["header"]["cluster_id"]),
                    Revision=int(row["mod_revision"]), Lease=int(row["lease"]), Timeline=int(timeline, 16))

    def start(self, witness_pub):
        self.previous = self.term("pg-a")
        addresses = [self.d.command("inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}",
                                   self.d.containers[n]) for n in NODES]
        self.peer("prepare", {"Addresses": addresses, "Previous": self.previous,
                              "Witness": base64.b64encode(witness_pub).decode()})
        for role in NODES:
            self.start_seat(role)
        self.peer("before", {})
        self.initial_pids = self.pids.copy()
        self.lab.log("three resident node Agents authenticated by mTLS", pids=self.initial_pids)
        return self.previous

    def start_seat(self, role):
        raw = json.loads(self.d.run("probe", "cat", PROBE + role[-1].upper() + ".json"))
        files = {"tmp/whole-state/" + name: base64.b64decode(value, validate=True) for name, value in raw.items()}
        files["tmp/whole-agent"] = self.binary
        self.d.run(role, "mkdir", "-m", "700", "/tmp/whole-state", "/tmp/whole-root")
        self.copy(role, files)
        image = "sha256:" + "a" * 64
        self.d.command("exec", "-d", self.d.containers[role], "sh", "-ec", """
umask 077
exec >/tmp/whole-agent.log 2>&1
chmod 700 /tmp/whole-agent
chmod 600 /tmp/whole-state/*
echo $$ >/tmp/whole-pid
export PROVISIONER_MODE=node NODE_ACTION=serve NODE_RUNTIME=enabled
export NODE_STATE_DIR=/tmp/whole-state NODE_PROJECT_ROOT=/tmp/whole-root NODE_READY_FILE=/tmp/whole-state/ready
export NODE_HA_WRITER_INGRESS=1 PROVISIONER_IMAGE_REF="$1" NODE_HA_ETCD_IMAGE="$1"
export NODE_HA_PRIMARY_IMAGE="$1" NODE_HA_STANDBY_IMAGE="$1" NODE_HA_SEED_IMAGE="$1"
exec /tmp/whole-agent
""", "sh", image)
        wait("Agent " + role, lambda: self.d.run(role, "cat", "/tmp/whole-state/ready", optional=True) == "ready",
             limit=10, interval=.15)
        self.pids[role] = int(self.d.run(role, "cat", "/tmp/whole-pid"))

    def resident(self):
        def ip(role):
            return self.d.command("inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}",
                                  self.d.containers[role])

        def background(role, script):
            self.d.command("exec", "-d", self.d.containers[role], "sh", "-ec", "umask 077\n" + script)

        self.d.run("probe", "mkdir", "-m", "700", "/tmp/takeover", "/tmp/controller-state", "/tmp/controller-root")
        cfg = dict(Probe=ip("probe"), Hosts={n: ip(n) for n in ("dcs-a", "dcs-b", "dcs-c")})
        self.peer("configure", cfg)
        background("probe", """cd /tmp/agent-probe
export SBI_WHOLE_FENCE=1
exec ./test -test.run='^TestWholeFence$' -test.v <fence.json >fence.log 2>&1""")
        cfg["Witness"] = wait("power witness", lambda: self.d.run("probe", "cat", "/tmp/whole-fence.pub",
                                                                 optional=True), limit=8)
        self.peer("configure", cfg)
        for node in NODES[1:]:
            config = self.d.run("probe", "cat", PROBE + "sample-" + node[-1].upper() + ".json")
            self.copy(node, {"tmp/sample.json": config.encode(), "tmp/sample": self.driver})
            background(node, """cd /tmp
chmod 700 sample
chmod 600 sample.json
chown postgres sample sample.json
export SBI_WHOLE_REPLICA=1
exec su-exec postgres ./sample -test.run='^TestWholeReplica$' -test.v <sample.json >sample.log 2>&1""")
        background("probe", """cd /tmp
exec >controller.log 2>&1
chmod 700 controller
echo $$ >controller.pid
export PROVISIONER_MODE=node NODE_ACTION=serve NODE_RUNTIME=enabled
export NODE_STATE_DIR=/tmp/controller-state NODE_PROJECT_ROOT=/tmp/controller-root
export NODE_READY_FILE=/tmp/controller-state/ready NODE_HA_TAKEOVER_DIR=/tmp/takeover
export PROVISIONER_IMAGE_REF=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
exec ./controller""")
        wait("resident controller armed", lambda: "HA controller armed" in
             (self.d.run("probe", "cat", "/tmp/controller.log", optional=True) or ""), limit=20)
        self.pid = int(self.d.run("probe", "cat", "/tmp/controller.pid"))
        self.lab.log("production provisioner controller armed before network loss", pid=self.pid)

    def received(self):
        self.current = self.term("pg-b")
        self.history = "/tmp/whole-state/writer-grant.json"
        self.first = wait("controller writer grant", lambda: self.d.run("pg-b", "cat", self.history,
                                                                       optional=True), limit=15)
        self.lab.log("controller grant delivered", revision=self.current["Revision"])

    def stop(self):
        require(self.d.run("probe", "readlink", f"/proc/{self.pid}/exe") == "/tmp/controller",
                "controller did not survive takeover")
        initial = json.loads(self.first)
        latest = json.loads(self.d.run("pg-b", "cat", self.history))
        require(latest["Proof"] == initial["Proof"] and latest["Signature"] != initial["Signature"]
                and latest["IssuedAt"] != initial["IssuedAt"], "controller did not renew B")
        self.peer("after", {"Grant": latest})
        self.lab.log("signed renewal verified", first=initial["IssuedAt"], renewed=latest["IssuedAt"])
        self.d.run("probe", "kill", "-TERM", str(self.pid))
        wait("controller stopped", lambda: self.d.run("probe", "readlink", f"/proc/{self.pid}/exe",
                                                      optional=True) is None, limit=10)
        self.lab.log("same controller renewed grant and was stopped for expiry check", pid=self.pid)

    def verify(self):
        for role in NODES[1:]:
            require(self.d.run(role, "readlink", f"/proc/{self.pids[role]}/exe") == "/tmp/whole-agent",
                    "Agent restarted on " + role)
        history = f"/tmp/whole-state/.writer-ingress/grant-{self.previous['Revision']}.json"
        require(self.d.run("pg-c", "test", "!", "-e", history, optional=True) is not None, "C received a grant")
        grant = json.loads(self.d.run("pg-b", "cat", history))
        self.peer("after", {"Grant": grant})
        require(self.term("pg-b") == self.current, "B term changed")
        return dict(started=self.initial_pids, survivingHeartbeats=["pg-b", "pg-c"], signedHistory=["pg-b"],
                    witnessSignatureVerified=True, leaseStillOwned=True)

    def rejoined(self):
        """Pin a freshly cloned A to the current B lease, without granting writes."""
        require(self.term("pg-b") == self.current and self.lab.sql("pg-a", "SELECT pg_is_in_recovery()") == "t",
                "replacement did not join as a replica")
        ip = self.d.command("inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}",
                            self.d.containers["pg-a"])
        self.peer("replace", {"Current": self.current, "Addresses": [ip]})
        self.start_seat("pg-a")
        self.peer("before", {})
        # Agent mTLS has succeeded from this same network namespace. A standby
        # may refuse TCP or close after accept, but must never forward SQL.
        result = self.d.run("probe", "python3", "-I", "-c", """
import socket
try:
    with socket.create_connection(("pg-a",6401), timeout=2) as sock:
        sock.sendall(bytes.fromhex("0000000804d2162f"))
        if sock.recv(1):
            raise RuntimeError("replacement A admitted SQL")
except (ConnectionRefusedError,ConnectionResetError,BrokenPipeError):
    pass
print("closed")
""")
        require(result == "closed" and self.term("pg-b") == self.current, "A replacement was not fenced")
        self.lab.log("fresh A identity authenticated with B still pinned, A write ingress closed")
        return dict(seat="A", freshIdentity=True, agentPid=self.pids["pg-a"], allHeartbeats=True,
                    refusedSQL=True, leaseOwner="B")
