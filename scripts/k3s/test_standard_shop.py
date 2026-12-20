import hashlib
import json
import subprocess
import unittest
from unittest.mock import patch

import standard_shop_lab as lab


class ShopAudit(unittest.TestCase):
    def test_probe_rejects_stale_data_and_unknown_routes(self):
        def read(status=200, gate='a', row=103):
            raw = f'HTTP/1.1 {status} Test\r\nX-Gate: {gate}\r\n\r\n' + json.dumps([dict(id=row)])
            with patch.object(lab.lab, 'docker', return_value=raw):
                return lab.read_probe('client', 'addr')
        self.assertEqual(read(), ('a', 200))
        self.assertEqual(read(503), (None, 503))
        for args in (dict(row=102), dict(status=500), dict(status=403), dict(gate='other')):
            with self.assertRaises(ValueError):
                read(**args)
        with patch.object(lab.lab, 'docker', side_effect=subprocess.CalledProcessError(28, 'curl')):
            self.assertEqual(lab.read_probe('client', 'addr'), (None, 'curl-28'))
        with patch.object(lab.lab, 'docker', side_effect=subprocess.CalledProcessError(60, 'curl')):
            with self.assertRaises(subprocess.CalledProcessError):
                lab.read_probe('client', 'addr')

    def test_synchronous_pair_required(self):
        state = dict(writer=True, safe=True, copies=1, lag_bytes=0)
        for key, value in (('writer',False), ('safe',False), ('copies',0), ('copies',2)):
            with self.subTest(key=key, value=value), self.assertRaises(ValueError):
                lab.safety(lambda *_: json.dumps({**state,key:value}), 'db')

    def test_confirmed_orders_buyer_inventory_and_both_routes(self):
        rows = '100001:2:4\n100002:3:9'
        result = dict(ok=True, count=2, digest=hashlib.sha256((rows+'\n').encode()).hexdigest(),
                      gates=dict(a=2,b=1))
        def run(copy=rows, stock='0', recovery='t', **values):
            def sql(node, query):
                if 'pg_is_in_recovery' in query:
                    return recovery
                if 'stock' in query:
                    return stock if node == 'writer' else '0'
                return rows if node == 'writer' else copy
            with patch.object(lab,'safety',return_value=0):
                lab.audit(sql,'writer','standby',{**result,**values})
        run()
        for changes in (dict(copy=rows.splitlines()[0]),dict(copy=rows.replace(':2:',':1:')),
                        dict(copy=rows.replace(':4',':3')), dict(stock='1'), dict(recovery='f'),
                        dict(ok=False), dict(count=1), dict(gates=dict(a=3))):
            with self.subTest(changes=changes), self.assertRaises(ValueError):
                run(**changes)
