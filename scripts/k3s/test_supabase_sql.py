import base64
from contextlib import contextmanager, ExitStack
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import supabase_sql as sql


@contextmanager
def sql_fixture(root):
    assets = dict(ref="self-hosted/v1.2.3", sha256="a"*64,
                  sql={name: base64.b64encode(b"SELECT 1;") for name in sql.SCRIPTS})
    with patch.object(sql, "DIRECTORY", root.resolve() / "seed"):
        sql.prepare(assets, sql.DIRECTORY)
        yield assets


def use_sql_fixture(case, root):
    stack = ExitStack()
    case.addCleanup(stack.close)
    stack.enter_context(sql_fixture(root))


class Payload(unittest.TestCase):
    def test_database_mounts_keep_installer_roles_and_support_legacy_keys(self):
        import elastic_pg
        with tempfile.TemporaryDirectory() as tmp, sql_fixture(Path(tmp)):
            data = elastic_pg.inputs("localhost", True)
            self.assertEqual(data["upstream-roles.sql"], b"SELECT 1;")
            self.assertIn(b"ALTER ROLE", data["roles.sql"])
            for keys in (data, {}):
                pod = elastic_pg.database_pod("node", "owner", "/test", "secret", True, keys)
                items = pod["volumes"][1]["secret"]["items"]
                names = [item["key"] for item in items]
                self.assertEqual(len(set(names)), len(names))
                self.assertIn("roles.sql", names)
                self.assertEqual("upstream-roles.sql" in names, bool(keys))
                self.assertEqual("privileges.sql" in names, bool(keys))

    def test_verified_offline_sql(self):
        with tempfile.TemporaryDirectory() as tmp, sql_fixture(Path(tmp)) as assets:
            sql.prepare(assets, sql.DIRECTORY)
            self.assertEqual(set(sql.read()), set(sql.SCRIPTS))
            with self.assertRaisesRegex(ValueError, "different SQL release"):
                sql.prepare(dict(assets, ref="self-hosted/v1.2.4"), sql.DIRECTORY)
            file = sql.DIRECTORY / "jwt.sql"
            file.write_bytes(b"changed")
            with self.assertRaisesRegex(ValueError, "checksum"):
                sql.read()
            file.unlink()
            with self.assertRaises(ValueError):
                sql.read()
            file.symlink_to(sql.DIRECTORY / "logs.sql")
            with self.assertRaises(ValueError):
                sql.read()
