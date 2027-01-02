"""Single-authority failover for synchronous K3s PostgreSQL. Optional out-of-band primary retirement."""
from concurrent.futures import ThreadPoolExecutor
import argparse
import base64
import ipaddress
import json
from pathlib import Path
import re
import sys
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
import checkpoint
import compute
from compute import require
import core_pg as ha
import core_fence
import db_promote
import elastic_host
import elastic_services
import elastic_pg as pg

# The original boot scripts require owner. Retire it only after clean shutdown.
FENCE = r"""
set -eu
cd /store
test ! -e first
if test -e owner; then
  test "$(cat owner)" = "$OWNER"
  test ! -e retired
  mv owner retired
  sync
fi
test "$(cat retired)" = "$OWNER"
test ! -e owner
test ! -e data/postmaster.pid
LC_ALL=C pg_controldata data | grep -Eq '^Database cluster state: +shut down$'
test "$(LC_ALL=C pg_controldata data | awk '/Database system identifier/ {print $NF}')" = "$SYSTEM_ID"
"""

WRITER = r"""
set -eu
umask 077
cd /store
test "$(cat owner)" = "$OWNER"
test ! -e data/standby.signal
test "$(LC_ALL=C pg_controldata data | awk '/Database system identifier/ {print $NF}')" = "$SYSTEM_ID"
cp /keys/server.key /tmp/server.key
chmod 600 /tmp/server.key
if test -f /keys/sodium; then
  cp /keys/sodium /etc/postgresql-custom/pgsodium_root.key
  chmod 600 /etc/postgresql-custom/pgsodium_root.key
fi
printf '%s\n' "$RULES" > /tmp/pg_hba.conf
if [ "${SBI_STARTER:-}" = true ]; then
  # On first boot only. Later restarts must retain the rebuilt synchronous peer.
  if [ ! -f starter-initialized ]; then
    sed -i '/^synchronous_standby_names[[:space:]]*=/d' data/postgresql.auto.conf
    touch starter-initialized
    sync
  fi
else
  set -- -c "synchronous_standby_names=ANY 1 (sbi_b, sbi_c)" "$@"
fi
exec postgres -D data -k /tmp -c listen_addresses='*' -c ssl=on -c ssl_cert_file=/keys/server.crt \
 -c ssl_key_file=/tmp/server.key -c hba_file=/tmp/pg_hba.conf -c synchronous_commit=on "$@"
"""


def choose(samples, armed, *, starter=False, quorum_floor=False):
    require(set(samples)==set(armed["started"]) and len(samples)==(1 if starter else 2), "all configured receivers required")
    positions = {}
    floor = db_promote._lsn(armed["floor"])
    for name, row in samples.items():
        require(row["recovery"] and row["receiver"] is None and row["paused"] == "not paused"
                and row["started"] == armed["started"][name] and row["system"] == armed["system"]
                and row["fsync"] == "on", "receiver identity or recovery changed")
        receive = db_promote._lsn(row["receive"])
        replay = db_promote._lsn(row["replay"])
        require(replay >= receive and (quorum_floor or replay >= floor), "WAL replay incomplete")
        positions[name] = replay
    # ANY 1 can acknowledge a transaction while the second receiver lags.
    # Both independent histories must be present and fully replayed. Only the
    # longest one can win. The other receiver follows that timeline or is rebuilt.
    winner = max(sorted(positions), key=positions.get)
    require(positions[winner] >= floor, "WAL replay incomplete")
    return winner


