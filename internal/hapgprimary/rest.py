import base64
import http.client
import json
import socket
import ssl
import sys


def rest(path, auth=None, payload=None, timeout=3):
    # Dial loopback even with ambiguous DNS, verify the member's actual SAN.
    context = ssl.create_default_context(cafile="/run/supabase-ha/tls/pg-ca.crt")
    conn = http.client.HTTPSConnection(sys.argv[2], 8008, context=context, timeout=timeout)
    conn._create_connection = lambda addr, timeout, *args: socket.create_connection(("127.0.0.1", 8008), timeout)
    try:
        if auth is None:
            conn.request("GET", path)
        else:
            token = base64.b64encode((auth["username"] + ":" + auth["password"]).encode()).decode()
            conn.request("POST", path, json.dumps(payload or {}),
                         {"Authorization": "Basic " + token, "Content-Type": "application/json"})
        response = conn.getresponse()
        if response.status not in (200, 202):
            sys.exit(1)
        return response.read()
    finally:
        conn.close()
