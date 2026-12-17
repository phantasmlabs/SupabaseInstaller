#!/usr/bin/env python3
"""Unit checks. Set HA_SINGLETON_DOCKER=1 to exercise a disposable internal network."""
from contextlib import ExitStack
import importlib.util
import ipaddress
import json
import os
from pathlib import Path
import secrets
import subprocess
import sys
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import AsyncMock, patch

spec = importlib.util.spec_from_file_location("singleton", Path(__file__).with_name("run-ha-singleton.py"))
runner = importlib.util.module_from_spec(spec)
spec.loader.exec_module(runner)
guard_spec = importlib.util.spec_from_file_location("guard", runner.RELAY.with_name("guard.py"))
guard = importlib.util.module_from_spec(guard_spec)
guard_spec.loader.exec_module(guard)
PREFIX = "org.supabase-manager.ha-"
LABELS = {PREFIX + "writer-ingress": "on", PREFIX + "s3-gate": "9443,10.1.4.1:443,10.1.4.2,20",
          PREFIX + "writer-gates": "10.1.1.1:8003,10.1.1.2:8003,10.1.1.3:8003",
          PREFIX + "singleton-gates": "10.1.2.1,10.1.2.2,10.1.2.3,8444,8445,4"}


class TestScheduleGuard(unittest.IsolatedAsyncioTestCase):
    async def test_duplicate_and_async_claims_never_admit_a_job(self):
        session = guard.Guard(None)
        session.query = AsyncMock(side_effect=[(True,), (False,)])
        with self.assertRaisesRegex(RuntimeError, "another owner"):
            await session.acquire("job", "run")
        session.query = AsyncMock(side_effect=[(True,), (True,), (False,)])
        with self.assertRaisesRegex(RuntimeError, "synchronous replication"):
            await session.acquire("job", "run")
        session.query = AsyncMock(side_effect=[(True,), (True,), (True,), None, None])
        with self.assertRaises(guard.AlreadyClaimed):
            await session.acquire("job", "run")
        calls = session.query.await_args_list
        self.assertIn("remote_apply", calls[3].args[0])
        self.assertIn("ON CONFLICT (job, run_id) DO NOTHING", calls[4].args[0])
        self.assertEqual(calls[4].args[1], ("job", "run"))

    async def test_lost_reply_and_withdrawn_writer_abort_startup(self):
        session = guard.Guard(None)
        for result in ([ConnectionError("lost reply")], [(True,), (False,)]):
            session.query = AsyncMock(side_effect=[(True,), (True,), (True,), None, *result])
            with self.assertRaises((ConnectionError, RuntimeError)):
                await session.acquire("job", "run")
            claims = [c for c in session.query.await_args_list if c.args[0].startswith("INSERT")]
            self.assertEqual(len(claims), 1)


