"""Single-writer K3s compute pool. Existing workers are parked, never deleted."""
import argparse
from contextlib import ExitStack, nullcontext
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import re
import secrets
import stat
import subprocess
import sys
import time
import tempfile

sys.path.insert(0, str(Path(__file__).resolve().parent))
import capacity
import compute_control
import checkpoint
import compute_nodes as nodes
import ecs
import ess
import ess_budget
import ess_stage
import ess_firewall
from scaling_group import ScalingGroup
import release
import workloads


def require(condition, message):
    if not condition:
        raise ValueError(message)


def unique(pairs):
    result = dict(pairs)
    require(len(result) == len(pairs), "duplicate policy field")
    return result


CLOUD_PINS = ("ecs-console", "ecs-identity")


def provider(cfg, *, signed_identity=False):
    if "ess" in cfg:
        require("anchor" in cfg and "ecsTemplates" not in cfg, "ESS needs an anchor and a fixed configuration")
        if cfg["ess"] == {}:
            from project_ess_cloud import WorkerQuote
            WorkerQuote(cfg["ecs"], cfg["cluster"])
            require(ecs.matches(cfg["ecs"]["imageId"], ess.PUBLIC_IMAGE)
                    and cfg.get("join", {}).get("knownHosts") == "ecs-identity",
                    "new ESS groups require signed worker identity")
            return None
        cloud = ess.ESS(cfg["ecs"], cfg["cluster"], cfg["ess"])
        if signed_identity:
            require(cloud.stage_public and cfg["join"]["knownHosts"] in CLOUD_PINS,
                    "signed identity requires public ESS with cloud pinning")
        if signed_identity or (isinstance(cfg.get("join"), dict) and cfg["join"].get("knownHosts") == "ecs-identity"):
            cloud.identity_anchor = cfg["anchor"]["ip"]
        return cloud
    require(not signed_identity, "signed identity requires ESS")
    return ecs.ECS(cfg["ecs"], cfg["cluster"])


def validate(cfg):
    fields = {"cluster", "minNodes", "maxNodes", "workers"}
    optional = {"starter", "proactive", "ess", "ecsTemplates", "anchor", "upWindows", "downWindows", "cooldown", "ecs", "join", "maxMonthlyCents"}
    require(isinstance(cfg, dict) and fields <= cfg.keys() <= fields | optional, "unexpected policy fields")
    require(isinstance(cfg["cluster"], str) and re.fullmatch("[A-Za-z0-9-]{1,64}", cfg["cluster"]), "invalid cluster UID")
    for field in ("minNodes", "maxNodes", "upWindows", "downWindows", "cooldown", "maxMonthlyCents"):
        require(type(cfg.get(field, 1)) is int and cfg.get(field, 1) > 0, "invalid " + field)
    if "starter" in cfg:
        require(cfg["starter"] is True and "anchor" in cfg and cfg["minNodes"] >= 2,
                "starter requires a protected pair")
    require(type(cfg.get("proactive", False)) is bool, "invalid proactive mode")
    require(cfg["minNodes"] <= cfg["maxNodes"] <= 100, "invalid node bounds")
    workers = cfg["workers"]
    require(isinstance(workers, list), "workers must be a list")
    protected = [cfg["anchor"]] if "anchor" in cfg else []
    for w in workers + protected:
        require(isinstance(w, dict) and set(w) == {"name", "ip", "uid"} and all(isinstance(v, str) and v for v in w.values())
                and re.fullmatch(workloads.LABEL, w["name"]) and
                any(ipaddress.ip_address(w["ip"]) in network for network in nodes.PRIVATE), "invalid worker")
    for key in ("name", "ip", "uid"):
        require(len({w[key] for w in workers + protected}) == len(workers + protected), "duplicate worker")
    if "ecsTemplates" in cfg:
        templates = cfg["ecsTemplates"]
        require("anchor" in cfg and "ecs" in cfg and isinstance(templates, dict) and 1 <= len(templates) <= 12,
                "templates require an anchored ECS pool and 1..12 alternatives")
        for label, item in templates.items():
            require(isinstance(label, str) and re.fullmatch(workloads.LABEL, label) and label != "default",
                    "invalid resource template name")
            ecs.ECS(item, cfg["cluster"])
            require(item["currency"] == cfg["ecs"]["currency"] and item["profile"] == cfg["ecs"]["profile"],
                    "template must retain account and currency")
    if "ecs" in cfg:
        require("maxMonthlyCents" in cfg and "join" in cfg, "ECS requires a budget and join settings")
        cloud = provider(cfg)
        join = cfg["join"]
        require(isinstance(join, dict) and set(join) == {"server", "digest", "tokenFile", "identityFile", "knownHosts"}
                and re.fullmatch(r"https://[A-Za-z0-9][A-Za-z0-9.-]*:6443", join["server"])
                and re.fullmatch("[a-f0-9]{64}", join["digest"]), "invalid join settings")
        if join.get("knownHosts") in CLOUD_PINS and cfg.get("ess") != {}:
            require(isinstance(cloud, ess.ESS) and cloud.stage_public, "cloud pinning requires ESS Ubuntu")
        for key in ("identityFile", "knownHosts", "tokenFile"):
            if key == "knownHosts" and join[key] in CLOUD_PINS:
                continue
            require(re.fullmatch(r"/[a-zA-Z0-9_./-]+", join[key]), "absolute credential paths required")
    else:
        require("ess" not in cfg and "join" not in cfg and "maxMonthlyCents" not in cfg, "no cloud provider configured")


def initial_policy(cluster, inventory, *, starter=False):
    require(len(inventory) == 1, "expected a single initial K3s server")
    node = inventory[0]
    require(node["control"] and node["ready"] and node["schedulable"],
            "initial server must be ready and schedulable")
    cfg = dict(cluster=cluster, anchor={k: node[k] for k in ("name", "uid", "ip")},
               workers=[], minNodes=1, maxNodes=3)
    if starter:
        cfg.update(starter=True,minNodes=2)
    validate(cfg)
    return cfg


