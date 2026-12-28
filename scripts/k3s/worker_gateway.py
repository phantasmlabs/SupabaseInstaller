"""Review and pin the direct, host Nginx route of an enrolled two-node Worker.

This operator tool never changes the Worker grant, pod, auth rules or Manager.
It can also run separately against an already enrolled, manifest-pinned kit.
"""
import argparse
from contextlib import contextmanager
import hashlib
import http.client
import ipaddress
import os
from pathlib import Path
import re
import socket
import ssl
import stat
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlsplit


def arguments():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("action", choices=["prepare", "verify", "restore"])
    parser.add_argument("--kit", type=Path, default=Path(__file__).resolve().parents[2])
    for key in ("operation", "manifest", "scope", "site-sha256", "nginx-sha256", "public-ip"):
        parser.add_argument("--"+key, required=True)
    parser.add_argument("--approve")
    return parser.parse_args()


def bootstrap(args):
    # No Python imports from the host kit until its bootstrap module matches
    # the operator-supplied manifest pin. verify_kit checks every file next.
    os.umask(0o077)
    os.environ.clear()
    os.environ.update(PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
                      HOME="/root", LC_ALL="C")
    if not (sys.flags.isolated and sys.dont_write_bytecode and not sys.flags.optimize and
            os.geteuid()==0 and sys.platform=="linux"):
        raise SystemExit("Run as root with python3 -IB.")
    import resource
    resource.setrlimit(resource.RLIMIT_CORE,(0,0))
    kit = args.kit
    path = kit/"scripts/k3s/installer_host.py"
    sums = kit/"SHA256SUMS"
    if (not kit.is_relative_to("/opt") or any(p.resolve(strict=True)!=p or p.stat().st_uid or
            p.stat().st_mode & 0o022 for p in (sums,path,*path.parents))):
        raise SystemExit("Untrusted kit path.")
    manifest = sums.read_bytes()
    entry = hashlib.sha256(path.read_bytes()).hexdigest().encode()+b"  scripts/k3s/installer_host.py"
    if hashlib.sha256(manifest).hexdigest()!=args.manifest or manifest.splitlines().count(entry)!=1:
        raise SystemExit("Untrusted kit bootstrap.")
    sys.path.append(str(path.parent))
    import installer_host
    if installer_host.verify_kit(kit,args.manifest).get("inventoryProtocol")!=2:
        raise SystemExit("Worker protocol 2 required.")


if __name__=="__main__":
    options = arguments()
    try:
        bootstrap(options)
    except Exception:
        raise SystemExit("Kit verification failed.") from None

import installer_host as host
from installer_host import need, trusted, sha
import installer_units as units
import installer_upgrade as upgrade
import standard_gateway
import v3_auth_gateway as auth
import worker_change as change
import worker_executor as writer
import worker_guard as guard
import worker_ledger as ledger

LOCATION = " location /functions/v1/ {\n"
TIMEOUTS = "  proxy_read_timeout 75s;\n  proxy_send_timeout 75s;\n  send_timeout 75s;\n"
# These are conservative admission ceilings for a confirmed *direct* route.
# A proxy_read_timeout alone never establishes a total request deadline.
BUDGET = dict(parallelism=1,totalMs=65000,idleMs=65000)
NGINX = "/usr/sbin/nginx"
MAIN = Path("/etc/nginx/nginx.conf")


def candidate(original,binding,upstream):
    """Accept only the enrolled site form, without inherited site overrides."""
    text = original.decode("utf-8")
    try:
        verified = auth.render(text,binding)
    except ValueError:
        raise host.Stop("unverified gateway authentication binding") from None
    need(verified==text and text.count("\n"+LOCATION)==1 and text.count(LOCATION)==1 and
         text.count("/functions/")==1 and text.count("listen 443 ssl;")==1,
         "unrecognized or ambiguous Functions location")
    before,tail = text.split(LOCATION)
    block,sep,_ = tail.partition("\n }\n")
    server = before.rfind("\nserver {")
    need(sep and server>=0 and before.rfind(" listen 443 ssl;")>server and
         before.rfind(" server_name "+urlsplit(binding["api"]).hostname+";")>server and
         "\n}\n" not in before[server:] and
         not re.search(r"(?m)^\s*(?:proxy_\w+_timeout|send_timeout)\s",before[server:]),
         "not in the bound TLS server")
    rules = [line.strip() for line in block.splitlines() if line.strip()]
    required = ["if ($sbi_valid = 0) { return 401; }","proxy_http_version 1.1;",
                "proxy_set_header Authorization $sbi_auth;","proxy_set_header apikey $sbi_forward_key;",
                "proxy_set_header Host $host;","proxy_next_upstream off;","proxy_pass http://"+upstream+"/;"]
    need(all(rules.count(line)==1 for line in required) and rules[-1]==required[-1] and
         all(line in required or line=="if ($request_method = OPTIONS) { return 204; }" or
             re.fullmatch(r'(?:proxy_hide_header|add_header) Access-Control-[\w-]+[^;{}#]*;',line) or
             re.fullmatch(r'proxy_set_header X-(?:Forwarded-For|Real-IP|Forwarded-Host|Forwarded-Proto) '
                          r'(?:\$remote_addr|\$host|https);',line) for line in rules),
         "unexpected Functions forwarding, authentication or timeout")
    return (before+LOCATION+TIMEOUTS+tail).encode()