class TestSingleton(unittest.TestCase):
    def test_check_schedule_without_docker(self):
        with TemporaryDirectory() as directory, patch.object(runner, "docker") as docker:
            base = Path(directory).resolve()
            env, creds, ca = [base / name for name in ("env", "scheduler", "ca.crt")]
            subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                            "-subj", "/CN=local", "-keyout", str(base / "key"), "-out", str(ca)],
                           check=True, stderr=subprocess.DEVNULL)
            env.write_text("JOB_TEST=1\n")
            creds.write_text('{"database":"postgres","user":"scheduler","password":"test"}')
            for path in (env, creds):
                path.chmod(0o600)
            image = "sha256:" + "1" * 64
            argv = ["run", "--check", "--schedule", "job", "--run-id", "first", "--scheduler-file", str(creds),
                    "--pg-ca", str(ca), "--env-file", str(env), "--bridge", "task", "--pg-name", "pg-a",
                    "--s3-name", "objects.example", "--relay-image", image, "--task-image", image]
            with patch.object(sys, "argv", argv):
                self.assertEqual(runner.main(), 0)
                for bad in ('{"user":"one","user":"two","database":"postgres","password":"test"}',
                            '{"database":"postgres","user":"scheduler","password":""}', '[]', '{}', '{'):
                    creds.write_text(bad)
                    with self.assertRaises((RuntimeError, ValueError)):
                        runner.main()
                creds.write_text('{"database":"postgres","user":"scheduler","password":"test"}')
                ca.write_text("not a certificate")
                with self.assertRaises(OSError):
                    runner.main()
            docker.assert_not_called()

    def test_local_lock_and_crash_recovery(self):
        with TemporaryDirectory() as directory, patch.object(runner, "docker", return_value="") as docker:
            path = Path(directory) / "state"
            with self.assertRaisesRegex(RuntimeError, "crash"):
                with runner.ownership(path) as old:
                    with self.assertRaisesRegex(RuntimeError, "supervisor is active"):
                        with runner.ownership(path):
                            self.fail("concurrent owner")
                    self.assertEqual(docker.call_count, 1)
                    raise RuntimeError("crash")
            ids = {c * 64: runner.NAME + "-" + role for c, role in zip("abc", ["back", "front", "task"])}
            volume = runner.NAME + "-" + old
            removed = []

            def recover(*cmd):
                if cmd[:2] == ("container", "ls"):
                    return "\n".join(k + " " + v for k, v in ids.items())
                if cmd[:2] == ("container", "inspect"):
                    return "/" + ids[cmd[-1]] + " " + old
                if cmd[:2] == ("volume", "ls"):
                    return volume
                if cmd[:2] == ("volume", "inspect"):
                    return old
                if cmd[0] == "rm" or cmd[:2] == ("volume", "rm"):
                    removed.append(cmd[-1])
                    return ""
                raise AssertionError(cmd)
            docker.side_effect = recover
            with runner.ownership(path) as fresh:
                self.assertNotEqual(fresh, old)
                self.assertEqual(removed, ["c" * 64, "b" * 64, "a" * 64, volume])
            self.assertEqual(list(path.iterdir()), [])

    def test_does_not_delete_foreign_or_legacy_task(self):
        name = runner.NAME + "-task"
        for token in (None, "a" * 32):
            with patch.object(runner, "docker", side_effect=["b" * 64 + " " + name, "/" + name + " foreign"]) as docker:
                with self.assertRaises(RuntimeError):
                    runner.recover(token)
                self.assertFalse(any(c.args[0] == "rm" for c in docker.call_args_list))

    def test_revoke_stops_task_before_removing_relays(self):
        route = ("10.1.2.2", "10.1.1.2", "8444", "8445", "4")
        args = SimpleNamespace(bridge="task", relay_image="relay", task_image="task", pg_name="pg-b",
                               s3_name="s3.test", env_file="/dev/null", schedule="job", run_id="first",
                               scheduler_file="/scheduler", pg_ca="/ca")
        ids = {role: c * 64 for role, c in zip(("back", "front", "task"), "abc")}
        removed = []
        started = []
        token = "e" * 32

        def docker(*cmd):
            if cmd[0] == "network":
                return json.dumps([dict(Id="net", Name="task", Driver="bridge", IPAM={"Config":[{"Subnet":"10.1.2.0/24"}]})])
            if cmd[:2] == ("volume", "create"):
                self.assertIn(runner.OWNER + "=" + token, cmd)
                return cmd[-1]
            if cmd[0] == "create":
                self.assertIn(runner.OWNER + "=" + token, cmd)
                return ids[cmd[2].removeprefix(runner.NAME + "-")]
            if cmd[0] == "start":
                started.append(cmd[1])
            if cmd[0] == "inspect":
                return "false" if cmd[-1] == ids["back"] and ids["task"] in started else "true"
            if cmd[0] == "rm":
                removed.append(cmd[-1])
            return ""

        with patch.object(runner, "docker", docker), patch.object(runner, "relay_ready", return_value=True):
            with self.assertRaisesRegex(RuntimeError, "agent or relay stopped"):
                runner.launch(args, "agent", route, token)
        self.assertEqual(removed, [ids[k] for k in ("task", "front", "back")])

    def test_routes(self):
        self.assertEqual(runner.routes(LABELS, {"10.1.1.2"}), ("10.1.2.2", "10.1.1.2", "8444", "8445", "4"))
        for local in (set(), {"10.1.1.1", "10.1.1.3"}):
            with self.assertRaises(ValueError):
                runner.routes(LABELS, local)
        for value in ("", "10.1.1.1,10.1.2.2,10.1.2.3,8444,8445,4", "10.1.2.1,10.1.2.2,10.1.2.3,5432,8445,4"):
            with self.assertRaises((RuntimeError, ValueError)):
                runner.routes({**LABELS, PREFIX + "singleton-gates": value}, {"10.1.1.2"})

    @unittest.skipUnless(os.getenv("HA_SINGLETON_DOCKER") == "1", "Docker opt-in")
    def test_docker(self):
        docker = runner.docker
        image = docker("image", "inspect", "--format", "{{.Id}}", "supabase/studio:2026.11.30-sha-2135b29")
        name = "test-singleton-" + secrets.token_hex(8)
        args = SimpleNamespace(bridge=name, relay_image=image, task_image=image, pg_name="pg-a", s3_name="s3.test",
                               env_file="/dev/null")
        with ExitStack() as stack:
            network = docker("network", "create", "--internal", name)
            stack.callback(docker, "network", "rm", network)
            subnet = ipaddress.ip_network(json.loads(docker("network", "inspect", network))[0]["IPAM"]["Config"][0]["Subnet"])
            source, host = str(subnet[3]), str(subnet[2])
            server = """
import asyncio, sys
revoked=False
sessions=set()
async def answer(r,w):
    global revoked
    data = await r.read(32)
    port=w.get_extra_info('sockname')[1]
    if revoked:
        w.close()
        return
    if data == b'revoke':
        revoked=True
        for channel in sessions:
            channel.close()
        w.close()
        return
    if data == b'hold':
        sessions.add(w)
        w.write(b'ok')
        await w.drain()
        await r.read()
        sessions.discard(w)
        w.close()
        return
    if data == bytes.fromhex('0000000804d2162f') and port==8444:
        w.write(b'S')
    else:
        w.write((w.get_extra_info('peername')[0] + ':' + str(port)).encode() + data)
    await w.drain()
    w.close()
async def main():
    servers = [await asyncio.start_server(answer,'0.0.0.0',p) for p in (8444,8445,5432,443)]
    await asyncio.gather(*(s.serve_forever() for s in servers))
asyncio.run(main())
"""
            target = docker("run", "--rm", "-d", "--network", network, "--ip", host,
                            "--entrypoint", "python3", image, "-I", "-B", "-c", server)
            stack.callback(docker, "rm", "-f", "-v", target)
            probe = """
import os, socket, sys
host,source=sys.argv[1:]
assert os.getuid()==10001 and not os.path.exists('/relay/sql')
assert all(name=='lo' or open('/sys/class/net/'+name+'/operstate').read().strip() == 'down' for _,name in socket.if_nameindex()), socket.if_nameindex()
for name,p in [('pg-a',8444),('s3.test',8445)]:
    with socket.create_connection((name,p),timeout=2) as sock:
        sock.sendall(b'challenge')
        assert sock.recv(128)==(source+':'+str(p)+'challenge').encode()
for dest,p in [(host,5432),(host,443),(host,8444),(host,8445),('127.0.0.1',5432),('127.0.0.1',443)]:
    try:
        socket.create_connection((dest,p),timeout=1)
    except OSError:
        continue
    raise AssertionError('bypass')
# Hold both streams through a simulated withdrawal and then try fresh
# connections via the only paths reachable from the task namespace.
routes=[('pg-a',8444),('s3.test',8445)]
held=[socket.create_connection(route,timeout=3) for route in routes]
for channel in held:
    channel.sendall(b'hold')
    assert channel.recv(2)==b'ok'
with socket.create_connection(routes[0],timeout=3) as trigger:
    trigger.sendall(b'revoke')
    assert trigger.recv(1)==b''
for channel in held:
    assert channel.recv(1)==b''
    channel.close()
for route in routes:
    with socket.create_connection(route,timeout=3) as channel:
        channel.sendall(b'challenge')
        assert channel.recv(1)==b''
"""
            def instrument(*cmd):
                if cmd[0] == "create" and cmd[2] == name + "-task":
                    return docker(*(x for x in cmd[:-1] if x != "--log-driver=none"), "--entrypoint", "python3", image, "-I", "-B", "-c", probe, host, source)
                if cmd[0] == "wait":
                    import subprocess
                    subprocess.run(["docker", "logs", cmd[1]])
                return docker(*cmd)
            # The job never exits voluntarily. Exercise the same supervisor
            # path taken when a scheduled back relay loses its guard session.
            created = {}
            removed = []
            def lose_relay(*cmd):
                if cmd[0] == "create":
                    role = cmd[2].removeprefix(name + "-")
                    if role == "task":
                        cmd = (*cmd[:-1], "--entrypoint", "python3", image,
                               "-I", "-B", "-c", "import time; time.sleep(60)")
                    created[role] = docker(*cmd)
                    return created[role]
                if cmd[0] == "start" and cmd[1] == created.get("task"):
                    result = docker(*cmd)
                    self.assertEqual(docker("inspect", "--format", "{{.State.Running}}", cmd[1]), "true")
                    docker("kill", created["back"])
                    return result
                if cmd[0] == "rm":
                    removed.append(cmd[-1])
                return docker(*cmd)
            with patch.object(runner, "docker", lose_relay), patch.object(runner, "NAME", name):
                with self.assertRaisesRegex(RuntimeError, "agent or relay stopped"):
                    runner.launch(args, target, (source, host, "8444", "8445", "4"))
                self.assertEqual(removed, [created[role] for role in ("task", "front", "back")])
                self.assertEqual(docker("container", "ls", "-aq", "--filter", "name=" + name + "-"), "")

            with patch.object(runner, "docker", instrument), patch.object(runner, "NAME", name):
                self.assertEqual(runner.launch(args, target, (source, host, "8444", "8445", "4")), 0)
                with self.assertRaises(RuntimeError):
                    runner.launch(args, target, (source, host, "8444", "8445", "4"))


if __name__ == "__main__":
    unittest.main()
