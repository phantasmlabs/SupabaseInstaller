"""Bounded P8 synchronous write and replica read soak. Not a peak benchmark."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import json
from pathlib import Path
import re
import secrets
import subprocess
import sys
import tempfile
import time

sys.path.insert(0,str(Path(__file__).resolve().parent))
from p8_fault import ROOT, lab, docker, require


def exercise(root, cfg):
    a,b,c=cfg["nodes"]
    password=(root/"password").read_text()
    def sql(n, query):
        return docker("exec","-u","postgres",n,"psql","-XAtq","-v","ON_ERROR_STOP=1","-d","postgres","-c",query)
    sql(a,"CREATE SEQUENCE sale START 2; GRANT USAGE ON SEQUENCE sale TO lab;")
    cfg.update(minStandbys=2,maxLagBytes=262144)
    policy=root/"policy.json"
    policy.write_text(json.dumps(cfg))
    def tick():
        return json.loads(subprocess.check_output([
            str(ROOT/"scripts/install-supabase-node.sh"),"k3s","database","tick","--policy",str(policy),
            "--state",str(root/"state")]))
    for _ in range(10):
        if set(tick().get("readers",[]))=={b,c}:
            break
        time.sleep(1)
    else:
        raise RuntimeError("readers unavailable")
    def run(port,rate,script):
        output=docker("exec","-i","-u","postgres",b,"sh","-ec",'''
read -r PGPASSWORD; export PGPASSWORD PGCONNECT_TIMEOUT=5 LC_ALL=C
cat >"/tmp/bench-$2.sql"
exec pgbench -n -c 4 -T 120 -R "$3" -f "/tmp/bench-$2.sql" -h "$1" -p "$2" -U lab postgres
''',"bench",cfg["proxy"],str(port),str(rate),body=password+"\n"+script+"\n")
        def stat(label):
            return re.search(label+r"\s*[:=]\s*([0-9.]+)",output)[1]
        count=int(stat("number of transactions actually processed"))
        require(count>=rate*100 and int(stat("number of failed transactions"))==0,"incomplete sustained workload")
        return dict(transactions=count,failed=0,clients=4,target_tps=rate,latency_ms=float(stat("latency average")))
    start=time.monotonic()
    checks=0
    with ThreadPoolExecutor(2) as workers:
        write=workers.submit(run,5432,100,"INSERT INTO orders SELECT id,id*100 FROM nextval('sale') AS id;")
        read=workers.submit(run,5433,200,"SELECT 1/(pg_is_in_recovery() AND amount=id*100)::int FROM orders ORDER BY id DESC LIMIT 10;")
        while not write.done() and not read.done():
            time.sleep(5)
            require(tick().get("primary")==a and sql(a,"SELECT current_setting('synchronous_commit')='on' AND EXISTS (SELECT FROM pg_stat_replication WHERE sync_state='sync' AND state='streaming')")=="t","sync unavailable")
            checks+=1
        writes,reads=write.result(),read.result()
    count=writes["transactions"]+1
    query=f"SELECT count(*)={count} AND min(id)=1 AND max(id)={count} AND bool_and(amount=id*100) FROM orders"
    for _ in range(20):
        if all(sql(n,query)=="t" for n in (a,b,c)):
            break
        time.sleep(.5)
    else:
        raise RuntimeError("replica audit failed")
    return dict(duration_s=120,elapsed_s=round(time.monotonic()-start,2),writes=writes,reads=reads,
                sync_checks=checks,verified_orders_per_node=count)


if __name__=="__main__":
    parser=argparse.ArgumentParser()
    parser.add_argument("--report",type=Path,required=True)
    args=parser.parse_args()
    require(not args.report.exists(),"new report path required")
    with tempfile.TemporaryDirectory(prefix="p8load-") as temp:
        root=Path(temp)
        pool="p8load-"+secrets.token_hex(5)
        docker("network","create","--internal",pool)
        try:
            cfg=lab.setup(root,pool)
            lab.proxy_start(cfg)
            volumes={m["Name"] for row in json.loads(docker("inspect",*cfg["nodes"],cfg["proxy"]))
                     for m in row["Mounts"] if m["Type"]=="volume"}
            result=exercise(root,cfg)
        finally:
            lab.clean(pool)
        require(not docker("ps","-aq","--filter","label=sbi.database="+pool)
                and pool not in docker("network","ls","--format","{{.Name}}").splitlines()
                and not volumes.intersection(docker("volume","ls","-q").splitlines()),"resources remain")
    result.update(scope="single-host-docker",cleanup=True,status="passed")
    args.report.write_text(json.dumps(result,indent=2)+"\n")
    print(result)
