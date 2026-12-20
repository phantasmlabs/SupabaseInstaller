import json
import unittest
from types import SimpleNamespace
from unittest.mock import Mock

import core_pg
import v3_rotation as r


def studio(name):
    containers = [dict(name=c,env=[dict(name=key,valueFrom=dict(
        secretKeyRef=dict(name=name,key='admin')))]) for c,key in r.CONSUMERS['studio'].items()]
    return dict(metadata=dict(name='app-studio'),spec=dict(template=dict(spec=dict(containers=containers))))


class RotationTest(unittest.TestCase):
    def setUp(self):
        self.journal = SimpleNamespace(write=lambda data:setattr(self,'job',data))
        self.job = dict(system='1',operationId='database-'+'f'*24,status='queued')
        self.old = dict(studio='app-pg-keys',realtime='app-realtime-keys')
        self.prior = b'a'*64
        self.next = b'b'*64
        self.value = self.prior
        self.db = Mock(name='app')
        self.db.name='app'
        self.db.writer=dict(system='1')
        self.db.verifier.side_effect=lambda:core_pg.verifier(self.value,b'x'*16)
        self.db.password.side_effect=lambda ref:self.prior if ref in self.old.values() else self.next
        self.db.stage.return_value='app-admin-'+'f'*24
        self.db.inspect.return_value=(self.old,dict(studio='s',realtime='r'))
        self.db.replace.side_effect=lambda expected,pw:setattr(self,'value',pw)

    def test_committed(self):
        r.rotate(self.db,self.job,self.journal)
        self.assertEqual(self.value,self.next)
        self.assertEqual(self.job['status'],'applied')
        self.assertNotIn(self.next.decode(),json.dumps(self.job))

    def test_uncertain_rollout(self):
        self.db.switch.side_effect=[TimeoutError(),None]
        with self.assertRaises(TimeoutError):
            r.rotate(self.db,self.job,self.journal)
        self.assertEqual(self.value,self.prior)
        self.assertEqual(self.job['status'],'rolled-back')
        self.assertTrue(self.db.switch.call_args.kwargs['reverse'])

    def test_interruption_reverts_only_own_credential(self):
        self.db.switch.side_effect=KeyboardInterrupt()
        with self.assertRaises(KeyboardInterrupt):
            r.rotate(self.db,self.job,self.journal)
        self.assertEqual(self.job['status'],'pending')
        self.db.switch.side_effect=None
        self.value=b'z'*64
        with self.assertRaises(ValueError):
            r.rotate(self.db,self.job,self.journal)
        self.assertEqual(self.value,b'z'*64)
        self.value=self.next
        r.rotate(self.db,self.job,self.journal)
        self.assertEqual(self.value,self.prior)

    def test_unexpected_source(self):
        self.value=b'c'*64
        with self.assertRaises(ValueError):
            r.rotate(self.db,self.job,self.journal)
        self.db.stage.assert_not_called()
        self.db.replace.assert_not_called()

    def test_scoped(self):
        cfg=dict(project='id',application='app',namespace='ns',cluster='cluster')
        req=dict(cfg,action='readKey',name='databasePassword')
        r.validate(cfg,req)
        r.validate(cfg,dict(cfg,action='changeKeys',change=dict(key='database',revision=0,value='')))
        for ext in [dict(project='other'),dict(name='admin'),dict(secret='oops')]:
            with self.assertRaises(ValueError):
                r.validate(cfg,dict(req,**ext))

    def test_reinstall(self):
        rotated='app-admin-'+'f'*24
        desired=studio('app-pg-keys')
        r.preserve_studio_key(studio(rotated),desired)
        self.assertEqual(set(r.references(desired,'studio').values()),{rotated})
        with self.assertRaises(ValueError):
            r.preserve_studio_key(studio('foreign-keys'),desired)

    def test_plaintext_never_submitted(self):
        db=r.Database.__new__(r.Database)
        db.writer=dict(system='1234')
        db.sql=Mock()
        db.verifier=Mock(return_value=core_pg.verifier(self.next,b'y'*16))
        db.replace(self.db.verifier(),self.next)
        query=db.sql.call_args.args[0]
        self.assertNotIn(self.next.decode(),query)
        self.assertIn('ALTER ROLE supabase_admin',query)
