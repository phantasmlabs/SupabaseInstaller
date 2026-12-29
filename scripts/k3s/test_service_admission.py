"""Regression for the boundary between health probes and Worker admission."""
from concurrent.futures import ThreadPoolExecutor
from http.server import BaseHTTPRequestHandler, HTTPServer
import os
import unittest
from unittest.mock import patch

import installer_host
import topology
import worker_services


class Admission(unittest.TestCase):
    @unittest.skipUnless(os.getenv("SBI_LOCAL_HTTP")=="1","requires local loopback")
    def test_health_request_does_not_leave_a_keepalive(self):
        for path in ("/health","/status"):
            seen=[]
            class Handler(BaseHTTPRequestHandler):
                protocol_version="HTTP/1.1"
                def log_message(self,*args):
                    pass
                def do_GET(self):
                    self.connection.settimeout(2)
                    seen.append((self.path,self.headers.get("Connection")))
                    self.send_response(200)
                    self.send_header("Content-Length","2")
                    self.end_headers()
                    self.wfile.write(b"ok")
                    seen.append(self.connection.recv(1))
            with HTTPServer(("127.0.0.1",0),Handler) as server, ThreadPoolExecutor(1) as pool:
                server.timeout=3
                future=pool.submit(server.handle_request)
                topology.node_get(None,*server.server_address,path,timeout=6,limit=65536)
                future.result(timeout=4)
            self.assertEqual(seen,[(path,"close"),b""])

    def test_worker_rejects_busy_or_incomplete_samples_after_probe(self):
        for role,port in (("auth",9999),("storage",5000)):
            c=dict(name=role,image="pinned")
            member=dict(metadata=dict(name="pod",namespace="test"),
                        spec=dict(nodeName="node",containers=[c]),
                        status=dict(containerStatuses=[dict(name=role,ready=True)]))
            def verify(raw):
                with patch.object(worker_services,"image_check"):
                    worker_services.check_listener(lambda *a,**kw:raw.encode(),dict(namespace="test"),
                                                   {},role,c,port,"node",{},member)
            def row(width,state):
                return f"1: {'0'*width}:{port:04X} {'0'*width}:01FF {state} 0 0 0 0 0 1\n"
            header="sl local_address\n"
            for width in (8,32):
                def sample(state):
                    rows=row(width,"0A")+row(width,state)
                    return header+rows+header if width==8 else header+header+rows
                verify(sample("06"))
                for state in ("01","02","03","04","05","08","09","0B","0C","FF"):
                    with patch("sys.stderr") as err, self.assertRaisesRegex(installer_host.Stop,"listener busy"):
                        verify(sample(state))
                    message=err.write.call_args_list[0].args[0]
                    self.assertIn("-"+state,message)
                    self.assertNotIn("01FF",message)
                    self.assertNotIn("node",message)
            for raw in (header+row(8,"0A"),header*2,header+"truncated\n"+header):
                with self.assertRaises(ValueError):
                    verify(raw)