def credentials(cfg, *, ephemeral=False):
    for key in ("identityFile", "knownHosts", "tokenFile"):
        if ephemeral and key == "tokenFile":
            continue
        if key == "knownHosts" and cfg[key] in CLOUD_PINS:
            continue
        path = Path(cfg[key])
        info = path.lstat()
        require(path.resolve(strict=True) == path and stat.S_ISREG(info.st_mode) and
                info.st_uid == os.geteuid() and stat.S_IMODE(info.st_mode) in (0o600, 0o400)
                and info.st_nlink == 1 and info.st_size, "expected private " + key)
    if ephemeral:
        return None
    token = Path(cfg["tokenFile"]).read_bytes()
    require(len(token) <= 4096 and re.fullmatch(rb"K10[0-9a-f]{64}::[!-~]+\n?", token), "invalid join token")
    return token


class BootstrapUncertain(ValueError):
    pass


def join_worker(cfg, name, ip, *, server=False, stage_instance=None, worker_bundle=None, ephemeral_kubeconfig=None):
    require(not ephemeral_kubeconfig or not server, "bootstrap credentials are agent-only")
    require(re.fullmatch("sbi-[0-9a-f]{16}", name) and
            any(ipaddress.ip_address(ip) in net for net in nodes.PRIVATE), "invalid worker endpoint")
    require(cfg["knownHosts"] not in CLOUD_PINS, "missing pinned worker key")
    if worker_bundle:
        require(stage_instance and not server, "worker-only bundle")
        cfg = dict(cfg, digest=worker_bundle[1])
    # Never copy the private key or pass the token in the shell command.
    role = "join-server" if server else "join-agent"
    remote = ('set -eu; umask 077; test "$(hostname)" = ' + name +
              '; f=$(mktemp /run/sbi.XXXXXXXX); trap \'rm -f "$f"\' EXIT; cat >"$f"; '
              'bash /opt/sbi/scripts/install-supabase-node.sh k3s ' + role + ' --bundle /opt/sbi/offline '
              '--digest ' + cfg["digest"] + ' --server ' + cfg["server"] + ' --token-file "$f"')
    cmd = ["ssh", "-F", "/dev/null", "-oBatchMode=yes", "-oIdentitiesOnly=yes",
           "-oStrictHostKeyChecking=yes", "-oUserKnownHostsFile=" + cfg["knownHosts"],
           "-oGlobalKnownHostsFile=/dev/null", "-oConnectTimeout=10", "-i", cfg["identityFile"],
           "root@" + ip, remote]
    try:
        token = credentials(cfg, ephemeral=bool(ephemeral_kubeconfig))
        with tempfile.TemporaryDirectory(dir="/tmp") if worker_bundle else nullcontext(None) as private:
            if private:
                cmd[1:1] = ess_stage.multiplex(Path(private)/"ssh")
            if stage_instance is not None:
                require(not server and ess.ESS.node_name(stage_instance) == name, "wrong ESS target")
                ess_stage.stage(cmd[:-1], stage_instance, cfg["digest"], worker_bundle[0] if worker_bundle else ess_stage.ROOT)
            if ephemeral_kubeconfig:
                result = subprocess.run(["k3s", "token", "create", "--ttl", "15m",
                                         "--kubeconfig", str(ephemeral_kubeconfig)],
                                        stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                                        stderr=subprocess.DEVNULL, timeout=30)
                require(result.returncode == 0 and re.fullmatch(
                    rb"K10[0-9a-f]{64}::[a-z0-9]{6}\.[a-z0-9]{16}\n?", result.stdout),
                    "unable to issue short-lived K3s agent credential")
                token = result.stdout
            subprocess.run(cmd, input=token, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                           timeout=600, check=True)
    except (OSError, subprocess.SubprocessError):
        raise BootstrapUncertain("worker bootstrap failed or uncertain; check SSH trust and retry this operation") from None


def wait_schedulable(call, name, ip):
    # Ready can precede removal of startup taints. Never uncordon or tolerate them.
    deadline = time.monotonic() + 60
    live = nodes.verify(call, name, ip)
    uid = live["uid"]
    while not live["schedulable"]:
        require(not live["cordoned"], "worker cordoned during join")
        require(time.monotonic() < deadline, "worker not schedulable after 60s")
        time.sleep(1)
        live = nodes.verify(call, name, ip, uid)
    return live


def pin(worker):
    return worker["name"], worker["ip"], worker["uid"]


def timestamp(now):
    return time.strftime("%Y-%m", time.gmtime(now))


def decision(obs, previous, now, cfg, *, min_interval=5):
    # Polling metrics-server twice can return the same CPU observation.
    # A cached observation cannot advance the purchase or retirement window.
    stamp = obs.get("sampledAt")
    hot = obs["signal"] == "up" and "sampleEnd" in obs
    if obs["signal"] == previous.get("signal") == "up" and (
            hot != ("sampleEnd" in previous) or obs.get("component") != previous.get("component")):
        # Never combine Pending, REST CPU and Functions CPU into one streak.
        previous = dict(previous, signal="hold", windows=0)
    if (stamp is not None and previous.get("signal") == obs["signal"]
            and stamp <= previous.get("sampleEnd", previous.get("sampledAt", -1))
            and now >= previous["lastSample"]):
        return "hold", dict(previous)
    # Proactive mode requires ten elapsed minutes of low demand. A sample
    # count alone is unsafe when tick is invoked more often than run.
    windows = cfg.get("upWindows", 3)
    action, history = capacity.decide(obs, previous, now, max(2, windows) if hot else windows,
                                      cfg.get("downWindows", 12), cfg.get("cooldown", 300),
                                      min_interval=min_interval)
    if stamp is not None and history["signal"] == obs["signal"] and history["lastSample"] == now:
        history["sampledAt"] = stamp
        if hot:
            history.update(sampleEnd=obs["sampleEnd"], component=obs["component"])
    if cfg.get("proactive") and history["signal"] == "down":
        history["idleSince"] = previous.get("idleSince", now) if previous.get("signal") == "down" and (
            0 <= now - previous.get("lastSample", now) <= 90) else now
        if now - history["idleSince"] < 600:
            action = "hold"
    return action, history


