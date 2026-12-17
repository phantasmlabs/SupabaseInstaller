import json
from unittest import TestCase, mock

import v3_metrics as m
import v3_pool


class Monitoring(TestCase):
    def test_private_credentials_and_idempotent_role(self):
        pod = dict(volumes=[], containers=[])
        data = {"stats.password":b"pool-secret", "ca.crt":b"public", "roles.sql":b"SELECT 1;",
                "server.key":b"private"}
        m.attach(pod,"shop","lab",data)
        original = data.copy()
        another = dict(volumes=[],containers=[])
        m.attach(another,"shop","lab",data)
        self.assertEqual(original,data)
        self.assertEqual(another,pod)
        self.assertEqual(data["roles.sql"].count(b"CREATE ROLE v3_monitor"),1)
        self.assertIn(b"GRANT pg_read_all_stats",data["roles.sql"])
        self.assertEqual({item["key"] for item in pod["volumes"][0]["secret"]["items"]},
                         {"ca.crt","stats.password","monitor.password"})
        self.assertNotIn("pool-secret",json.dumps(pod))
        self.assertNotIn(data["monitor.password"].decode(),json.dumps(pod))
        self.assertIn(dict(name="BACKENDS",value=str(v3_pool.MAX_BACKENDS)),pod["containers"][0]["env"])

    def test_refuse_missing_pool(self):
        with self.assertRaisesRegex(ValueError,"pool stats"):
            m.attach({},"shop","lab",{})

    def test_private_prometheus(self):
        call, create = mock.Mock(), mock.Mock()
        m.install(call,"shop","lab","owner",create,"node-b",[])
        config,svc,dep=create.call_args_list
        self.assertIn('shop-pg.lab.svc.cluster.local:9187',config.kwargs['data']['prometheus.yml'])
        self.assertEqual(svc.kwargs['spec']['type'],'ClusterIP')
        self.assertEqual(svc.kwargs['spec']['selector'],dep.kwargs['spec']['selector']['matchLabels'])
        spec=dep.kwargs['spec']['template']['spec']
        self.assertEqual(spec['nodeName'],'node-b')
        self.assertFalse(spec['automountServiceAccountToken'])
        self.assertEqual(spec['containers'][0]['image'],m.PROMETHEUS)
        call.assert_called_once_with('rollout','status','deployment/shop-db-prom','--timeout=180s')

    def test_install_requires_fresh_samples_from_both_sources(self):
        rows = [dict(metric={"__name__":"sbi_pg_up"},values=[[123,"1"]])]
        call = mock.Mock(side_effect=lambda *a,**kw:json.dumps(dict(status="success",data=dict(result=rows))))
        with self.assertRaisesRegex(ValueError,"missing fresh"):
            m.wait_ready(call,"shop",1)
        rows.append(dict(metric={"__name__":"sbi_pool_up"},values=[[123,"1"]]))
        m.wait_ready(call,"shop",1)
        self.assertIn("%5B10s%5D",call.call_args.args[-1])
