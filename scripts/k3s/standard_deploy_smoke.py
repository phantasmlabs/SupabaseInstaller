"""Exercise the Manager HA workflow against three isolated Docker K3s nodes."""
import contextlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile
from types import SimpleNamespace
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
import cluster_join
import core_pg
import p8_control as lab
import project_balance
import project_ha
import project_node_guard
import project_starter
import standard_binding
import standard_entry_smoke
import standard_gateway
import v3
import v3_evolve
import v3_smoke


def install_single(call, args, db, state):
    import functools
    import standard_install
    opts = SimpleNamespace(project=args.name, namespace=args.namespace, s3_files=args.s3_files,
                           project_origin=args.project_origin)
    # The isolated lab disables CoreDNS. Retain the existing lab host aliases.
    with patch.object(v3, 'install', functools.partial(v3.install, lab_aliases=True)):
        record = standard_install.install_project(call, opts, db, state)
        assert record == standard_install.install_project(call, opts, db, state)
        print('first-host install and idempotent replay verified',flush=True)


def drill(call, args, journal, launch, *, manager=None):
    record = journal.read()
    cfg = SimpleNamespace(cluster=args.authorize_cluster, project="shop", namespace="lab",
                          namespace_uid=record["identity"]["namespaceUID"], operation=record["operation"],
                          server=record["identity"]["db"]["ip"], kubeconfig="lab")
    hosts = []
    stages = []
    def sql(query, node="shop-pg"):
        return core_pg.sql(call, node, "supabase_admin", query)
    sql("CREATE TABLE starter_orders(id int PRIMARY KEY); INSERT INTO starter_orders SELECT generate_series(1,100); GRANT SELECT ON starter_orders TO anon; NOTIFY pgrst,'reload schema'")

    def guard(action, **fields):
        return project_node_guard.handle(cfg, dict(action=action, **fields))

    def status():
        return guard('starterStatus')

    def systemctl(cmd, **kw):
        if cmd[1] == 'enable':
            live = v3_evolve.active(journal)
            def arm():
                try:
                    v3.reconcile(call, live)
                except (ValueError, RuntimeError):
                    return False
                return live.read()["database"]["failover"].get("armed")
            lab.wait(arm, 120)
        return SimpleNamespace(returncode=0)

    def join(role):
        launch(role)
        node, = [n for n in cluster_join.status(cfg) if n['role'] == role]
        hosts.append(dict(host=node['ip'], role=role))
        if role == 'mixed':
            project_balance.apply(cfg, node)
        return node

    def evolve(uid):
        role, = [n['role'] for n in cluster_join.status(cfg) if n['uid']==uid]
        assert guard('starterStart', uid=uid)
        state = v3_evolve.active(journal).read()['database']['failover']
        assert bool(state.get('armed')) == (role == 'witness')
        assert sql("SHOW synchronous_commit") in ("on", "remote_apply")
        expected = 101 + int(role == 'witness')
        sql("INSERT INTO starter_orders VALUES (%d)" % expected)
        peer, = state['receiverNames']
        lab.wait(lambda: sql("SELECT count(*) FROM starter_orders WHERE pg_is_in_recovery()",peer) == str(expected))
        print(role, 'synchronous records', expected, flush=True)
        return True

    def admitted(role):
        node = join(role)
        evolve(node['uid'])
        return node

    def entry(uid):
        standard_entry_smoke.exercise(call, args, journal, 'cache', deployer=lambda: guard('entryDeploy',uid=uid))
        return True

    def progress(stage, message):
        stages.append(stage)
        print(stage, message, flush=True)

    with contextlib.ExitStack() as stack:
        root = Path(stack.enter_context(tempfile.TemporaryDirectory()))
        db = root/'db/etcd/member/snap/db'
        db.parent.mkdir(parents=True)
        db.touch()
        subprocess.run(['openssl','req','-x509','-newkey','rsa:2048','-nodes','-days','1',
                        '-subj','/CN=shop.test','-addext','subjectAltName=DNS:shop.test',
                        '-keyout',str(root/'key'),'-out',str(root/'crt')],stderr=subprocess.PIPE,check=True)
        binding = dict(name='shop',namespace='lab',operation=cfg.operation,
                       api='https://shop.test',cachePublicTable='products')
        (root/(cfg.operation+'.json')).write_text(json.dumps(binding))
        for module, name, value in [
            (standard_binding,'ENTRIES',root),
            (standard_gateway,'certificate',lambda *_: ((root/'crt').read_bytes(),(root/'key').read_bytes())),
            (project_starter,'_state',lambda _: journal.path),
            (project_starter.checkpoint,'locked',lambda *a,**kw: contextlib.nullcontext(journal)),
            (project_starter,'subprocess',SimpleNamespace(run=systemctl, DEVNULL=subprocess.DEVNULL, SubprocessError=subprocess.SubprocessError)),
            (cluster_join.release,'kubectl',lambda *a,**kw: call),
            (cluster_join,'STARTER_STATE',root), (cluster_join,'SERVER_TOKEN',root/'token'),
            (cluster_join,'starter_config',lambda _: dict(autoCIDRs=['172.16.0.0/12'],hosts=hosts))]:
            stack.enter_context(patch.object(module,name,value))
        if manager:
            manager(call, args, record, guard, join, evolve, entry)
        else:
            project_ha.deploy(['mixed','witness'],admitted,status,entry,progress)
            assert stages == ['mixed','witness','entry','complete']
        assert status()['entry']['phase'] == 'ready'


if __name__ == '__main__':
    v3_smoke.run(drill, evolving=True, starter=True, mixed_mib=4096, witness_mib=2048, version=lab.NEW, install_single=install_single)
