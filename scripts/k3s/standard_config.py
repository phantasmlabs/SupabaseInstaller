"""A bound standard Manager can inspect settings without acquiring a project write socket."""
import base64
import json
import re

import checkpoint
import project_starter
import project_worker
from project_worker import require
import v3_manager_settings as settings
import v3_recovery


class Reader:
    # Do not construct a Project here. That would create a state directory
    # and enable a writer on the privileged guard's Kubernetes connection.
    config = project_worker.Project.config

    def __init__(self, call, cfg):
        self.id, self.cfg, self._call = cfg["project"], cfg, call

    def call(self, verb, *args, **kwargs):
        require(verb == "get" and "body" not in kwargs)
        return self._call(verb, *args, **kwargs)

    def get(self, ref):
        return json.loads(self.call("get",ref,"-o","json",timeout=6))


def policy(binding, api, functions_uid, system):
    value = dict(binding=binding,api=api,uid=functions_uid,system=system)
    return base64.urlsafe_b64encode(json.dumps(value,sort_keys=True,separators=(",",":")).encode()).decode()


def read(call, r, permission):
    cfg = json.loads(base64.b64decode(permission,altchars=b"-_",validate=True))
    require(cfg["binding"] == v3_recovery.bind(r) and cfg["uid"] and
            cfg["system"] == r["database"]["replication"]["identity"]["system"] and
            re.fullmatch(r"https://[a-z0-9.-]+",cfg["api"]))
    cfg.update(project="ha.k3s-"+r["operation"],application=r["name"],namespace=r["namespace"],
               cluster=r["identity"]["cluster"],independentApps=True,v3View=True,readOnly=True)
    p = Reader(call,cfg)
    deps,envs,revision,applied = settings.read(p)
    require(applied and revision>0)
    saved = settings.snapshot(cfg,deps,envs)
    # No OAuth/SMTP attributes, secret names, unfiltered annotations or
    # provider destinations go through the onboarding service.
    allowed = set(settings.AUTH) | set(settings.RT) | {
        "publicBase","apiOrigin","workerTimeoutMs","memoryLimitMb","verifyJWT","fileLimit","storage",
        "database.maxConnections","database.sharedBuffers","network.gateway","network.apiPort",
        "network.poolerPort","network.directDatabasePort","pooler.kind","pooler.transactionPort","pooler.sessionPort"}
    values = {k:v for k,v in saved["values"].items() if k in allowed or k.startswith("services.")}
    require(all(isinstance(v,str) for v in values.values()))
    values.update(workerLimitsEnabled="false",configurationReadOnly="true")
    return dict(revision=revision, applied=revision, values=values, secrets=[])


def view(args, call, permission):
    path = project_starter._state(args)
    with checkpoint.runtime_reader(path):
        root = checkpoint.snapshot(path)
        r = v3_recovery.snapshot(path)
        require(r["operation"]==args.operation and r["namespace"]==args.namespace and
                r["name"]==args.project and r["identity"]["cluster"]==args.cluster and
                r["identity"]["namespaceUID"]==args.namespace_uid and
                v3_recovery.bind(root)==v3_recovery.bind(r))
        v3_recovery.verify_bound_writer(call,r)
        result = read(call,r,permission)
        import runtime_topology
        current = checkpoint.snapshot(path)
        require(runtime_topology.same_observation(root,current) if root.get("pairedController") else current==root)
        return result
