from types import SimpleNamespace
from unittest import TestCase
from unittest.mock import Mock

from v3_site_smoke import rebuild


class DisposableSite(TestCase):
    def test_reject_reuse_before_mutations(self):
        for original,db,exists in [("fresh","sbi-v3-0123abcd-db",False),
                                   ("old","sbi-v3-0123abcd-db",True),
                                   ("old","existing",False)]:
            with self.subTest(original=original,db=db,exists=exists):
                call=Mock()
                path=Mock()
                path.exists.return_value=exists
                args=SimpleNamespace(name="shop",namespace="lab",database_node=db,authorize_cluster="fresh")
                with self.assertRaises(ValueError):
                    rebuild(call,args,db,path,original,None,None,None)
                call.assert_not_called()

    def test_unready_tenant_cannot_start_writes(self):
        from unittest.mock import patch
        import v3_site_smoke as site
        call=Mock()
        with patch.object(site.v3_apps,"wait_tenant",side_effect=ValueError("not ready")) as wait:
            with self.assertRaisesRegex(ValueError,"not ready"):
                site.probe(call,{},[])
            wait.assert_called_once_with(call,"shop",consecutive=3)
            call.assert_not_called()

    def test_failed_broadcast_never_replays_purchase(self):
        from unittest.mock import patch
        import v3_site_smoke as site
        hosts=b'{"spec":{"clusterIP":"10.43.0.15"}}'
        call=Mock(side_effect=[hosts,hosts,hosts,b'{"failed":"realtime broadcast"}'])
        with patch.object(site.v3_apps,"wait_tenant"):
            with self.assertRaisesRegex(ValueError,"realtime broadcast"):
                site.probe(call,{},[])
        self.assertEqual(sum(c.args[0]=="exec" for c in call.call_args_list),1)
