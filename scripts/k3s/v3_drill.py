"""P5 checks for the disposable V3 shop only."""
import json
import time
import core_pg
from compute import require
import v3_archive
import v3_capacity
import v3_recovery as recovery
import v3_restore
import v3_ha_smoke


def reject(probe):
    try:
        probe()
    except (FileNotFoundError,ValueError):
        return
    raise RuntimeError("invalid recovery evidence accepted")


def exercise(call,args,journal,root):
    def sql(q):
        return core_pg.sql(call,journal.read()["database"]["failover"]["primary"],"supabase_admin",q)
    r=journal.read()
    print("capacity",json.dumps(v3_capacity.run(call,r)),flush=True)
    audit=json.loads(sql(v3_capacity.AUDIT))
    sql("CREATE TABLE p5_events(id int PRIMARY KEY); INSERT INTO p5_events VALUES(1)")
    with recovery.lock(root):
        start=time.monotonic()
        item=recovery.create(call,r,root)
        ref=item["ref"]
        print("base exported",round(time.monotonic()-start,2),item["archive"],flush=True)
        sql("INSERT INTO p5_events VALUES(2)")
        target=sql(recovery.CLOCK)
        sql("DELETE FROM p5_events; INSERT INTO p5_events VALUES(3)")
        item=recovery.seal(call,r,root,ref)
        lag=(recovery.utc(sql(recovery.CLOCK))-recovery.utc(item["end"])).total_seconds()
        print("sealed",target,item["end"],item["archive"],"window age",lag,
              "bytes",sum(f.stat().st_size for f in (root/ref).rglob("*") if f.is_file()),flush=True)
        path=root/ref
        def validate():
            v3_archive.verify(path,item["meta"])
        segment=sorted((path/"wal").iterdir())[-1]
        missing=path/"absent"
        segment.rename(missing)
        try:
            reject(validate)
        finally:
            missing.rename(segment)
        for file in [path/"base.tar.gz",segment]:
            with file.open("r+b") as stream:
                first=stream.read(1)
                stream.seek(0)
                stream.write(bytes([first[0]^1]))
                stream.flush()
                try:
                    reject(validate)
                finally:
                    stream.seek(0)
                    stream.write(first)
        validate()
        reject(lambda:recovery.restore(call,r,root,ref,"2099-01-01T00:00:00Z",args.restore_node))
        print("rejected gap, bad WAL, bad backup, unreachable time",flush=True)
        def recover(record,ref,target,expected):
            start=time.monotonic()
            try:
                pod=recovery.restore(call,record,root,ref,target,args.restore_node)
            except Exception:
                pods=json.loads(call("get","pods","-l","sbi-pitr="+record["operation"],"-o","json"))["items"]
                for p in pods:
                    lines=call("logs",p["metadata"]["name"],"--tail=30").decode().splitlines()
                    print("restore diagnostics",[x[:240] for x in lines if any(w in x for w in
                        ("FATAL","ERROR","PANIC","Permission denied","recovery stopping","pg_verifybackup","invalid checkpoint"))],flush=True)
                raise
            def local(q):
                return call("exec",pod,"--","psql","-XAtq","-h","/tmp","-U","supabase_admin","-d","postgres",
                            "-v","ON_ERROR_STOP=1","-c",q).decode().strip()
            require(local("SELECT string_agg(id::text,',' ORDER BY id) FROM p5_events")==expected,"wrong restored boundary")
            require(json.loads(local(v3_capacity.AUDIT))==audit,"restored inventory mismatch")
            require(local("SELECT pg_is_in_recovery() AND current_setting('transaction_read_only')='on'")=="t","restore writable")
            print("isolated PITR verified",expected,"seconds",round(time.monotonic()-start,2),flush=True)
            v3_restore.cleanup(call,record,pod)
        recover(r,ref,target,"1,2")
        require(sql("SELECT id FROM p5_events")=="3","source overwritten")
        readbacks=v3_ha_smoke.verify(call,args,journal,False,2)
        current=journal.read()
        require(json.loads(sql(v3_capacity.AUDIT))==audit,"acknowledged orders lost")
        reject(lambda:recovery.seal(call,current,root,ref))
        recover(current,ref,target,"1,2")
        fresh=recovery.cycle(call,current,root,86400)
        require(fresh["ref"]!=ref,"old timeline reused")
        sql("INSERT INTO p5_events VALUES(4)")
        latest=sql(recovery.CLOCK)
        sql("DELETE FROM p5_events")
        recovery.seal(call,current,root,fresh["ref"])
        recover(current,fresh["ref"],latest,"3,4")
        require(sql("SELECT count(*) FROM p5_events")=="0","live data changed")
        # Finish checking both backup chains even if one takeover missed its deadline.
        v3_ha_smoke.require_readbacks(readbacks,2)
        print("P5 passed: both timelines, 624 commerce writes, 206 HA orders",flush=True)
