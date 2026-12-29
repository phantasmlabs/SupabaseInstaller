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

    def receipts(self):
        from uuid import uuid4
        session=dict(id=str(uuid4()),orders=[str(uuid4()),str(uuid4())])
        rows=[dict(id=oid,customer=session["id"],product=123,amount=223,fixture=False,
                   placed_at=f"2026-12-30T00:00:0{i}+00:00") for i,oid in enumerate(session["orders"])]
        return rows,session

    def test_reject_foreign_or_duplicated_receipts_before_write(self):
        import v3_site_smoke as site
        from unittest.mock import patch
        rows,session=self.receipts()
        for change in (dict(id=rows[0]["id"]),dict(customer="foreign"),dict(product=456),
                       dict(amount=1),dict(fixture=True),dict(placed_at="invalid")):
            with self.subTest(change=change),patch.object(site,"sql") as sql:
                with self.assertRaises(ValueError):
                    site.backfill(Mock(),[rows[0],dict(rows[1],**change)],dict(session=session))
                sql.assert_not_called()

    def test_refuse_existing_target_sales_and_repeated_backfill(self):
        import json
        import v3_site_smoke as site
        from unittest.mock import patch
        rows,session=self.receipts()
        for present in (rows,rows[1:],[],[dict(rows[0],amount=1)]):
            with self.subTest(present=present),patch.object(site,"sql",return_value=json.dumps(present)) as sql:
                with self.assertRaisesRegex(ValueError,"no longer at base"):
                    site.backfill(Mock(),rows,dict(session=session))
                sql.assert_called_once_with(sql.call_args.args[0],site.RECEIPTS)

    def test_only_one_atomic_backfill_and_verify_inventory(self):
        import json
        import v3_site_smoke as site
        from unittest.mock import patch
        rows,session=self.receipts()
        for valid in (True,False):
            audit=dict(orders=2,inventory=True)
            with patch.object(site,"sql",side_effect=[json.dumps(rows[:1]),"",json.dumps(rows),
                                                      json.dumps(dict(audit,inventory=valid))]) as sql:
                if valid:
                    site.backfill(Mock(),rows,dict(session=session,audit=audit))
                else:
                    with self.assertRaisesRegex(ValueError,"reconciliation"):
                        site.backfill(Mock(),rows,dict(session=session,audit=audit))
                self.assertEqual(sql.call_count,4)
                batch=sql.call_args_list[1].args[1]
                self.assertIn("LOCK TABLE",batch)
                self.assertIn("stock=99999",batch)
                self.assertIn("COMMIT;",batch)
                self.assertEqual(batch.count("INSERT INTO public.p5_orders"),1)
                self.assertNotIn("p5_buy",batch)
