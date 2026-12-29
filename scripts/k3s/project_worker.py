"""One local project per socket. No HTTP listener or browser-supplied destinations."""
import fcntl
import argparse
import datetime
import hashlib
import json
import os
from pathlib import Path
import re
import socketserver
import subprocess
import sys
import tempfile
import threading
import uuid

sys.path.insert(0, str(Path(__file__).resolve().parent))
import release
import workloads


def require(ok):
    if not ok:
        raise ValueError("project identity or state mismatch")


def now():
    return datetime.datetime.now(datetime.timezone.utc).isoformat()


def persist(path, data):
    with tempfile.NamedTemporaryFile(mode="w", dir=path.parent, delete=False) as f:
        json.dump(data, f)
        f.flush()
        os.fsync(f.fileno())
    os.replace(f.name, path)


def digest(data):
    return hashlib.sha256(json.dumps(data, sort_keys=True, separators=(",", ":")).encode()).hexdigest()


def sources(config):
    result = {}
    for key, text in config["data"].items():
        if key == "main.index.ts":
            continue
        name, module = key.split(".", 1)
        require(re.fullmatch(workloads.LABEL, name) and name not in ("main", "health"))
        require(re.fullmatch(r"[a-zA-Z0-9_][a-zA-Z0-9_-]{0,62}\.ts", module))
        result.setdefault(name, {})[module] = text
    return result


def enable_dispatcher(items):
    config = items[0]
    data = config["data"]
    source = data["main.index.ts"]
    require(source.count("envVars:[]") == 1 and source.count("if(!await authorized(req))") == 1)
    # Pass only dedicated user variables. Never copy the verifier or the host environment.
    source = source.replace("envVars:[]", 'envVars:Object.entries(Deno.env.toObject()).filter(([k])=>/^SBI_FN_[A-Z][A-Z0-9_]{0,62}$/.test(k)).map(([k,v])=>[k.slice(7),v])')
    import v3_function_logs
    import v3_dispatcher
    source = v3_dispatcher.with_public_key(source)
    data["main.index.ts"] = v3_function_logs.instrument(source).replace("if(!await authorized(req))",
        'if(Deno.env.get("HA_VERIFY_JWT")!=="false" && !await authorized(req))')
    old = config["metadata"]["name"]
    current = config["metadata"]["name"] = old[:-16] + digest(data)[:16]
    for item in items:
        if item["kind"] == "Deployment":
            for vol in item["spec"]["template"]["spec"].get("volumes", []):
                if vol.get("configMap", {}).get("name") == old:
                    vol["configMap"]["name"] = current


def upgrade_config(raw, overlay):
    """A unit override may add an operator-reviewed budget, never a permission."""
    cfg = json.loads(raw)
    if not overlay:
        return cfg
    checksum, parallelism, total, idle = overlay.split(":")
    require(checksum == hashlib.sha256(raw).hexdigest() and "workerBudget" not in cfg
            and all(cfg.get(k) is True for k in ("v3View","readOnly","independentApps","functionWrite","runtimeWrite"))
            and "functions" in cfg.get("runtimeRoles",["functions"]))
    require(all(re.fullmatch("[1-9][0-9]{0,8}",s) for s in (parallelism,total,idle)))
    cfg["workerBudget"] = dict(parallelism=int(parallelism),totalMs=int(total),idleMs=int(idle))
    return cfg