def observe_run(call, namespace, name, uid, interval):
    """Report recommendations without constructing any cloud provider or pool."""
    def read(verb, *args):
        require(verb == "get", "observer only permits get")
        return call(verb, *args)

    history = {}
    cfg = dict(proactive=True, downWindows=(600 + interval - 1) // interval + 1)
    while True:
        started = time.monotonic()
        live = json.loads(read("get", "namespace/kube-system", "-o", "json"))
        require(live["metadata"]["uid"] == uid, "wrong Kubernetes cluster")
        obs = capacity.observe(read, namespace, name, proactive=True)
        now = time.time()
        action, history = decision(obs, history, now, cfg)
        print(json.dumps(dict(obs, at=now, preview=True, action=action, windows=history["windows"])),
              flush=True)
        time.sleep(max(0, interval - (time.monotonic() - started)))


class Pool:
    def __init__(self, call, journal, cfg, ns, app, cloud=None):
        self.call, self.journal, self.cfg, self.ns, self.app, self.cloud = call, journal, cfg, ns, app, cloud
        self.project_hpa = None
        self.db_aware_hpa = False
        self.fast_rest_hpa = False
        self.prewarm_rest = False
        self.no_purchase = False
        self.project_ips = set()
        self.manage_peers = False
        self.ephemeral_kubeconfig = None
        self.worker_bundle = None
        self.group = cloud if isinstance(cloud, ScalingGroup) else None
        self.data = journal.read() if journal else None
        identity = hashlib.sha256(json.dumps(cfg, sort_keys=True).encode()).hexdigest()
        if self.data is None:
            self.data = dict(operation=secrets.token_hex(16), identity=identity, namespace=ns, name=app, workers=[], pending=None,
                             history={}, month="", reserved=0, events=[])
        require((identity, ns, app) == (self.data["identity"], self.data["namespace"], self.data["name"]),
                "policy or application changed; restore the original controller configuration")

        if "essBinding" in self.data:
            binding = self.data["essBinding"]
            self.cfg = cfg = dict(cfg, ecs=binding["ecs"], ess=binding["ess"])
            self.group = self.cloud = provider(cfg)

        if "limits" in self.data:
            limits = self.data["limits"]
            self.cfg = dict(cfg, **compute_control.limits(cfg, limits["maxNodes"], limits["maxMonthlyCents"]))

        if "scalingWindows" in self.data:
            self.cfg = dict(self.cfg, **compute_control.deployment_windows(self.data["scalingWindows"]))
        selected = self.data.get("template", "default")
        if selected != "default":
            require(selected in cfg.get("ecsTemplates", {}), "unknown resource template")
            self.select_template(cfg["ecsTemplates"][selected])

    def select_template(self, spec):
        if self.cloud is not None:
            self.cloud = ecs.ECS(spec, self.cfg["cluster"])
        self.cfg = dict(self.cfg, ecs=spec)

    def save(self):
        self.journal.write(self.data)

    def claim(self, system, preview=False):
        # A second state directory must never start its own spending ledger.
        key = "sbi-compute-owner"
        record = {k: self.data[k] for k in ("operation", "identity", "namespace", "name")}
        raw = system("get", "configmap/" + key, "--ignore-not-found", "-o", "json")
        if not raw.strip():
            if preview:
                return
            self.save()
            obj = dict(apiVersion="v1", kind="ConfigMap", immutable=True,
                       metadata=dict(name=key, namespace="kube-system"), data=record)
            raw = system("create", "-f", "-", "-o", "json", body=json.dumps(obj).encode())
        live = json.loads(raw)
        require(live.get("immutable") is True and live.get("data") == record and
                not live["metadata"].get("deletionTimestamp"), "different or terminating ECS controller")

    def event(self, action, worker, now):
        self.data["events"] = (self.data["events"] + [dict(at=now, action=action, name=worker["name"])])[-100:]
        self.save()

    def start(self, action, worker, now):
        self.data["pending"] = {"action": action, "worker": dict(worker)}
        self.event(action, worker, now)

    def inspect_worker(self, w):
        if self.group is not None:
            return self.group.inspect_worker(w)
        return self.cloud.inspect(w["operation"], w["name"], w["id"])

    def refresh_peers(self, joining=None, exclude=None):
        if not self.manage_peers:
            return
        require(isinstance(self.group, ess.ESS), "firewall requires ESS")
        peers = []
        for w in self.data["workers"]:
            if w["id"] == exclude:
                continue
            info = self.group.inspect_worker(w)
            require(info and info["status"] == "Running" and info["ip"] == w["ip"],
                    "ESS firewall membership drift")
            peers.append(w["ip"])
        if joining:
            peers.append(joining)
        ess_firewall.refresh(self.cfg["cluster"], self.cfg["anchor"]["ip"], peers)

    def project_inventory(self):
        """Count only pinned project members outside the separately budgeted ESS pool."""
        from cluster_join import OWNER, PROJECT, ROLE
        db = json.loads(self.call("get", "deployment/" + self.app + "-pg", "-o", "json"))["metadata"]
        require(db["namespace"] == self.ns and db["name"] == self.app + "-pg" and db["uid"]
                and not db.get("deletionTimestamp") and db["annotations"][OWNER] == self.project_hpa,
                "project identity changed")
        entries = nodes._inventory(self.call)
        inventory = {n["name"]:n for n, _ in entries}
        anchor = self.cfg["anchor"]
        managed = self.data["workers"] + ([self.data["pending"]["worker"]] if self.data["pending"] else [])
        protected = []
        permanent = []
        for n, obj in entries:
            if n["name"] == anchor["name"] or any(n["name"] == w["name"] for w in managed):
                continue
            labels = obj["metadata"]["labels"]
            role = labels.get(ROLE, "worker")
            require(labels.get(PROJECT) == self.project_hpa and n["ready"] and n["ip"]
                    and ((n["control"] and role in ("mixed", "standby", "witness"))
                         or (not n["control"] and role == "worker")), "unverified project node")
            if n["control"]:
                protected.append({k:n[k] for k in ("name", "ip", "uid")})
            if n["schedulable"] and role in ("mixed", "worker"):
                permanent.append(n)
        if self.data.get("cores"):
            require(sorted(map(pin, protected)) == sorted(map(pin, self.data["cores"])), "core binding changed")
        self.check_cores(inventory, protected)
        self.project_ips = {c["ip"] for c in protected}
        # maxWorkers in Manager is maxNodes - minNodes. Manually admitted nodes
        # never consume a paid worker slot and are never eligible for release.
        return inventory, 1 + len(permanent) + self.cfg["maxNodes"] - self.cfg["minNodes"]

    def demand(self, controls=None):
        proactive = self.cfg.get("proactive", False)
        if not self.project_hpa:
            if not proactive:
                return capacity.observe(self.call, self.ns, self.app, proactive=False)
            seats = self.cfg["workers"] + self.data["workers"]
            if "anchor" in self.cfg:
                seats = [self.cfg["anchor"], *seats]
            return capacity.observe(self.call, self.ns, self.app, proactive=True, seats=seats)
        pending = self.data["pending"]
        workers = [w for w in self.data["workers"] if not pending or w["id"] != pending["worker"].get("id")]
        return capacity.project_observe(self.call, self.ns, self.app, self.cfg["anchor"],
                                        self.project_hpa, workers, proactive, controls=controls)

    def guarded_demand(self, now, preview=False):
        controls = {} if self.db_aware_hpa and self.project_hpa and not self.data["pending"] else None
        obs = self.demand(controls) if controls is not None else self.demand()
        if not self.project_hpa:
            return obs
        result, state = capacity.guard_project(self.call, self.ns, self.app, self.project_hpa,
                                               obs, self.data.get("poolGuard", {}), now)
        if controls is not None:
            # Missing application metrics during a scale transition must not
            # refresh this lease. Never extend it across a writer change.
            previous = self.data.get("poolGuard", {})
            last_hot = previous.get("restHotAt")
            grace = (last_hot is not None and 0 <= now - last_hot <= 25
                     and previous.get("uid") == state.get("uid") and self.fast_rest_hpa
                     and result["database"]["status"] == "healthy")
            capacity.guard_rest_growth(self.call, self.app, self.data["operation"], controls, result, preview,
                                       fast=self.fast_rest_hpa, grace=grace)
            if self.prewarm_rest:
                capacity.prewarm_rest(self.call, self.app, self.project_hpa, controls, result, preview)
            if result["restGrowth"] in ("accelerate", "accelerated"):
                state["restHotAt"] = now
            elif grace and result["restGrowth"] in ("grace", "unavailable"):
                state["restHotAt"] = last_hot
        if not preview:
            self.data["poolGuard"] = state
            if self.data["pending"]:
                self.save()
        return result

    def place(self, worker, remove=False):
        import project_balance
        project_balance.ess_change(self.call, self.ns, self.app, worker, self.cfg["anchor"],
                                   operation=self.project_hpa, remove=remove)

    def join(self, w, info):
        w["ip"] = info["ip"]
        self.save()
        self.refresh_peers(joining=w["ip"])
        options = {}
        if self.ephemeral_kubeconfig:
            options["ephemeral_kubeconfig"] = self.ephemeral_kubeconfig
        if isinstance(self.cloud, ess.ESS) and self.cloud.stage_public:
            options["stage_instance"] = w["id"]
            if self.worker_bundle:
                options["worker_bundle"] = self.worker_bundle
        join = self.cfg["join"]
        if join.get("knownHosts") in CLOUD_PINS:
            try:
                key = self.cloud.worker_key(w["id"], w["ip"])
            except ess.IdentityPending:
                return False
            with tempfile.NamedTemporaryFile(mode="w") as hosts:
                hosts.write(w["ip"] + " " + key + "\n")
                hosts.flush()
                join_worker(dict(join, knownHosts=hosts.name), w["name"], w["ip"], **options)
        else:
            join_worker(join, w["name"], w["ip"], **options)
        live = wait_schedulable(self.call, w["name"], w["ip"])
        w["uid"] = live["uid"]
        return True

    def advance(self, now):
        op = self.data["pending"]
        action, w = op["action"], op["worker"]
        base = self.call, self.ns, self.app
        if action == "creating":
            require(not self.no_purchase, "purchases disabled for this process")
            # Reuse the persisted token if the creation reply was lost.
            require(0 <= now - w["started"] < 1800, "stale create attempt; reconcile cloud inventory")
            if self.group is not None:
                w["activity"] = self.group.submit(w["operation"])
                self.start("provisioning", w, now)
                return "provisioning"
            found = self.cloud.ensure(w["operation"], w["name"])
            w["id"] = found["id"]
            self.start("joining", w, now)
            return "joining"
        if action == "provisioning":
            ident = self.group.resolve(w["activity"])
            if not ident:
                return action
            w["id"] = ident
            w["name"] = self.group.node_name(ident)
            self.start("joining", w, now)
            return "joining"
        if action == "joining":
            info = self.inspect_worker(w)
            require(info is not None, "created ECS not visible; do not replace it")
            if info["status"] != "Running" or not info["ip"]:
                return action
            require(w.get("ip", info["ip"]) == info["ip"], "worker address changed")
            if "anchor" in self.cfg:
                require(info["ip"] not in {*self.project_ips, self.cfg["anchor"]["ip"], *(n["ip"] for n in self.data.get("cores", []))},
                        "initial server or core protected")
            if self.project_hpa and w.get("uid"):
                nodes.verify(self.call, *pin(w))
            elif not self.join(w, info):
                return action
            if self.project_hpa:
                self.save()
                self.place(w)
            self.data["workers"].append(w)
        elif action == "resuming":
            nodes.resume(*base, *pin(w))
            if self.project_hpa:
                self.place(w)
        elif action == "draining":
            if self.project_hpa and not op.get("evacuated"):
                if not nodes.can_withdraw(*base, *pin(w)):
                    return action
                self.place(w, remove=True)
                op["evacuated"] = True
                self.save()
            if not nodes.drain(*base, *pin(w)):
                return action
            if "id" in w:
                require(nodes.drained(*base, *pin(w)), "worker no longer drained")
                self.start("releasing", w, now)
                return self.advance(now)
        elif action == "releasing":
            info = self.inspect_worker(w)
            if info and (info["status"] == "Running" or (self.group is not None and not w.get("removal"))):
                require(nodes.drained(*base, *pin(w)), "worker no longer drained")
            if self.group is not None:
                if info and info["status"] != "Running" and not w.get("removal"):
                    return action
                if not self.group.remove_worker(w):
                    self.save()
                    return action
            elif not self.cloud.release(w["operation"], w["name"], w["id"], expected_ip=w["ip"]):
                return action
            self.start("removing", w, now)
            return self.advance(now)
        elif action == "removing":
            self.refresh_peers(exclude=w["id"])
            if not nodes.remove(*base, *pin(w), released=True):
                return action
            original, = [item for item in self.data["workers"] if pin(item) == pin(w) and item["id"] == w["id"]]
            if "ess" in self.cfg:
                ess_budget.settle(self.data, original, self.cfg["ecs"]["maxHourlyCents"], now)
            self.data["workers"].remove(original)
        else:
            raise ValueError("unknown checkpoint phase")
        self.data.update(pending=None, history={"lastChange": now})
        self.event(action + "-complete", w, now)
        return action + "-complete"

    def pause(self, paused, now):
        require(paused or self.cfg.get("ess") != {}, "unbound ESS controller")
        require(paused or not self.data.get("shrinking"), "core retirement incomplete")
        require(paused or not self.data.get("coreBuild") or self.data["coreBuild"].get("complete"),
                "core enrollment incomplete")
        if self.data.get("paused", False) != paused:
            self.data["paused"] = paused
            self.data["revision"] = self.data.get("revision", 0) + 1
            self.data["history"].update(signal="hold", windows=0)
            self.event("paused" if paused else "resumed", {"name": self.app}, now)
        return dict(paused=paused, pending=(self.data["pending"] or {}).get("action"))

    def check_cores(self, inventory, cores):
        protected = [self.cfg["anchor"], *cores]
        actual = {n["name"] for n in inventory.values() if n.get("control")}
        require(actual == {n["name"] for n in protected}, "control membership changed; freeze compute")
        owned = self.cfg["workers"] + self.data["workers"]
        if self.data["pending"]:
            owned = owned + [self.data["pending"]["worker"]]
        for core in protected:
            live = inventory[core["name"]]
            require(live["ready"] and pin(live) == pin(core), "core unavailable or replaced")
            require(not any(w.get(k) == core[k] for w in owned for k in core),
                    "initial server or core protected")
            require(sum(n.get("ip") == core["ip"] for n in inventory.values()) == 1,
                    "ambiguous core address")

    def bind_cores(self, cores, now):
        if self.data.get("coreBuild"):
            members = self.data["coreBuild"]["members"]
            require(len(members) == 2 and all("uid" in m for m in members)
                    and sorted(pin(m) for m in members) == sorted(pin(c) for c in cores),
                    "core enrollment mismatch")
        require("anchor" in self.cfg and self.data.get("paused") and not self.data["pending"],
                "pause anchored compute with no pending changes")
        require(isinstance(cores, list) and len(cores) == (1 if self.cfg.get("starter") else 2), "unexpected number of cores")
        validate(dict(self.cfg, workers=self.cfg["workers"] + cores))
        cores = sorted(cores, key=pin)
        require(self.data.get("cores", cores) == cores, "core replacement requires recovery")
        self.check_cores({n["name"]: n for n in nodes.discover(self.call)}, cores)
        require(self.call("get", "--raw=/readyz").strip() == b"ok", "control plane not ready")
        if "cores" not in self.data:
            self.data.update(cores=cores, revision=self.data.get("revision", 0)+1)
            self.event("cores-bound", {"name":self.app}, now)
        return dict(cores=cores, paused=True)

    def tick(self, now, preview=False):
        cfg, data = self.cfg, self.data
        if data.get("paused") and not (preview and self.project_hpa):
            return dict(action="paused", pending=(data["pending"] or {}).get("action"))
        require(cfg.get("ess") != {}, "unbound ESS controller")
        ceiling = cfg["maxNodes"]
        if self.project_hpa:
            inventory, ceiling = self.project_inventory()
        else:
            inventory = {n["name"]: n for n in nodes.discover(self.call)}
        if "anchor" in cfg:
            anchor = cfg["anchor"]
            live = inventory.get(anchor["name"])
            require(live and live["control"] and live["ready"] and live["schedulable"]
                    and pin(live) == pin(anchor), "initial server unavailable or replaced")
            if not self.project_hpa:
                self.check_cores(inventory, data.get("cores", []))
        active = sum(n["schedulable"] for n in inventory.values())
        allocated = len(inventory)
        if self.project_hpa:
            # A cordoned or retiring paid host still consumes a worker slot.
            allocated = active + sum(not inventory[w["name"]]["schedulable"]
                                     for w in data["workers"] if w["name"] in inventory)
        result = dict(active=active, action="hold")
        pending = data["pending"]
        if preview and data.get("paused"):
            return dict(result, **self.guarded_demand(now, preview), paused=True, ceiling=ceiling)
        if preview and pending:
            return dict(result, action="reconcile", pending=pending["action"])
        if pending and (pending["action"] == "provisioning" or
                        (pending["action"] == "releasing" and pending["worker"].get("removal"))):
            return dict(result, action=self.advance(now))
        if pending and "anchor" in cfg and pending["action"] in ("creating", "releasing"):
            # A retry may still be the first successful cloud mutation.
            creating = pending["action"] == "creating"
            worker = pending["worker"]
            if creating:
                matches = [] if self.group is not None else [
                    row for row in self.cloud.inventory() if row["operation"] == worker["operation"]]
                if matches:
                    require(len(matches) == 1 and matches[0]["hostname"] == worker["name"],
                            "ambiguous pending instance")
                    self.start("joining", dict(worker, id=matches[0]["id"]), now)
                    return dict(result, action="joining")
                if not data.get("purchases", True):
                    return dict(result, reason="purchases revoked; reconcile existing operation")
                require(allocated < ceiling and timestamp(now) == data["month"],
                        "capacity limit or reservation expired; reconcile pending creation")
            else:
                instance = self.inspect_worker(worker)
                if instance is None:
                    self.start("removing", worker, now)
                    return dict(result, action="removing")
                require(active - int(inventory[worker["name"]]["schedulable"]) >= cfg["minNodes"],
                        "capacity floor")
            obs = self.guarded_demand(now, preview)
            if obs["signal"] != ("up" if creating else "down"):
                if self.project_hpa:
                    return dict(result, **obs)
                return dict(result, reason="pending cloud change requires current demand")
        if pending and pending["action"] in ("creating", "joining", "releasing", "removing"):
            result["action"] = self.advance(now)
            return result
        pool = cfg["workers"] + data["workers"]
        for w in pool:
            live = inventory.get(w["name"])
            require(live and not live["control"] and live["ready"] and pin(live) == pin(w),
                    "configured worker replaced, protected or unavailable")
        if not preview:
            if not pending or pending["action"] != "removing":
                self.refresh_peers()
            nodes.prefer_removal(self.call, self.ns, self.app, {w["name"]: w["uid"] for w in pool})
        obs = self.guarded_demand(now, preview)
        result.update(obs)
        if pending:
            if pending["action"] == "draining" and obs["signal"] != "down":
                if obs["signal"] == "up":
                    self.start("resuming", pending["worker"], now)
                else:
                    return result
            w = data["pending"]["worker"]
            if data["pending"]["action"] == "draining":
                require(active - int(inventory[w["name"]]["schedulable"]) >= cfg["minNodes"], "capacity floor")
            result["action"] = self.advance(now)
            return result
        # Faster HPA polling must not compress the default 15s ESS windows.
        action, history = decision(obs, data["history"], now, cfg,
                                   min_interval=15 if self.fast_rest_hpa else 5)
        if not preview:
            data["history"] = history
            self.save()
        if action == "up" and active < ceiling:
            spare = next((w for w in cfg["workers"] if inventory[w["name"]]["cordoned"]), None)
            if spare:
                if preview:
                    return dict(result, action="resume", worker=spare["name"])
                self.start("resuming", spare, now)
            elif self.cloud and allocated < ceiling:
                if self.no_purchase:
                    return dict(result, reason="purchases disabled for this process", requested="create")
                if not data.get("purchases", True):
                    return dict(result, reason="purchases revoked")
                if preview:
                    return dict(result, action="create", **self.budget(now))
                self.reserve(now)
            else:
                return dict(result, reason="no spare capacity or cloud limit")
        elif action == "down" and active > cfg["minNodes"]:
            selected = next((w for w in reversed(pool) if inventory[w["name"]]["schedulable"]), None)
            if not selected:
                return dict(result, reason="no dedicated worker to park")
            if preview:
                return dict(result, action="drain", worker=selected["name"], paid="id" in selected)
            self.start("draining", selected, now)
        else:
            return result
        result["action"] = self.advance(now)
        return result

    def budget(self, now):
        require(self.cloud is not None and self.data.get("purchases", True), "cloud disabled")
        cfg, data = self.cfg, self.data
        known = {(w["id"], w["operation"], w["name"], w["ip"]) for w in data["workers"]}
        if self.group is not None:
            self.group.check_inventory(data["workers"])
        else:
            observed = {(w["id"], w["operation"], w["hostname"], w["ip"]) for w in self.cloud.inventory()}
            require(known == observed, "cloud inventory drift; reconcile before creating")
        credentials(cfg["join"], ephemeral=bool(self.ephemeral_kubeconfig))
        if isinstance(self.cloud, ess.ESS) and self.cloud.stage_public:
            if self.worker_bundle:
                ess_stage.verify(self.worker_bundle[1], self.worker_bundle[0])
            else:
                ess_stage.verify(cfg["join"]["digest"])
        rate = cfg["ecs"]["maxHourlyCents"]
        require(self.cloud.quote() <= rate, "hourly budget exceeded")
        month = timestamp(now)
        require(month >= data["month"], "clock moved backwards")
        reserved = data["reserved"] if month == data["month"] else len(known) * rate * 744
        if "ess" in cfg:
            reserved, _ = ess_budget.current(data, rate, now)
            total = reserved + ess_budget.next_reservation(rate, now)
        else:
            total = reserved + rate * 744
        require(total <= cfg["maxMonthlyCents"], "monthly budget exceeded")
        return dict(month=month, reservedCents=reserved, afterCents=total,
                    remainingCents=cfg["maxMonthlyCents"] - total)

    def reserve(self, now):
        require(not self.no_purchase, "purchases disabled for this process")
        budget = self.budget(now)
        entry = {}
        if "ess" in self.cfg:
            _, self.data["estimatedCents"] = ess_budget.current(self.data, self.cfg["ecs"]["maxHourlyCents"], now)
            entry["heldCents"] = budget["afterCents"] - budget["reservedCents"]
        self.data.update(month=budget["month"], reserved=budget["afterCents"])
        operation = secrets.token_hex(16)
        self.start("creating", dict(name="sbi-" + operation[:16], operation=operation, started=now, **entry), now)


def poll_delay(cloud, action, interval):
    if isinstance(cloud, ess.ESS) and cloud.identity_anchor and action in ("provisioning", "joining"):
        return 1
    return interval


def controller_client(args, namespace):
    cli = release.kubectl(args.kubeconfig, namespace)
    if args.action == "run" and args.project_hpa:
        try:
            import compute_reads
        except ModuleNotFoundError as error:
            # Old bundles may only have the CLI adapter.
            if error.name != "compute_reads":
                raise
        else:
            return compute_reads.wrap(args.kubeconfig, namespace, cli)
    return cli


def main():
    p = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    p.add_argument("action", choices=("observe-run", "ess-check", "bind-cores", "initial-policy", "inspect", "tick", "run", "status", "plan", "pause", "resume"))
    for k in ("namespace", "name"):
        p.add_argument("--" + k, required=True)
    p.add_argument("--state", type=Path)
    p.add_argument("--cores", type=Path)
    p.add_argument("--policy", type=Path)
    p.add_argument("--kubeconfig")
    p.add_argument("--no-purchase", action="store_true", help="report sustained demand without reserving or submitting purchases")
    p.add_argument("--prewarm-rest", action="store_true", help="add one REST replica at the start of a healthy transaction burst")
    p.add_argument("--fast-rest-hpa", action="store_true", help="shorten Manager REST scale-up delays under load")
    p.add_argument("--db-aware-hpa", action="store_true", help="suspend Manager REST HPA growth during writer pool pressure")
    p.add_argument("--project-hpa", help="bind Manager CPU autoscaling to this elastic-install operation ID")
    p.add_argument("--manager-socket", type=Path)
    p.add_argument("--start-paused", action="store_true", help="initialize a paused ESS ledger and restrict the socket to project policies")
    p.add_argument("--ephemeral-join-token", action="store_true", help="issue short-lived agent credentials at ESS bootstrap")
    p.add_argument("--manager-uid", type=int, help="owner of the restricted project ESS socket")
    p.add_argument("--manage-ess-peers", action="store_true", help="maintain the dedicated private nftables set")
    p.add_argument("--authorize-ecs", help="explicitly authorize paid lifecycle for this cluster UID")
    p.add_argument("--cluster-uid", help="pin the read-only observer to this Kubernetes cluster")
    p.add_argument("--starter", action="store_true", help="initial-policy only, protect two data nodes plus an external etcd voter")
    p.add_argument("--signed-identity", action="store_true", help="require signed ESS identity with the existing ledger")
    p.add_argument("--interval", type=int, default=15)
    a = p.parse_args()
    os.umask(0o077)
    try:
        require(not a.starter or a.action=="initial-policy", "--starter requires initial-policy")
        require(not a.signed_identity or a.action in ("run", "tick", "plan", "ess-check"),
                "signed identity requires an ESS lifecycle command")
        require(not a.ephemeral_join_token or a.start_paused, "temporary join credentials require paused ESS startup")
        require(not a.start_paused or (a.action == "run" and a.manager_socket and a.authorize_ecs),
                "paused ESS startup requires an authorized controller and a socket")
        require(a.manager_uid is None or (a.start_paused and 0 <= a.manager_uid < 2**31),
                "invalid ESS control user")
        require(not a.manage_ess_peers or (a.action == "run" and a.authorize_ecs),
                "managed firewall requires an authorized run")
        require(not a.prewarm_rest or a.fast_rest_hpa, "--prewarm-rest requires --fast-rest-hpa")
        require(not a.fast_rest_hpa or a.db_aware_hpa, "--fast-rest-hpa requires --db-aware-hpa")
        require(not a.db_aware_hpa or (a.project_hpa and a.action in ("plan", "run", "tick")),
                "--db-aware-hpa requires --project-hpa and plan, run or tick")
        require(a.project_hpa is None or (a.action in ("tick", "plan", "run", "ess-check")
                and re.fullmatch("[a-f0-9]{32}", a.project_hpa)), "invalid Manager HPA binding")
        workloads.render(a.namespace, a.name, "unused")
        if a.action == "observe-run":
            require(a.cluster_uid and re.fullmatch(r"[A-Za-z0-9-]{1,64}", a.cluster_uid)
                    and a.kubeconfig and 5 <= a.interval <= 60, "observer requires cluster UID, kubeconfig and 5..60 second interval")
            require(all(v is None for v in (a.authorize_ecs, a.policy, a.state, a.cores, a.manager_socket)),
                    "observer rejects cloud authorization, state, policy and control options")
            observe_run(release.kubectl(a.kubeconfig, a.namespace), a.namespace, a.name, a.cluster_uid, a.interval)
            return
        require(a.cluster_uid is None, "--cluster-uid is only for observe-run")
        if a.action == "status":
            require(a.state, "missing --state")
            record = checkpoint.snapshot(a.state)
            require(record and (record["namespace"], record["name"]) == (a.namespace, a.name),
                    "missing or mismatched pool")
            print(json.dumps(record))
            return
        if a.action in ("pause", "resume"):
            require(a.state and a.policy, "missing --state or --policy")
            cfg = json.loads(a.policy.read_text(), object_pairs_hook=unique)
            validate(cfg)
            require("anchor" in cfg, "pause requires an anchored policy")
            with checkpoint.locked(a.state, blocking=True) as journal:
                pool = Pool(None, journal, cfg, a.namespace, a.name)
                require(journal.read() is not None or a.action == "pause", "no controller state")
                print(json.dumps(pool.pause(a.action == "pause", time.time())))
            return
        require(a.kubeconfig and 5 <= a.interval <= 60, "explicit kubeconfig and 5..60 second interval required")
        call = controller_client(a, a.namespace)
        def cluster():
            return json.loads(call("get", "namespace/kube-system", "-o", "json"))["metadata"]["uid"]
        if a.action == "initial-policy":
            print(json.dumps(initial_policy(cluster(), nodes.discover(call),starter=a.starter), indent=2))
            return
        if a.action == "inspect":
            print(json.dumps(dict(cluster=cluster(), nodes=nodes.discover(call),
                                  demand=capacity.observe(call, a.namespace, a.name))))
            return
        require(a.policy and a.state, "missing --policy or --state")
        cfg = json.loads(a.policy.read_text(), object_pairs_hook=unique)
        validate(cfg)
        require(not a.project_hpa or ("ess" in cfg and not cfg["workers"] and cfg.get("proactive")),
                "Manager HPA requires a dedicated proactive ESS policy")
        if a.action == "bind-cores":
            require(a.cores and cluster() == cfg["cluster"], "expected --cores and matching cluster")
            cores = json.loads(a.cores.read_text(), object_pairs_hook=unique)
            with checkpoint.locked(a.state, blocking=True) as journal:
                pool = Pool(call, journal, cfg, a.namespace, a.name)
                print(json.dumps(pool.bind_cores(cores, time.time())))
            return
        cloud = None
        if "ecs" in cfg:
            require(a.action in ("plan", "ess-check") or a.authorize_ecs == cfg["cluster"], "ECS disabled without explicit cluster authorization")
            info = a.policy.lstat()
            require(stat.S_ISREG(info.st_mode) and info.st_uid == os.geteuid() and not info.st_mode & 0o022,
                    "expected a trusted ECS policy")
            system = controller_client(a, "kube-system")
            cloud = provider(cfg, signed_identity=a.signed_identity)
        else:
            require(not a.signed_identity and not a.authorize_ecs, "unexpected ECS authorization")
        if a.action in ("plan", "ess-check"):
            require(cluster() == cfg["cluster"], "wrong Kubernetes cluster")
            class Snapshot:
                def read(self):
                    return checkpoint.snapshot(a.state)
            pool = Pool(call, Snapshot() if a.state.exists() else None, cfg, a.namespace, a.name, cloud)
            pool.project_hpa = a.project_hpa
            pool.db_aware_hpa = a.db_aware_hpa
            pool.fast_rest_hpa = a.fast_rest_hpa
            pool.prewarm_rest = a.prewarm_rest
            pool.no_purchase = a.no_purchase
            if cloud:
                pool.claim(system, preview=True)
            if a.action == "ess-check":
                require(isinstance(cloud, ess.ESS) and not a.authorize_ecs, "expected read-only ESS policy")
                require(not pool.data["pending"], "reconcile pending operation before checking capacity")
                inventory = nodes.discover(call)
                require(any(n["control"] and n["ready"] and pin(n) == pin(cfg["anchor"]) for n in inventory),
                        "initial server unavailable or replaced")
                if pool.project_hpa:
                    live, limit = pool.project_inventory()
                    require(sum(n["schedulable"] for n in live.values()) < limit, "no room for another worker")
                else:
                    require(len(inventory) < pool.cfg["maxNodes"], "no room for another worker")
                budget = pool.budget(time.time())
                print(json.dumps(dict(preview=True, group=cloud.group, budget=budget,
                                      writePermissions="not tested")))
                return
            print(json.dumps(dict(pool.tick(time.time(), preview=True), preview=True)))
            return
        # Keep one scheduler across sleep intervals. Anchored policies also
        # allow local pause/resume between atomic reconciliation steps.
        require(not a.starter or a.action=="initial-policy", "--starter requires initial-policy")
        require(not a.signed_identity or a.action in ("run", "tick", "plan", "ess-check"),
                "signed identity requires an ESS lifecycle command")
        require(not a.manage_ess_peers or isinstance(cloud, ess.ESS), "firewall requires ESS")
        anchored = "anchor" in cfg
        owner = a.state.with_name(a.state.name + ".scheduler") if anchored else a.state
        require(not a.manager_socket or (anchored and a.action == "run" and os.geteuid() == 0),
                "Manager socket requires an anchored run as root")
        def factory(journal):
            pool = Pool(call, journal, cfg, a.namespace, a.name, cloud)
            pool.project_hpa = a.project_hpa
            pool.db_aware_hpa = a.db_aware_hpa
            pool.fast_rest_hpa = a.fast_rest_hpa
            pool.prewarm_rest = a.prewarm_rest
            pool.no_purchase = a.no_purchase
            pool.manage_peers = a.manage_ess_peers
            if a.ephemeral_join_token:
                pool.ephemeral_kubeconfig = a.kubeconfig
            return pool
        with checkpoint.locked(owner) as lock, ExitStack() as stack:
            if a.start_paused:
                require((isinstance(cloud, ess.ESS) or cfg.get("ess") == {}) and cfg["maxNodes"] > cfg["minNodes"],
                        "expected a dedicated ESS group with worker capacity")
                with checkpoint.locked(a.state, blocking=True) as journal:
                    initial = factory(journal)
                    if journal.read() is None:
                        initial.pause(True, time.time())
                    else:
                        try:
                            ess_budget.migrate(initial, time.time())
                        except (OSError, ValueError):
                            print("ESS reconciliation deferred; prior reservation retained", flush=True)
            stack.enter_context(compute_control.serve(a.manager_socket, a.state, factory, cfg,
                                ess_only=a.start_paused, uid=10001 if a.manager_uid is None else a.manager_uid))
            while True:
                with (checkpoint.locked(a.state, blocking=True) if anchored else nullcontext(lock)) as journal:
                    pool = factory(journal)
                    if not pool.data.get("paused"):
                        require(cluster() == cfg["cluster"], "wrong Kubernetes cluster")
                    try:
                        if pool.cloud and not pool.data.get("paused"):
                            pool.claim(system)
                        result = pool.tick(time.time())
                    except (ValueError, TypeError, KeyError, IndexError) as error:
                        pool = factory(journal)
                        pool.data["history"].update(signal="hold", windows=0)
                        pool.save()
                        if a.action == "tick":
                            raise
                        result = {"action": "blocked", "reason": str(error)}
                print(json.dumps(dict(result, at=time.time())), flush=True)
                if a.action == "tick":
                    break
                time.sleep(poll_delay(pool.cloud, result["action"], a.interval))
    except (ValueError, OSError, TypeError, KeyError, IndexError) as error:
        p.error(str(error))


if __name__ == "__main__":
    main()
