"""Operator bridge from an existing paused V3 Pod to a pinned application export."""
import hashlib
import json

from compute import require
import v3_restore as restore


def export(call, record, meta, target, node, ref, uid, sql, approved_sha256):
    """Return original JSON bytes. Callers supply reviewed SQL, never player input."""
    require(hashlib.sha256(sql.encode()).hexdigest() == approved_sha256, "unapproved export")
    expected = restore._manifest(record, meta, target, node, ref)
    pod = expected["metadata"]["name"]
    restore._cluster(call, record)

    def guard():
        obj = restore._pod(call, record, pod)
        require(obj and uid and obj["metadata"]["uid"] == uid and not obj["metadata"].get("deletionTimestamp")
                and obj["status"]["phase"] == "Running" and obj["spec"]["nodeName"] == node, "restore pod changed")
        actual = obj["spec"]["containers"][0]
        template = expected["spec"]["containers"][0]
        require(all(actual[k] == template[k] for k in ("image", "command", "env")), "restore point mismatch")

    guard()
    query = ("begin read only; set local statement_timeout='45s'; set local sbi.expected='" + meta["system"]
             + "'; select (" + sql + ") where (" + restore.CHECK + "); rollback;")
    raw = call("exec", pod, "--", "psql", "-XAtq", "-h", "/tmp", "-U", "supabase_admin", "-d", "postgres",
               "-v", "ON_ERROR_STOP=1", "-c", query, timeout=60).strip()
    guard()
    require(raw and json.loads(raw)["system"] == meta["system"], "snapshot rejected")
    return raw
