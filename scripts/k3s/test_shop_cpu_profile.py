import tempfile
import unittest
from pathlib import Path

import shop_cpu_profile as p


def stat(name, start, user, system):
    fields = [b"S"] + [b"0"] * 19
    fields[11], fields[12], fields[19] = (str(v).encode() for v in (user, system, start))
    return b"42 (" + name + b") " + b" ".join(fields)


class Profile(unittest.TestCase):
    def test_proc_names_redacted_and_unreadable_tasks_counted(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root/"stat").write_bytes(b"cpu  1 2 3 4 5 6 7 8 9 10\n")
            for i, name in enumerate((b"never ) log\nme", b"nginx", b"k3s-server", b"sshd-session",
                                      b"postgres", b"postgrest", b"node"), 1):
                (root/str(i)).mkdir()
                (root/str(i)/"stat").write_bytes(stat(name, 4242, 21, 14))
            (root/"8").mkdir()
            a = p.snapshot(tmp)
            self.assertEqual(a[2], tuple(range(1, 9)))
            self.assertEqual(a[3], 1)
            self.assertEqual(a[1][1, 4242], ("other", 35))
            self.assertEqual(set(v[0] for v in a[1].values()), set(p.GROUPS)-{"gateway", "fixture"})
            self.assertNotIn("never", repr(a))

    def test_delta_pid_reuse_and_multicore(self):
        old = {(7,1):("node", 10), (8,1):("node", 20), (9,1):("node", 5)}
        new = {(7,1):("node", 310), (8,2):("node", 900), (9,1):("node", 35)}
        result = p.delta((1, old, [0]*8, 0), (3, new, [287,0,38,50,10,3,2,10], 1),
                         100, {(7,1):"gateway", (8,1):"fixture"})
        self.assertEqual(result["cpu_pct"]["gateway"], 150)
        self.assertEqual(result["cpu_pct"]["fixture"], 0)
        self.assertEqual(result["cpu_pct"]["node"], 15)
        self.assertEqual(result["busy_pct"], 82.5)
        self.assertEqual(result["steal_pct"], 2.5)
        self.assertEqual(sum(result["cpu_pct"].values()), 165)
