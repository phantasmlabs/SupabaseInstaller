"""Local HA Realtime supervisor checks. No database or Docker daemon needed."""
import asyncio
import hashlib
import importlib.util
import json
import socket
import ssl
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import AsyncMock, patch

spec = importlib.util.spec_from_file_location("realtime", Path(__file__).with_name("run-ha-realtime.py"))
rt = importlib.util.module_from_spec(spec)
spec.loader.exec_module(rt)
ENV = dict(DB_PASSWORD="p" * 43, API_JWT_SECRET="a" * 43, ANON_KEY="a.b." + "c" * 40,
           SECRET_KEY_BASE="z" * 80, DB_ENC_KEY="e" * 16)
CFG = dict(network="sbi-ha-" + "a" * 32, image="sha256:" + "b" * 64,
           relayImage="sha256:" + "c" * 64, pgName="pg-b")
GATES = {"org.supabase-manager.ha-writer-ingress": "on",
         "org.supabase-manager.ha-writer-gates": "10.1.1.1:6501,10.1.1.2:6502,10.1.1.3:6503"}


class Configuration(unittest.TestCase):
    def test_pg17_bootstrap_requires_pinned_migrations(self):
        spec = importlib.util.spec_from_file_location("prepare", Path(__file__).with_name("render-ha-realtime-prepare.py"))
        prepare = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(prepare)
        fixture = b"-- test migration\nSET row_security = off;\nSELECT pg_catalog.set_config('search_path', '', false);"
        with self.assertRaises(ValueError):
            prepare.render(fixture)
        with patch.object(prepare, "SHA256", hashlib.sha256(fixture).hexdigest()):
            script = prepare.render(fixture)
        self.assertNotIn(r"\ir ", script)
        self.assertIn("SET LOCAL row_security = off;", script)
        self.assertIn("set_config('search_path', '', true)", script)
        self.assertLess(script.index("BEGIN;"), script.index("-- test migration"))
        self.assertLess(script.index("-- test migration"), script.index("COMMIT;"))
        self.assertIn("NOSUPERUSER NOCREATEDB NOCREATEROLE", script)
        self.assertNotIn("GRANT supabase_admin TO ha_realtime", script)

    def test_local_only(self):
        self.assertEqual(rt.local_gate(GATES, {"10.1.1.2"}, "pg-b"), ("10.1.1.2", 6502))
        for addresses in (set(), {"10.1.1.1"}, {"10.1.1.2", "10.1.1.3"}):
            with self.assertRaises((ValueError, RuntimeError)):
                rt.local_gate(GATES, addresses, "pg-b")

    def test_config_and_ca(self):
        with tempfile.TemporaryDirectory() as temp:
            d = Path(temp).resolve()
            ca, key, conf, env = (d / name for name in ("ca.pem", "key", "cfg", "rt.env"))
            ini = d / "openssl.cnf"
            ini.write_text("[req]\ndistinguished_name=dn\nx509_extensions=v3\n[dn]\n[v3]\nbasicConstraints=critical,CA:true\n")
            subprocess.run(["openssl", "req", "-new", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                            "-keyout", str(key), "-out", str(ca), "-config", str(ini),
                            "-subj", "/CN=" + CFG["network"] + ":pg-ca"], check=True, stderr=subprocess.DEVNULL)
            cfg = dict(CFG, pgCA=str(ca), envFile=str(env))
            conf.write_text(json.dumps(cfg))
            env.write_text("".join(f"{k}={v}\n" for k, v in ENV.items()))
            ca.chmod(0o644)
            conf.chmod(0o600)
            env.chmod(0o600)
            self.assertEqual(rt.settings(conf)[2], ENV)
            for file in (ca, env, conf):
                file.chmod(0o666)
                with self.assertRaises(RuntimeError):
                    rt.settings(conf)
                file.chmod(0o600)
            conf.write_text(json.dumps(dict(cfg, network="sbi-ha-" + "e" * 32)))
            with self.assertRaisesRegex(RuntimeError, "unrelated"):
                rt.settings(conf)
            conf.write_text(json.dumps(cfg))
            env.write_text(env.read_text() + "DB_HOST=pg-a\n")
            with self.assertRaises(RuntimeError):
                rt.settings(conf)

    def test_loopback_and_no_secret_arguments(self):
        args, values = rt.app_args(CFG, ENV, "private", False)
        self.assertEqual(values["DB_HOST"], "127.0.0.1")
        self.assertEqual(values["DB_PORT"], "5432")
        self.assertEqual(values["DB_USER"], "ha_realtime")
        self.assertEqual(values["SEED_SELF_HOST"], "false")
        self.assertEqual(values["DB_PASSWORD"], ENV["DB_PASSWORD"])
        self.assertIn("container:private", args)
        for secret in ENV.values():
            self.assertNotIn(secret, " ".join(args))


