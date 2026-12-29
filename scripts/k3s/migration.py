"""Bind a fenced PostgreSQL/Storage cutover to an isolated K3s application."""
import argparse
import base64
import importlib.util
import json
import os
from pathlib import Path
import re
import sys
from urllib.parse import parse_qs, urlsplit

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import release
import workloads

spec = importlib.util.spec_from_file_location("ha_cutover", HERE.parent / "ha-cutover.py")
ha = importlib.util.module_from_spec(spec)
spec.loader.exec_module(ha)
require = ha.require


def resource(call, kind, name, ns):
    obj = ha.parse(call("get", kind + "/" + name, "-o", "json"))
    meta = obj["metadata"]
    require(obj["kind"] == kind and meta["name"] == name and meta["uid"] and
            meta.get("namespace") == ns and not meta.get("deletionTimestamp"),
            "missing or terminating K3s resource")
    return obj


def target(call, opts, cfg, plan):
    ns = resource(call, "Namespace", opts.namespace, None)
    require(ns["status"]["phase"] == "Active" and
            ns["metadata"].get("annotations", {}).get("supabase-manager.io/migration-plan") == plan,
            "target namespace not approved for this plan")
    secret = resource(call, "Secret", opts.secret, opts.namespace)
    require(secret.get("immutable") is True, "target credentials must be immutable")
    data = secret["data"]
    jwt = base64.b64decode(data["PGRST_JWT_SECRET"], validate=True)
    require(re.fullmatch(rb"[a-zA-Z0-9_-]{43}", jwt) and ha.sha(jwt) == cfg["signingSHA256"],
            "target signing identity mismatch")
    uri = urlsplit(base64.b64decode(data["PGRST_DB_URI"], validate=True).decode())
    query = parse_qs(uri.query, strict_parsing=True, keep_blank_values=True)
    require(uri.scheme in ("postgres", "postgresql") and uri.username and uri.password and
            uri.hostname == opts.target_host and re.fullmatch(r"[a-z0-9][a-z0-9.-]{0,252}", uri.hostname)
            and uri.path == "/postgres" and not uri.fragment and (uri.port is None or 0 < uri.port <= 65535)
            and set(query) <= {"sslmode", "sslrootcert", "connect_timeout"}
            and query.get("sslmode") == ["verify-full"] and query.get("sslrootcert") == ["/etc/pg-ca.crt"]
            and base64.b64decode(data["pg-ca.crt"], validate=True), "target database identity or TLS mismatch")
    # Never persist Secret content, connection strings or kubeconfig credentials.
    return dict(namespace=opts.namespace, namespaceUID=ns["metadata"]["uid"], name=opts.name,
                secret=opts.secret, secretUID=secret["metadata"]["uid"], host=opts.target_host)


