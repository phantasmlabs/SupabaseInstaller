"""Exercise worker admission without connecting to a host or a cloud account."""
import json
import os
from pathlib import Path
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import cluster_join as join

TOKEN = b'K10'+b'a'*64+b'::abcdef.1234567890abcdef\n'
TARGET = dict(host='10.1.0.2', port=22, user='root', fingerprint='SHA256:'+'A'*43)


def node(name, ip, control=False):
    labels = {'kubernetes.io/os':'linux', 'kubernetes.io/hostname':name}
    if control:
        labels['node-role.kubernetes.io/control-plane']='true'
    return dict(metadata=dict(uid=name+'-uid',name=name,labels=labels,resourceVersion='42'),
                spec=dict(taints=[]), status=dict(conditions=[dict(type='Ready',status='True')],
                addresses=[dict(type='InternalIP',address=ip)]))


class JoinTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.args = SimpleNamespace(server='10.1.0.1', cluster='cluster', project='shop', namespace='sbi-shop',
            namespace_uid='ns-uid', state=Path(temp.name), runtime=Path(temp.name), digest='c'*64,
            kubeconfig='/private/kube', bundle=Path(temp.name))
        self.nodes = [node('server', self.args.server, True)]
        self.worker = node('worker', TARGET['host'])
        self.worker['spec']['taints']=[dict(key=join.GUARD,value='a'*32,effect='NoSchedule')]
        self.patches = []
        for obj, attr, value in [(join.release,'kubectl',self.kube),(join.secrets,'token_hex','a'*32),
                                  (join,'prepare_worker',SimpleNamespace(digest='d'*64,measurement={},catalog=None)),
                                  (join.ssh,'check_space',{}),(join.ssh,'stage','b'*64)]:
            mock = patch.object(obj,attr,return_value=value)
            mock.start()
            self.addCleanup(mock.stop)
        connection = patch.object(join.ssh,'connect')
        self.remote = connection.start().return_value.__enter__.return_value
        self.addCleanup(connection.stop)
        self.remote.side_effect = self.ssh

    def ssh(self, script, **options):
        subprocess.run(['bash','-n'],input=script,text=True,check=True)
        if 'hostname |' in script and 'join-agent' not in script:
            self.assertNotIn('20971520', script)
            return 'worker'
        if 'ip -j -4 route get' in script:
            return json.dumps([dict(prefsrc=TARGET['host'])])
        if 'join-agent' in script:
            self.assertNotIn(TOKEN.decode().strip(), script)
            self.assertEqual(options['data'],TOKEN)
            self.assertIn('--join-guard '+'a'*32,script)
            self.assertIn('--digest '+'d'*64+' --cleanup-worker --parent-digest '+'c'*64,script)
            self.assertNotIn('join-server',script)
            self.nodes.append(self.worker)

    def kube(self, action, resource, *args):
        if action == 'patch':
            self.assertEqual(resource,'node/worker')
            operations=json.loads(args[-1])
            self.patches.append(operations)
            self.assertEqual([op['value'] for op in operations[:3]],
                             ['worker-uid','42',self.worker['spec']['taints']])
            self.worker['spec']['taints']=[operations[-1]['value']] if operations[-1]['op']=='replace' else []
            self.worker['metadata']['labels'][join.ROLE]=operations[4]['value']
            self.worker['metadata']['labels'][join.PROJECT]=operations[3]['value']
            return b''
        self.assertEqual(action,'get')
        if resource == 'nodes':
            return json.dumps(dict(items=self.nodes))
        uid={'namespace/kube-system':'cluster','namespace/sbi-shop':'ns-uid','deployment/shop-pg':'db-uid'}[resource]
        return json.dumps(dict(metadata=dict(uid=uid,namespace='sbi-shop', annotations={join.OWNER:'e'*32})))

    def test_network_pinpoints_destination_without_echoing_remote_errors(self):
        self.args.other_voters = ["10.1.0.3"]
        for ip,port in (("10.1.0.1",6443),("10.1.0.1",2379),("10.1.0.3",2380)):
            for reply in ("124","secret"):
                def run(script):
                    if f"/dev/tcp/{ip}/{port}" in script:
                        return reply
                    return self.ssh(script)
                with self.assertRaises(join.ssh.CheckFailure) as error:
                    join._check_network(run,self.args,dict(TARGET,role="mixed"))
                self.assertIn(f"from 10.1.0.2 to {ip} TCP {port}",str(error.exception))
                self.assertEqual("timed out" in str(error.exception),reply=="124")
                self.assertNotIn("secret",str(error.exception))
        with self.assertRaisesRegex(join.ssh.CheckFailure,"instead of"):
            join._check_network(lambda cmd:'[{"prefsrc":"10.1.0.4"}]',self.args,TARGET)
        with self.assertRaisesRegex(join.ssh.CheckFailure,"private route"):
            join._check_network(lambda cmd:'[]',self.args,TARGET)

    def test_private_hostname_and_binding(self):
        for host in ('1.1.1.1',self.args.server,'127.0.0.1','100.100.100.200'):
            with self.assertRaises(ValueError):
                join.preview(self.args,dict(TARGET,host=host),'key')
        self.remote.assert_not_called()
        for field in ('cluster','namespace_uid','operation'):
            with patch.object(self.args,field,'other',create=True), self.assertRaises(ValueError):
                join.status(self.args)
        self.nodes.append(self.worker)
        with self.assertRaises(ValueError):
            join.preview(self.args,dict(TARGET,host='10.1.0.3'),'key')

    def test_starter_admission_isolates_reserved_members(self):
        self.nodes.append(self.worker)
        labels = self.worker['metadata']['labels']
        labels['node-role.kubernetes.io/etcd'] = 'true'
        for role in join.SERVERS:
            labels.pop(join.PROJECT,None)
            labels.pop(join.ROLE,None)
            self.worker['spec']['taints']=[dict(key=join.GUARD,value='a'*32,effect='NoSchedule')]
            join._admit(self.kube,'worker',TARGET['host'],'a'*32,'e'*32,role)
            row = next(n for n in join.status(self.args) if n['name']=='worker')
            self.assertEqual(row['role'],role)
            self.assertFalse(row['drainable'] or row['removable'])
            self.assertEqual(row['schedulable'],role=='mixed')
            if role!='mixed':
                self.assertEqual(self.worker['spec']['taints'],[dict(key=join.ROLE,value=role,effect='NoSchedule')])

    def test_server_credentials_stay_in_guard(self):
        self.args.guard_socket='/run/guard.sock'
        target=dict(TARGET, role='mixed')
        with patch.object(join,'_check'), patch.object(join,'_guard',return_value={'name':'mixed'}) as guard, \
             patch.object(join,'_server_token') as secret:
            join.join(self.args,target,'key','mixed')
            self.assertEqual(guard.call_args.args[1],'starterJoin')
            self.assertEqual(guard.call_args.kwargs['target'],target)
            secret.assert_not_called()
        self.remote.assert_not_called()

    def test_starter_rejects_untrusted_host_before_contact(self):
        target = dict(TARGET,role='witness')
        req = dict(action='starterPreview',target=target,key='key',digest=self.args.digest)
        for bad in ({'role':'worker'},{'host':'10.1.0.3'},{'port':2022},{'user':'ubuntu'},{'fingerprint':'other'}):
            with patch.object(join,'starter_config',return_value=dict(hosts=[dict(target,**bad)],digest=self.args.digest)), \
                 self.assertRaisesRegex(join.ssh.CheckFailure,'not authorized'):
                join.starter_request(self.args,req,[])
        self.remote.assert_not_called()

    def test_root_guard_uses_server_token_only_for_trusted_server(self):
        target = dict(TARGET,role="witness")
        secret = b"server-test-token"
        self.args.operation='e'*32
        self.args.state=join.STARTER_STATE
        def run(script,**opts):
            if 'join-server' not in script:
                return self.ssh(script,**opts)
            self.assertIn('join-server --starter --witness',script)
            self.assertNotIn(secret.decode(),script)
            self.assertEqual(opts['data'],secret)
            self.worker['metadata']['labels']['node-role.kubernetes.io/etcd']='true'
            self.nodes.append(self.worker)
        self.remote.side_effect=run
        with patch.object(join,'_server_token',return_value=secret) as read, \
             patch.object(join,'starter_hosts',return_value=[]):
            with self.assertRaises(join.ssh.Rejected):
                join.join(self.args,target,'key','worker')
            read.assert_not_called()
        with tempfile.TemporaryDirectory() as tmp, patch.object(join,'STARTER_STATE',Path(tmp)), \
             patch.object(join,'_server_token',return_value=secret), \
             patch.object(join,'starter_hosts',return_value=[target]):
            self.args.state=Path(tmp)
            result=join.join(self.args,target,'key','worker')
            self.assertEqual(result['uid'],'worker-uid')
            self.assertEqual(self.worker['spec']['taints'][0]['value'],'witness')

    def test_quorum_order(self):
        members = [dict(control=True,ready=True)]
        join._topology(members,dict(role='witness'))
        join._topology(members,dict(role='mixed'))
        for data in ('mixed','standby'):
            pair = members+[dict(control=True,role=data,ready=True)]
            join._topology(pair,dict(role='witness'))
            with self.assertRaises(join.ssh.CheckFailure):
                join._topology(pair,dict(role='mixed'))
        members.append(dict(control=True,role='witness',ready=False))
        with self.assertRaises(join.ssh.CheckFailure):
            join._topology(members,dict(role='standby'))
        members[-1]['ready']=True
        join._topology(members,dict(role='standby'))
        with self.assertRaises(join.ssh.CheckFailure):
            join._topology(members,dict(role='witness'))

    def test_guard_preview_binds_dynamic_trust_and_never_persists_credentials(self):
        args = self.args
        args.operation='e'*32
        state = args.state.resolve()
        policy=state/'policy'
        policy.write_text(json.dumps(dict(cluster=args.cluster,operation=args.operation,
            bundle=str(state),digest=args.digest,hosts=[],autoCIDRs=["10.1.0.0/24"])))
        policy.chmod(0o600)
        db=state/'db/etcd/member/snap/db'
        db.parent.mkdir(parents=True)
        db.touch()
        target=dict(TARGET,role='standby')
        nodes=join.status(args)
        req=dict(action='starterPreview',target=target,key='test-private-key',digest=args.digest)
        apply=dict(req,action='starterJoin',hostname='worker')
        stat=Path.stat
        def owned(path, **opts):
            value=stat(path,**opts)
            if path==state or path.parent==state:
                fields=list(value)
                fields[4]=0
                return os.stat_result(fields)
            return value
        def run(script,**opts):
            if "join-server" not in script:
                return self.ssh(script,**opts)
            self.assertEqual(join.starter_hosts(args),[target])
            self.worker["metadata"]["labels"]["node-role.kubernetes.io/etcd"]='true'
            self.worker["metadata"]["labels"]["node-role.kubernetes.io/control-plane"]='true'
            self.nodes.append(self.worker)
        self.remote.side_effect=run
        with patch.object(join,"STARTER_STATE",state),patch.object(join,"TRUST",policy), \
             patch.object(join,"SERVER_TOKEN",state/"token"),patch.object(Path,"stat",owned), \
             patch.object(join,"_server_token",return_value=b'test-token') as token:
            for bad in (dict(host='10.1.1.1'),dict(user='admin'),dict(role='worker'),dict(host=args.server)):
                with self.assertRaises(ValueError):
                    join.starter_request(args,dict(req,target=dict(target,**bad)),nodes)
            with self.assertRaisesRegex(join.ssh.CheckFailure,"data server"):
                join.starter_request(args,dict(req,target=dict(target,role="witness")),nodes)
            self.remote.assert_not_called()
            future = dict(req,target=dict(target,role="witness"),futureWitness=True)
            self.assertEqual(join.starter_request(args,future,nodes)["hostname"],'worker')
            self.assertFalse((state/'preview.json').exists())
            with self.assertRaises(ValueError):
                join.starter_request(args,dict(future,action="starterJoin",hostname="worker"),nodes)
            mixed = dict(target,role="mixed")
            join.starter_request(args,dict(req,target=mixed),nodes)
            with patch("project_balance.preflight",side_effect=ValueError("placement blocked")), \
                 patch.object(join,"join") as admit, self.assertRaisesRegex(ValueError,"placement blocked"):
                join.starter_request(args,dict(apply,target=mixed),nodes)
            admit.assert_not_called()
            self.assertFalse((state/'hosts.json').exists())
            self.assertEqual(join.starter_request(args,req,nodes)["hostname"],'worker')
            self.assertFalse((state/'hosts.json').exists())
            self.assertNotIn(req["key"],(state/'preview.json').read_text())
            for bad in (dict(hostname="other"),dict(target=dict(target,role="mixed")),
                        dict(target=dict(target,fingerprint='SHA256:'+'B'*43))):
                with self.assertRaises(ValueError):
                    join.starter_request(args,dict(apply,**bad),nodes)
            token.assert_not_called()
            self.assertEqual(join.starter_request(args,apply,nodes)["uid"],"worker-uid")
            token.assert_called_once()
            self.assertFalse((state/'preview.json').exists())
            self.assertNotIn(req["key"],(state/'hosts.json').read_text())
            self.assertEqual(join.starter_hosts(args),[target])
            with patch.object(args,"namespace_uid","recreated"), self.assertRaises(ValueError):
                join.starter_hosts(args)

    def test_bootstrap_token_rejects_permanent_credentials(self):
        with patch.object(join.subprocess,'run',return_value=SimpleNamespace(returncode=0,stdout=TOKEN)) as cli:
            self.assertEqual(join._token(self.args),TOKEN)
            self.assertEqual(cli.call_args.args[0],['k3s','token','create','--ttl','15m','--kubeconfig','/private/kube'])
            for value in (TOKEN.replace(b'::',b'::server:'),TOKEN.replace(b'::',b'::node:'),b'abc',TOKEN+TOKEN):
                cli.return_value.stdout=value
                with self.assertRaises(join.ssh.Rejected):
                    join._token(self.args)

    def test_join(self):
        with patch.object(join,'_token',return_value=TOKEN):
            self.assertEqual(join.join(self.args,TARGET,'key','worker'),
                             dict(name='worker',uid='worker-uid',ip=TARGET['host']))
        self.assertEqual(len(self.patches),1)
        self.assertEqual(self.patches[0][-1],dict(op='remove',path='/spec/taints/0'))

    def test_no_admission_if_host_changed_or_guard_missing(self):
        with patch.object(join,'_token',return_value=TOKEN) as issue:
            with self.assertRaises(ValueError):
                join.join(self.args,TARGET,'key','changed')
            issue.assert_not_called()
            self.worker['spec']['taints']=[]
            with self.assertRaisesRegex(ValueError,'guard'):
                join.join(self.args,TARGET,'key','worker')
        self.assertFalse(self.patches)

    def test_waits_for_cloud_taints_without_removing_them(self):
        self.nodes.append(self.worker)
        self.worker['spec']['taints'].append(dict(key='node.cloudprovider.kubernetes.io/uninitialized',effect='NoSchedule'))
        with patch.object(join.time,'sleep',side_effect=lambda _: self.worker['spec']['taints'].pop()):
            join._admit(self.kube,'worker',TARGET['host'],'a'*32,'e'*32)
        self.assertEqual(len(self.patches[0][2]['value']),1)

    def test_refuses_control_plane_or_wrong_ip(self):
        self.nodes.append(self.worker)
        for ip in ('10.1.0.3','10.1.0.2'):
            if ip == TARGET['host']:
                self.worker['metadata']['labels']['node-role.kubernetes.io/control-plane']='true'
            with self.assertRaises(ValueError):
                join._admit(self.kube,'worker',ip,'a'*32,'e'*32)
        self.assertFalse(self.patches)

