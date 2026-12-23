"""Install the project-local HA enrollment policy alongside an existing join service."""
import ipaddress
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

HERE = Path(__file__).resolve().parent
SYSTEM = Path("/etc/systemd/system")


def settings(argv, addresses):
    def arg(key):
        flag = "--" + key
        if argv.count(flag) != 1:
            raise ValueError(flag)
        return argv[argv.index(flag)+1]
    project = arg("project")
    server = ipaddress.IPv4Address(arg("server"))
    subnet, = [ipaddress.IPv4Interface(f"{a['local']}/{a['prefixlen']}").network
               for link in addresses for a in link["addr_info"] if a["local"] == str(server)]
    if not (re.fullmatch("[a-z][a-z0-9-]{0,62}", project)
            and re.fullmatch("[a-f0-9]{32}",arg("operation"))
            and re.fullmatch("[a-f0-9]{64}",arg("digest"))
            and any(subnet.subnet_of(ipaddress.ip_network(n))
                    for n in ("10.0.0.0/8","172.16.0.0/12","192.168.0.0/16"))):
        raise ValueError("Expected a private, project-bound join service")
    return project, dict(cluster=arg("cluster"),operation=arg("operation"),digest=arg("digest"),
                         bundle=arg("bundle"),hosts=[],autoCIDRs=[str(subnet)])


def install(argv=None):
    if os.geteuid():
        raise PermissionError("Run as root")
    standard = argv is not None
    if argv is None:
        pid = int(subprocess.check_output(["systemctl","show","sbi-project-servers","-p","MainPID","--value"]))
        argv = Path(f"/proc/{pid}/cmdline").read_bytes().decode().split("\0")
    entry, = [Path(v) for v in argv if v.endswith("/project_servers.py")]
    base = entry.parent
    if (not re.fullmatch(r"/[a-zA-Z0-9_./-]+",str(base)) or entry.resolve()!=entry
            or any(p.stat().st_uid or p.stat().st_mode & 0o022 for p in (entry,*entry.parents))):
        raise ValueError("Untrusted installation path")
    project, policy = settings(argv,json.loads(subprocess.check_output(["ip","-j","-4","addr"])))
    state = Path("/var/lib/sbi-starter-join")
    sys.path.insert(0,str(base))
    import checkpoint
    record = checkpoint.snapshot(Path("/var/lib/sbi/v3")/project)
    if (not record or not record.get("installed") or record["name"]!=project or record["operation"]!=policy["operation"]
            or record["identity"]["cluster"]!=policy["cluster"] or not record["identity"].get("single")):
        raise ValueError("Mismatched project journal")
    trust = Path("/etc/sbi/starter-join.json")
    if trust.is_symlink() or (trust.exists() and json.loads(trust.read_bytes())!=policy):
        raise ValueError("Refusing to replace a different trust policy")
    state.mkdir(mode=0o700,exist_ok=True)
    if state.resolve()!=state or state.stat().st_uid or state.stat().st_mode & 0o777 != 0o700:
        raise ValueError("Untrusted enrollment state")
    template = "sbi-starter-ha@.service"
    access = (HERE/"sbi-starter-guard.conf.example").read_text().replace("PROJECT",project)
    # The join executor never sees the Manager's credentials or other tenants' keys.
    op = policy["operation"]
    if standard:
        access += (f"BindReadOnlyPaths=-/etc/sbi/manager/entries/{op}.json\n"
                   f"BindReadOnlyPaths=-/etc/sbi/manager/tls/{op}\n")
    dropin = SYSTEM/"sbi-project-guard@.service.d"/"starter.conf"
    files = [(trust,json.dumps(policy)+"\n",0o600),
             (SYSTEM/template,(HERE/template).read_text().replace("/opt/sbi/scripts/k3s",str(base)),0o644),
             (dropin,access,0o644)]
    capacity = "sbi-mixed-capacity@.service"
    files.append((SYSTEM/capacity,(HERE/capacity).read_text().replace("/opt/sbi/scripts/k3s",str(base)),0o644))
    for path, body, mode in files:
        path.parent.mkdir(exist_ok=True)
        if path.is_file() and not path.is_symlink() and path.stat().st_uid == 0 and (
                path.stat().st_mode & 0o777 == mode and path.read_text() == body):
            continue
        with tempfile.NamedTemporaryFile(dir=path.parent,mode="w",delete=False) as tmp:
            tmp.write(body)
            os.fchmod(tmp.fileno(),mode)
        os.replace(tmp.name,path)
    subprocess.run(["systemctl","daemon-reload"],check=True)
    print("Starter enrollment configured",project,policy["autoCIDRs"])


if __name__=="__main__":
    install()
