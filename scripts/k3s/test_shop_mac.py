"""Monitor and credential boundary tests without any cloud access."""
import argparse
import json
import os
import subprocess
import unittest
from unittest.mock import patch

import shop_mac


class MacRunner(unittest.TestCase):
    def setUp(self):
        self.args = argparse.Namespace(domain='shop.test', reader='/unused', fixture='sbi_shop_test',
                                       duration=10, concurrency=8)

    def pipe(self, tokens):
        r, w = os.pipe()
        with os.fdopen(w, 'wb') as stream:
            stream.write(b'a.b.c\n' + json.dumps(tokens).encode() + b'\n')
        return os.fdopen(r, 'rb')

    def test_missing_identities_do_not_start_adapter(self):
        with self.pipe(['x'] * 999) as stream, patch('shop_mac.subprocess.Popen') as launch:
            with self.assertRaises(ValueError):
                shop_mac.run(self.args, stream)
            launch.assert_not_called()

    def test_monitor_closed_before_ready_stops_adapter(self):
        proc = subprocess.Popen(['sleep', '20'], stdout=subprocess.PIPE, start_new_session=True)
        self.addCleanup(proc.wait)
        self.addCleanup(proc.kill)
        with self.pipe(['x'] * 1000) as stream, patch('shop_mac.subprocess.Popen', return_value=proc) as launch:
            with self.assertRaisesRegex(RuntimeError, 'monitor disconnected'):
                shop_mac.run(self.args, stream)
            launch.assert_called_once()
            self.assertIsNotNone(proc.poll())
            self.assertTrue(proc.stdout.closed)