class ForgetReleased(unittest.TestCase):
    def setUp(self):
        self.worker=node("gone","10.1.0.2")
        self.worker["metadata"]["labels"][join.PROJECT]="owned"
        self.worker["status"]["conditions"][0]["status"]="Unknown"
        self.req=dict(action="forgetReleased",host="10.1.0.2",node="gone",uid="gone-uid")
        self.args=SimpleNamespace(operation="owned",server="10.1.0.1")
        self.data={"nodes":[self.worker]}
        self.deleted=False

    def kube(self,verb,kind,*args,body=None):
        if verb=="get":
            return json.dumps(dict(items=self.data.get(kind,[])))
        self.assertEqual((verb,kind,args[0]),("delete","--raw","/api/v1/nodes/gone"))
        self.assertEqual(json.loads(body)["preconditions"],dict(uid="gone-uid",resourceVersion="42"))
        self.deleted=True
        self.data["nodes"]=[]

    def test_pinned_orphan(self):
        self.assertTrue(join.forget_released(self.kube,self.args,self.req))
        self.assertTrue(self.deleted)

    def test_protected_or_replaced(self):
        for hazard in ("online","control","owner","uid","pods","disk","placement"):
            self.setUp()
            if hazard=="online":self.worker["status"]["conditions"][0]["status"]="True"
            if hazard=="control":self.worker["metadata"]["labels"]["node-role.kubernetes.io/control-plane"]="true"
            if hazard=="owner":self.args.operation="other"
            if hazard=="uid":self.req["uid"]="reused"
            if hazard=="pods":self.data["pods"]=[{}]
            if hazard=="disk":self.worker["status"]["volumesInUse"]=["disk"]
            if hazard=="placement":self.data["deployments"]=[dict(metadata={},spec=dict(template=dict(spec=dict(nodeName="gone"))))]
            with self.assertRaises(ValueError,msg=hazard):
                join.forget_released(self.kube,self.args,self.req)
            self.assertFalse(self.deleted)
