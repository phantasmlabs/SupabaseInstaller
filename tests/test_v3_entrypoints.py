"""Exercise the public installer without connecting to any cluster."""
from pathlib import Path
import subprocess
import unittest

ROOT = Path(__file__).resolve().parents[1]


class V3Entrypoints(unittest.TestCase):
    def test_bootstrap_help_does_not_require_a_host_or_bundle(self):
        for command in ("init", "join-server", "join-agent"):
            with self.subTest(command=command):
                result = subprocess.run(
                    ["bash", "scripts/install-supabase-node.sh", "k3s", command, "--help"],
                    cwd=ROOT, text=True, capture_output=True, timeout=10,
                )
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn("--bundle DIR", result.stdout)

    def test_node_installer_dispatches_documented_commands(self):
        for command in ("plan", "install", "preview", "evolve", "resume", "rollback",
                        "watch", "migrate", "recovery", "joint", "control"):
            with self.subTest(command=command):
                result = subprocess.run(
                    ["bash", "scripts/install-supabase-node.sh", "k3s", "v3", command, "--help"],
                    cwd=ROOT, text=True, capture_output=True, timeout=30,
                )
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn("usage:", result.stdout.lower())
                if command in ("plan", "install", "preview", "evolve"):
                    self.assertIn("--profile", result.stdout)
                    self.assertIn("--authorize-cluster", result.stdout)


if __name__ == "__main__":
    unittest.main()
