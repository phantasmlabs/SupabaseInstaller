"""Read-only checks for an existing four-host HA lab. Never provision or sign in."""
import argparse
import getpass
import http.client
import json
import re
import ssl
import subprocess
import sys
from datetime import date
from pathlib import Path
from urllib.parse import urlsplit

# Run locally on each host over SSH. Only selected flags/IDs leave the host.
PROBE = r'''
import json, re, subprocess, sys
def docker(*args):
    return subprocess.check_output(["docker", *args], text=True).strip()
def config(cid):
    lines=docker("inspect","--format","{{range .Config.Env}}{{println .}}{{end}}",cid)
    return dict(line.split("=",1) for line in lines.splitlines() if "=" in line)
def healthy(cid):
    return docker("inspect","--format","{{if .State.Health}}{{.State.Health.Status}}{{end}}",cid)=="healthy"
role=sys.argv[1]
if role=="m":
    def service(name):
        ids=docker("ps","-q","--filter","label=com.docker.compose.service="+name).split()
        return ids[0] if len(ids)==1 else None
    mid=service("manager")
    env=config(mid) if mid else {}
    project="{{index .Config.Labels \"com.docker.compose.project\"}}"
    replicas=[service(n) for n in ("oauth-gateway","oauth-gateway-b")]
    print(json.dumps(dict(manager=bool(mid and healthy(mid)),cluster=env.get("MANAGER_MODE")=="cluster",
        auth="auth" in [v.strip() for v in env.get("HA_APP_SERVICES","").split(",")],
        binding=env.get("HA_SOCIAL_SERVER_ID",""),
        origins=all(env.get(k,"").startswith("https://") for k in ("SOCIAL_GATEWAY_ORIGIN","HA_SOCIAL_API_ORIGIN","HA_SOCIAL_SITE_ORIGIN","HA_SOCIAL_ADMIN_ORIGIN")),
        gateways=bool(mid and all(c and healthy(c) and docker("inspect","--format",project,c)==docker("inspect","--format",project,mid) for c in replicas)))))
else:
    names=docker("ps","--format","{{.Names}}").split()
    env=config("supabase-manager-node") if "supabase-manager-node" in names else {}
    prefix="sbi-ha-"+sys.argv[2]+"-"
    images=["NODE_HA_ETCD_IMAGE","NODE_HA_STANDBY_IMAGE","NODE_HA_WRITER_IMAGE"]
    pins=all(re.fullmatch("sha256:[0-9a-f]{64}", env.get(key,"")) for key in images)
    if role=="a":
        pins=pins and env["NODE_HA_STANDBY_IMAGE"]==env.get("NODE_HA_PRIMARY_IMAGE")
    print(json.dumps(dict(agent=bool(env),apps=env.get("NODE_HA_APPS")=="1",pins=pins,
        any_pg=any(re.fullmatch("sbi-ha-[0-9a-f]{32}-pg-"+role,n) for n in names),
        any_auth=any(re.fullmatch("sbi-ha-[0-9a-f]{32}-auth-"+role+"-[0-9]+",n) for n in names),
        database=prefix+"pg-"+role in names,
        auth=any(re.fullmatch(prefix+"auth-"+role+"-[0-9]+",n) for n in names))))
'''

def probe(config, role, server):
    cmd = ["ssh", "-F", str(config), "-oBatchMode=yes", "-oStrictHostKeyChecking=yes",
           "-oConnectTimeout=6", "-oClearAllForwardings=yes", role, "python3", "-I", "-B", "-", role, server]
    return json.loads(subprocess.run(cmd, input=PROBE, text=True, capture_output=True,
                                     check=True, timeout=25).stdout)


def validate(days):
    if type(days) is not list or len(days) > 124:
        raise ValueError()
    result = {}
    fields = ("logins", "unique_users", "recorded_links", "recorded_unlinks")
    for row in days:
        if type(row) is not dict or set(row) != {"day_utc", "provider", *fields}:
            raise ValueError()
        day, provider = row["day_utc"], row["provider"]
        counts = tuple(row[k] for k in fields)
        if (date.fromisoformat(day).isoformat() != day or (day, provider) in result or
                provider not in ("custom:wechat", "custom:weibo", "custom:alipay", "custom:taobao", "custom:douyin", "custom:tiktok") or
                any(type(n) is not int or n < 0 for n in counts) or counts[1] > counts[0]):
            raise ValueError()
        result[day, provider] = counts
    return result


def report(origin, server, ca):
    url = urlsplit(origin)
    if (url.scheme != "https" or not url.hostname or url.username is not None or
            url.path not in ("", "/") or url.query or url.fragment or not sys.stdin.isatty()):
        raise ValueError()
    conn = http.client.HTTPSConnection(url.hostname, url.port or 443, timeout=28,
                                       context=ssl.create_default_context(cafile=ca))
    try:
        token = getpass.getpass("Manager session cookie value for "+url.netloc+": ")
        if not re.fullmatch(r"[a-zA-Z0-9_=.~-]+", token):
            raise ValueError()
        conn.request("GET", "/api/ha/servers/"+server+"/auth/login-report",
                     headers={"Cookie": "supabase_manager_session="+token})
        response = conn.getresponse()
        if response.status != 200 or response.getheader("Cache-Control") != "no-store":
            print("Report unavailable or cache policy invalid, HTTP", response.status)
            raise ValueError()
        data = response.read(65537)
        if len(data) > 65536 or response.headers.get_content_type() != "application/json":
            raise ValueError()
        payload = json.loads(data)
        if type(payload) is not dict or set(payload) != {"days"}:
            raise ValueError()
        return validate(payload["days"])
    finally:
        conn.close()


def inventory(config):
    manager = probe(config, "m", "unbound")
    server = manager.pop("binding")
    manager["bound"] = bool(re.fullmatch("[a-f0-9]{32}", server))
    if not manager["bound"]:
        server = "unbound"
    nodes = [probe(config, seat, server) for seat in "abc"]
    for role, flags in zip("mabc", [manager, *nodes]):
        def status(key, value):
            if role != "m" and not manager["bound"] and key in ("database", "auth"):
                return "unknown"
            return "yes" if value else "no"
        print(role, " ".join(key+"="+status(key, value) for key, value in flags.items()))
    if (all(manager.values()) and all(n["agent"] and n["apps"] and n["pins"] and n["database"] for n in nodes)
            and sum(n["auth"] for n in nodes) >= 2):
        return server
    return None


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("ssh_config", type=Path, help="trusted SSH config with m/a/b/c aliases")
    parser.add_argument("--manager", help="trusted Manager HTTPS origin")
    parser.add_argument("--ca")
    parser.add_argument("--compare", type=Path, help="independent aggregate JSON array")
    args = parser.parse_args()
    if (args.ca or args.compare) and not args.manager:
        parser.error("--ca and --compare require --manager")
    server = inventory(args.ssh_config)
    if not server:
        print("Not ready. No report requested. Unbound seats cannot be matched.")
        return 2
    if not args.manager:
        print("Inventory only. Authenticated report not checked.")
        return 0
    rows = report(args.manager, server, args.ca)
    print("Authenticated report validated. Aggregate rows:", len(rows))
    if args.compare:
        if not rows or args.compare.stat().st_size > 65536 or rows != validate(json.loads(args.compare.read_bytes())):
            print("No evidence or aggregate mismatch.")
            return 3
        print("Independent aggregates match.")
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, ValueError, TypeError, KeyError, subprocess.SubprocessError, http.client.HTTPException):
        sys.exit("Read-only check failed. Verify SSH access, TLS, session and response format.")
