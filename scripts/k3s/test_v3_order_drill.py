import unittest

from v3_order_drill import reconcile, standby_result


class Orders(unittest.TestCase):
    def test_each_recovery_readback_must_finish_before_twenty_seconds(self):
        from v3_ha_smoke import require_readbacks
        require_readbacks([12.6,19.9999],2)
        for durations in ([],[12.6],[20,12.6],[12.6,20.41],[12.6,float("nan")],[0,1]):
            with self.subTest(durations=durations),self.assertRaises(ValueError):
                require_readbacks(durations,2)

    def setUp(self):
        self.sent=dict(oid="key",sub="customer",sku=17,ack=True,status="ok",readback=True)
        self.row=["key","customer",17,117]
        self.audit=dict(inventory=True,history=100000,orders=1)

    def test_no_ack_resolves_either_way_without_replay(self):
        sent=dict(self.sent,ack=False,status="timeout",readback=False)
        self.assertEqual(reconcile([sent],[self.row],self.audit),{"key"})
        self.assertEqual(reconcile([sent],[],dict(self.audit,orders=0)),set())

    def test_ack_before_readback_timeout_is_binding(self):
        sent=dict(self.sent,status="timeout",readback=False)
        with self.assertRaisesRegex(ValueError,"acknowledged"):
            reconcile([sent],[],dict(self.audit,orders=0))

    def test_ledger_and_settlement_are_exact(self):
        for rows in ([self.row]*2,[["unissued",*self.row[1:]]],[["key","other",17,117]],
                     [["key","customer",18,118]],[["key","customer",17,99]]):
            with self.subTest(rows=rows),self.assertRaises(ValueError):
                reconcile([self.sent],rows,self.audit)
        for change in (dict(orders=2),dict(history=99999),dict(inventory=False)):
            with self.assertRaises(ValueError):
                reconcile([self.sent],[self.row],dict(self.audit,**change))
        for sent in ([self.sent]*2,[dict(self.sent,ack=False)],[dict(self.sent,status="invalid")]):
            with self.assertRaises(ValueError):
                reconcile(sent,[self.row],self.audit)


class FaultResources(unittest.TestCase):
    def test_windows_and_different_pool_epochs(self):
        from v3_order_drill import metrics, fault_resources
        rows=[dict(start=1,end=1.1,status="ok"),dict(start=0,end=3,status="timeout"),
              dict(start=1,end=2,status="503")]
        w=metrics(rows,4)
        self.assertEqual((w["successRps"],w["failed"],w["timeouts"]),(.25,2,1))
        a=dict(cpu=20,disk=23,wait=85,wal=123,operations=100,ioMillis=300)
        b=dict(cpu=1000020,disk=28,wait=.25,wal=223,operations=102,ioMillis=303,lag=None,memory=9)
        r=fault_resources(a,b,{"sbi_pool_waiting":2},w)
        self.assertEqual((r["cpuSeconds"],r["vmDiskAwaitMs"],r["walLsnAdvanceBytes"]),(1,1.5,100))
        self.assertEqual(r["poolWaitSecondsByWriter"],dict(retiredAtStart=85,promotedAtEnd=.25))
        self.assertIsNone(r["endReplayLagBytes"])
        self.assertIsNone(r["estimatedCostPer1000"])
        for change in (dict(cpu=0),dict(disk=1),dict(wal=0),dict(wait=float("nan"))):
            with self.assertRaises(ValueError):
                fault_resources(a,dict(b,**change),{},w)

    def test_no_success_cannot_have_latency_or_unit_cost(self):
        from v3_order_drill import metrics, fault_resources
        w=metrics([dict(start=0,end=2,status="timeout")],2)
        self.assertEqual((w["successRps"],w["p95Ms"],w["p99Ms"]),(0,None,None))
        a=dict(cpu=1,disk=1,wait=0,wal=0,lag=None,memory=1)
        self.assertIsNone(fault_resources(a,a,{},w)["costPer1000AtHourlyRateOne"])


class StandbyLoss(unittest.TestCase):
    def setUp(self):
        self.before=dict(oid="before",start=0,end=1,status="ok",ack=True,ackAt=.5,readback=True)
        self.lost=dict(oid="late",start=3,end=6.5,status="timeout",readback=False)
        self.after=dict(self.before,oid="after",start=10,end=11,ackAt=10.5)

    def check(self,*during):
        return standby_result([self.before,*during,self.after],{"before","late","after"},2,8,10)

    def test_both_timeout_outcomes_and_late_ack(self):
        result=self.check(self.lost,dict(self.lost,oid="absent"),
                          dict(self.lost,oid="pending",ack=True,ackAt=8.1,end=9))
        self.assertEqual(result,dict(submittedWhileDisconnected=3,timeoutsWhileDisconnected=2,
                         timeoutCommitted=1,timeoutAbsent=1))

    def test_premature_ack_is_not_hidden_by_readback_timeout(self):
        with self.assertRaisesRegex(ValueError,"acknowledged"):
            self.check(dict(self.lost,ack=True,ackAt=4))

    def test_window_boundaries_require_timeout_and_recovery(self):
        for row in (dict(self.lost,start=1.99),dict(self.lost,end=8),dict(self.lost,status="503")):
            with self.assertRaisesRegex(ValueError,"timeout"):
                self.check(row)
        self.after["start"]=9.99
        with self.assertRaisesRegex(ValueError,"readback"):
            self.check(self.lost)
