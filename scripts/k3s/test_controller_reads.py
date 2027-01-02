import json
from pathlib import Path
import unittest
from unittest.mock import Mock, patch

import compute_reads as reads
import release
import starter_controller


class ControllerReads(unittest.TestCase):
    def test_gets_only_and_scoped_credentials(self):
        for args in (('replace','-f','-'), ('exec','deployment/demo-pg'),
                     ('get','secrets','-o','json'), ('get','secret/demo-s3','-o','json'),
                     ('get','secret/other-controller','-o','json'),
                     ('get','deployment/demo-pg-../bad','-o','json'),
                     ('get','namespace/other','-o','json'), ('get','--raw=/api/v1/secrets'),
                     ('get','--raw=/readyz?verbose')):
            self.assertIsNone(reads.controller_routes('lab','demo',args))
        cli = Mock()
        for config in (reads.VIEW, Path('/other')):
            self.assertIs(reads.wrap(config,'lab',cli,controller='demo'),cli)

    def test_offline_loader_still_rejects_other_servers(self):
        cfg = dict(contexts=[dict(name="ctx",context=dict(cluster="main",user="reader"))],
                   clusters=[dict(name="main",cluster={"server":"https://other:6443",
                                                       "certificate-authority-data":""})],
                   users=[dict(name="reader",user={"client-certificate-data":"","client-key-data":""})],
                   **{"current-context":"ctx"})
        with patch.dict("sys.modules",yaml=None), patch.object(reads.subprocess,'run') as run, \
                patch.object(reads.ssl,'create_default_context') as tls:
            run.return_value.stdout=json.dumps(cfg).encode()
            self.assertIsNone(reads.connection(reads.LOCAL))
            self.assertIsNone(reads.connection(reads.VIEW))
            run.assert_called_once()
            self.assertEqual(run.call_args.kwargs['stdout'],reads.subprocess.PIPE)
            self.assertEqual(run.call_args.kwargs['stderr'],reads.subprocess.DEVNULL)
            tls.assert_not_called()

    def test_member_gets_always_fresh_and_mutations_use_cli_once(self):
        binding=dict(name='demo',namespace='lab')
        conn=Mock()
        response=conn.getresponse.return_value
        response.status=200
        def payload():
            path=conn.request.call_args.args[1]
            self.assertEqual(conn.request.call_args.args[0],'GET')
            if path=='/readyz':
                return b'ok'
            name=path.split('/')[-1]
            if name=='nodes' or name.startswith('pods?'):
                kind='NodeList' if name=='nodes' else 'PodList'
                return json.dumps(dict(kind=kind,metadata={},items=[])).encode()
            return json.dumps(dict(metadata=dict(name=name,resourceVersion=str(conn.request.call_count)))).encode()
        response.read.side_effect=lambda _:payload()
        with patch.object(reads.os,'memfd_create',create=True), patch.object(reads.Path,'stat'), \
                patch.object(reads,'connection',return_value=conn) as open_tls, \
                patch.object(release.subprocess,'run') as cli:
            cli.return_value.returncode=0
            cli.return_value.stdout=b'fallback'
            call=starter_controller.Member(release.kubectl(str(reads.LOCAL),'lab'),binding,'a').call
            def get(*args):
                return json.loads(call('get',*args,'-o','json'))
            versions=[]
            for _ in range(2):
                versions.append(get('secret/demo-controller')['metadata']['resourceVersion'])
                self.assertEqual(call('get','--raw=/readyz'),b'ok')
                call('get','--raw=/apis/coordination.k8s.io/v1/namespaces/kube-node-lease/leases/a')
                get('nodes')
                get('pods','-l','sbi-standby=demo-pg-b')
                for refs in (('namespace/kube-system','namespace/lab'),
                             ('secret/demo-pg-keys','secret/demo-pg-stream','service/demo-pg','deployment/demo-pg')):
                    self.assertEqual([i['metadata']['name'] for i in get(*refs)['items']],
                                     [r.split('/')[1] for r in refs])
            self.assertNotEqual(*versions)
            cli.assert_not_called()
            open_tls.assert_called_once()
            self.assertEqual(conn.request.call_count,22)
            call('replace','-f','-',body=b'{}')
            cli.assert_called_once()
            self.assertEqual(cli.call_args.kwargs['input'],b'{}')
            response.status=403
            self.assertEqual(call('get','namespace/kube-system','namespace/lab','-o','json'),b'fallback')
            self.assertEqual(cli.call_count,2)
            conn.close.assert_called_once()


