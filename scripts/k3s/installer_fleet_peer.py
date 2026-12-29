"""Standalone peer verifier, run with isolated Python over the pinned SSH connection."""
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import socket
import stat
import subprocess
import sys
import tempfile


def require(ok):
    if not ok:
        raise ValueError("Fleet peer conflict")


def trusted(path,directory=False):
    info = path.lstat()
    require(path.is_absolute() and path.resolve(strict=True)==path and
            (stat.S_ISDIR(info.st_mode) if directory else stat.S_ISREG(info.st_mode) and info.st_nlink==1)
            and all(not p.stat().st_uid and not p.stat().st_mode & 0o022 for p in (path,*path.parents)))
    return path


def publish(path,data):
    trusted(path.parent,True)
    with tempfile.NamedTemporaryFile(dir=path.parent) as f:
        f.write(data)
        f.flush()
        os.fsync(f.fileno())
        os.link(f.name,path)


def command(*args):
    return subprocess.check_output(args,stdin=subprocess.DEVNULL,timeout=12).decode().strip()


def digest(data):
    return hashlib.sha256(json.dumps(data,sort_keys=True,separators=(",",":")).encode()).hexdigest()


def snapshot(folder,unit):
    trusted(folder,True)
    return dict(directory=str(folder),unit=trusted(unit).read_text(),
                code={p.name:base64.b64encode(trusted(p).read_bytes()).decode() for p in folder.iterdir()})


def install(package,folder,unit,pin):
    require(digest(package)==pin and package["directory"]==str(folder))
    trusted(folder.parent,True)
    folder.mkdir(mode=0o700)
    for name,data in package["code"].items():
        require(re.fullmatch(r"[A-Za-z0-9_]+\.py",name))
        publish(folder/name,base64.b64decode(data,validate=True))
    command("/usr/bin/python3","-IB",str(folder/"v3.py"),"controller-peer","--help")
    publish(unit,package["unit"].encode())
    require(digest(snapshot(folder,unit))==pin)
    command("systemctl","daemon-reload")


def main(q):
    os.umask(0o077)
    name,op,node = q["project"],q["operation"],q["node"]
    require(os.geteuid()==0 and re.fullmatch("[a-z][a-z0-9-]{0,18}[a-z0-9]",name)
            and re.fullmatch("[0-9a-f]{32}",op) and socket.gethostname().lower()==node["name"])
    command("systemctl","is-active","--quiet","k3s")
    for resource,uid in (("namespace/kube-system",q["cluster"]),("node/"+node["name"],node["uid"])):
        require(command("kubectl","--kubeconfig","/etc/rancher/k3s/k3s.yaml","get",resource,"-o","jsonpath={.metadata.uid}")==uid)
    require(command("kubectl","--kubeconfig","/etc/rancher/k3s/k3s.yaml","get","node/"+node["name"],"-o",
                    'jsonpath={.status.addresses[?(@.type=="InternalIP")].address}')==node["ip"])
    unit = Path("/etc/systemd/system")/("sbi-starter-peer@"+name+".service")
    folder = Path("/opt")/("sbi-peer-"+op)
    config = Path("/etc/sbi/manager")/(name+"-controller.json")
    for path in (config.parent.parent,config.parent,unit.parent,folder.parent):
        if os.path.lexists(path):
            trusted(path,True)
    def prop(key):
        return command("systemctl","show",unit.name,"-p",key,"--value")
    require(not prop("DropInPaths") and prop("NeedDaemonReload")=="no")
    if not q["uid"]:
        require(not os.path.lexists(config) and prop("ActiveState")=="inactive")
    if not q["staged"] and not q["uid"]:
        require(not os.path.lexists(folder) and not os.path.lexists(unit))
        template = unit.with_name("sbi-starter-peer@.service")
        if os.path.lexists(template):
            require(hashlib.sha256(trusted(template).read_bytes()).hexdigest()==q["shared"]
                    and prop("FragmentPath")==str(template) and prop("UnitFileState")=="disabled")
            shared = q["shared"]
        else:
            require(prop("LoadState")=="not-found" and not prop("FragmentPath"))
            shared = None
        if not q["install"]:
            return dict(code=q["pin"],shared=shared)
        require(q["expected"]==shared)
        install(q["package"],folder,unit,q["pin"])
    require(digest(snapshot(folder,unit))==q["pin"] and prop("FragmentPath")==str(unit)
            and prop("NeedDaemonReload")=="no" and not prop("DropInPaths"))
    if not q["uid"]:
        require(prop("UnitFileState")=="disabled" and prop("ActiveState")=="inactive")
        return dict(code=q["pin"],staged=True)
    expected = dict(cluster=q["cluster"],namespace=q["namespace"],operation=op,name=name,uid=q["uid"])
    invocation = prop("InvocationID")
    require(stat.S_IMODE(trusted(config).stat().st_mode)==0o600 and
            json.loads(config.read_bytes())==expected and re.fullmatch("[0-9a-f]{32}",invocation)
            and prop("UnitFileState")=="enabled" and prop("ActiveState")=="active"
            and prop("InvocationID")==invocation)
    pid = int(prop("MainPID"))
    require(pid>1 and Path(f"/proc/{pid}/cmdline").read_bytes().split(b"\0")==[
        b"/usr/bin/python3",b"-IB",os.fsencode(folder/"v3.py"),b"controller-peer",
        b"--binding",os.fsencode(config),b"--kubeconfig",b"/etc/rancher/k3s/k3s.yaml",b""]
        and prop("InvocationID")==invocation and prop("MainPID")==str(pid))
    return dict(code=q["pin"],instance=invocation)


if __name__=="__main__":
    print(json.dumps(main(json.load(sys.stdin))))
