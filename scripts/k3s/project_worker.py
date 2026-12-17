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
        known["database"] = True
        return dict(services=known)

    def functions(self, req):
        cfg = self.cfg
        require(self.id.startswith("ha.k3s-"))
        require(self.get("namespace/kube-system")["metadata"]["uid"] == cfg["cluster"])
        app = cfg["application"]
        ref = "deployment/" + app + "-functions"
        dep = self.get(ref)
        meta = dep["metadata"]
        require(meta["uid"] == cfg["uid"] and meta["namespace"] == cfg["namespace"] and
                meta["labels"]["app.kubernetes.io/managed-by"] == "supabase-manager")
        pod = dep["spec"]["template"]["spec"]
        containers = pod["containers"]
        require(meta["labels"]["app.kubernetes.io/instance"] == app and
                meta["labels"]["app.kubernetes.io/component"] == "functions")
        require(len(containers) == 1 and containers[0]["name"] == "functions")
        volumes = pod["volumes"]
        index = next(i for i, v in enumerate(volumes) if v["name"] == "source")
        current = volumes[index]["configMap"]["name"]
        config = self.config(current)
        files = sources(config)
        # Pin rollback pointers to the deployment revision in the same atomic patch.
        annotations = meta.get("annotations", {})
        pointers = json.loads(annotations.get("sbi.local/function-history", "{}"))
        if pointers.get("current") != current:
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
        name = req["name"]
        require(re.fullmatch(workloads.LABEL, name) and name not in ("main", "health"))
        if action == "deploy":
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
        new = items[0]
        target = new["metadata"]["name"]
        existing = self.call("get", "configmap/" + target, "--ignore-not-found", "-o", "json", timeout=5)
        if not existing:
            self.call("create", "-f", "-", body=json.dumps(new).encode(), timeout=5)
        require(self.config(target)["data"] == new["data"])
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
    project = Project(json.loads(args.config.read_text()))
    address = args.socket_directory / (project.id + ".sock")
    lock = address.with_suffix(".lock").open("a")
    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    if address.is_socket():
        address.unlink()
    with socketserver.UnixStreamServer(str(address), Handler) as server:
        server.project = project
        os.chmod(address, 0o660)
        server.serve_forever()