def ready(call, opts):
    """Only called after the site has started its isolated destination."""
    resources = {}
    for role, port, image in (("rest", 3000, workloads.REST_IMAGE),
                              ("functions", 9000, workloads.FUNCTIONS_IMAGE)):
        name = opts.name + "-" + role
        labels = {"app.kubernetes.io/instance": opts.name, "app.kubernetes.io/component": role,
                  "app.kubernetes.io/managed-by": "supabase-manager"}
        dep = resource(call, "Deployment", name, opts.namespace)
        svc = resource(call, "Service", name, opts.namespace)
        for obj in (dep, svc):
            require(labels.items() <= obj["metadata"]["labels"].items(), "foreign K3s resource")
        service = svc["spec"]
        require(service["type"] == "ClusterIP" and service["selector"] == labels and not service.get("externalIPs")
                and len(service["ports"]) == 1 and service["ports"][0]["port"] == port
                and service["ports"][0]["targetPort"] == "http", "unexpected service routing")
        spec, status = dep["spec"], dep["status"]
        replicas = spec["replicas"]
        require(replicas > 0 and status["observedGeneration"] == dep["metadata"]["generation"] and
                all(status.get(k) == replicas for k in ("availableReplicas", "readyReplicas", "updatedReplicas", "replicas"))
                and labels.items() <= spec["template"]["metadata"]["labels"].items(), "deployment not ready")
        pod = spec["template"]["spec"]
        container, = pod["containers"]
        require(container["name"] == role and container["image"] == image, "unexpected workload")
        env = {item["name"]: item.get("valueFrom", {}).get("secretKeyRef", {}) for item in container["env"]}
        keys = {"HA_EDGE_JWT_SECRET": "PGRST_JWT_SECRET"} if role == "functions" else {
            "PGRST_DB_URI": "PGRST_DB_URI", "PGRST_JWT_SECRET": "PGRST_JWT_SECRET"}
        for key, remote in keys.items():
            require(env[key]["name"] == opts.secret and env[key]["key"] == remote, "wrong secret binding")
        volumes = {v["name"]: v for v in pod["volumes"]}
        if role == "rest":
            require(volumes["ca"]["secret"]["secretName"] == opts.secret, "wrong database CA binding")
        else:
            config = volumes["source"]["configMap"]["name"]
            source = resource(call, "ConfigMap", config, opts.namespace)
            require(source.get("immutable") is True and
                    config == opts.name + "-fn-" + ha.sha(ha.canonical(source["data"]))[:16],
                    "unexpected functions content")
            resources["source"] = source["metadata"]["uid"]
        resources[role] = [dep["metadata"]["uid"], svc["metadata"]["uid"],
                           ha.sha(ha.canonical([spec, service]))]
    return ha.sha(ha.canonical(resources))


class Migration(ha.Cutover):
    def prepare(self):
        cfg, identity, pins = super().prepare()
        require(cfg["direction"] == "to-cluster", "expected a to-cluster migration")
        if self.opts.action == "abort":
            # Never require access to a broken cluster to attempt guarded cancellation.
            pins["k3s"] = self.state.get("pins", {}).get("k3s")
            require(pins["k3s"], "no K3s attempt to abort")
        else:
            workloads.render(self.opts.namespace, self.opts.name, self.opts.secret)
            self.cluster = release.kubectl(self.opts.kubeconfig, self.opts.namespace)
            pins["k3s"] = target(self.cluster, self.opts, cfg, pins["config"])
        return cfg, identity, pins

    def check_target(self):
        pins = self.state["pins"]
        require(target(self.cluster, self.opts, self.cfg, pins["config"]) == pins["k3s"],
                "K3s target changed")

    def check_ready(self):
        self.check_target()
        require(ready(self.cluster, self.opts) == self.state["workloads"], "K3s release changed")

    def advance(self, phase, **fields):
        if phase == "ready":
            self.check_target()
            fields["workloads"] = ready(self.cluster, self.opts)
        super().advance(phase, **fields)

    def site(self, action, **expected):
        if action in ("drain", "start"):
            self.check_target()
        if action == "switch":
            self.check_ready()
        response = super().site(action, **expected)
        if action == "inspect" and self.state["phase"] in ("ready", "handoff", "switch", "verify", "active"):
            self.check_ready()
        return response


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("action", choices=("stage", "commit", "abort", "status"))
    parser.add_argument("--state", type=Path, required=True)
    for flag in ("plan", "adapter"):
        parser.add_argument("--" + flag, type=Path)
    for flag in ("confirm", "kubeconfig", "namespace", "name", "secret", "target-host"):
        parser.add_argument("--" + flag)
    opts = parser.parse_args()
    if opts.action != "status" and not (opts.plan and opts.adapter and opts.confirm):
        parser.error("supply --plan, --adapter and --confirm PROJECT_ID")
    if opts.action in ("stage", "commit") and not all((opts.kubeconfig, opts.namespace, opts.name,
                                                      opts.secret, opts.target_host)):
        parser.error("supply --kubeconfig --namespace --name --secret --target-host")
    os.umask(0o077)
    try:
        print(json.dumps(ha.execute(opts, coordinator=Migration), sort_keys=True))
    except ha.Blocked as exc:
        sys.exit(str(exc))
    except Exception:
        sys.exit("K3s migration interrupted. Check status, fencing, target credentials and readiness before retry.")


if __name__ == "__main__":
    main()
