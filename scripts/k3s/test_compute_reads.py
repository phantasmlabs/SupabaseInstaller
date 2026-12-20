import json
import unittest
from unittest.mock import Mock,patch
import compute_reads as c


class Reads(unittest.TestCase):
    def test_scope(self):
        for args in [('patch','deployment/foo'),('get','secrets','-o','json'),
                     ('get','--raw','/api/v1/secrets'),('get','pods','--all-namespaces','-o','json'),
                     ('get','deployment/../../foo','-o','json')]:
            self.assertIsNone(c.routes('project',args))
        self.assertEqual(c.routes('project',('get','pods','-l','a=b','-o','json')),
                         [('/api/v1/namespaces/project/pods?labelSelector=a%3Db','Pod')])

    def test_reuse_is_not_result_cache(self):
        cli=Mock(return_value=b'fallback')
        conn=Mock()
        resp=conn.getresponse.return_value
        resp.status=200
        def page(uid,token=''):
            return json.dumps(dict(apiVersion='v1',kind='NodeList',metadata={'continue':token},
                                   items=[dict(metadata=dict(uid=uid))])).encode()
        resp.read.side_effect=[page('old'),page('new'),page('partial','next')]
        with patch.object(c.os,'memfd_create',create=True), patch.object(c.Path,'stat') as stat, patch.object(c,'connection',return_value=conn) as open_tls:
            stat.return_value.st_ino=1
            read=c.wrap(c.LOCAL,'project',cli)
            for uid in ['old','new']:
                obj=json.loads(read('get','nodes','-o','json'))['items'][0]
                self.assertEqual((obj['kind'],obj['metadata']['uid']),('Node',uid))
            open_tls.assert_called_once()
            stat.return_value.st_ino=2
            self.assertEqual(read('get','nodes','-o','json'),b'fallback')
            self.assertEqual(open_tls.call_count,2)
            self.assertEqual(read('patch','deployment/foo',body=b'{}'),b'fallback')
            cli.assert_called_with('patch','deployment/foo',body=b'{}')

    def test_view_uses_only_its_token_and_current_namespace(self):
        conn=Mock(view_auth="Bearer fixture")
        resp=conn.getresponse.return_value
        resp.status=200
        resp.read.return_value=b'{"kind":"Deployment"}'
        cli=Mock(return_value=b'fallback')
        with patch.object(c.Path,'stat'),patch.object(c,'connection',return_value=conn) as open_tls:
            read=c.wrap(c.VIEW,'demo',cli)
            self.assertEqual(read('get','deployment/demo-rest','-o','json',timeout=5),resp.read.return_value)
            open_tls.assert_called_once_with(c.VIEW)
            conn.request.assert_called_once_with("GET","/apis/apps/v1/namespaces/demo/deployments/demo-rest",
                headers={"Accept":"application/json","Authorization":"Bearer fixture"})
            self.assertEqual(read('get','secrets','-o','json'),b'fallback')
            self.assertEqual(conn.request.call_count,1)

    def test_unexpected_context_cannot_use_in_process_credentials(self):
        cfg = dict(contexts=[dict(name="ctx",context=dict(cluster="main",user="reader"))],
                   clusters=[dict(name="main",cluster={"server":"https://not-local:6443",
                                                       "certificate-authority-data":""})],
                   users=[dict(name="reader",user={"token":"fixture"})],
                   **{"current-context":"ctx"})
        loader = Mock()
        loader.safe_load.return_value = cfg
        with patch.dict("sys.modules",yaml=loader), patch.object(c.Path,'read_bytes',return_value=b''), \
                patch.object(c.ssl,'create_default_context') as tls:
            self.assertIsNone(c.connection(c.VIEW))
            cfg['clusters'][0]['cluster']['server']='https://127.0.0.1:6443'
            cfg['users'][0]['user']['as']='other'
            self.assertIsNone(c.connection(c.VIEW))
            tls.assert_not_called()

    def test_selector_and_multi_resource_namespace(self):
        paths = c.routes('sbi-a',('get','services,endpointslices.discovery.k8s.io','-o','json'))
        self.assertEqual(paths,[('/api/v1/namespaces/sbi-a/services','Service'),
                     ('/apis/discovery.k8s.io/v1/namespaces/sbi-a/endpointslices','EndpointSlice')])
        self.assertIsNone(c.routes('sbi-a',('get','--raw',
            '/apis/metrics.k8s.io/v1beta1/namespaces/sbi-b/pods?labelSelector=a')))

    def test_owner_binding_is_live_and_only_cli_may_confirm_absence(self):
        cli = Mock(return_value=b"cli")
        conn = Mock()
        response = conn.getresponse.return_value
        response.status = 200
        def owner(name, revision):
            return json.dumps(dict(kind="ConfigMap", apiVersion="v1",
                                  metadata=dict(namespace="kube-system", name=name),
                                  data=dict(operation=revision))).encode()
        first, second = [owner("sbi-compute-owner", r) for r in ("one", "two")]
        response.read.side_effect = [first, second, b"", owner("unrelated","one"), b"{}"]
        with patch.object(c.os,"memfd_create",create=True), patch.object(c.Path,"stat"), \
                patch.object(c,"connection",return_value=conn):
            read = c.wrap(c.LOCAL, "kube-system", cli)
            self.assertEqual(read(*c.OWNER_QUERY),first)
            self.assertEqual(read(*c.OWNER_QUERY),second)
            cli.assert_not_called()
            for status in (200,200,404):
                response.status = status
                self.assertEqual(read(*c.OWNER_QUERY),b"cli")
                cli.assert_called_with(*c.OWNER_QUERY)
            conn.request.assert_called_with("GET",c.OWNER_PATH,headers={"Accept":"application/json"})
            self.assertEqual(conn.request.call_count,5)
            for config,ns in ((c.VIEW,"kube-system"),(c.LOCAL,"demo")):
                self.assertEqual(c.wrap(config,ns,cli)(*c.OWNER_QUERY), b"cli")
            read("get","configmap/other","--ignore-not-found","-o","json")
            read("create","-f","-",body=b"data")
            cli.assert_called_with("create","-f","-",body=b"data")
            self.assertEqual(conn.request.call_count,5)

    def test_old_bundle_falls_back_to_kubectl(self):
        import compute
        from types import SimpleNamespace
        args = SimpleNamespace(kubeconfig=str(c.LOCAL),action="run",project_hpa=True)
        with patch.dict("sys.modules",compute_reads=None), patch.object(compute.release,"kubectl") as cli:
            self.assertIs(compute.controller_client(args,"kube-system"),cli.return_value)
            cli.assert_called_once_with(str(c.LOCAL),"kube-system")
