"""Project-bound recent invocation metadata. Never return raw container output."""
import base64
import datetime
import hashlib
import json
import os
import re
import tempfile
import time

import workloads

_TIMESTAMP = re.compile(r"(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?(Z|[+-]\d\d:\d\d)")
_RECORD = re.compile(r"(\S+)\s+(?:\[Info\]\s+)?SBI_INVOCATION (" + workloads.LABEL + r") ([1-5]\d\d)")
_COLOR = re.compile(r"\x1b\[[0-9;]*m")


def instrument(source):
    """Called before the immutable source ConfigMap digest is computed."""
    if "SBI_INVOCATION " in source:
        return source
    original = "return await worker.fetch(req)"
    failure = "catch { return new Response(null,{status:502}) }"
    require(source.count(original) == source.count(failure) == 1)
    return source.replace(original, '''const response = await worker.fetch(req)
  console.log("SBI_INVOCATION "+name+" "+response.status)
  return response''').replace(failure, '''catch {
  console.log("SBI_INVOCATION "+name+" 502")
  return new Response(null,{status:502})
 }''')


def require(ok):
    if not ok:
        raise ValueError("unverified function log request")


def _stamp(raw):
    match = _TIMESTAMP.fullmatch(raw)
    require(match)
    zone = "+00:00" if match[3] == "Z" else match[3]
    utc = datetime.datetime.fromisoformat(match[1] + zone).astimezone(datetime.timezone.utc)
    return utc.strftime("%Y-%m-%dT%H:%M:%S") + "." + (match[2] or "").ljust(9, "0") + "Z"


def _now():
    seconds, nanos = divmod(time.time_ns(), 10**9)
    return time.strftime("%Y-%m-%dT%H:%M:%S", time.gmtime(seconds)) + f".{nanos:09}Z"


def _owner(meta, kind):
    owner, = [o for o in meta["ownerReferences"] if o.get("controller") is True]
    require(owner["kind"] == kind and owner["apiVersion"] == "apps/v1" and owner["uid"])
    return owner


def _records(project, dep, files):
    cfg = project.cfg
    ns, app = cfg["namespace"], cfg["application"]
    meta = dep["metadata"]
    require(meta["namespace"] == ns and meta["name"] == app + "-functions" and
            meta["uid"] == cfg["uid"] and re.fullmatch(workloads.LABEL, ns) and
            re.fullmatch(workloads.LABEL, app))
    labels = {"app.kubernetes.io/instance": app, "app.kubernetes.io/component": "functions",
              "app.kubernetes.io/managed-by": "supabase-manager"}
    selector = ",".join(k+"="+v for k, v in labels.items())
    pods = json.loads(project.call("get", "pods", "-l", selector, "-o", "json", timeout=5))["items"]
    require(len(pods) <= 64)
    verified = set()
    for pod in pods:
        m = pod["metadata"]
        name = m["name"]
        require(m["namespace"] == ns and all(m["labels"].get(k) == v for k, v in labels.items())
                and re.fullmatch(r"[a-z0-9-]{1,253}", name))
        if m.get("deletionTimestamp") or pod["status"]["phase"] != "Running":
            continue
        rs = _owner(m, "ReplicaSet")
        require(re.fullmatch(r"[a-z0-9-]{1,253}", rs["name"]))
        key = rs["name"], rs["uid"]
        if key not in verified:
            parent = project.get("replicaset.apps/" + rs["name"])["metadata"]
            owner = _owner(parent, "Deployment")
            require(parent["namespace"] == ns and parent["uid"] == rs["uid"] and
                    parent["name"] == rs["name"] and owner["uid"] == meta["uid"] and owner["name"] == meta["name"])
            verified.add(key)
        url = f"/api/v1/namespaces/{ns}/pods/{name}/log?container=functions&timestamps=true&tailLines=2000&limitBytes=524288"
        raw = project.call("get", "--raw", url, timeout=5)
        for line in raw.decode("utf-8", "replace").splitlines():
            match = _RECORD.fullmatch(_COLOR.sub("", line))
            if not match or match[2] not in files:
                continue
            ts, fn, code = match.groups()
            if not _TIMESTAMP.fullmatch(ts):
                continue
            ts = _stamp(ts)
            ident = hashlib.sha256(f"{project.id}:{m['uid']}:{ts}:{fn}:{code}".encode()).hexdigest()
            yield dict(id=ident, executionId=ident, projectId=project.id, functionName=fn,
                       timestamp=ts, ingestedAt=ts, eventType="Invocation", truncated=False,
                       level="error" if code[0]=="5" else "warn" if code[0]=="4" else "info",
                       message=f"{fn} · HTTP {code}")


def _cursor(row):
    raw = json.dumps({"timestamp": row["timestamp"], "id": row["id"]}).encode()
    return base64.urlsafe_b64encode(raw).decode().rstrip("=")


def _key(row):
    return row["timestamp"], row["id"]


def handle(project, req, files, dep):
    # The caller already pinned the cluster UID, Deployment and immutable source.
    require(req["project"] == project.id and req["action"] in ("logs", "clearLogs"))
    clear = req["action"] == "clearLogs"
    if not clear:
        fn, q = req["name"], req["logQuery"]
        require(fn in files and re.fullmatch(workloads.LABEL, fn))
        n = q["limit"]
        require(type(n) is int and 1 <= n <= 200 and q["level"] in ("","debug","info","warn","error")
                and len(q["search"].encode()) <= 256 and not (q["before"] and q["after"]))
    watermark = project.state / (project.id + ".invocation-cutoff")
    cutoff = _stamp(watermark.read_text()) if watermark.exists() else ""
    now = _now()
    rows = [r for r in _records(project, dep, files) if r["timestamp"] > cutoff]
    if clear:
        # Remove entries from Manager's view, never touch Kubernetes' source log.
        horizon = max(now, cutoff)
        with tempfile.NamedTemporaryFile(mode="w", dir=project.state, delete=False) as tmp:
            tmp.write(horizon)
            tmp.flush()
            os.fsync(tmp.fileno())
        os.replace(tmp.name, watermark)
        return dict(cleared=dict(deletedLogs=sum(r["timestamp"] <= horizon for r in rows), deletedSnapshotFiles=0))
    rows = [r for r in rows if r["functionName"] == fn and (not q["level"] or q["level"] == r["level"])
            and q["search"].casefold() in r["message"].casefold()]
    cursor = q["before"] or q["after"]
    if cursor:
        require(len(cursor) <= 512)
        point = json.loads(base64.urlsafe_b64decode(cursor+"==="))
        require(re.fullmatch("[0-9a-f]{64}", point["id"]))
        key = (_stamp(point["timestamp"]), point["id"])
        rows = [r for r in rows if (_key(r) < key if q["before"] else _key(r) > key)]
    rows.sort(key=_key, reverse=True)
    page = rows[-n:] if q["after"] else rows[:n]
    return dict(logPage=dict(logs=page, olderCursor=_cursor(page[-1]) if len(rows)>n and not q["after"] else "",
        newerCursor=_cursor(page[0]) if page else q["after"], hasMoreNewer=bool(q["after"] and len(rows)>n),
        health=dict(status="healthy", dropped=0, rejected=0, detail="Recent pod invocations"), serverTime=now))