class InventoryReads(unittest.TestCase):
    def test_only_local_named_inventory_reads(self):
        cli = Mock(kube_target=(reads.LOCAL,"lab"))
        self.assertIs(reads.inventory_client(cli,"other","shop"),cli)
        for config in (reads.VIEW,Path("/other")):
            self.assertIs(reads.wrap(config,"lab",cli,inventory="shop"),cli)
        for ref in ("secrets","configmaps","secret/shop-s3","deployment/other-functions",
                    "secret/other-api","configmap/shop-fn-bad","pod/shop-pg-a/exec","namespace/other"):
            self.assertIsNone(reads.inventory_routes("lab","shop",("get",ref,"-o","json"),{}))
        for ref in ("deployment/shop-functions","deployment/shop-realtime","secret/shop-api",
                    "configmap/shop-fn-0123456789abcdef","endpoints/shop-pg","replicaset/shop-pg-xyz"):
            self.assertTrue(reads.inventory_routes("lab","shop",("get",ref,"-o","json"),{}))

    def test_reuse_transport_but_never_a_previous_result(self):
        conn = Mock()
        response = conn.getresponse.return_value
        response.status = 200
        response.read.side_effect = [b'{"rev":1}',b'{"rev":2}',b'forbidden']
        cli = Mock(kube_target=(reads.LOCAL,"lab"),return_value=b"cli")
        with patch.object(reads.os,"memfd_create",create=True), patch.object(reads.Path,"stat"), \
             patch.object(reads,"connection",return_value=conn) as connect:
            call = reads.inventory_client(cli,"lab","shop")
            args = ("get","deployment/shop-functions","-o","json")
            for rev in (1,2):
                self.assertEqual(json.loads(call(*args,timeout=6))["rev"],rev)
            connect.assert_called_once()
            cli.assert_not_called()
            response.status = 403
            self.assertEqual(call(*args,timeout=6),b"cli")
            self.assertLessEqual(cli.call_args.kwargs["timeout"],6)
            conn.close.assert_called_once()
            self.assertEqual(call("exec","deployment/shop-pg",body=b"check"),b"cli")
            self.assertEqual(conn.request.call_count,3)


class ReaderObservations(unittest.TestCase):
    def test_only_exact_reader_inventory_gets(self):
        def paths(*args):
            return reads.reader_routes("lab","shop",("get",*args,"-o","json"),{"timeout":4})
        refs=("deployment/shop-ro-1","replicaset/shop-ro-1-a","deployment/shop-ro-2","replicaset/shop-ro-2-b")
        batch=paths(*refs,"--ignore-not-found")
        self.assertEqual([p.split("/")[-1] for p,_ in batch],[ref.split("/")[1] for ref in refs])
        self.assertIn("labelSelector=",paths("pods","-l","sbi-read in (shop-ro-1,shop-ro-2)")[0][0])
        for bad in (("secret/shop-pg-keys",),("deployment/other-read",),("pods","-l","sbi-read in (other-ro-1)"),
                    ("deployment/shop-ro-1","replicaset/shop-ro-2-a","--ignore-not-found"),("pods",)):
            self.assertIsNone(paths(*bad))

    def test_same_connection_fresh_observations_and_cli_fallback(self):
        import v3
        conn=Mock()
        cli=Mock(kube_target=(reads.LOCAL,"lab"),return_value=b"cli")
        response=conn.getresponse.return_value
        response.status=200
        response.read.side_effect=[b'{"revision":1}',b'{"revision":2}',b"missing"]
        with patch.object(reads.os,"memfd_create",create=True),patch.object(reads.Path,"stat"), \
             patch.object(reads,"connection",return_value=conn) as connect:
            read=v3.reader_client(cli,"shop")
            args=("get","deployment/shop-read","-o","json")
            for rev in (1,2):
                self.assertEqual(json.loads(read(*args,timeout=4))["revision"],rev)
            connect.assert_called_once()
            cli.assert_not_called()
            response.status=404
            self.assertEqual(read(*args,timeout=4),b"cli")
            conn.close.assert_called_once()
            for command in (("patch","deployment/shop-read"),("exec","-i","deployment/shop-pg"),
                            ("get","secret/shop-pg-keys","-o","json")):
                self.assertEqual(read(*command),b"cli")
            self.assertEqual(conn.request.call_count,3)
            self.assertEqual(cli.call_count,4)

    def test_expired_read_cannot_refresh_a_route_or_restart_the_timeout(self):
        conn=Mock()
        cli=Mock()
        with patch.object(reads.os,"memfd_create",create=True),patch.object(reads.Path,"stat"), \
             patch.object(reads.time,"monotonic",side_effect=[0,1,5,5]), \
             patch.object(reads,"connection",return_value=conn):
            read=reads.wrap(reads.LOCAL,"lab",cli,reader="shop")
            with self.assertRaises(TimeoutError):
                read("get","deployment/shop-read","-o","json",timeout=4)
            cli.assert_not_called()
            conn.close.assert_called_once()
