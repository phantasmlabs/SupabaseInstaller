"""Pull verified base backups and closed WAL segments to a private management volume.

The caller serializes writers to each repository. Never fast-forward past missing WAL.
"""
import base64
import gzip
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import stat
import struct
import tempfile

from compute import require
import core_pg
from v3_backup import lsn

CHUNK=8*1024*1024


def _private(path,directory=False):
    info=path.lstat()
    require(info.st_uid==os.geteuid() and
            (stat.S_ISDIR(info.st_mode) and stat.S_IMODE(info.st_mode)==0o700 if directory else
             stat.S_ISREG(info.st_mode) and info.st_nlink==1 and stat.S_IMODE(info.st_mode)==0o600),
            "expected private archive path")


def _digest(path):
    _private(path)
    h=hashlib.sha256()
    with path.open("rb") as src:
        for block in iter(lambda:src.read(CHUNK),b""):
            h.update(block)
    return h.hexdigest()


def _publish(path,write):
    with tempfile.NamedTemporaryFile(dir=path.parent,delete=False) as f:
        tmp=Path(f.name)
        try:
            write(f)
            f.flush()
            os.fsync(f.fileno())
            os.replace(tmp,path)
            fd=os.open(path.parent,os.O_RDONLY|os.O_DIRECTORY)
            try:
                os.fsync(fd)
            finally:
                os.close(fd)
        finally:
            tmp.unlink(missing_ok=True)


def _save(repo,index):
    _publish(repo/"archive.json",lambda f:f.write(json.dumps(index,sort_keys=True).encode()))


def _name(timeline,pos,size):
    return f"{timeline:08X}{pos>>32:08X}{(pos&0xffffffff)//size:08X}"


