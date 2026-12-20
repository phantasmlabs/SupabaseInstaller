import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
from types import SimpleNamespace

import workloads
import v3_function_logs as logs


class InvocationTest(unittest.TestCase):
    def test_k3s_offset_preserves_nanoseconds(self):
        self.assertEqual(logs._stamp("2026-12-18T01:56:10.596024664+08:00"),
                         "2026-12-17T17:56:10.596024664Z")

    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        uid = "dep1"
        self.dep = dict(metadata=dict(name="shop-functions", uid=uid, namespace="prod"))
        self.rs = dict(metadata=dict(name="shop-functions-a", uid="rs1", namespace="prod",
            ownerReferences=[dict(apiVersion="apps/v1", controller=True, kind="Deployment", name="shop-functions", uid=uid)]))
        self.pod = dict(status=dict(phase="Running"), metadata=dict(name="shop-functions-a-1", uid="pod1", namespace="prod",
            ownerReferences=[dict(apiVersion="apps/v1", controller=True, kind="ReplicaSet", name="shop-functions-a", uid="rs1")],
            labels={"app.kubernetes.io/instance": "shop", "app.kubernetes.io/component": "functions",
                    "app.kubernetes.io/managed-by": "supabase-manager"}))
        self.p = SimpleNamespace(state=Path(temp.name), id="ha.k3s-"+"a"*32, cfg=dict(application="shop",namespace="prod",uid=uid),
                                 call=self.call, get=self.get)
        self.raw = b"""2026-01-01T00:00:00Z [Info] SBI_INVOCATION shop 200
2026-01-01T00:00:01.45Z SBI_INVOCATION shop 403
2026-01-01T00:00:02.111222333Z SBI_INVOCATION shop 502
2026-01-01T00:00:03Z SBI_INVOCATION other 202
2026-01-01T00:00:04Z SBI_INVOCATION shop 200 password
2026-01-01T00:00:05Z untrusted log body
2026-01-01T00:00:06Z SBI_INVOCATION unknown 200
"""
        self.fetches = 0

    def get(self, path):
        self.assertEqual(path, "replicaset.apps/shop-functions-a")
        return self.rs

    def call(self, action, resource, *args, timeout=None):
        self.assertEqual(action, "get")
        if resource == "pods":
            return json.dumps(dict(items=[self.pod])).encode()
        self.assertEqual(resource, "--raw")
        self.assertTrue(args[0].startswith("/api/v1/namespaces/prod/pods/shop-functions-a-1/log?container=functions&"))
        self.fetches += 1
        return self.raw

    def request(self, action="logs", **kwargs):
        q = dict(limit=200, search="", before="", after="", level="")
        q.update(kwargs)
        return logs.handle(self.p, dict(project=self.p.id, name="shop", action=action, logQuery=q), {"shop", "other"}, self.dep)

    def test_query_and_continuation(self):
        response = self.request()
        self.assertNotRegex(json.dumps(response), "password|other|untrusted|unknown")
        self.assertEqual([x["level"] for x in response["logPage"]["logs"]], ["error", "warn", "info"])
        page = self.request(limit=1)["logPage"]
        second = self.request(limit=1, before=page["olderCursor"])["logPage"]
        self.assertEqual(second["logs"][0]["level"], "warn")
        third = self.request(before=second["olderCursor"])["logPage"]
        newer = self.request(after=third["newerCursor"],limit=1)["logPage"]
        self.assertTrue(newer["hasMoreNewer"])
        self.assertEqual(newer["logs"], second["logs"])
        self.assertEqual(self.request(search="http 403", level="warn")["logPage"]["logs"], second["logs"])

    def test_clear(self):
        with patch.object(logs, "_now", return_value="2026-01-01T00:00:06.000000000Z"):
            self.assertEqual(self.request("clearLogs")["cleared"]["deletedLogs"], 4)
            self.assertEqual(self.request("clearLogs")["cleared"]["deletedLogs"], 0)
        self.raw += b"2026-01-01T00:00:07Z SBI_INVOCATION shop 201\n"
        self.assertEqual([r["message"] for r in self.request()["logPage"]["logs"]], ["shop · HTTP 201"])

    def test_ownership(self):
        self.rs["metadata"]["ownerReferences"][0]["uid"] = "other"
        with self.assertRaises(ValueError):
            self.request()
        self.assertEqual(self.fetches, 0)

    def test_instrumentation(self):
        rendered = logs.instrument(workloads.DISPATCHER)
        self.assertIn('console.log("SBI_INVOCATION "+name+" "+response.status)', rendered)
        self.assertEqual(logs.instrument(rendered), rendered)
        self.assertEqual(rendered.count("worker.fetch(req)"), 1)
        with self.assertRaises(ValueError):
            logs.instrument("unknown")