class Controller:
    prepared = False
    v3 = False
    warm = False
    starter = False
    def __init__(self, call, record, journal, transport=None, *, shrinking=False):
        self.transport = transport
        self.offline = False
        self.call, self.record, self.journal = call, record, journal
        db = record["database"]
        self.base, self.owner = record["name"]+"-pg", record["operation"]
        self.user = "supabase_admin" if db.get("supabase") else "postgres"
        require(shrinking or not db.get("shrink"), "automatic failover suspended during shrink")
        replication = db["replication"]
        identity = replication["identity"]
        require(replication["synchronous"] and re.fullmatch("[a-f0-9]{32}",self.owner)
                and len(self.base)<=49, "requires managed synchronous replication and short project name")
        self.v3 = bool(record.get("identity",{}).get("replicas"))
        self.starter = identity.get("starter") is True
        require(len(identity["cores"]) == (1 if self.starter else 2), "unexpected replication topology")
        self.warm = self.starter and identity.get("warm") is True
        self.system = identity["system"]
        self.apps = db.get("services",{})
        self.origin = record.get("project") if db.get("supabase") else None
        self.roles = [role for role in elastic_services.PORTS if self.origin and
                      (role!="storage" or self.apps.get("shared"))]
        self.nodes = [db["node"], *identity["cores"]]
        if self.v3:
            layout = record["identity"]
            require(self.starter == bool(layout.get("starterRole")) and not self.origin and db.get("supabase")
                    and len({n["uid"] for n in self.nodes})==(2 if self.starter else 3)
                    and list(map(compute.pin,self.nodes))==list(map(compute.pin,[layout["db"],*layout["replicas"]])),
                    "V3 requires three distinct pinned database nodes")
        self.s = db.setdefault("failover", dict(generation=db.get("single",{}).get("generation",0), primary=self.base, anchor=self.nodes[0],
            followers=self.nodes[1:], path=db.get("single",{}).get("path",str(pg.ROOT/self.owner)), selector={("sbi-v3-database" if self.v3 else "sbi-elastic-pg"):self.owner},
            uid=identity["deployment"], phase="watch"))
        self.old = self.s["primary"]
        self.future = self.base+"-g"+str(self.s["generation"]+2) if self.warm else None
        self.next = self.base+"-g"+str(self.s["generation"]+1)

        self.prepared = self.v3 and bool(self.s.get("receiverNames"))
        if self.v3 and self.starter:
            require(self.prepared and len(self.s["receiverNames"]) == 1 and not self.warm,
                    "strict starter requires one prepared receiver")
        self.term = self.next
        if self.prepared and self.s["phase"] in ("promote","rebuild","replicate","route","returning","finish"):
            self.next = self.s["winner"]

    def save(self, **changes):
        self.s.update(changes)
        self.journal.write(self.record)

    def get(self, ref):
        return json.loads(self.call("get",ref,"-o","json"))

    def owned(self, ref):
        return self.check_owner(self.get(ref))

    def check_owner(self,obj):
        meta = obj["metadata"]
        require(meta["annotations"][pg.OWNER]==self.owner and not meta.get("deletionTimestamp"), "ownership changed")
        return obj

    def sql(self, name, query):
        call = self.call
        if (self.starter or self.v3) and name == self.old and self.s["phase"] == "watch" and not self.record.get("migration"):
            # Bound only the read-only primary probe, never promotion or DDL.
            def call(*args,body):
                return self.call(*args,body=body,timeout=1 if self.warm or self.v3 else 4)
        return ha.sql(call,name,self.user,query)

    def sample(self, name):
        return json.loads(self.sql(name, db_promote._STATUS))

    def guard(self):
        if self.v3:
            # Check voter ownership and readiness against the same node snapshot.
            # Re-fetch on every guard, including the last check before opening HBA.
            with ThreadPoolExecutor(3) as pool:
                if self.starter:
                    import starter_evolve
                    require(self.record["identity"].get("witness"),"independent witness required for failover")
                    live = pool.submit(starter_evolve.checked_voters,self.call,self.record["identity"],self.owner,
                                       offline=self.s["anchor"]["name"] if self.transport else None)
                else:
                    live = pool.submit(compute.nodes.discover,self.call)
                    health = pool.submit(self.call,"get","--raw=/readyz")
                namespaces = json.loads(self.call("get","namespace/kube-system",
                    "namespace/"+self.record["namespace"],"-o","json"))["items"]
                identities = {ns["metadata"]["name"]:ns["metadata"]["uid"] for ns in namespaces}
                require(identities.get("kube-system")==self.record["cluster"] and
                        identities.get(self.record["namespace"])==self.record["identity"]["namespaceUID"],
                        "control plane or project identity changed")
                if self.starter:
                    inventory = {name:n for name,(n,_) in live.result().items()}
                    starter_evolve.live_witness(self.call,self.record["identity"])
                else:
                    require(health.result().strip()==b"ok","control plane or project identity changed")
                    inventory = {n["name"]:n for n in live.result()}
        else:
            require(self.get("namespace/kube-system")["metadata"]["uid"]==self.record["cluster"]
                    and self.call("get","--raw=/readyz").strip()==b"ok", "control plane unavailable")
            inventory = {n["name"]:n for n in compute.nodes.discover(self.call)}
        for n in self.nodes:
            live = inventory[n["name"]]
            if n["name"]==self.s["anchor"]["name"]:
                self.offline = not live["ready"]
            require((self.v3 or live["control"]) and compute.pin(live)==compute.pin(n) and (live["ready"]
                    or (self.transport and n["name"]==self.s["anchor"]["name"])),
                    "cannot verify core host")
        db = self.record["database"]
        secrets = {self.base+"-keys":db["uid"],self.base+"-stream":db["replication"]["uid"]}
        if self.apps.get("shared"):
            secrets[self.record["name"]+"-s3"]=db["s3UID"]
        if self.warm or self.v3:
            # A single kubectl process still performs every named GET, with
            # no reuse across reconciliation steps and no extra list privileges.
            refs = ["secret/"+k for k in secrets]+["service/"+self.base,"deployment/"+self.old]
            items = json.loads(self.call("get",*refs,"-o","json"))["items"]
            found = {obj["kind"].lower()+"/"+obj["metadata"]["name"]:self.check_owner(obj) for obj in items}
            require(len(items)==len(refs) and set(found)==set(refs),"unexpected guard objects")
            read = found.__getitem__
        else:
            read = self.owned
        for name,uid in secrets.items():
            obj=read("secret/"+name)
            require(obj["metadata"]["uid"]==uid,"secret replaced")
            if name.endswith("-s3"):
                require(obj["immutable"],"shared storage secret changed")
        service = read("service/"+self.base)
        require(service["metadata"]["uid"]==self.s.get("serviceUID",service["metadata"]["uid"]),
                "writer service replaced")
        dep = read("deployment/"+self.old)
        require(dep["metadata"]["uid"]==self.s["uid"] and
                dep["spec"]["template"]["spec"]["nodeName"]==self.s["anchor"]["name"], "primary replaced")
        return dep

    def confirm_partition(self):
        # A stale Ready bit may outlive both the API tunnel and the WAL link.
        # Three failed SQL probes are only suspicion. Require a pinned,
        # disconnected and fully replayed receiver before requesting a fence.
        armed = self.s["armed"]
        if not ((self.warm or self.v3) and self.transport and armed.get("container")):
            return False
        if self.v3:
            # Overlap two additional probes, then independently check both WAL receivers.
            # A single successful reply vetoes fencing, as does a live receiver.
            def failed(delay):
                time.sleep(delay)
                try:
                    self.sql(self.old,"SELECT 1")
                except (ValueError,RuntimeError):
                    return True
                return False
            with ThreadPoolExecutor(2) as probes:
                checks=[probes.submit(failed,t) for t in (0,.25)]
                if not all(job.result() for job in checks):
                    return False
            return self.disconnected_pair()
        for _ in range(2):
            try:
                self.sql(self.old,"SELECT 1")
                return False
            except (ValueError,RuntimeError):
                time.sleep(.15)
        for _ in range(12):
            row = self.sample(self.next)
            if row["receiver"] is None:
                require(self.owned("deployment/"+self.next)["metadata"]["uid"]==armed["uids"][self.next],
                        "prepared peer replaced")
                choose({self.next:row},armed,starter=True)
                return True
            time.sleep(.2)
        return False

    def pair(self,armed):
        def probe(name):
            require(self.owned("deployment/"+name)["metadata"]["uid"]==armed["uids"][name],
                    "standby replaced")
            return name,self.sample(name)
        with ThreadPoolExecutor(2) as pool:
            return dict(pool.map(probe,armed["started"]))

    def disconnected_pair(self):
        armed = self.s["armed"]
        rows = self.pair(armed)
        if any(row["receiver"] is not None for row in rows.values()):
            return False
        choose(rows,armed,starter=self.starter,quorum_floor=True)
        return True

    def observe(self):
        svc = self.owned("service/"+self.base)
        require(svc["spec"]["selector"]==self.s["selector"], "writer service moved")
        if getattr(self,"offline",False):
            require(self.s.get("armed") and self.s["armed"].get("container"), "no pinned writer sample")
            count = self.s.get("failures",0)+1
            self.save(failures=count,phase="fence" if count>=3 else "watch")
            return
        try:
            if self.owned("deployment/"+self.old)["spec"]["replicas"]==0:
                raise RuntimeError("writer stopped")
            status = self.sql(self.old,"""SELECT system_identifier,pg_is_in_recovery(),current_setting('fsync'),
                current_setting('synchronous_commit'),current_setting('synchronous_standby_names'),
                left(pg_walfile_name(pg_current_wal_flush_lsn()),8),pg_current_wal_flush_lsn()
                FROM pg_control_system()""")
        except (ValueError,RuntimeError):
            require(self.s.get("armed"), "no verified synchronous sample")
            dep = self.owned("deployment/"+self.old)
            if dep["spec"]["replicas"] and self.confirm_partition():
                self.save(failures=3,phase="fence",suspected=True)
                return
            if dep["spec"]["replicas"] and dep.get("status",{}).get("availableReplicas",0):
                self.save(failures=0)
                raise ValueError("probe inconclusive while Kubernetes reports a healthy writer")
            failures = 3 if self.v3 and not dep["spec"]["replicas"] else self.s.get("failures",0)+1
            self.save(failures=failures,phase="fence" if failures>=3 else "watch")
            return
        # Avoid a durable unarmed window while refreshing the observation.
        # A V3 partition may interrupt any of the following API probes.
        if not self.v3:
            self.save(failures=0,armed=None)
        system, recovery, fsync, commit, sync, timeline, floor = status.split("|")
        if not (system==self.system and recovery=="f" and fsync=="on" and commit in ("on","remote_apply")
                and sync==ha.SYNC):
            if self.v3:
                self.save(failures=0,armed=None)
            raise ValueError("unsafe primary")
        require(ha.verify_receivers(self.call,lambda q:self.sql(self.old,q),self.old,self.s["followers"],True,warm=self.next if self.warm else None,receivers=self.s.get("receiverNames")),
                "configured synchronous receivers must be ready")
        started, uids = {}, {}
        def snapshot(item):
            suffix,node=item
            name = self.s["receiverNames"][0 if suffix=="b" else 1] if self.prepared else self.next if self.warm else self.old+"-"+suffix
            dep = self.owned("deployment/"+name)
            require(dep["spec"]["template"]["spec"]["nodeName"]==node["name"],"standby moved")
            row = self.sample(name)
            require(row["system"]==system and row["recovery"] and row["fsync"]=="on" and row["receiver"]
                    and row["receiver"]["timeline"]==int(timeline,16) and row["receiver"]["state"]=="streaming",
                    "unexpected receiver timeline")
            return name,row["started"],dep["metadata"]["uid"]
        peers = list(zip(("b","c"), self.s["followers"]))
        if self.v3 and len(peers)==2:
            # These are independent reads. Publish a single complete WAL/UID sample.
            with ThreadPoolExecutor(2) as probes:
                snapshots = list(probes.map(snapshot,peers))
        else:
            snapshots = list(map(snapshot,peers))
        for name,started_at,uid in snapshots:
            require(name not in started, "duplicate standby")
            started[name],uids[name]=started_at,uid
        container = None
        if self.transport:
            selector = ",".join(k+"="+v for k,v in self.s["selector"].items())
            pod, = json.loads(self.call("get","pods","-l",selector,"-o","json"))["items"]
            require(pod["spec"]["nodeName"]==self.s["anchor"]["name"] and not pod["metadata"].get("deletionTimestamp"),
                    "ambiguous primary pod")
            status = pod["status"]
            db, = [c for c in status.get("containerStatuses",[])+status.get("initContainerStatuses",[])
                   if c["name"]=="postgres" and c["ready"]]
            engine, container = db["containerID"].split("://")
            require(engine=="containerd" and re.fullmatch("[a-f0-9]{64}",container),"unknown container runtime")
        self.save(failures=0,serviceUID=svc["metadata"]["uid"],armed=dict(container=container,system=system, timeline=int(timeline,16), floor=floor, started=started, uids=uids))

    def scale_down(self,name,obj):
        # Pod health changes can update resourceVersion between GET and scale.
        # Reconcile only a lost reply or a status-only update on this UID.
        for attempt in range(3):
            if not obj["spec"]["replicas"]:
                return
            try:
                self.call("scale","deployment/"+name,"--replicas=0","--resource-version="+obj["metadata"]["resourceVersion"])
                return
            except (RuntimeError, ValueError, TimeoutError):
                fresh = self.owned("deployment/"+name)
                require(fresh["metadata"]["uid"]==obj["metadata"]["uid"],"deployment replaced")
                if not fresh["spec"]["replicas"]:
                    return
                if (attempt==2 or fresh["spec"]!=obj["spec"] or
                        fresh["metadata"]["resourceVersion"]==obj["metadata"]["resourceVersion"]):
                    raise
                obj = fresh

    def stop(self,name,uid):
        obj = self.owned("deployment/"+name)
        require(obj["metadata"]["uid"]==uid,"deployment replaced")
        self.scale_down(name,obj)
        selector = ",".join(k+"="+v for k,v in obj["spec"]["selector"]["matchLabels"].items())
        self.wait(lambda: not json.loads(self.call("get","pods","-l",selector,"-o","json"))["items"])

    def wait(self,check):
        if not self.v3:
            return ha.wait(check)
        deadline = time.monotonic()+90
        while not check():
            require(time.monotonic()<deadline,"V3 convergence timed out")
            time.sleep(.15)

    def fence(self):
        dep = self.owned("deployment/"+self.old)
        if (self.warm or self.v3) and self.s.get("suspected") and not self.s.get("retiring"):
            disconnected = self.disconnected_pair() if self.v3 else self.sample(self.next)["receiver"] is None
            if not disconnected:
                self.save(phase="watch",suspected=False,failures=0,armed=None)
                return
        if getattr(self,"offline",False) or self.s.get("retiring") or ((self.warm or self.v3) and self.s.get("suspected")):
            require(self.transport and dep["metadata"]["uid"]==self.s["uid"],"independent retirement required")
            self.save(retiring=True)
            receipt = core_fence.retire(self.transport,self.record,self.s)
            self.scale_down(self.old,dep)
            self.save(phase="elect",external=True,fenceUID=receipt)
            return
        if dep["spec"]["replicas"] and dep.get("status",{}).get("availableReplicas",0):
            self.save(phase="watch",failures=0,armed=None)
            return
        self.stop(self.old,self.s["uid"])
        pod = self.next+"-fence"
        if not self.call("get","pod/"+pod,"--ignore-not-found","-o","name").strip():
            spec = dict(nodeName=self.s["anchor"]["name"],restartPolicy="Never",automountServiceAccountToken=False,
                volumes=[dict(name="store", hostPath=dict(path=self.s["path"],type="Directory"))],
                containers=[dict(name="retire",image=pg.IMAGE,imagePullPolicy="Never",command=["sh","-ec",FENCE],
                    env=self.env(),securityContext=dict(runAsUser=100,runAsGroup=101,allowPrivilegeEscalation=False,
                    capabilities={"drop":["ALL"]}),volumeMounts=[dict(name="store",mountPath="/store")])])
            elastic_host.create(self.call,"Pod",pod,self.owner,spec=spec)
        def done():
            obj = self.owned("pod/"+pod)
            require(obj["spec"]["nodeName"]==self.s["anchor"]["name"] and
                    obj["spec"]["volumes"][0]["hostPath"]["path"]==self.s["path"] and
                    obj["spec"]["containers"][0]["command"]==["sh","-ec",FENCE] and
                    obj["status"]["phase"]!="Failed","old database shutdown not proven")
            return obj["status"]["phase"]=="Succeeded"
        self.wait(done)
        self.save(phase="elect",fenceUID=self.owned("pod/"+pod)["metadata"]["uid"])

    def env(self):
        return [dict(name="OWNER",value=self.owner),dict(name="SYSTEM_ID",value=self.system)]

    def elect(self, preferred=None):
        armed = self.s["armed"]
        samples = {}
        def disconnected():
            samples.update(self.pair(armed) if self.v3 else {k:self.sample(k) for k in armed["started"]})
            return all(row["receiver"] is None for row in samples.values())
        self.wait(disconnected)
        winner = choose(samples,armed,starter=self.starter,quorum_floor=self.v3)
        if preferred is not None:
            require(preferred in samples and samples[preferred]["replay"] == samples[winner]["replay"],
                    "requested primary has not replayed the longest WAL")
            winner = preferred
        idx = 0 if self.warm or winner.endswith("-b") else 1
        if self.prepared:
            idx = self.s["receiverNames"].index(winner)
            self.s["nextReceivers"]=([self.term+"-b"] if self.starter else
                                      [self.s["receiverNames"][1-idx],self.term+"-c"])
        node = self.s["followers"][idx]
        path = str(pg.ROOT/self.owner/winner)
        require(self.owned("deployment/"+winner)["spec"]["template"]["spec"]["volumes"][0]["hostPath"]["path"]==path,
                "candidate storage changed")
        if self.prepared:
            self.next=winner
        self.save(phase="promote",winner=winner,leader=node,newPath=path,
                  remaining=[n for n in self.s["followers"] if n != node]+[self.s["anchor"]], flush=samples[winner]["replay"])

    def promote(self):
        armed, winner = self.s["armed"], self.s["winner"]
        if self.record.get("realtimePair"):
            import realtime_election
            realtime_election.binding(self)
        if self.s.get("external"):
            require(self.transport and core_fence.retire(self.transport,self.record,self.s)==self.s["fenceUID"],
                    "independent fence lost")
        else:
            fence = self.owned("pod/"+getattr(self,"term",self.next)+"-fence")
            require(fence["metadata"]["uid"]==self.s["fenceUID"] and fence["status"]["phase"]=="Succeeded","fence lost")
        require(self.guard()["spec"]["replicas"]==0,"fence lost")
        require(self.owned("deployment/"+winner)["metadata"]["uid"]==armed["uids"][winner],"candidate replaced")
        elastic_host.create(self.call,"ConfigMap",getattr(self,"term",self.next)+"-election",self.owner,immutable=True,
            data=dict(primary=self.s["uid"],winner=armed["uids"][winner],fence=self.s["fenceUID"]))
        status = self.sample(winner)
        require(status["system"]==self.system and status["started"]==armed["started"][winner],"candidate restarted")
        if status["recovery"]:
            require(status["receiver"] is None and status["replay"]==self.s["flush"],"WAL changed")
            if self.v3 and self.starter:
                # Election and promotion can be separated by a controller
                # restart. The old election cannot authorize a paused or lagging copy.
                choose({winner:status},armed,starter=True)
            require(self.sql(winner,"SELECT pg_promote(true,15)")=="t","promotion uncertain")
            status = self.sample(winner)
        parent = status["history"].strip().splitlines()[-1].split()
        require(not status["recovery"] and status["system"]==self.system and parent[0]==str(armed["timeline"])
                and db_promote._lsn(parent[1])>=db_promote._lsn(self.s["flush"]), "unexpected promotion fork")
        if self.prepared:
            self.open_hba(winner,active=False)
            elastic_host.create(self.call,"Service",winner,self.owner,spec=dict(selector={"sbi-writer":winner},
                    ports=[dict(port=5432,targetPort=5432)]))
        # On the strict pair there is no surviving replica to redirect. Go
        # straight to the fenced-host return path. Older journals may still
        # resume at replicate, which performs the same transition.
        phase = "replicate" if self.prepared else "rebuild"
        self.save(phase="returning" if self.prepared and self.starter else phase)

    def open_hba(self,name,active):
        # HBA is local-only during recovery, replication-only until a second
        # durable copy exists, and open to application roles only after replay.
        script = r"""
cd /store
test "$(cat owner)" = "$OWNER"
test ! -e data/standby.signal
if test "$1" = elected; then
  printf '%s\n' "$RULES" | grep -E '^(local |hostssl replication )' > /tmp/pending
else
  test "$(cat elected)" = "$OWNER"
  printf '%s\n' "$RULES" > /tmp/pending
fi
echo "$OWNER" > pending
mv pending "$1"
sync
mv /tmp/pending /tmp/v3-hba
pg_ctl -D data reload >/dev/null
"""
        self.call("exec","deployment/"+name,"-c","postgres","--","sh","-ec",script,"writer",
                  "active" if active else "elected")

    def activate(self):
        require(self.s["winner"]==self.next and self.owned("deployment/"+self.next)["metadata"]["uid"]
                ==self.s["armed"]["uids"][self.next],"prepared writer changed")
        query = lambda q:self.sql(self.next,q)
        require(query("SELECT system_identifier FROM pg_control_system() WHERE NOT pg_is_in_recovery()")==self.system,
                "wrong promoted database")
        query("ALTER SYSTEM RESET synchronous_standby_names")
        self.call("exec","deployment/"+self.next,"-c","postgres","--","sh","-ec",
                  'cd /store; test "$(cat owner)" = "$OWNER"; test ! -e data/standby.signal; '
                  'cp /tmp/writer /tmp/pending; mv /tmp/pending /tmp/hba')
        require(query("SELECT pg_reload_conf()")=="t","reload failed")
        ha.wait(lambda: query("SHOW synchronous_standby_names")=="")
        require(query("SELECT current_setting('fsync')='on' AND current_setting('full_page_writes')='on' "
                      "AND current_setting('synchronous_commit') IN ('on','remote_apply')")=="t","unsafe writer")
        self.call("exec","deployment/"+self.next,"-c","postgres","--","sh","-ec",
                  'cd /store; test "$(cat owner)" = "$OWNER"; echo "$OWNER" > activating; mv activating active; sync')
        elastic_host.create(self.call,"Service",self.next,self.owner,spec=dict(selector={"sbi-writer":self.next},
            ports=[dict(port=5432,targetPort=5432)],publishNotReadyAddresses=True))
        # The only other data node is the isolated former writer. Its
        # replica is built by returning(), never before independent retirement.
        self.save(phase="route" if self.s.get("external") else "replicate")

    def writer(self):
        if self.warm:
            return self.activate()
        for name,uid in self.s["armed"]["uids"].items():
            self.stop(name,uid)
        rules = ["local all postgres,supabase_admin trust", "hostssl postgres authenticator all scram-sha-256"]
        for n in self.s["remaining"]:
            cidr = ipaddress.ip_network(self.get("node/"+n["name"])["spec"]["podCIDR"])
            rules.append(f"hostssl replication sbi_stream {cidr} scram-sha-256")
        mounts = ["server.crt","server.key"]
        extra = []
        if self.user=="supabase_admin":
            mounts.append("sodium")
            if self.origin:
                rules.append("host postgres supabase_admin,supabase_auth_admin,supabase_storage_admin 127.0.0.1/32 scram-sha-256")
            extra = ["-c","config_file=/etc/postgresql/postgresql.conf","-c","data_directory=/store/data"]
        container = dict(name="postgres",image=pg.IMAGE,imagePullPolicy="Never",
            command=["sh","-ec",WRITER,"writer",*extra],env=self.env()+[dict(name="RULES",value="\n".join(rules))],
            resources=dict(requests=dict(cpu="500m",memory="512Mi")),
            securityContext=dict(runAsUser=100,runAsGroup=101,allowPrivilegeEscalation=False,capabilities={"drop":["ALL"]}),
            readinessProbe={"exec":{"command":["pg_isready","-h","/tmp","-U","postgres"]},"periodSeconds":3},
            volumeMounts=[dict(name="data",mountPath="/store"),dict(name="keys",mountPath="/keys",readOnly=True)])
        labels = {"sbi-writer":self.next}
        pod = dict(nodeName=self.s["leader"]["name"],automountServiceAccountToken=False,containers=[container],
            volumes=[dict(name="data",hostPath=dict(path=self.s["newPath"],type="Directory")),
                     dict(name="keys",secret=dict(secretName=self.base+"-keys",items=[dict(key=k,path=k) for k in mounts]))])
        if self.v3:
            import v3
            keys = self.owned("secret/"+self.base+"-keys")
            require(keys["metadata"]["uid"]==self.record["database"]["uid"] and keys["immutable"],
                    "writer credentials replaced")
            v3.attach_writer(pod,self.record,{k:base64.b64decode(value,validate=True)
                                              for k,value in keys["data"].items()})
        if self.starter:
            container["env"].append(dict(name="SBI_STARTER",value="true"))
        if self.origin:
            elastic_services.attach(pod,self.base+"-keys",self.record["name"],self.origin,self.apps,restoring=True)
        if self.origin and not self.starter:
            # Keep the loopback services stopped until the writer has a synchronous peer.
            container["startupProbe"]["exec"]["command"] = ["sh","-ec",
                """test "$(psql -XAtq -h /tmp -U postgres -c "SELECT count(*) FROM pg_stat_replication WHERE sync_state='quorum' AND state='streaming'")" -ge 1"""]
            container["startupProbe"]["failureThreshold"] = 1800
        elastic_host.create(self.call,"Deployment",self.next,self.owner,spec=dict(replicas=1,strategy=dict(type="Recreate"),
            selector=dict(matchLabels=labels),template=dict(metadata=dict(labels=labels),spec=pod)))
        spec = dict(selector=labels,ports=[dict(port=5432,targetPort=5432)])
        if self.origin:
            spec["publishNotReadyAddresses"]=True
        else:
            self.call("rollout","status","deployment/"+self.next,"--timeout=180s")
        elastic_host.create(self.call,"Service",self.next,self.owner,spec=spec)
        if self.origin:
            def started():
                try:
                    return self.sql(self.next,"SELECT NOT pg_is_in_recovery()")=="t"
                except (ValueError,RuntimeError):
                    return False
            ha.wait(started)
        self.save(phase="replicate")

    def replicate(self):
        address = ipaddress.ip_address(self.owned("service/"+self.next)["spec"]["clusterIP"])
        if self.prepared:
            host = self.base+"."+self.record["namespace"]+".svc.cluster.local"
            def source(suffix):
                return (f"host={host} hostaddr={address} port=5432 user=sbi_stream application_name=sbi_{suffix} "
                        "sslmode=verify-full sslrootcert=/replica/ca passfile=/tmp/pass")
            if self.starter:
                # No surviving synchronous copy. Keep the new primary behind
                # replication-only HBA until the fenced host has been reseeded.
                if self.s["phase"]=="replicate":
                    self.save(phase="returning")
                    return
                retired, = self.s["nextReceivers"]
            else:
                peer,retired = self.s["nextReceivers"]
            if self.s["phase"]=="replicate":
                require(self.owned("deployment/"+peer)["metadata"]["uid"]==self.s["armed"]["uids"][peer],
                        "surviving standby replaced")
                # The new Service can exist before this peer can reach it. A
                # first SYN lost here can stall the WAL receiver for minutes.
                # Leave the journal in replicate on failure. This checks only
                # reachability; route still requires TLS quorum and WAL replay.
                self.call("exec","deployment/"+peer,"-c","postgres","--",
                          "pg_isready","-q","-h",str(address),"-p","5432","-t","2",timeout=6)
                status = self.sample(peer)
                require(status["started"]==self.s["armed"]["started"][peer] and status["recovery"] and
                        status["system"]==self.system,"surviving standby changed")
                # psql reads each statement from stdin in its own transaction.
                self.sql(peer,"ALTER SYSTEM SET primary_conninfo = '"+source("b")+"';\nSELECT pg_reload_conf()")
                self.save(phase="route")
                return
            keys = self.owned("secret/"+self.base+"-keys")
            require(keys["metadata"]["uid"]==self.record["database"]["uid"] and keys["immutable"],
                    "writer credentials replaced")
            data={k:base64.b64decode(v,validate=True) for k,v in keys["data"].items()}
            ha.standby(self.call,retired,self.s["remaining"][-1],self.owner,self.base+"-stream",
                       source("b" if self.starter else "c"),self.system,True,v3=True,prepared=(self.record,data))
            self.save(phase="finish")
            return
        for suffix,node in zip(("b","c"),self.s["remaining"]):
            if (suffix=="c" or self.starter) and self.s.get("external") and self.s["phase"]=="replicate":
                break
            source = (f"host={self.base}.{self.record['namespace']}.svc.cluster.local hostaddr={address} port=5432 "
                      f"user=sbi_stream application_name=sbi_{suffix} sslmode=verify-full sslrootcert=/replica/ca passfile=/tmp/pass")
            ha.standby(self.call,self.next+"-"+suffix,node,self.owner,self.base+"-stream",source,self.system,
                       self.user=="supabase_admin",starter=self.starter,v3=self.v3,
                       warm=(self.record,self.s["leader"],self.future) if self.warm else None)
        if self.starter and not (self.s.get("external") and self.s["phase"]=="replicate"):
            primary = lambda q:self.sql(self.next,q)
            ha.wait(lambda: ha.verify_receivers(self.call,primary,self.next,self.s["remaining"],False,warm=self.future))
            primary("ALTER SYSTEM SET synchronous_standby_names = '"+ha.SYNC+"'")
            primary("SELECT pg_reload_conf()")
            ha.wait(lambda: primary("SHOW synchronous_standby_names")==ha.SYNC)
        self.save(phase="route" if self.s["phase"]=="replicate" else "finish")

    def replayed(self, suffix, floor):
        # K3s can mark a node Ready before the API-to-kubelet exec tunnel reconnects.
        try:
            ref = self.future if self.warm else self.next+"-"+suffix
            if self.prepared:
                ref = self.s["nextReceivers"][("b","c").index(suffix)]
            return self.sql(ref,
                "SELECT pg_is_in_recovery() AND pg_last_wal_replay_lsn()>='"+floor+"'")=="t"
        except (ValueError, RuntimeError, TimeoutError):
            return False

    def route(self):
        if getattr(self,"origin",None):
            self.call("rollout","status","deployment/"+self.next,"--timeout=180s")
        primary = lambda q:self.sql(self.next,q)
        strict = self.prepared and self.starter
        require(not strict or self.s["phase"]=="finish", "starter standby must be rebuilt before routing")
        solo = self.starter and not strict and self.s.get("external") and self.s["phase"]=="route"
        if self.prepared:
            require(primary("""SELECT system_identifier FROM pg_control_system()
                WHERE NOT pg_is_in_recovery() AND current_setting('fsync')='on'
                AND current_setting('full_page_writes')='on'
                AND current_setting('synchronous_commit') IN ('on','remote_apply')
                AND current_setting('synchronous_standby_names')='ANY 1 (sbi_b, sbi_c)'""")==self.system,
                "unsafe elected writer or synchronous configuration")
        else:
            require(primary("SELECT system_identifier FROM pg_control_system() WHERE NOT pg_is_in_recovery()")==self.system
                    and primary("SHOW synchronous_standby_names")==("" if solo else ha.SYNC),"new primary mismatch")
        if not self.prepared and (self.starter or self.v3):
            require(primary("""SELECT current_setting('fsync')='on' AND current_setting('full_page_writes')='on'
                AND current_setting('synchronous_commit') IN ('on','remote_apply')""")=="t",
                    "unsafe writer durability")
        degraded = (self.s.get("external") or self.prepared) and self.s["phase"]=="route"
        followers = self.s["remaining"][:1] if degraded else self.s["remaining"]
        if solo:
            followers = []
        else:
            self.wait(lambda: ha.verify_receivers(self.call,primary,self.next,followers,True,
                       warm=self.future if self.warm else None,receivers=self.s.get("nextReceivers")))
        floor = primary("SELECT pg_current_wal_flush_lsn()")
        db_promote._lsn(floor)
        for suffix in ("b","c")[:len(followers)]:
            self.wait(lambda:self.replayed(suffix, floor))
        if self.prepared and (degraded or strict):
            winner = self.owned("deployment/"+self.next)
            require(winner["metadata"]["uid"]==self.s["armed"]["uids"][self.next] and
                    winner["spec"]["template"]["spec"]["nodeName"]==self.s["leader"]["name"],
                    "promoted writer replaced")
            if strict:
                # Rebuilding and waiting for WAL can outlive a witness lease.
                # Revalidate after the wait, before making the writer reachable.
                self.guard()
            if self.record.get("realtimePair"):
                import realtime_election
                realtime_election.authorize(self)
            else:
                self.open_hba(self.next,active=True)
        svc = self.owned("service/"+self.base)
        labels = {"sbi-writer":self.next}
        if svc["spec"]["selector"]!=labels:
            require(svc["spec"]["selector"]==self.s["selector"],"unexpected writer selector")
            patch = [dict(op="test",path="/metadata/resourceVersion",value=svc["metadata"]["resourceVersion"]),
                     dict(op="replace",path="/spec/selector",value=labels)]
            self.call("patch","service/"+self.base,"--type=json","-p",json.dumps(patch))
        def routed():
            if self.prepared:
                with ThreadPoolExecutor(3) as pool:
                    query=pool.submit(self.get,"endpoints/"+self.base)
                    listing=pool.submit(self.call,"get","pods","-l","sbi-writer="+self.next,"-o","json")
                    service=self.owned("service/"+self.base)
                    pods=json.loads(listing.result())["items"]
                    endpoints=query.result()
            else:
                service = self.owned("service/"+self.base)
                pods = json.loads(self.call("get","pods","-l","sbi-writer="+self.next,"-o","json"))["items"]
                endpoints = self.get("endpoints/"+self.base)
            require(service["metadata"]["uid"]==self.s["serviceUID"] and service["spec"]["selector"]==labels,
                    "service binding changed")
            if len(pods)!=1 or not compute.nodes.topology._ready(pods[0]):
                return False
            require(pods[0]["spec"]["nodeName"]==self.s["leader"]["name"],"new primary moved")
            ready = [a["targetRef"]["uid"] for subset in endpoints.get("subsets",[]) for a in subset.get("addresses",[])]
            return ready==[pods[0]["metadata"]["uid"]]
        self.wait(routed)
        if self.v3 and (self.s["phase"]=="route" or strict):
            import v3_apps
            peers=v3_apps.reconnect(self)
            if self.record.get("realtimePair"):
                require(peers and peers["phase"]=="paired","Realtime election incomplete")
                self.record["realtimePair"]=peers
        def route_app(role):
            ref = self.record["name"]+"-"+role
            obj = self.owned("service/"+ref)
            if obj["spec"]["selector"]!=labels:
                require(obj["spec"]["selector"]==self.s["selector"],"application selector changed")
                patch = [dict(op="test",path="/metadata/resourceVersion",value=obj["metadata"]["resourceVersion"]),
                         dict(op="replace",path="/spec/selector",value=labels)]
                self.call("patch","service/"+ref,"--type=json","-p",json.dumps(patch))
            def restored():
                endpoints = self.get("endpoints/"+ref)
                targets = [a["targetRef"]["uid"] for subset in endpoints.get("subsets",[]) for a in subset.get("addresses",[])]
                pg_targets = [a["targetRef"]["uid"] for subset in self.get("endpoints/"+self.base).get("subsets",[])
                              for a in subset.get("addresses",[])]
                return len(targets)==1 and targets==pg_targets
            ha.wait(restored)
        roles = getattr(self,"roles",[])
        if self.warm and len(roles)>1:
            with ThreadPoolExecutor(max_workers=3) as pool:
                list(pool.map(route_app,roles))
        else:
            for role in roles:
                route_app(role)
        if degraded:
            self.save(phase="returning")
            return
        if self.prepared:
            self.s["receiverNames"]=self.s["nextReceivers"]
        self.save(phase="watch",external=False,retiring=False,suspected=False,generation=self.s["generation"]+1,primary=self.next,selector=labels,
                  anchor=self.s["leader"],followers=self.s["remaining"],path=self.s["newPath"],
                  uid=self.owned("deployment/"+self.next)["metadata"]["uid"],armed=None,failures=0)

    def returning(self):
        if self.offline:
            return
        if self.prepared and not self.s.get("external"):
            fence=self.owned("pod/"+getattr(self,"term",self.next)+"-fence")
            require(fence["metadata"]["uid"]==self.s["fenceUID"] and fence["status"]["phase"]=="Succeeded",
                    "old host retirement lost")
        else:
            require(self.transport and core_fence.retire(self.transport,self.record,self.s)==self.s["fenceUID"],
                    "old host retirement lost")
        self.stop(self.old,self.s["uid"])
        self.replicate()

    def tick(self):
        self.guard()
        actions = dict(watch=self.observe,fence=self.fence,elect=self.elect,promote=self.promote,
                       rebuild=self.writer,replicate=self.replicate,route=self.route,returning=self.returning,finish=self.route)
        actions[self.s["phase"]]()
        return self.s["phase"]


