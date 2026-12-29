import json
import unittest
from types import SimpleNamespace
from unittest.mock import Mock, patch

import shop_profile as p


class Sampler(unittest.TestCase):
    def test_inventory_redacts_specs_and_distinguishes_hpa(self):
        pods = [dict(kind="Pod",metadata={"name":name},spec=dict(env="never-log",nodeName="node"),
                     status=dict(podIP="10.0.0.2",phase="Running",
                                 containerStatuses=[dict(name="db-metrics",ready=True,restartCount=1)]))
                for name in ("shop-pg-ab-12","other-pg-ab-12")]
        hpa = dict(kind="HorizontalPodAutoscaler",metadata={"name":"shop-rest"},spec=dict(maxReplicas=8),
                   status=dict(currentReplicas=2,desiredReplicas=4,currentMetrics=[
                       dict(resource=dict(name="cpu",current=dict(averageUtilization=92)))]))
        data,ip = p.inventory(pods+[hpa],"shop","shop-pg")
        self.assertEqual(ip,"10.0.0.2")
        standby = dict(pods[0],metadata={"name":"shop-pg-x957cb83597-b-ab-12"},
                       status=dict(pods[0]["status"],podIP="10.0.0.9"))
        self.assertEqual(p.inventory(pods+[standby],"shop","shop-pg")[1],ip)
        self.assertIsNone(p.inventory([standby],"shop","shop-pg")[1])
        self.assertIsNone(p.inventory(pods+pods,"shop","shop-pg")[1])
        self.assertEqual(data["hpa"]["shop-rest"],[1,8,2,4,92,None])
        self.assertEqual(list(data["pods"]),["shop-pg-ab-12"])
        self.assertNotIn("never-log",json.dumps(data))
        self.assertNotIn(ip,json.dumps(data))

    @patch.object(p.http.client, "HTTPConnection")
    def test_exporter_no_redirect_and_private_only(self, connection):
        for ip in ("127.0.0.1","169.254.169.254","::1","0.0.0.0","8.8.8.8"):
            with self.assertRaises(ValueError):
                p.exporter(ip)
        connection.assert_not_called()
        reply=connection.return_value.getresponse.return_value
        reply.status=302
        with self.assertRaises(ValueError):
            p.exporter("10.42.0.8")
        reply.status=200
        reply.read.return_value=b"sbi_pool_up 1\nsbi_pool_waiting 4\nother never-log\n"
        self.assertEqual(p.exporter("10.42.0.8"),{"pool_up":1,"pool_waiting":4})

    @patch.object(p.subprocess,"check_output",side_effect=TimeoutError("hidden error details"))
    @patch.object(p,"host",return_value={"available_kib":17})
    def test_sampler_errors_are_missing_not_zero(self,*_):
        db=Mock()
        db.read.side_effect=ValueError("never-log")
        data=p.sample(SimpleNamespace(namespace="sbi-shop"),[],db)
        self.assertEqual(data["errors"],["pg","cluster","usage"])
        db.close.assert_called_once()
        self.assertNotIn("pg",data)
        self.assertNotIn("hidden",json.dumps(data))
        self.assertNotIn("never-log",json.dumps(data))
