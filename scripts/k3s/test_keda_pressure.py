import json
import unittest
from unittest.mock import Mock

import keda_pressure
import metrics


class PressureSamples(unittest.TestCase):
    def read(self, size, value, active="True", missing=False, current=None):
        items=[]
        for role in metrics.PORTS:
            external=dict(metric=dict(name="s0-prometheus"),current=dict(averageValue=value))
            status=dict(desiredReplicas=size,currentReplicas=current or size,
                        conditions=[dict(type="ScalingActive",status=active)],
                        currentMetrics=[dict(type="External",external=external)])
            if missing and role=="rest":
                status["currentMetrics"]=[]
            items.append(dict(metadata=dict(name="keda-hpa-shop-"+role),status=status))
        call=Mock(return_value=json.dumps(dict(items=items)))
        return keda_pressure.observations(call,size)

    def test_reports_both_real_samples(self):
        self.assertEqual(set(self.read(1,"0")),{"rest","functions"})
        self.assertEqual(self.read(2,"7311m")["rest"]["average"],"7311m")

    def test_missing_stale_or_inactive_is_not_convergence(self):
        self.assertIsNone(self.read(1,"0",missing=True))
        self.assertIsNone(self.read(1,"0",active="False"))
        self.assertIsNone(self.read(1,"1m"))
        self.assertIsNone(self.read(2,"0"))
        self.assertIsNone(self.read(2,"4",current=1))