def available_api(clients, cluster):
    """Select once per tick. Never replay an uncertain mutation on another API."""
    for client in clients:
        try:
            if client("get","--raw=/readyz","--request-timeout=4s").strip()!=b"ok":
                continue
            uid = json.loads(client("get","namespace/kube-system","-o","json","--request-timeout=4s"))["metadata"]["uid"]
        except (ValueError,RuntimeError,KeyError,TypeError,OSError):
            continue
        require(uid==cluster, "fallback API belongs to another cluster")
        return client
    raise ValueError("no healthy Kubernetes endpoint")


def main():
    parser = argparse.ArgumentParser(description=__doc__,allow_abbrev=False)
    parser.add_argument("--host-state",required=True,type=Path)
    parser.add_argument("--kubeconfig",required=True)
    parser.add_argument("--authorize-cluster",required=True)
    parser.add_argument("--management",type=Path)
    parser.add_argument("--fallback-kubeconfig",action="append",default=[])
    args = parser.parse_args()
    transport = core_fence.management(args.management) if args.management else None
    with checkpoint.locked(args.host_state) as journal:
        def endpoints(record):
            return [compute.release.kubectl(path,record["namespace"])
                    for path in [args.kubeconfig,*args.fallback_kubeconfig]]
        watch(journal,args.authorize_cluster,endpoints,transport)


