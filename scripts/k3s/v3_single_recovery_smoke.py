"""Verify V3 single recovery without requiring any synchronous peers."""
from pathlib import Path
import sys
import tempfile
sys.path.insert(0,str(Path(__file__).resolve().parent))
import core_pg
from compute import require
import v3_smoke


def verify(call,args,journal,join):
    import v3_recovery as rec
    import v3_restore
    def sql(query):
        return core_pg.sql(call,"shop-pg","supabase_admin",query)
    r=rec.snapshot(journal.path)
    require(r["identity"]["single"] and not sql("SHOW synchronous_standby_names"),"not standalone")
    with tempfile.TemporaryDirectory() as folder,rec.lock(Path(folder)):
        root=Path(folder)
        sql("CREATE TABLE p5_single(id int primary key); INSERT INTO p5_single VALUES(1)")
        def reject(value):
            try:
                rec.cycle(call,r,root,86400)
            except (ValueError,RuntimeError):
                require(sql("SELECT coalesce(current_setting('sbi.v3_jwt_v1',true),'absent')")==value,
                        "conflicting identity was overwritten")
                return
            raise ValueError("unexpected backup success")
        sql("ALTER DATABASE postgres SET sbi.v3_jwt_v1 TO 'conflict'")
        reject("conflict")
        require(not list(root.glob("set-*")),"conflict published a backup")
        sql("ALTER DATABASE postgres RESET sbi.v3_jwt_v1")
        first=rec.cycle(call,r,root,86400)
        sql("INSERT INTO p5_single VALUES(2)")
        point=sql(rec.CLOCK)
        # No subsequent business transaction. The archive boundary must still be usable.
        second=rec.cycle(call,r,root,86400)
        require(first["ref"]==second["ref"] and first["archive"]["segments"]<second["archive"]["segments"],
                "archive did not extend")
        sql("DELETE FROM p5_single")
        pod=rec.restore(call,r,root,first["ref"],point,args.database_node)
        rows=call("exec",pod,"--","psql","-XAtq","-h","/tmp","-U","supabase_admin","-d","postgres",
                  "-c","SELECT count(*) FROM p5_single WHERE pg_is_in_recovery()")
        require(rows.strip()==b"2" and sql("SELECT count(*) FROM p5_single")=="0","unexpected restored rows")
        v3_restore.cleanup(call,r,pod)
        sql("ALTER DATABASE postgres RESET sbi.v3_jwt_v1")
        reject("absent")
        print("standalone PITR passed, archive extension, conflict and marker loss verified",flush=True)


if __name__=="__main__":
    v3_smoke.run(verify,evolving=True)
