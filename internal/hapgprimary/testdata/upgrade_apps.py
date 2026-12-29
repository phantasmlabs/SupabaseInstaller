"""No Docker access. Exercise the public command boundary and primary binding."""
import base64
import contextlib
import io
import json
from pathlib import Path
import runpy
import sys
from unittest.mock import MagicMock, patch

driver = MagicMock()
sys.modules["psycopg2"] = driver
scope = "sbi-ha-" + "a" * 32
manifest = dict(id="a" * 32, scope=scope, manifestSha256="b" * 64, state="prepared")
# The primary embeds these sources even when the standalone HA CLI isn't shipped.
source = Path(__file__).resolve().parents[1]
program = "\n".join((source / name).read_text() for name in ("rest.py", "quorum.py", "upgrade_apps.py")) + "\nmain()\n"
compile(program, "upgrade", "exec")
cli = source.parents[1] / "scripts/upgrade-ha-app-services.py"
if cli.is_file():
    module = runpy.run_path(str(cli))
    upgrade = module["upgrade"]
    inspect = f"{'1'*64} /{scope}-pg-a true {'2'*64} /bin/bash adopt 123"
    with patch.dict(upgrade.__globals__, check_local_engine=lambda: None,
                    run=MagicMock(side_effect=[inspect, "upgrade-required"])) as env:
        assert upgrade(manifest, "123", False) == "upgrade-required"
        args = env["run"].call_args.args
        assert args[3] == "1" * 64 and args[-1] == "check"
        assert env["run"].call_args.kwargs["program"] == program
    for case in (inspect.replace("adopt 123", "adopt 124"), inspect.replace("true", "false")):
        with patch.dict(upgrade.__globals__, check_local_engine=lambda: None, run=MagicMock(return_value=case)) as env:
            try:
                upgrade(manifest, "123", True)
                raise AssertionError("wrong primary")
            except module["Failure"]:
                assert env["run"].call_count == 1

code = {}
exec(program.removesuffix("\nmain()\n"), code)
sys.argv = ["-", "123", "pg-a", scope, manifest["manifestSha256"], "apply"]
password = "p" * 43
replication = code["derive"](password, "replication", manifest["manifestSha256"])
cfg = {"scope": scope, "name": "pg-a", "postgresql": {"authentication": {
    "superuser": {"username": "supabase_admin", "password": password},
    "replication": {"password": replication}}}}
for case in ("ok", "wrong-manifest", "switch", "lost", "legacy-hba", "wrong-db"):
    cfg["postgresql"]["authentication"]["replication"]["password"] = "bad" if case == "wrong-manifest" else replication
    cur = driver.connect.return_value.cursor.return_value.__enter__.return_value
    cur.fetchone.return_value = ("124" if case == "wrong-db" else "123", False, True, "/run/supabase-ha/writer_hba.conf")
    cur.fetchall.return_value = [] if case == "legacy-hba" else [
        ("postgres", "supabase_auth_admin"), ("postgres", "supabase_storage_admin"), ("_supabase", "ha_pool_meta")]
    code["rest"] = MagicMock(side_effect=[
        json.dumps(dict(role="primary", state="running", database_system_identifier="123")),
        json.dumps(dict(scope=scope, scheduled_switchover=case == "switch"))])
    code["quorum"] = MagicMock(side_effect=[9, 10 if case == "lost" else 9])
    code["migrate"] = MagicMock(side_effect=["upgraded", "ready"])
    with patch("builtins.open", return_value=io.StringIO(json.dumps(cfg))), contextlib.redirect_stdout(io.StringIO()) as output:
        try:
            code["main"]()
            assert case == "ok" and output.getvalue() == "upgraded\n"
        except SystemExit:
            assert case != "ok" and not output.getvalue()
            if case != "lost":
                assert not code["migrate"].called