class Project:
    def __init__(self, cfg):
        self.cfg = cfg
        self.id = cfg["project"]
        require(re.fullmatch(r"ha\.(k3s-)?[a-f0-9]{32}", self.id))
        self.state = Path(cfg["state"])
        require(self.state.is_absolute() and self.state.resolve() == self.state)
        self.state.mkdir(mode=0o700, exist_ok=True)
        require(self.state.stat().st_uid == os.geteuid() and self.state.stat().st_mode & 0o077 == 0)
        self.record = self.state / (self.id + ".json")
        self.lock = threading.Lock()
        self.jobs = json.loads(self.record.read_text()) if self.record.exists() else []
        for job in self.jobs:
            if job["status"] == "RUNNING":
                job.update(status="FAILED", finishedAt=now())
        if self.id.startswith("ha.k3s-"):
            self.call = release.kubectl(cfg["kubeconfig"], cfg["namespace"])
            if cfg.get("v3View") and cfg.get("readOnly"):
                import compute_reads
                if Path(cfg["kubeconfig"]) == compute_reads.VIEW:
                    self.call = compute_reads.wrap(cfg["kubeconfig"], cfg["namespace"], self.call)
            require(re.fullmatch(workloads.LABEL, cfg["application"]) and
                    re.fullmatch(workloads.LABEL, cfg["namespace"]) and cfg["uid"] and cfg["cluster"])

    def get(self, ref):
        return json.loads(self.call("get", ref, "-o", "json", timeout=5))

    def config(self, ref):
        require(re.fullmatch(re.escape(self.cfg["application"]) + "-fn-[0-9a-f]{16}", ref))
        item = self.get("configmap/" + ref)
        require(item["immutable"] and item["metadata"]["name"] == ref and
                item["metadata"]["namespace"] == self.cfg["namespace"] and
                ref.endswith("-" + digest(item["data"])[:16]))
        return item

    def services(self):
        cfg = self.cfg
        require(self.id.startswith("ha.k3s-"))
        require(self.get("namespace/kube-system")["metadata"]["uid"] == cfg["cluster"])
        dep = self.get("deployment/" + cfg["application"] + "-pg")
        meta = dep["metadata"]
        require(meta["namespace"] == cfg["namespace"] and
                meta["annotations"]["supabase-manager.io/elastic-install"] == self.id[7:])
        pod = dep["spec"]["template"]["spec"]
        roles = {c["name"] for c in pod["containers"]}
        known = {name: name in roles for name in ("auth", "storage", "realtime")}
        if cfg.get("v3View"):
            require(cfg.get("independentApps") and cfg.get("readOnly"))
            return self.v3_view(dep)
        if cfg.get("independentApps"):
            for role in known:
                ref = cfg["application"] + "-" + role
                app = self.get("deployment/" + ref)
                identity = app["metadata"]
                require(identity["namespace"] == cfg["namespace"] and identity["name"] == ref
                        and identity["annotations"]["supabase-manager.io/elastic-install"] == self.id[7:]
                        and not identity.get("deletionTimestamp"))
                known[role] = any(c["name"] == role for c in app["spec"]["template"]["spec"]["containers"])
        known["database"] = True
        return dict(services=known)

    def v3_view(self, database):
        # Read only the bound deployments. Never resolve Secret references or forward arbitrary env values.
        cfg = self.cfg
        ready, values, names = {}, {}, []
        allowed = {"auth": {"GOTRUE_DISABLE_SIGNUP", "GOTRUE_JWT_EXP", "GOTRUE_DB_MAX_POOL_SIZE",
                            "GOTRUE_MAILER_AUTOCONFIRM", "GOTRUE_MFA_TOTP_ENROLL_ENABLED",
                            "GOTRUE_RATE_LIMIT_EMAIL_SENT", "GOTRUE_EXTERNAL_EMAIL_ENABLED"},
                   "storage": {"STORAGE_BACKEND", "FILE_SIZE_LIMIT", "ENABLE_IMAGE_TRANSFORMATION"},
                   "rest": {"PGRST_DB_SCHEMAS", "PGRST_DB_POOL", "PGRST_DB_ANON_ROLE"}}
        roles = ["pg", "auth", "storage", "realtime", "functions", "rest"]
        if "studio" in cfg.get("runtimeServices", []):
            roles.append("studio")
        for role in roles:
            ref = cfg["application"] + "-" + role
            dep = database if role == "pg" else self.get("deployment/" + ref)
            meta, spec, status = dep["metadata"], dep["spec"], dep.get("status", {})
            require(meta["namespace"] == cfg["namespace"] and meta["name"] == ref
                    and meta["annotations"]["supabase-manager.io/elastic-install"] == self.id[7:]
                    and not meta.get("deletionTimestamp"))
            containers = spec["template"]["spec"]["containers"]
            key = "database" if role == "pg" else role
            container, = [c for c in containers if c["name"] == ("postgres" if role == "pg" else role)]
            desired = spec.get("replicas", 1)
            ready[key] = (desired > 0 and status.get("observedGeneration", 0) >= meta["generation"]
                          and status.get("readyReplicas", 0) >= desired and status.get("updatedReplicas", 0) >= desired)
            if role == "pg":
                values["pool"] = "PgBouncer" if any(c["name"] == "pgbouncer" for c in containers) else "Unknown"
                if values["pool"] == "PgBouncer":
                    ready["pgbouncer"] = ready[key]
            if role == "studio":
                require(sum(c["name"] == "meta" for c in containers) == 1)
                ready["postgresMeta"] = ready[key]
            if role == "functions":
                require(meta["uid"] == cfg["uid"])
                values["bulkRefs"] = str(bool(container.get("envFrom"))).lower()
            for entry in container.get("env", []):
                name = entry["name"]
                if role == "functions" and entry.get("valueFrom", {}).get("secretKeyRef"):
                    if re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]{0,127}", name):
                        names.append(name)
                if name in allowed.get(role, ()) and re.fullmatch(r"[A-Za-z0-9_., -]{1,256}", entry.get("value", "")):
                    values[name] = entry["value"]
        if cfg.get("gateway") == "nginx":
            values["gateway"] = "Nginx"
            host = cfg["gatewayHost"]
            require(re.fullmatch(r"[a-zA-Z0-9.-]{1,253}", host))
            # Verify the local HTTPS listener and API-key challenge without any API key.
            try:
                response = subprocess.run(["/usr/bin/curl", "-q", "--noproxy", "*", "--max-time", "3",
                    "--resolve", host + ":443:127.0.0.1", "-s", "-o", "/dev/null", "-w", "%{http_code}",
                    "https://" + host + "/rest/v1/"], timeout=4, capture_output=True)
                ready["gateway"] = response.returncode == 0 and response.stdout == b"401"
            except (OSError, subprocess.TimeoutExpired):
                ready["gateway"] = False
        return dict(services=ready, settings=dict(values=values, secrets=sorted(names)))

    def functions(self, req):
        cfg = self.cfg
        require(self.id.startswith("ha.k3s-"))
        require(self.get("namespace/kube-system")["metadata"]["uid"] == cfg["cluster"])
        app = cfg["application"]
        ref = "deployment/" + app + "-functions"
        dep = self.get(ref)
        meta = dep["metadata"]
        require(meta["uid"] == cfg["uid"] and meta["namespace"] == cfg["namespace"]
                and not meta.get("deletionTimestamp"))
        labels = meta.get("labels", {})
        if cfg.get("independentApps"):
            # V3 pins ownership on the Deployment, workload labels on its pod template.
            require(meta["annotations"]["supabase-manager.io/elastic-install"] == self.id[7:])
            template = dep["spec"]["template"]["metadata"]["labels"]
            require(all(template.get(k) == v for k, v in dep["spec"]["selector"]["matchLabels"].items()))
            require(all(labels.get(k, v) == v for k, v in template.items()))
            labels = template
        pod = dep["spec"]["template"]["spec"]
        containers = pod["containers"]
        require(labels.get("app.kubernetes.io/managed-by") == "supabase-manager" and
                labels.get("app.kubernetes.io/instance") == app and
                labels.get("app.kubernetes.io/component") == "functions")
        require(len(containers) == 1 and containers[0]["name"] == "functions")
        volumes = pod["volumes"]
        index = next(i for i, v in enumerate(volumes) if v["name"] == "source")
        current = volumes[index]["configMap"]["name"]
        config = self.config(current)
        files = sources(config)
        if req["action"] in ("logs", "clearLogs") and cfg.get("functionLogs"):
            import v3_function_logs
            return v3_function_logs.handle(self, req, files, dep)
        # Pin rollback pointers to the deployment revision in the same atomic patch.
        annotations = meta.get("annotations", {})
        pointers = json.loads(annotations.get("sbi.local/function-history", "{}"))
        if pointers.get("current") != current:
            require(not pointers or "supabase-manager.io/worker-limits" not in annotations)
            pointers = {"current": current, "previous": {}}
        previous = pointers["previous"]
        action = req["action"]
        if action == "list":
            rows = []
            for name, modules in sorted(files.items()):
                row = dict(name=name, current=dict(sha256=digest(modules), deployedAt=config["metadata"]["creationTimestamp"]))
                if name in previous:
                    old = self.config(previous[name])
                    row["previous"] = dict(sha256=digest(sources(old)[name]), deployedAt=old["metadata"]["creationTimestamp"])
                rows.append(row)
            return dict(functions=rows)
        name = req.get("name", "upgrade-dispatcher")
        require(re.fullmatch(workloads.LABEL, name) and name not in ("main", "health"))
        if action == "upgradeDispatcher":
            require(cfg.get("functionWrite") and cfg.get("dispatcherEnv"))
        elif action == "deploy":
            if files.get(name) == req["files"]:
                return {}
            if name in files:
                previous[name] = current
            files[name] = req["files"]
        elif action == "rollback":
            require(name in files and name in previous)
            files[name] = sources(self.config(previous[name]))[name]
            previous[name] = current
        else:
            require(action == "delete" and name in files)
            del files[name]
            previous.pop(name, None)
        # Rebuild only the source mounts. Preserve the live image, probes, env,
        # placement, HPA replica count and every other deployment field.
        with tempfile.TemporaryDirectory() as root:
            for fn, modules in files.items():
                directory = Path(root) / fn
                directory.mkdir()
                for module, text in modules.items():
                    require(re.fullmatch(r"[a-zA-Z0-9_][a-zA-Z0-9_-]{0,62}\.ts", module))
                    (directory / module).write_text(text, encoding="utf8")
            items = workloads.render(cfg["namespace"], app, "unused", root)["items"]
        if cfg.get("dispatcherEnv"):
            enable_dispatcher(items)
        new = items[0]
        if "supabase-manager.io/worker-limits" in annotations:
            import v3_worker_limits as limits
            *_,values,prior = limits.source(self,dep)
            if action!="upgradeDispatcher":
                require(("HA_EDGE_EC_PUBLIC" in prior)==bool(cfg.get("dispatcherEnv")))
            new["data"]["main.index.ts"] = limits.render(new["data"]["main.index.ts"],values)
            new["metadata"]["name"] = app+"-fn-"+digest(new["data"])[:16]
        target = new["metadata"]["name"]
        existing = self.call("get", "configmap/" + target, "--ignore-not-found", "-o", "json", timeout=5)
        if not existing:
            self.call("create", "-f", "-", body=json.dumps(new).encode(), timeout=5)
        saved = self.config(target)
        require(saved["data"] == new["data"])
        if "supabase-manager.io/worker-limits" in annotations:
            limits.owned(self,saved)
        rendered = next(x for x in items if x["kind"] == "Deployment" and x["metadata"]["name"] == app + "-functions")
        mounts = [v for v in containers[0]["volumeMounts"] if v["name"] != "source"]
        mounts += [v for v in rendered["spec"]["template"]["spec"]["containers"][0]["volumeMounts"] if v["name"] == "source"]
        pointers["current"] = target
        patch = [
            dict(op="test", path="/metadata/uid", value=cfg["uid"]),
            dict(op="test", path="/metadata/resourceVersion", value=meta["resourceVersion"]),
            dict(op="add", path="/metadata/annotations", value={**annotations, "sbi.local/function-history": json.dumps(pointers)}),
            dict(op="replace", path=f"/spec/template/spec/volumes/{index}/configMap/name", value=target),
            dict(op="replace", path="/spec/template/spec/containers/0/volumeMounts", value=mounts),
        ]
        self.call("patch", ref, "--type=json", "--patch-file=/dev/stdin", body=json.dumps(patch).encode(), timeout=8)
        return {}

    def complete(self, job):
        cfg = self.cfg
        try:
            result = subprocess.run([sys.executable, "-I", "-B", str(Path(__file__).resolve().parents[1] / "migrate-ha-postgres.py"),
                "--online-backup", "--project-id", self.id[3:], "--system-id", cfg["system"],
                "--service-file", cfg["serviceFile"], "--service", "source", "--bin-dir", cfg["binDir"],
                "--output", cfg["repository"]], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, check=True, timeout=172800)
            receipt = json.loads(result.stdout)
            require(receipt["phase"] == "database-backup" and receipt["projectId"] == self.id[3:]
                    and receipt["backupId"] and receipt["systemId"] == cfg["system"] and re.fullmatch("[0-9a-f]{64}", receipt["manifestSHA256"]))
            status = "SUCCEEDED"
        except Exception:
            status = "FAILED"
        with self.lock:
            job.update(status=status, verified=status == "SUCCEEDED", finishedAt=now())
            if status == "SUCCEEDED":
                job["backupId"] = receipt["backupId"]
            persist(self.record, self.jobs)

    def handle(self, req):
        require(req["project"] == self.id)
        if self.id.startswith("ha.k3s-"):
            require(all(req[k] == self.cfg[k] for k in ("cluster", "namespace", "application")))
        action = req["action"]
        if self.cfg.get("backupSocket") and (action in ("deploy","delete","rollback","upgradeDispatcher","changeKeys")
                or action=="settings" and req.get("change")):
            # UnixStreamServer serializes admission with joint submissions.
            import v3_manager_backup as bridge
            report = bridge.operation(self.cfg,dict(action="history",**{k:self.cfg[k] for k in bridge.FIELDS}))
            require(not any(j.get("scope") in ("joint","jointRestore") and j["status"]=="RUNNING"
                            for j in report["jobs"]))
        if action == "settings" and self.cfg.get("v3View"):
            import v3_manager_settings
            try:
                return v3_manager_settings.handle(self, req)
            except v3_manager_settings.ManagedSetting as error:
                return dict(managedSetting=str(error))
            except v3_manager_settings.StaleRevision:
                return dict(staleSettings=True)
        if self.cfg.get("functionLogs") and action in ("logs", "clearLogs"):
            return self.functions(req)
        if self.cfg.get("functionWrite") and action == "upgradeDispatcher":
            require(self.cfg.get("dispatcherEnv"))
            return self.functions(req)
        if self.cfg.get("functionWrite") and action in ("deploy", "delete", "rollback"):
            with self.lock:
                return self.functions(req)
        if self.cfg.get("v3View") and action in ("readKey", "changeKeys"):
            if (req.get("name") == "databasePassword" or req.get("change", {}).get("key") == "database"):
                if not self.cfg.get("rotationSocket"):
                    require(action == "readKey")
                    return dict(secret="")
                import v3_rotation
                return v3_rotation.operation(self.cfg, req)
            require(self.cfg.get("authKeysSocket"))
            import v3_auth_keys
            return v3_auth_keys.operation(self.cfg, req)
        if action in ("history", "backup", "loginReport", "joint", "jointRestore") and self.cfg.get("backupSocket"):
            import v3_manager_backup
            return v3_manager_backup.operation(self.cfg, req)
        if self.cfg.get("readOnly"):
            if action == "history":
                return dict(backupDisabled=True, jobs=self.jobs)
            require(action in ("services", "list"))
        if action == "services":
            return self.services()
        if action not in ("backup", "history"):
            return self.functions(req)
        cfg = self.cfg
        require(req.get("system", cfg["system"] if self.id.startswith("ha.k3s-") else "") == cfg["system"])
        repo = Path(cfg["repository"])
        require(repo.is_absolute() and (repo / ".ha-repository").read_text().strip() == self.id[3:] + "/" + cfg["system"])
        with self.lock:
            if action == "history":
                return dict(jobs=self.jobs)
            require(not any(j["status"] == "RUNNING" for j in self.jobs))
            job = dict(operationId=uuid.uuid4().hex, status="RUNNING", createdAt=now())
            self.jobs = [job] + self.jobs[:49]
            persist(self.record, self.jobs)
            threading.Thread(target=self.complete, args=(job,)).start()
            return dict(operationId=job["operationId"])


class Handler(socketserver.StreamRequestHandler):
    def handle(self):
        self.request.settimeout(5)
        project = self.server.project
        try:
            data = project.handle(json.loads(self.rfile.readline(128 << 10)))
        except Exception:
            data = {"error": "unavailable"}
        self.wfile.write(json.dumps(dict(project=project.id, **data)).encode() + b"\n")


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("config", type=Path)
    parser.add_argument("socket_directory", type=Path)
    args = parser.parse_args()
    os.umask(0o077)
    project = Project(upgrade_config(args.config.read_bytes(),os.environ.get("SBI_WORKER_BUDGET")))
    address = args.socket_directory / (project.id + ".sock")
    lock = address.with_suffix(".lock").open("a")
    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    if address.is_socket():
        address.unlink()
    with socketserver.UnixStreamServer(str(address), Handler) as server:
        server.project = project
        if project.cfg.get("snapshot"):
            import v3_manager_snapshot
            threading.Thread(target=v3_manager_snapshot.publish, args=(project,), daemon=True).start()
        os.chmod(address, 0o660)
        server.serve_forever()
