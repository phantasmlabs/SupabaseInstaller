import unittest
from itertools import product
import starter


class Starter(unittest.TestCase):
    def test_every_gate_required(self):
        armed = dict(primary="a",standby="b",system="db",floor=10)
        for flags in product([False, True], repeat=9):
            fence, quorum, uid, system, recovery, offline, active, applied, fresh = flags
            live = dict(standby="b" if uid else "x",system="db" if system else "other",
                        recovery=recovery,connected=not offline,paused=not active,
                        received=10 if fresh else 9,replay=10 if applied else 8)
            if all(flags):
                self.assertTrue(starter.can_promote(armed,live,fence,quorum))
            else:
                with self.assertRaises(ValueError):
                    starter.can_promote(armed,live,fence,quorum)