def _status(index):
    size=index["size"]
    count=len(index["wal"])
    pos=(lsn(index["meta"]["endLSN"])//size+count)*size
    return dict(baseSHA256=index["baseSHA256"],segments=count,nextLSN=f"{pos>>32:X}/{pos&0xffffffff:X}")


def _read(repo,meta,full):
    _private(repo,True)
    _private(repo/"wal",True)
    manifest=repo/"archive.json"
    _private(manifest)
    index=json.loads(manifest.read_bytes())
    size=index["size"]
    require(index["meta"]==meta and size==16777216 and isinstance(index["wal"],list),
            "archive identity or segment size mismatch")
    if full:
        require(_digest(repo/"base.tar.gz")==index["baseSHA256"],"base archive corrupted")
    start=lsn(meta["endLSN"])//size*size
    for i,entry in enumerate(index["wal"]):
        name=_name(meta["timeline"],start+i*size,size)
        require(entry[0]==name,"WAL discontinuity")
        path=repo/"wal"/name
        _private(path)
        require(path.stat().st_size==size and (not full or _digest(path)==entry[1]),"missing or damaged WAL")
    if full:
        require(set(p.name for p in (repo/"wal").iterdir())=={e[0] for e in index["wal"]},
                "unverified WAL present")
    return index


def verify(repo,meta):
    return _status(_read(Path(repo),meta,True))


def _writer(call,record,meta):
    state=record["database"]["failover"]
    require(state["generation"]==meta["generation"] and state["anchor"]["name"]==meta["node"]
            and state.get("phase","watch")=="watch","backup writer retired")
    writer=state["primary"]
    row=core_pg.sql(call,writer,"supabase_admin","""SELECT system_identifier,
      left(pg_walfile_name(pg_current_wal_flush_lsn()),8),pg_current_wal_flush_lsn()
      FROM pg_control_system() WHERE NOT pg_is_in_recovery() AND current_setting('fsync')='on'
        AND current_setting('full_page_writes')='on' AND current_setting('synchronous_commit') IN ('on','remote_apply')
        AND pg_size_bytes(current_setting('wal_segment_size'))=16777216""").split("|")
    require(len(row)==3 and row[0]==meta["system"] and int(row[1],16)==meta["timeline"]
            and lsn(row[2])>=lsn(meta["endLSN"]),"unexpected archive source")
    return writer,lsn(row[2])


def _remote(call,writer,record,script,*args):
    guard='set -eu; cd /store; test "$(cat owner)" = "$1"; test ! -e data/standby.signal; shift; '
    return call("exec","deployment/"+writer,"-c","postgres","--","sh","-ec",
                guard+script,"archive",record["operation"],*args,timeout=3600)


def _decode(raw):
    return base64.b64decode(b"".join(raw.split()),validate=True)


def export(call,record,repo,meta):
    repo=Path(repo)
    _private(repo,True)
    if (repo/"archive.json").exists():
        return verify(repo,meta)
    (repo/"wal").mkdir(mode=0o700,exist_ok=True)
    _private(repo/"wal",True)
    writer,_=_writer(call,record,meta)
    source=Path(meta["path"]).name
    require(re.fullmatch(r"g[0-9]+-[a-z0-9-]+",source),"invalid backup directory")
    stage="backups/.send-"+secrets.token_hex(12)
    try:
        output=_remote(call,writer,record,r"""
umask 077
src="backups/$1"
test ! -L "$src"
test "$(sha256sum "$src/backup_manifest" | cut -d ' ' -f1)" = "$2"
pg_verifybackup --exit-on-error "$src" >/dev/null
tar -czf "$3" -C "$src" .
stat -c %s "$3"
sha256sum "$3" | cut -d ' ' -f1
""",source,meta["sha256"],stage)
        length,digest=output.decode().split()
        def download(f):
            h=hashlib.sha256()
            for offset in range(0,int(length),CHUNK):
                raw=_remote(call,writer,record,'dd if="$1" bs=8388608 skip="$2" count=1 2>/dev/null | base64',
                            stage,str(offset//CHUNK))
                block=_decode(raw)
                require(len(block)==min(CHUNK,int(length)-offset),"base transfer interrupted")
                f.write(block)
                h.update(block)
            require(h.hexdigest()==digest,"base transfer checksum mismatch")
        _publish(repo/"base.tar.gz",download)
    finally:
        _remote(call,writer,record,'rm -f "$1"',stage)
    _writer(call,record,meta)
    index=dict(meta=meta,size=16777216,baseSHA256=digest,wal=[])
    _save(repo,index)
    return _status(index)


def _validate_segment(raw,pos,meta,size):
    require(len(raw)==size,"short WAL segment")
    flags,timeline,address,system,segsize,blocksize=struct.unpack_from("<2xHIQ8xQII",raw)
    require(flags&2 and address==pos and 0<timeline<=meta["timeline"] and str(system)==meta["system"]
            and segsize==size and blocksize==8192,"invalid or recycled WAL segment")


def archive(call,record,repo,meta,*,switch=False):
    repo=Path(repo)
    index=_read(repo,meta,False)
    writer,flush=_writer(call,record,meta)
    if switch:
        core_pg.sql(call,writer,"supabase_admin","SELECT pg_switch_wal()")
        _,current=_writer(call,record,meta)
        require(current>=flush,"writer WAL regressed")
    else:
        current=flush
    size=index["size"]
    pos=lsn(_status(index)["nextLSN"])
    require(current>=pos,"archive ahead of primary")
    while pos+size<=current:
        name=_name(meta["timeline"],pos,size)
        output=_remote(call,writer,record,r"""
src="data/pg_wal/$1"
test -f "$src"
sha256sum "$src" | cut -d ' ' -f1
gzip -1c "$src" | base64
""",name)
        digest,body=output.split(b"\n",1)
        raw=gzip.decompress(_decode(body))
        require(hashlib.sha256(raw).hexdigest()==digest.decode(),"WAL transfer checksum mismatch")
        _validate_segment(raw,pos,meta,size)
        dest=repo/"wal"/name
        if dest.exists():
            require(_digest(dest)==digest.decode(),"different WAL already archived")
        else:
            _publish(dest,lambda f:f.write(raw))
        index["wal"].append([name,digest.decode()])
        _save(repo,index)
        pos+=size
    if switch:
        require(pos>=flush,"WAL switch not durable")
    _writer(call,record,meta)
    return _status(index)


def upload(call,pod,path,dest):
    path=Path(path)
    dest=str(dest)
    _private(path)
    require(re.fullmatch(r"/[a-zA-Z0-9_./-]+",dest) and ".." not in dest.split("/"),"invalid upload path")
    zipped=path.name.endswith(".gz")
    h=hashlib.sha256()
    with path.open("rb") as src:
        for offset,block in enumerate(iter(lambda:src.read(CHUNK),b"")):
            h.update(block)
            data=block if zipped else gzip.compress(block,compresslevel=1)
            # stdin is binary-safe (no tty). Never append a partial transfer or
            # replay an ambiguous append when the exec stream disconnects.
            chunk=dest+".part"
            digest=hashlib.sha256(data).hexdigest()
            for attempt in range(3):
                try:
                    observed=call("exec","-i","pod/"+pod,"--","sh","-ec",
                        'umask 077; cat > "$1"; sha256sum "$1"', "upload",chunk,body=data,timeout=300)
                    if observed.decode().split()[0]==digest:
                        break
                except (ValueError,RuntimeError,TimeoutError):
                    if attempt==2:
                        raise
            else:
                raise ValueError("short or damaged restore chunk")
            copy='cat "$1"' if zipped else 'gzip -dc "$1"'
            # An exec disconnect can occur before or after the write. Under
            # the destination lock, accept only a whole block or the exact
            # original boundary. A partial write stops recovery. The full
            # SHA-256 check below remains mandatory.
            publish = """umask 077
exec 9>>"$2"
flock -n 9
size=$(wc -c < "$2")
if test "$size" -eq "$3"; then
    """+copy+""" >&9
fi
test "$(wc -c < "$2")" -eq "$4"
rm -f "$1" """
            for attempt in range(3):
                try:
                    call("exec","pod/"+pod,"--","sh","-ec",publish,
                         "publish",chunk,dest,str(offset*CHUNK),str(offset*CHUNK+len(block)),timeout=300)
                    break
                except (RuntimeError,TimeoutError):
                    if attempt==2:
                        raise
    result=call("exec","pod/"+pod,"--","sha256sum",dest,timeout=300)
    require(result.decode().split()[0]==h.hexdigest(),"restore upload checksum mismatch")
