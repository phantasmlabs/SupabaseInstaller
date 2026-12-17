"""Run the real Manager and two TLS pass-through processes in a separate internal network."""
import base64
import json
import os
from pathlib import Path
import secrets
import subprocess
import time

from fixture import DCS, Docker
from scenarios import Lab, require, topology, wait
from dcs_tls import DCSTLS, raft


class Control:
    def __init__(self, pg, etcd):
        self.d = Docker("sbi-ha-" + secrets.token_hex(16))
        self.lab = Lab(self.d, pg, etcd, policy="strict_sync")

    def start(self, root):
        d = self.d
        d.verify()
        self.lab._manifest = topology(d.name, "strict_sync", dcs_tls=True)
        self.lab.dcs_tls = DCSTLS(d.name)
        client = self.lab.dcs_tls.files("probe")
        d.network()
        d.create("probe", "exec sleep 1200", {**client, "tmp/admin.crt": (root/"server.crt").read_bytes()})
        d.create("provisioner","chmod 700 /tmp/lab; exec /tmp/lab",{"tmp/lab":(root/"lab").read_bytes()},
                 env={"PROVISIONER_HEALTH_STUB":"1"},memory=100)
        self.lab.start_dcs()
        self.data = d.volume("control")
        self.ipc = d.volume("ipc")
        subprocess.run(["go","build","-o",str(root/"manager"),"./apps/manager/cmd/manager"],
                       cwd=Path(__file__).resolve().parents[2],check=True,
                       env=dict(os.environ,GOOS="linux",GOARCH="arm64",CGO_ENABLED="0"))
        binary = {"tmp/manager": (root/"manager").read_bytes()}
        shared = dict(MANAGER_MODE="cluster",MANAGER_DATABASE_PATH="/data/manager.db",
                      MASTER_ENCRYPTION_KEY=base64.b64encode(secrets.token_bytes(32)).decode(),
                      PROVISIONER_TOKEN=secrets.token_hex(32),FUNCTION_UPLOAD_SPOOL_DIR="/data/uploads",
                      MANAGER_VOLUME_ID=secrets.token_hex(16),PUBLIC_ORIGIN="https://manager.example.test",
                      SECURE_COOKIES="true")
        self.credentials = json.dumps(dict(username="operator",password="Az!"+secrets.token_hex(24))).encode()
        # Bootstrap an existing control database offline. Never allow setup on a failover host.
        d.create("seed-manager","""chmod 700 /tmp/manager
        MANAGER_VOLUME_ID= MANAGER_LISTEN_ADDR=127.0.0.1:8080 /tmp/manager &
        pid=$!
        while [ ! -f /tmp/seal ]; do sleep 0.1; done
        kill -TERM "$pid"
        wait "$pid"
        exec /tmp/manager seal-volume""",binary,[(self.data,"/data",False)],env=shared)
        wait("bootstrap",lambda:d.run("seed-manager","curl","-fsS","http://127.0.0.1:8080/health/live",optional=True) is not None,limit=20)
        d.run("seed-manager","curl","-fsS","-o","/dev/null","-H","Origin: https://manager.example.test",
              "-H","Content-Type: application/json","--data-binary","@-","http://127.0.0.1:8080/api/setup",payload=self.credentials)
        d.run("seed-manager","touch","/tmp/seal")
        require(d.command("wait",d.containers["seed-manager"])=="0","unable to seal database")
        d.discard("seed-manager")
        files = {**binary, **{k.replace("opt/lab/tls","run/grant-tls"):v for k,v in client.items()},
                 "run/manager-tls/server.key":(root/"server.key").read_bytes(),
                 "run/manager-tls/server.crt":(root/"server.crt").read_bytes()}
        env = dict(shared,MANAGER_RELOCATABLE="1",MANAGER_LISTEN_ADDR="0.0.0.0:8443",
                   SOCIAL_ETCD_ENDPOINTS="https://dcs-a:2379,https://dcs-b:2379,https://dcs-c:2379",
                   SOCIAL_GRANT_EPOCH=secrets.token_hex(16),SOCIAL_GATEWAY_ORIGIN="https://login.example.test",
                   HA_SOCIAL_API_ORIGIN="https://api.example.test",HA_SOCIAL_SERVER_ID="0123456789abcdef0123456789abcdef",
                   HA_SOCIAL_ADMIN_ORIGIN="https://admin.example.test",HA_SOCIAL_SITE_ORIGIN="https://app.example.test")
        for role in ("manager-a","manager-b"):
            d.create(role,"""chmod 700 /tmp/manager
            while [ ! -f /tmp/activate ]; do sleep 0.1; done
            exec /tmp/manager""",files,[(self.data,"/data",False),(self.ipc,"/run/social",False)],env=env)
        d.run("manager-a","touch","/tmp/activate")
        ips = [d.command("inspect","--format","{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}",
                         d.containers[r]) for r in ("manager-a","manager-b")]
        for role in ("front-a","front-b"):
            d.create(role,"chmod 700 /tmp/manager; exec /tmp/manager serve-pair",{**binary,"tmp/admin.crt":(root/"server.crt").read_bytes()},
                     env={"MANAGER_BACKENDS":",".join(ips),"PUBLIC_ORIGIN":shared["PUBLIC_ORIGIN"],"SSL_CERT_FILE":"/tmp/admin.crt"},memory=100)
            wait(role,lambda:self.status(role),limit=20)
        self.login("front-a")
        print("Both Manager TLS entrances verified",flush=True)

    def status(self, role):
        raw=self.d.run("probe","curl","-fsS","--max-time","4","--cacert","/tmp/admin.crt",
                       "--connect-to","manager.example.test:443:"+role+":8443",
                       "https://manager.example.test/api/setup/status",optional=True)
        return (raw and json.loads(raw)["required"] is False and
                self.d.run(role,"/tmp/manager","probe-pair",optional=True) is not None)

    def login(self, role):
        raw=self.d.run("probe","curl","-fsS","--max-time","6","--cacert","/tmp/admin.crt",
                       "--connect-to","manager.example.test:443:"+role+":8443",
                       "-H","Origin: https://manager.example.test","-H","Content-Type: application/json",
                       "--data-binary","@-","https://manager.example.test/api/session",payload=self.credentials)
        require(json.loads(raw)["username"]=="operator","admin identity changed")

    def promote(self):
        require(self.d.state("manager-a")=="exited","old Manager not fenced")
        self.d.run("manager-b","touch","/tmp/activate")

    def fault(self, pg):
        d=self.d
        cluster,old,term,_=wait("grant agreement",lambda:raft(self.lab,DCS))
        try:
            self.promote()
        except RuntimeError as error:
            require(str(error)=="old Manager not fenced","unexpected pre-fence error")
        else:
            raise RuntimeError("admitted second writer")
        started=time.monotonic()
        d.command("kill",*(d.containers[r] for r in ("manager-a","front-a",old)),pg.containers["pg-a"])
        require(pg.state("pg-a")=="exited" and d.state("front-a")=="exited" and d.state(old)=="exited","incomplete fault")
        self.promote()
        wait("surviving entrance",lambda:self.status("front-b"),limit=20)
        self.login("front-b")
        manager=round(time.monotonic()-started,2)
        pair=tuple(r for r in DCS if r!=old)
        same,new,next_term,_=wait("grant reelection",lambda:raft(self.lab,pair),limit=25)
        require(same==cluster and new!=old and next_term>term,"grant leader unchanged")
        wait("writable ledger",lambda:d.run("manager-b","curl","--unix-socket","/run/social/config.sock","-fsS",
             "--max-time","3","http://localhost/ready",optional=True) is not None,limit=12)
        print(json.dumps(dict(managerSeconds=manager,grantReadySeconds=round(time.monotonic()-started,2),
                              oldGrant=old,newGrant=new,oldManagerFenced=True)),flush=True)
