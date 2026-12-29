from concurrent.futures import ThreadPoolExecutor
import json
import os
import secrets
import subprocess
import tempfile
import time
import unittest
from pathlib import Path

import elastic_pg
import v3_pool as pool


class Pool(unittest.TestCase):
    def test_separate_roles_and_idempotent(self):
        data = {k:f"postgresql://{role}:{secrets.token_hex(32)}@db/postgres".encode()
                for role,k in pool.ROLES.items()}
        pod = {"containers":[],"volumes":[]}
        pool.attach(pod,"shop","lab",data)
        before = data.copy()
        pool.configure(data)
        self.assertEqual(data,before)
        self.assertNotIn(data["stats.password"].decode(),json.dumps(pod))
        self.assertIn(b"max_db_connections = 32",data["pool.ini"])
        self.assertIn(b"authenticator = pool_mode=transaction",data["pool.ini"])
        self.assertEqual(data["pool.ini"].count(b"pool_mode=session"),2)
        data["authURI"]=data["storageURI"]
        with self.assertRaises(ValueError):
            pool.configure(data)

    @unittest.skipUnless(os.getenv("SBI_V3_POOL_SMOKE")=="1","local Docker only")
    def test_docker_reuse(self):
        def docker(*args, body=None, env=None):
            return subprocess.run(["docker",*args],input=body,env=env,stdout=subprocess.PIPE,
                                  check=True,timeout=35).stdout.decode().strip()
        data=elastic_pg.inputs("localhost",True)
        pool.configure(data)
        ids=[]
        with tempfile.TemporaryDirectory() as folder:
            root=Path(folder)
            for key in ("server.crt","server.key","pool.ini","pool.users"):
                (root/key).write_bytes(data[key])
            try:
                db=docker("run","--rm","-d","--network","none","--pull=never","-e","POSTGRES_PASSWORD",
                          "postgres:16",env=dict(os.environ,POSTGRES_PASSWORD=secrets.token_hex(32)))
                ids.append(db)
                # The image first runs a temporary Unix-socket-only server.
                # Never create roles there if initialization outlasts the wait.
                deadline=time.monotonic()+90
                while docker("exec",db,"sh","-c",
                             "if pg_isready -q -h 127.0.0.1 -U postgres; then echo ready; fi")!="ready":
                    if time.monotonic()>=deadline:
                        self.fail("PostgreSQL did not accept TCP connections after initialization")
                    time.sleep(.4)
                passwords={name:data[key].split(b":")[2].split(b"@")[0] for name,key in pool.ROLES.items()}
                password=passwords["authenticator"]
                for role,pw in passwords.items():
                    docker("exec","-i",db,"psql","-U","postgres","-v","ON_ERROR_STOP=1",
                           body=b"CREATE ROLE "+role.encode()+b" LOGIN PASSWORD '"+pw+b"';")
                proxy=docker("run","-d","--pull=never","--network","container:"+db,"--read-only","-v",folder+":/pool:ro",
                             "--entrypoint","/usr/bin/pgbouncer",pool.IMAGE,"/pool/pool.ini")
                ids.append(proxy)
                time.sleep(.5)
                if docker("inspect","-f","{{.State.Running}}",proxy)!="true":
                    docker("logs",proxy)
                    self.fail("pool did not start")
                def query(user,pw,dbname,sql,mode="verify-full"):
                    return docker("exec","-e","PGPASSWORD",proxy,"psql","-XAtqw","-v","ON_ERROR_STOP=1",
                                  f"host=localhost hostaddr=127.0.0.1 port=6432 user={user} dbname={dbname} sslmode={mode} sslrootcert=/pool/server.crt",
                                  "-c",sql,env=dict(os.environ,PGPASSWORD=pw.decode()))
                pids={query("authenticator",password,"postgres","SELECT pg_backend_pid()") for _ in range(8)}
                self.assertEqual(len(pids),1)
                stats=query("v3_stats",data["stats.password"],"pgbouncer","SHOW POOLS")
                self.assertIn("postgres|authenticator|",stats)
                self.assertIn("|transaction|",stats)
                def occupy(user,count):
                    # Each process opens a separate frontend session.
                    sql='SELECT pg_sleep(3)'
                    dsn=f"host=localhost hostaddr=127.0.0.1 port=6432 user={user} dbname=postgres sslmode=verify-full sslrootcert=/pool/server.crt"
                    return docker("exec","-e","PGPASSWORD",proxy,"sh","-ec",
                                  'for i in $(seq 1 "$1"); do psql -XAtqw "$2" -c "$3" & done; wait',
                                  "occupy",str(count+2),dsn,sql,env=dict(os.environ,PGPASSWORD=passwords[user].decode()))
                with ThreadPoolExecutor(max_workers=3) as workers:
                    jobs=[workers.submit(occupy,name,n) for name,n in pool.POOL_SIZES.items()]
                    for _ in range(20):
                        rows=query("v3_stats",data["stats.password"],"pgbouncer","SHOW POOLS").splitlines()
                        counts={row[1]:(int(row[2]),int(row[3])) for row in (r.split("|") for r in rows)
                                if row[0]=="postgres"}
                        if counts=={name:(n,2) for name,n in pool.POOL_SIZES.items()}:
                            break
                        time.sleep(.05)
                    self.assertEqual(counts,{name:(n,2) for name,n in pool.POOL_SIZES.items()})
                    for job in jobs:
                        job.result()
                with self.assertRaises(subprocess.CalledProcessError):
                    query("authenticator",password,"postgres","SELECT 1","disable")
            finally:
                for cid in reversed(ids):
                    docker("rm","-fv",cid)
