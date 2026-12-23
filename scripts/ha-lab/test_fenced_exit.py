import unittest
from fenced_exit import identity,retired


class Witness(unittest.TestCase):
    def setUp(self):
        self.project='bgsgs-dr-'+'a'*16+'-source'
        self.name='node-c'
        self.obj=dict(Id='d'*64,Name='/'+self.project+'-node-c-1',
            Config=dict(Image='sbi-ecs:patroni',Labels={'com.docker.compose.project':self.project,
                                                      'com.docker.compose.service':self.name}),
            HostConfig=dict(RestartPolicy=dict(Name='no')),
            Mounts=[dict(Destination='/data',Name=self.project+'_node-c')],
            State=dict(Status='exited',ExitCode=137,Pid=0,Running=False,Paused=False,Restarting=False,Dead=False,
                       StartedAt='test'),RestartCount=0)
        self.pin=identity(self.obj,self.project,self.name)

    def test_only_verified_killed_process(self):
        retired(self.obj,self.project,self.name,self.pin)
        for key,value in [('Pid',23),('Running',True),('Paused',True),('Restarting',True),('ExitCode',0),
                          ('StartedAt','replacement'),('Status','running')]:
            with self.subTest(key=key),self.assertRaises(ValueError):
                retired(dict(self.obj,State={**self.obj['State'],key:value}),self.project,self.name,self.pin)

    def test_replacement_and_wrong_volume(self):
        for changed in [dict(Id='e'*64),dict(RestartCount=1),dict(Mounts=[]),
                        dict(HostConfig=dict(RestartPolicy=dict(Name='always')))]:
            with self.assertRaises(ValueError):
                retired({**self.obj,**changed},self.project,self.name,self.pin)

class Generation(unittest.TestCase):
    def setUp(self):
        self.sync='node-b'
        self.revision='33'
        self.promotion=False
        self.committed=False
        self.writes=[]

    def run_check(self, mode, proof=None):
        import base64, contextlib, io, json, sys
        from unittest.mock import patch
        from fenced_exit import CHECK
        def encoded(raw):
            return base64.b64encode(raw.encode()).decode()
        def row(key,value,rev='33'):
            return dict(key=encoded('/service/local-lab/'+key),value=encoded(value),mod_revision=rev,lease='20')
        rows=[row('leader','node-a',self.revision),row('members/node-a','{}'),row('initialize','123'),
              row('config',json.dumps(dict(synchronous_mode=True,synchronous_mode_strict=True))),
              row('sync',json.dumps(dict(leader='node-a',sync_standby=self.sync)))]
        if self.promotion:
            rows.append(row('failover','{}'))
        def request(req,timeout):
            if req.full_url.endswith('/patroni'):
                data=dict(database_system_identifier='123',patroni=dict(name='node-b'),role='replica',
                          state='running',sync_standby=True,replication_state='streaming',
                          xlog=dict(paused=False,received_location=1,replayed_location=1))
            elif req.full_url.endswith('/range'):
                data=dict(header=dict(cluster_id='100'),kvs=rows)
            else:
                self.assertTrue(req.full_url.endswith('/txn'))
                self.writes.append(json.loads(req.data))
                data=dict(succeeded=self.committed,responses=[dict(response_delete_range=dict(deleted='1'))])
            return io.BytesIO(json.dumps(data).encode())
        output=io.StringIO()
        with patch('urllib.request.build_opener') as op, patch.object(sys,'argv',['','node-a','node-b',mode,proof]), contextlib.redirect_stdout(output):
            op.return_value.open.side_effect=request
            exec(CHECK,{})
        return output.getvalue().strip()

    def test_replaced_leader_or_concurrent_switchover(self):
        proof=self.run_check('arm')
        self.revision='34'
        self.assertRaises(ValueError,self.run_check,'release',proof)
        self.revision='33'
        self.promotion=True
        self.assertRaises(ValueError,self.run_check,'release',proof)
        self.promotion=False
        self.sync='node-c'
        self.assertRaises(ValueError,self.run_check,'release',proof)
        self.assertEqual(self.writes,[])

    def test_atomic_refusal_no_retry(self):
        proof=self.run_check('arm')
        self.assertRaises(ValueError,self.run_check,'release',proof)
        self.assertEqual(len(self.writes),1)
        self.assertEqual(len(self.writes[0]['compare']),5)
        self.assertEqual(len(self.writes[0]['success']),1)