def starter_delay(previous,phase,failures):
    # Only advance immediately on durable progress. In particular, a missing
    # old host or an error must not cause an API retry loop.
    if phase != previous and phase not in ("watch","returning"):
        return 0
    if phase=="watch" and failures:
        return 1
    return 5


def poll_interval(controller, previous, phase):
    # Reduce detection latency only for an armed installation with an independent fence.
    # Back off as before on errors and while reconciling a returning host.
    if phase=="watch" and (controller.warm or
            (controller.v3 and controller.transport and (controller.s.get("armed") or {}).get("container"))):
        return 1
    return starter_delay(previous,phase,controller.s.get("failures",0))


def watch(journal,cluster,endpoints,transport,stopped=lambda:False,pause=time.sleep):
    while not stopped():
        record = journal.read()
        require(record and record["cluster"]==cluster,"wrong authorized cluster")
        try:
            clients = endpoints(record)
            call = available_api(clients,record["cluster"]) if len(clients)>1 else clients[0]
            controller = Controller(call,record,journal,transport)
            previous = controller.s["phase"]
            phase = controller.tick()
            print(phase,flush=True)
            if controller.starter or controller.v3:
                pause(poll_interval(controller,previous,phase))
                continue
        except (RuntimeError,ValueError,KeyError,IndexError,TypeError,OSError,AttributeError) as err:
            phase = record["database"].get("failover",{}).get("phase","startup")
            reason = str(err) if isinstance(err,ValueError) and not isinstance(err,json.JSONDecodeError) else type(err).__name__
            print("blocked",phase,reason,flush=True)
        pause(5)


if __name__=="__main__":
    main()