class Supervision(unittest.IsolatedAsyncioTestCase):
    async def test_local_gate_tls_negotiation_and_plaintext_refusal(self):
        with tempfile.TemporaryDirectory() as temp, socket.socket() as listener:
            d = Path(temp)
            ca, key = d / "cert", d / "key"
            ini = d / "openssl.cnf"
            ini.write_text("[req]\ndistinguished_name=dn\nx509_extensions=v3\n[dn]\n[v3]\n"
                           "subjectAltName=DNS:pg-b\nbasicConstraints=critical,CA:true\n")
            subprocess.run(["openssl", "req", "-new", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                            "-keyout", str(key), "-out", str(ca), "-config", str(ini), "-subj", "/CN=pg-b"],
                           check=True, stderr=subprocess.DEVNULL)
            client = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
            client.load_verify_locations(cafile=str(ca))
            server = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
            server.load_cert_chain(str(ca), str(key))
            listener.bind(("127.0.0.1", 0))
            listener.listen()
            listener.settimeout(3)

            def serve():
                with listener.accept()[0] as conn:
                    conn.settimeout(3)
                    self.assertEqual(conn.recv(8), rt.SSL_REQUEST)
                    conn.sendall(b"N")
                with listener.accept()[0] as conn:
                    conn.settimeout(3)
                    self.assertEqual(conn.recv(8), rt.SSL_REQUEST)
                    conn.sendall(b"S")
                    with server.wrap_socket(conn, server_side=True) as peer:
                        self.assertEqual(peer.recv(1), b"X")
                        peer.sendall(b"Y")
                        # Wait for the client to close instead of racing its final write.
                        self.assertEqual(peer.recv(1), b"")

            serving = asyncio.get_running_loop().run_in_executor(None, serve)
            with self.assertRaisesRegex(RuntimeError, "refused TLS"):
                await rt.upstream(listener.getsockname(), client, "pg-b")
            reader, writer = await rt.upstream(listener.getsockname(), client, "pg-b")
            writer.write(b"X")
            self.assertEqual(await reader.readexactly(1), b"Y")
            writer.close()
            await writer.wait_closed()
            await serving

    async def test_tenant_reused_only_for_same_project_and_credentials(self):
        state = {}
        async def fetch(conn, sql, args=()):
            if "INSERT" in sql:
                state["pin"] = args
                return args
            if "SELECT fingerprint" in sql:
                return state.get("pin")
            if "to_regclass" in sql:
                return ("tenants" in state,)
            return state["tenants"]
        with patch.object(rt, "fetch", fetch):
            self.assertTrue(await rt.initial_seed(None, CFG, ENV))
            state["tenants"] = (1, "realtime-dev")
            self.assertFalse(await rt.initial_seed(None, CFG, ENV))
            with self.assertRaises(RuntimeError):
                await rt.initial_seed(None, CFG, dict(ENV, DB_PASSWORD="other"))
            state.pop("pin")
            with self.assertRaises(RuntimeError):
                await rt.initial_seed(None, CFG, ENV)

    async def test_revocation_closes_idle_clients_before_waiting_for_server(self):
        active = asyncio.Event()
        finished = asyncio.Event()

        async def hold(reader, writer):
            active.set()
            try:
                await reader.read()
            finally:
                finished.set()

        async def exercise():
            async with rt.revocable_listener(asyncio.start_server, hold, "127.0.0.1", 0) as listener:
                reader, writer = await asyncio.open_connection(*listener.sockets[0].getsockname())
                await active.wait()
            self.assertTrue(finished.is_set())
            self.assertFalse(listener.is_serving())
            self.assertEqual(await reader.read(), b"")
            writer.close()
            await writer.wait_closed()

        await asyncio.wait_for(exercise(), 3)

    async def test_revocation_cuts_heartbeat_while_docker_is_busy(self):
        started = asyncio.Event()
        app_stopped = asyncio.Event()
        writers = []
        async def watch(conn, statement):
            await started.wait()
            raise RuntimeError("lost writer")
        async def start(role, *args, **kwargs):
            if role == "relay":
                src = args[-1]
                compile(src, "relay", "exec")
                self.assertIn("managed-realtime-b", args)
                reader, writer = await asyncio.open_unix_connection(d / "control")
                writers.append((reader, writer))
                writer.write(b"R")
                await writer.drain()
                return "private"
            started.set()
            try:
                await asyncio.Future()
            finally:
                app_stopped.set()
        with tempfile.TemporaryDirectory(dir="/tmp") as temp:
            d = Path(temp)
            with patch.object(rt, "query", watch), patch.object(rt, "start", start), \
                    patch.object(rt, "initial_seed", AsyncMock(return_value=False)):
                with self.assertRaisesRegex(RuntimeError, "lost writer"):
                    await asyncio.wait_for(rt.run_active(CFG, None, ENV, None, ("agent", ("10.1.1.2", 6502), "net"), d), 3)
                self.assertTrue(app_stopped.is_set())
                reader, writer = writers[0]
                self.assertEqual(await asyncio.wait_for(reader.read(), 1), b"")
                writer.close()
                await writer.wait_closed()

    async def test_foreign_container_not_removed(self):
        calls = AsyncMock(side_effect=["a" * 64, "/other v1"])
        with patch.object(rt, "docker", calls), self.assertRaises(RuntimeError):
            await rt.cleanup()
        self.assertEqual(calls.await_count, 2)

    async def test_new_writer_only_after_lock_acquired_and_cleanup_before_unlock(self):
        events = []
        class Conn:
            def close(self):
                events.append("released")
        async def ok(*args):
            events.append("cleanup")
        async def active(*args):
            events.append("running")
            raise RuntimeError("revoked")
        with tempfile.TemporaryDirectory(dir="/tmp") as temp, patch.object(rt, "STATE", Path(temp)), \
                patch.dict("sys.modules", psycopg2=type("PG", (), {"Error": OSError})), \
                patch.object(rt, "cleanup", ok), patch.object(rt, "run_active", active), \
                patch.object(rt, "installed", AsyncMock(return_value=("agent", (), "network"))), \
                patch.object(rt, "acquire", AsyncMock(side_effect=[OSError(), Conn()])) as acquire, \
                patch.object(rt.asyncio, "sleep", AsyncMock()), patch.object(asyncio.get_running_loop(), "add_signal_handler"):
            with self.assertRaisesRegex(RuntimeError, "revoked"):
                await rt.supervise(CFG, None, ENV)
            self.assertEqual(acquire.await_count, 2)
            self.assertEqual(events, ["cleanup", "running", "cleanup", "released"])


if __name__ == "__main__":
    unittest.main()
