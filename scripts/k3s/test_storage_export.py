import hashlib
from unittest import TestCase, mock

import storage_export as bridge


class Export(TestCase):
    def test_evidence(self):
        r = dict(name="shop", namespace="lab", operation="a"*32)
        meta = dict(sha256="b"*64, system="137", timeline=3)
        args = (r, meta, "2026-12-18T14:03:07.012345Z", "lab-n", "check")
        obj = bridge.restore._manifest(*args)
        obj["metadata"]["uid"] = "unique"
        obj["status"] = {"phase": "Running"}
        query = "select jsonb_build_object('system','137')"
        sha = hashlib.sha256(query.encode()).hexdigest()
        call = mock.Mock(return_value=b'{"system":"137"}')
        with mock.patch.object(bridge.restore, "_cluster"), mock.patch.object(bridge.restore, "_pod", return_value=obj):
            self.assertRaises(ValueError, bridge.export, call, *args, "unique", query, "invalid")
            self.assertRaises(ValueError, bridge.export, call, *args, "changed", query, sha)
            call.assert_not_called()
            self.assertEqual(bridge.export(call, *args, "unique", query, sha), call.return_value)
            self.assertIn("pg_get_wal_replay_pause_state()", call.call_args.args[-1])
            call.return_value = b'{"system":"138"}'
            self.assertRaises(ValueError, bridge.export, call, *args, "unique", query, sha)
            obj["spec"]["containers"][0]["env"][0]["value"] = "wrong"
            self.assertRaises(ValueError, bridge.export, call, *args, "unique", query, sha)
