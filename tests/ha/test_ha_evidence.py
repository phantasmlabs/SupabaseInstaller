"""Check internally consistent, redacted evidence from completed, isolated HA runs."""
import json
from pathlib import Path
import unittest


def unique_fields(pairs):
    data = {}
    for key, value in pairs:
        if key in data:
            raise ValueError("duplicate report key " + key)
        data[key] = value
    return data


class Evidence(unittest.TestCase):
    def test_reports(self):
        files = sorted((Path(__file__).parent / "evidence").glob("*.json"))
        self.assertTrue(files)
        seen = set()
        for path in files:
            with self.subTest(report=path.name):
                raw = path.read_text()
                self.assertNotRegex(raw, r"(?i)password|bearer |postgres://|eyJ[A-Za-z0-9_-]{12,}\.")
                data = json.loads(raw, object_pairs_hook=unique_fields)
                self.assertIs(data["cleaned"], True)
                self.assertEqual(data["scope"], "single-engine-arm64-lab")
                self.assertRegex(data["run"], "^sbi-ha-[0-9a-f]{24}$")
                self.assertNotIn(data["run"], seen)
                seen.add(data["run"])
                self.assertEqual(len(data["images"]), 4)
                self.assertEqual(len(data["bootstrapSQL"]), 6)
                for digest in data["images"].values():
                    self.assertRegex(digest, "^sha256:[0-9a-f]{64}$")
                self.assertTrue(data["authUIDReadsClaimsAfterGoTrue"])
                ledger = [write["id"] for write in data["writes"]]
                self.assertEqual(ledger, list(range(1, len(ledger) + 1)))
                decoded = set()
                timeline = 0
                events = data["observations"]
                for event in events:
                    if "timeline" in event:
                        self.assertGreaterEqual(event["timeline"], timeline)
                        timeline = event["timeline"]
                        self.assertEqual(event["writer"], event["etcdLeaderKey"])
                        self.assertNotIn(event["writer"], event["replicas"])
                        self.assertEqual(event["activeSlots"], len(event["replicas"]))
                        self.assertEqual(event["routes"], ["writer-a", "writer-b"])
                        self.assertTrue(event["sameTokensAndRLS"] and event["samePrivateKey"])
                        decoded.update(event["logicalInsertIDs"])
                        self.assertEqual(decoded, set(ledger[:event["confirmedRows"]]))
                    if "firstWriteAndAuthMs" in event:
                        self.assertLessEqual(event["firstWriteAndAuthMs"], 300000)
                        self.assertLessEqual(event["observedPromotionMs"], event["firstWriteAndAuthMs"])
                    if "demotionState" in event:
                        self.assertIn(event["demotionState"], {"replica", "stopped"})
                        self.assertLess(event["demotionObservedMs"], event["observedPromotionMs"])
                    if event.get("standaloneOnlyWrite"):
                        self.assertTrue(event["verifiedBackup"] and event["samePrivateKey"])
                        self.assertTrue(event["sameSystemID"] and event["isolatedNetwork"])
                        self.assertEqual(event["confirmedRows"], len(ledger))
                self.assertEqual(decoded, set(ledger))
                self.assertTrue(any(e.get("attempts") == 1 and e["oldConnectionClosed"] for e in events))
                self.assertTrue(any("stalePeer" in e and e["stalePeer"] != e["availableCandidate"] for e in events))
                self.assertTrue(any(e["event"] == "three-member DCS restored" for e in events))