def bounds(dep):
    pod = dep["spec"]["template"]["spec"]
    c, = pod["containers"]
    defaults = change.limits.limits({})
    settings = change.view.dispatcher(dep)
    need(not settings["values"] or settings["budget"]==BUDGET,"different active Worker budget")
    # Check both the active settings and the return path to the defaults.
    for values in (settings["values"],{}):
        change.limits.arguments(c,dict(workerBudget=BUDGET,gateway="envoy"),
                                values or {"workerTimeoutMs":str(defaults["workerTimeoutMs"])})
    res = c["resources"]
    memory = change.limits.mib(res.get("limits",{}).get("memory",res["requests"]["memory"]))
    duration = min(pod["terminationGracePeriodSeconds"]*1000-5000,
                   BUDGET["idleMs"]-1,BUDGET["totalMs"]-1)
    need(max(defaults["workerTimeoutMs"],change.limits.limits(settings["values"])["workerTimeoutMs"])
         <=duration,"insufficient drain time")
    return dict(memoryLimitMb=min(change.limits.LIMITS["memoryLimitMb"][1],
                                  (memory-96)//BUDGET["parallelism"]),workerTimeoutMs=duration)


def direct(hostname,address,*,hold=False):
    """Resume a locally issued session via the public address. No keys in probes."""
    ip = ipaddress.IPv4Address(address)
    need(ip.is_global and {r[4][0] for r in socket.getaddrinfo(hostname,443,type=socket.SOCK_STREAM)}
         =={address},"ambiguous public endpoint")
    context = ssl.create_default_context()
    session = None
    request = ("GET /functions/v1/health HTTP/1.1\r\nHost: "+hostname+"\r\n\r\n").encode("ascii")
    for dest in ("127.0.0.1",address):
        with socket.create_connection((dest,443),timeout=6) as sock, \
             context.wrap_socket(sock,server_hostname=hostname,session=session) as conn:
            need(session is None or conn.session_reused,"direct TLS termination not proved")
            for again in range(2 if hold and session is not None else 1):
                if again:
                    time.sleep(66)
                conn.sendall(request)
                response = http.client.HTTPResponse(conn)
                response.begin()
                need(response.status==401 and not response.will_close and len(response.read(4097))<=4096,
                     "public authentication challenge or idle connection failed")
                response.close()
            if session is None:
                conn_cert = conn.getpeercert(True)
            else:
                need(conn.getpeercert(True)==conn_cert,"different public certificate")
            session = conn.session
            need(session is not None and session.has_ticket,"missing TLS ticket")
    return sha(conn_cert)


def dump(*extra):
    result = subprocess.run([NGINX,"-T",*extra],stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,
                            stderr=subprocess.PIPE,timeout=15,cwd="/")
    need(result.returncode==0 and all(line.startswith(b"nginx: ") and
         line.endswith((b"syntax is ok",b"test is successful")) for line in result.stderr.splitlines()),
         "Nginx validation failed or emitted warnings")
    return result.stdout


def staged_config(main,sites,path,backup):
    wildcard = b"include /etc/nginx/sites-enabled/*;"
    need(main.count(wildcard)==1 and sites.count(path)==1 and
         all(re.fullmatch(r"[a-zA-Z0-9_.-]+",p.name) and p.parent==path.parent for p in sites),
         "unsupported Nginx site layout")
    includes = b"\n".join(b"include "+bytes(backup if p==path else p)+b";" for p in sorted(sites))
    return main.replace(wildcard,includes)


def validate_staged(path,backup,updated):
    # Run the actual parser with the candidate in place of exactly one include.
    # Keep the same config prefix, glob order and every unrelated include.
    main = trusted(MAIN).read_bytes()
    sites = [p for p in path.parent.iterdir() if not p.name.startswith(".")]
    candidate_main = staged_config(main,sites,path,backup)
    heading = b"# configuration file "
    need(updated.startswith(heading+bytes(MAIN)+b":\n"+main),"unexpected Nginx main config")
    with tempfile.NamedTemporaryFile(dir=MAIN.parent,prefix=".sbi-check-") as f:
        f.write(candidate_main)
        f.flush()
        expected = updated.replace(heading+bytes(MAIN)+b":\n"+main,
                                   heading+os.fsencode(f.name)+b":\n"+candidate_main,1)
        expected = expected.replace(heading+bytes(path)+b":\n",heading+bytes(backup)+b":\n",1)
        need(dump("-c",f.name)==expected,"staged Nginx inputs differ from the reviewed configuration")


def workers(master):
    ids = (master/"task"/master.name/"children").read_text().split()
    return sorted(pid for pid in ids if (Path("/proc")/pid/"cmdline").read_bytes().rstrip(b"\0")
                  ==b"nginx: worker process")


def process():
    master = units.process("nginx.service")
    need((master/"exe").samefile(trusted(NGINX)) and
         (master/"cmdline").read_bytes().rstrip(b"\0")==
         b"nginx: master process /usr/sbin/nginx -g daemon on; master_process on;" and
         units.prop("nginx.service","NeedDaemonReload")=="no","unrecognized Nginx master")
    ids = workers(master)
    need(ids,"no Nginx workers")
    return [master.name,ids,units.prop("nginx.service","InvocationID")]


def reload_nginx(previous):
    units.system("reload","nginx.service",timeout=20)
    master = Path("/proc")/previous[0]
    def ready():
        try:
            new = workers(master)
        except FileNotFoundError:
            # An old worker may have exited between reading children and cmdline.
            return False
        return new and not set(previous[1]).intersection(new)
    host.wait_for(ready,"no new Nginx workers after reload",timeout=15)
    now = process()
    need(now[::2]==previous[::2],"Nginx master changed")
    return now


def site_bytes(path):
    path = trusted(path,private=True)
    s = path.stat()
    need(stat.S_IMODE(s.st_mode)==0o600 and s.st_gid==0 and not os.listxattr(path),
         "unexpected Nginx site attributes")
    return path.read_bytes()


def exchange(path,backup,before,after,expected,live,check):
    """Keep displaced bytes outside the include directory, even on failure."""
    need(site_bytes(path)==before and site_bytes(backup)==after and
         dump()==expected and process()==live,"Nginx changed before exchange")
    updated = expected.replace(before,after,1)
    validate_staged(path,backup,updated)
    check()
    need(site_bytes(path)==before and site_bytes(backup)==after and
         dump()==expected and process()==live,"concurrent Nginx change")
    upgrade.atomic_swap(path,backup)
    host.sync_dir(path.parent)
    host.sync_dir(backup.parent)
    need(site_bytes(path)==after and site_bytes(backup)==before,"unexpected displaced gateway file")
    # Never reload on drift, including changes to files owned by other sites.
    check()
    need(site_bytes(path)==after and site_bytes(backup)==before and dump()==updated and
         process()==live,"changed Nginx inputs, reload withheld")
    current = reload_nginx(live)
    need(site_bytes(path)==after and site_bytes(backup)==before and dump()==updated and
         process()==current,"Nginx reload not confirmed")
    return current


@contextmanager
def enrolled(args):
    files = guard.Files(args.operation)
    fd = files.lock(args.action!="verify")
    try:
        scope = files.read_scope(args.scope)
        event = files.access(args.scope)
        activation = files.confirmed(args.scope)
        caller = guard.manager_peer(scope)
        need(scope["manifest"]==args.manifest and scope["protocol"]==2 and
             caller[2]==activation["active"]["services"][units.MANAGER] and
             event["action"] in ("versions","grant"),"wrong Worker activation")
        def check():
            files.verify_files(scope)
            guard.check_inputs(scope)
            guard.check_gateway(event)
            need(files.read_scope(args.scope)==scope and files.access(args.scope)==event and
                 files.confirmed(args.scope)==activation and guard.manager_peer(scope)==caller,
                 "Worker scope, grant or Manager changed")
        check()
        log = ledger.Ledger(files,scope)
        with guard.project(log.effective(scope),exclusive=args.action!="verify") as (a,call,root,r):
            writer.steady(a,call,root,r)
            state,capture = writer.read_state(scope,call,r)
            need(state==log.current and log.tenant==capture.get("tenant"),"unregistered runtime")
            dep = capture["dep"]
            change.no_autoscaler(call,dep)
            route = change.route(call,r,dep)
            target = scope["target"]
            change.probes(call,r,target)
            def guarded():
                check()
                change.no_autoscaler(call,dep)
                need(host.decode(call("get","deployment/"+dep["metadata"]["name"],"-o","json",timeout=6))==dep
                     and standard_gateway.upstreams(call,r)["functions"]==upstream
                     and change.route(call,r,dep)==route,
                     "Functions deployment or upstream changed")
            upstream = standard_gateway.upstreams(call,r)["functions"]
            evidence = [args.scope,caller,event,log.head,route,dep["metadata"]["resourceVersion"]]
            yield target,upstream,dep,event,evidence,guarded
            guarded()
            change.probes(call,r,target)
    finally:
        os.close(fd)


def inspect_site(args,target,upstream):
    path = auth.SITE
    backup = path.parents[1]/(".sbi-functions-"+args.operation+"-"+args.site_sha256)
    body = site_bytes(path)
    original = body if args.action=="prepare" else site_bytes(backup)
    need(sha(original)==args.site_sha256,"original site pin mismatch")
    desired = candidate(original,dict(api=target["api"],operation=args.operation),upstream)
    need(body==(original if args.action=="prepare" else desired),"different active gateway")
    if args.action=="prepare":
        need(host.absent(backup) or site_bytes(backup)==desired,"unexpected gateway recovery copy")
    hostname = urlsplit(target["api"]).hostname
    config = dump()
    need(config.count(body)==1 and config.count(b"# configuration file "+bytes(path)+b":\n"+body)==1
         and config.count(("server_name "+hostname+";").encode())==2
         and sha(config.replace(body,original,1))==args.nginx_sha256,"unreviewed Nginx configuration")
    return path,backup,original,desired,config,process()


def execute(args):
    need(re.fullmatch("[a-f0-9]{64}",args.site_sha256) and re.fullmatch("[a-f0-9]{64}",args.scope)
         and (args.action!="verify" or not args.approve),"invalid scope, site or action")
    # Never hold a Worker/project lock during the long public keepalive check.
    if args.action=="verify":
        scope = guard.Files(args.operation).read_scope(args.scope)
        need(scope["manifest"]==args.manifest,"different Worker kit")
        observed = direct(urlsplit(scope["target"]["api"]).hostname,args.public_ip,hold=True)
    with enrolled(args) as (target,upstream,dep,event,evidence,check):
        path,backup,original,desired,config,live = inspect_site(args,target,upstream)
        hostname = urlsplit(target["api"]).hostname
        cert = direct(hostname,args.public_ip)
        info = dict(project="ha.k3s-"+args.operation,action=args.action,api=target["api"],
                    publicIP=args.public_ip,certificate=cert,siteSHA256=sha(original),
                    preparedSHA256=sha(desired),nginxSHA256=args.nginx_sha256,
                    currentGrant=event["revision"],limits=bounds(dep),budget=BUDGET)
        proof = dict(file=str(path),sha256=sha(desired))
        if args.action=="verify":
            need(cert==observed,"public TLS identity changed")
            if event.get("budget"):
                need(event["budget"]==BUDGET and event["gateway"]==proof,"different approved gateway")
            need(inspect_site(args,target,upstream)==(path,backup,original,desired,config,live),
                 "Nginx changed during verification")
            return dict(info,verified=True,observedKeepaliveSeconds=66,gateway=proof)
        need(not event.get("budget") and not change.view.dispatcher(dep)["values"],
             "restore Worker defaults and withdraw limit permissions first")
        before,after = (original,desired) if args.action=="prepare" else (desired,original)
        token = upgrade.token([info,evidence,live],int(time.time()),args.approve)
        if not args.approve:
            return dict(info,approval=token,expires=int(token[:10])+600)
        if host.absent(backup):
            need(args.action=="prepare","missing original site")
            host.publish(backup,after)
        exchange(path,backup,before,after,config,live,check)
        need(direct(hostname,args.public_ip)==cert,"TLS endpoint changed")
        return dict(info,activeSHA256=sha(after),reloaded=True)


if __name__=="__main__":
    try:
        with host.serialized():
            print(host.encode(execute(options)).decode())
    except host.Stop as exc:
        raise SystemExit("Stopped: "+str(exc)) from None
    except Exception:
        raise SystemExit("Stopped. Inspect the site, running gateway and receipt before continuing.") from None
