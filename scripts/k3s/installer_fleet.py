"""Migrate a historical Fleet template without modifying any shared unit or code."""
import base64
import re
import shlex
from pathlib import Path

import installer_units as units
from installer_host import absent, command, decode, digest, encode, file_sha, need, publish, sha, trusted

SYSTEM = Path("/etc/systemd/system")
STANDARD = "/opt/sbi/scripts/k3s"
PRIMARY = "sbi-starter-ha@.service"
PEER = "sbi-starter-peer@.service"


def identity(args):
    need(re.fullmatch("[a-z][a-z0-9-]{0,18}[a-z0-9]",args.project) and
         re.fullmatch("[a-f0-9]{32}",args.operation) and args.namespace=="sbi-"+args.project,
         "invalid Fleet project")
    return Path("/opt")/("sbi-"+args.project+"-control")/"join.env"


def legacy(template, text):
    match = re.search(r"(?m)^WorkingDirectory=(/usr/local/lib/sbi/fleet-[a-zA-Z0-9]+/scripts/k3s)$",text)
    need(match,"not a historical Fleet service")
    base = match[1]
    expected = template.replace(STANDARD,base)
    need(text in (expected,expected.replace("HOME=/tmp","HOME=/var/lib/sbi/v3/%i")),
         "unrecognized Fleet controller directives")
    return Path(base)


def source_pin(template):
    path = trusted(SYSTEM/PRIMARY)
    base = legacy(template,path.read_text())
    trusted(base,directory=True)
    missing = base/"starter_controller.py"
    need(absent(missing),"Fleet controller already present")
    return digest([file_sha(path),file_sha(trusted(base/"v3.py")),None,
                   file_sha(trusted(base/"starter_evolve.py"))])


def primary(args,scope,origin,*,installed=False,install_pin=None):
    join = identity(args)
    env = units.parse_env(join)
    need(file_sha(join)==scope["inputs"][str(join)] and
         all(env["SBI_JOIN_"+key]==value for key,value in
             (("PROJECT",args.project),("OPERATION",args.operation),("CLUSTER",args.cluster),
              ("NAMESPACE",args.namespace),("NAMESPACE_UID",args.namespace_uid))),
         "different Fleet project environment")
    kit = Path(scope["kit"])
    need(re.fullmatch(r"/opt/sbi-upgrades/[a-f0-9]{12}",str(kit)),"unexpected Fleet release path")
    base = kit/"scripts/k3s"
    template = trusted(kit/"deploy"/PRIMARY).read_text()
    body = template.replace(STANDARD,str(base)).replace("/etc/sbi/manager/join.env",str(join)).encode()
    unit = PRIMARY.replace("@.","@"+args.project+".")
    dest = SYSTEM/unit
    need(source_pin(template)==origin and not units.prop(unit,"DropInPaths") and
         units.prop(unit,"NeedDaemonReload")=="no" and units.prop(unit,"ActiveState")=="inactive"
         and units.prop(unit,"LoadState")=="loaded" and units.prop(unit,"UnitFileState")=="disabled"
         and units.prop(unit,"FragmentPath")==str(dest if installed else SYSTEM/PRIMARY),
         "different Fleet source, instance or controller state")
    if installed:
        need(trusted(dest).read_bytes()==body,"different dedicated controller")
    else:
        need(absent(dest),"existing controller instance")
    names = ("v3.py","starter_controller.py","starter_evolve.py")
    pins = [file_sha(trusted(base/n)) for n in names]
    need(pins==[scope["inputs"][str(base/n)] for n in names],"different Fleet controller code")
    target = digest([sha(body),*pins])
    if install_pin is not None:
        need(not installed and target==install_pin,"controller target differs from approval")
        command(["/usr/bin/python3","-IB",str(base/"v3.py"),"watch","--help"],"controller CLI")
        publish(dest,body,0o644)
        units.system("daemon-reload")
        need(primary(args,scope,origin,installed=True)==target,"Fleet instance did not load")
    return target


def payload(args,scope):
    identity(args)
    base = Path(scope["kit"])/"scripts/k3s"
    directory = "/opt/sbi-peer-"+args.operation
    unit = trusted(base/PEER).read_text().replace(STANDARD,directory)
    code = {}
    for path in sorted(base.glob("*.py")):
        data = trusted(path).read_bytes()
        need(re.fullmatch(r"[A-Za-z0-9_]+\.py",path.name) and
             scope["inputs"][str(path)]==sha(data),"unverified peer module")
        code[path.name] = base64.b64encode(data).decode()
    need({"starter_controller.py","starter_evolve.py","v3.py"}<=code.keys(),"incomplete peer package")
    return dict(directory=directory,unit=unit,code=code)


def peer(run,args,node,package,uid,*,install=False,staged=False,expected=None):
    # Never import or execute the old remote Python tree. Only the verified
    # release's standalone checker is sent over the fingerprint-pinned channel.
    helper = trusted(Path(__file__).with_name("installer_fleet_peer.py")).read_text()
    request = dict(project=args.project,cluster=args.cluster,operation=args.operation,
                   namespace=args.namespace,node=node,uid=uid,install=install,staged=staged,
                   expected=expected,shared=file_sha(Path(__file__).with_name(PEER)),
                   package=package if install else None,pin=digest(package))
    row = decode(run("/usr/bin/python3 -IB -c "+shlex.quote(helper),data=encode(request),timeout=60))
    need(row["code"]==request["pin"],"different dedicated peer code")
    return row
