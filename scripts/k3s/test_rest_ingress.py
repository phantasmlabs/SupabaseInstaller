import os
import unittest

import rest_ingress
import v3_auth_gateway as gateway

BINDING = dict(api="https://shop.test", operation="a"*32)
UPSTREAM = "10.43.244.113:3000"
PORT = 18762


def site():
    routes = "".join(
        " location /"+role+"/v1/ {\n"
        "  if ($sbi_valid = 0) { return 401; }\n"
        + gateway.HEADER
        + "  proxy_http_version 1.1;\n  proxy_set_header Host $host;\n"
        + "  proxy_pass http://"+UPSTREAM+"/;\n }\n"
        for role in ("auth", "rest", "storage", "functions", "realtime"))
    return gateway.render(" server_name shop.test;\n"*2 +
                          " listen 443 ssl;\n set $sbi_valid 0;\n" + gateway.MARK + routes, BINDING)


class Ingress(unittest.TestCase):
    def test_retain_existing_retry_policy(self):
        header = "  proxy_set_header Host $host;\n"
        original = site().replace(header, "  proxy_next_upstream off;\n" + header)
        active = rest_ingress.render(original, BINDING, UPSTREAM, PORT)
        self.assertEqual(active.count("proxy_next_upstream off;"), 5)
        self.assertEqual(active, rest_ingress.render(active, BINDING, UPSTREAM, PORT))
        self.assertEqual(original, rest_ingress.render(active, BINDING, UPSTREAM, PORT, True))
        self.assertEqual(original, rest_ingress.render(original, BINDING, UPSTREAM, PORT, True))

    def test_rotation_safe_and_reversible(self):
        original = site()
        active = rest_ingress.render(original, BINDING, UPSTREAM, PORT)
        self.assertEqual(active.count("proxy_next_upstream off;"), 1)
        self.assertEqual(active.count("proxy_pass http://sbi_rest_18762/;"), 1)
        self.assertEqual(active.count("proxy_pass http://"+UPSTREAM+"/;"), 4)
        self.assertEqual(active, gateway.render(active, BINDING))
        self.assertEqual(active, rest_ingress.render(active, BINDING, UPSTREAM, PORT))
        self.assertEqual(original, rest_ingress.render(active, BINDING, UPSTREAM, PORT, True))
        self.assertEqual(original, rest_ingress.render(original, BINDING, UPSTREAM, PORT, True))
        self.assertEqual(original+"# updated\n", rest_ingress.render(
            active+"# updated\n", BINDING, UPSTREAM, PORT, True))

    def test_reject_drift(self):
        original = site()
        active = rest_ingress.render(original, BINDING, UPSTREAM, PORT)
        for text in [
            original.replace("shop.test", "other.test"),
            original.replace("location /rest/v1/", "location /wrong/v1/"),
            original.replace("location /storage/v1/", "location /rest/v1/"),
            original.replace("proxy_pass", "proxy_next_upstream error;\n  proxy_pass"),
            original.replace("proxy_set_header apikey", "#"),
            active.replace("18762", "18763"),
            active.replace("off;", "timeout;"),
            active.replace("keepalive 32;", "keepalive 4;"),
            active.replace('Connection "";', 'Connection "close";'),
            original.replace("proxy_http_version 1.1;", "proxy_http_version 1.0;"),
            "upstream sbi_rest_18762 {}\n" + original,
        ]:
            with self.assertRaises(ValueError):
                rest_ingress.render(text, BINDING, UPSTREAM, PORT)
        for address in ("192.168.1.1:3000", "169.254.169.254:3000", UPSTREAM+";"):
            with self.assertRaises(ValueError):
                rest_ingress.render(original, BINDING, address, PORT)
        for port in (0, 65536, "10000;"):
            with self.assertRaises(ValueError):
                rest_ingress.render(original, BINDING, UPSTREAM, port)


@unittest.skipUnless(os.getenv("SBI_NGINX_DOCKER") == "1", "local Docker only")
class Smoke(unittest.TestCase):
    def test_forwarding(self):
        import subprocess
        original = site().replace("  proxy_set_header Host", "  proxy_next_upstream off;\n  proxy_set_header Host")
        active = rest_ingress.render(original, BINDING, UPSTREAM, PORT)
        start = active.index(" location /rest/v1/")
        end = active.index("\n }", start) + 3
        conf = """events {}
http { access_log off;
 server {
  listen 127.0.0.1:18762;
  return 200 "$request_uri|$request_method|$http_authorization|$http_apikey|$http_prefer";
 }
 server {
  listen 127.0.0.1:8080;
  set $sbi_valid 1;
  set $sbi_key mapped;
  set $sbi_forward_key mapped;
""" + gateway.MARK + active[start:end] + "\n }\n}\n"
        conf = conf.replace("http {", "http {\n" + active.split("}\n", 1)[0] + "}\n")
        cmd = """set -eu
cat >/tmp/test.conf
nginx -t -c /tmp/test.conf
nginx -c /tmp/test.conf
wget -qO- --post-data '{}' --header "Authorization: Bearer user" --header "apikey: original" --header "Prefer: return=representation" 'http://127.0.0.1:8080/rest/v1/rpc/test?x=42'
"""
        reply = subprocess.check_output(["docker", "run", "--pull=never", "--network=none", "--rm",
                                         "-i", "nginx:alpine", "sh", "-c", cmd], input=conf, text=True, timeout=25)
        self.assertEqual(reply, "/rpc/test?x=42|POST|Bearer user|mapped|return=representation")
