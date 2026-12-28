"""Isolated GoTrue custom provider checks. Uses local Docker images only."""
import argparse
import base64
import hashlib
import hmac
import json
import secrets
import subprocess
import time
import urllib.error
import urllib.request
from urllib.parse import parse_qs, urlsplit
from contextlib import ExitStack

CHANNELS = ["custom:" + name for name in ("wechat", "weibo", "alipay", "taobao", "douyin", "tiktok")]


def docker(*args, optional=False):
    result = subprocess.run(["docker", *args], capture_output=True, text=True)
    if result.returncode and not optional:
        raise RuntimeError(result.stderr.strip())
    return result.stdout.strip()


def encode(value):
    return base64.urlsafe_b64encode(value).decode().rstrip("=")


def token(key):
    data = encode(b'{"alg":"HS256","typ":"JWT"}') + "." + encode(json.dumps(
        {"role": "service_role", "exp": int(time.time()) + 600}).encode())
    return data + "." + encode(hmac.new(key.encode(), data.encode(), hashlib.sha256).digest())


def wait_for(probe):
    for _ in range(120):
        try:
            if probe():
                return
        except OSError:
            pass
        time.sleep(0.5)
    raise RuntimeError("Startup failed: " + probe.__name__)


def check(version, project_domain=False, subnet=None, captcha=None):
    prefix = "social-test-" + secrets.token_hex(6)
    key, password = secrets.token_hex(32), secrets.token_hex(16)
    with ExitStack() as cleanup:
        docker("network", "create", *(["--subnet", subnet] if subnet else []), prefix)
        cleanup.callback(docker, "network", "rm", prefix)

        def start(name, image, env, *options):
            flags = [arg for k, v in env.items() for arg in ("-e", k + "=" + v)]
            cid = docker("run", "-d", "--pull=never", "--network", prefix,
                         "--network-alias", name, *flags, *options, image)
            cleanup.callback(docker, "rm", "-fv", cid)
            return cid

        db = start("db", "supabase/postgres:17.6.1.136", {
            "POSTGRES_PASSWORD": password, "POSTGRES_HOST": "/var/run/postgresql",
            "POSTGRES_DB": "postgres", "JWT_SECRET": key, "JWT_EXP": "3600"})

        def database_ready():
            return docker("exec", db, "psql", "-U", "postgres", "-h", "127.0.0.1",
                          "-Atc", "select 1", optional=True) == "1"

        wait_for(database_ready)
        docker("exec", db, "psql", "-U", "supabase_admin", "-d", "postgres",
               "-c", f"ALTER ROLE supabase_auth_admin PASSWORD '{password}'")
        api_origin = "https://example.com/auth/v1" if project_domain else "http://auth:9999"
        env = {
            "GOTRUE_JWT_AUD": "authenticated",
            "GOTRUE_API_HOST": "0.0.0.0", "GOTRUE_API_PORT": "9999",
            "GOTRUE_DB_DRIVER": "postgres", "GOTRUE_DB_DATABASE_URL":
            f"postgres://supabase_auth_admin:{password}@db:5432/postgres?sslmode=disable",
            "GOTRUE_JWT_SECRET": key, "GOTRUE_JWT_ADMIN_ROLES": "service_role",
            "GOTRUE_SITE_URL": "http://localhost", "API_EXTERNAL_URL": api_origin}
        if captcha:
            env.update(GOTRUE_SECURITY_CAPTCHA_ENABLED="true", GOTRUE_SECURITY_CAPTCHA_PROVIDER=captcha,
                       GOTRUE_SECURITY_CAPTCHA_SECRET="test-only", GOTRUE_EXTERNAL_X_ENABLED="true",
                       GOTRUE_EXTERNAL_X_CLIENT_ID="fresh-client", GOTRUE_EXTERNAL_X_SECRET="test-only",
                       GOTRUE_EXTERNAL_X_REDIRECT_URI=api_origin + "/callback")

        class NoRedirect(urllib.request.HTTPRedirectHandler):
            def redirect_request(self, *args):
                return None

        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
        bases = []
        for name in (["auth", "replica"] if version == "v2.199.0" else ["auth"]):
            auth = start(name, "supabase/gotrue:" + version, env, "-p", "127.0.0.1::9999")
            base = "http://" + docker("port", auth, "9999/tcp")
            bases.append(base)
            wait_for(lambda: opener.open(base + "/health", timeout=2).status == 200)
        print(version, "ready", flush=True)

        if captcha:
            for path in ("signup", "recover", "resend", "otp", "magiclink", "token?grant_type=password",
                         "token?grant_type=refresh_token", "token?grant_type=pkce"):
                req = urllib.request.Request(base + "/" + path, data=b"{}", headers={"Content-Type":"application/json"})
                try:
                    opener.open(req, timeout=4)
                except urllib.error.HTTPError as err:
                    wanted = "validation_failed" if path.endswith(("refresh_token", "pkce")) else "captcha_failed"
                    if err.code != 400 or json.load(err).get("error_code") != wanted:
                        raise RuntimeError("Unexpected CAPTCHA gate on " + path)
                else:
                    raise RuntimeError("Accepted incomplete request on " + path)
            try:
                opener.open(base + "/authorize?provider=x", timeout=4)
            except urllib.error.HTTPError as err:
                if err.code != 302 or urlsplit(err.headers.get("Location", "")).hostname != "x.com":
                    raise RuntimeError("X authorization blocked")
            else:
                raise RuntimeError("Missing X redirect")
            print(captcha, "PASS missing token, refresh, PKCE and X redirect")

        def api(method, path="", body=None):
            endpoint = bases[-1] if method == "GET" else bases[0]
            req = urllib.request.Request(endpoint + "/admin/custom-providers" + path,
                method=method, data=json.dumps(body).encode() if body else None,
                headers={"Authorization": "Bearer " + token(key), "Content-Type": "application/json"})
            try:
                with opener.open(req, timeout=5) as response:
                    return json.loads(response.read() or b"null")
            except urllib.error.HTTPError as err:
                raise RuntimeError(f"{method} {path} {err.code} {err.read()[:300]}") from None

        def gateway_path(identifier):
            return "/oauth/v1/" + identifier[7:] if project_domain else ""

        def provider(identifier):
            gateway = "https://example.com" + gateway_path(identifier)
            return dict(identifier=identifier, provider_type="oauth2",
                name=identifier[7:], client_id="test-client", client_secret=secrets.token_hex(16),
                authorization_url=gateway + "/authorize", token_url=gateway + "/token",
                userinfo_url=gateway + "/userinfo", enabled=True, email_optional=True)

        try:
            api("GET", "/custom:wechat")
        except RuntimeError as err:
            if " 404 " not in str(err):
                raise
        else:
            raise RuntimeError("Expected an empty deployment")

        private = provider("custom:wechat")
        private["token_url"] = "https://host.docker.internal/token"
        try:
            api("POST", body=private)
        except RuntimeError as err:
            if "private network addresses" not in str(err):
                raise
            print(version, "private token URL rejected")
        else:
            raise RuntimeError("Private endpoint unexpectedly accepted")

        for identifier in CHANNELS:
            api("POST", body=provider(identifier))

        def identifiers():
            rows = api("GET")
            return {p["identifier"] for p in rows["providers"]}

        if identifiers() != set(CHANNELS):
            raise RuntimeError("Unexpected provider list")
        for identifier in CHANNELS:
            path = "/" + identifier
            row = api("GET", path)
            if not row["enabled"] or not row["email_optional"]:
                raise RuntimeError("Provider flags not persisted")
            update = provider(identifier)
            del update["provider_type"], update["identifier"]
            api("PUT", path, update)
            persisted = api("GET", path)
            for field in ("client_id", "token_url", "authorization_url", "userinfo_url", "email_optional"):
                if persisted.get(field) != update[field]:
                    raise RuntimeError("Provider sync mismatch: " + field)
            verifier = secrets.token_urlsafe(48)
            challenge = encode(hashlib.sha256(verifier.encode()).digest())
            url = (bases[-1] + "/authorize?provider=" + identifier +
                   "&code_challenge_method=s256&code_challenge=" + challenge)
            try:
                opener.open(url, timeout=3)
            except urllib.error.HTTPError as err:
                location = urlsplit(err.headers.get("Location", ""))
                params = parse_qs(location.query)
                if (err.code not in (302, 303, 307) or location.hostname != "example.com"
                        or location.path != gateway_path(identifier) + "/authorize" or not params.get("state")
                        or params.get("redirect_uri") != [api_origin + "/callback"]):
                    raise RuntimeError(f"Unexpected authorize response: {err.code} {location.path}")
            else:
                raise RuntimeError("Missing authorization redirect")
            api("PUT", path, {"name": "updated", "enabled": False})
            row = api("GET", path)
            if row["enabled"] or row["name"] != "updated":
                raise RuntimeError("Update failed")
            for endpoint in bases:
                try:
                    opener.open(endpoint + "/authorize?provider=" + identifier, timeout=3)
                except urllib.error.HTTPError as err:
                    msg = err.read().lower()
                    if err.code != 400 or (identifier + " is disabled").encode() not in msg:
                        raise
                else:
                    raise RuntimeError("Disabled provider accepted")
            api("DELETE", path)
        if identifiers():
            raise RuntimeError("Delete failed")
        print(version, "PASS six providers, read, update, disable, delete")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--project-domain", action="store_true", help="Check same-origin routing on GoTrue v2.200.0")
    parser.add_argument("--subnet", help="Optional subnet for the temporary Docker network")
    parser.add_argument("--captcha", choices=("turnstile","hcaptcha"), help="Check CAPTCHA gates on v2.200.0 with project domains")
    args = parser.parse_args()
    if args.project_domain or args.captcha:
        check("v2.200.0", project_domain=True, subnet=args.subnet, captcha=args.captcha)
    else:
        for tag in ("v2.189.0", "v2.199.0"):
            check(tag, subnet=args.subnet)
