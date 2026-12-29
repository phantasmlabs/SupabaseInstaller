import json
import unittest
from unittest.mock import Mock

from shop_client import request


class ClientChecks(unittest.TestCase):
    def call(self, op, data, sku=1, status=200):
        conn = Mock()
        conn.getresponse.return_value = Mock(status=status, read=lambda: json.dumps(data).encode())
        return request(conn, "/rpc/sbi_shop_test", "fixture", 13, op, sku)

    def test_page_boundaries_and_misrouting(self):
        categories = [[] for _ in range(100)]
        for i in range(1, 40001):
            categories[i % 100].append(i)
        for sku in range(1, 2001):
            ids = categories[sku % 100]
            offset = sku // 100 % 20 * 20
            page = [{"id": i} for i in ids[offset:offset+20]]
            self.assertEqual(self.call(0, page, sku), 0)
        self.assertEqual(self.call(0, page, 100), "wrong_page")

    def test_buyer_and_order_id(self):
        self.assertEqual(self.call(1, [{"buyer": 13}] * 10), 0)
        self.assertEqual(self.call(1, [{"buyer": 14}] * 10), "wrong_buyer")
        self.assertEqual(self.call(2, 100001), 100001)
        for value in (False, 100000, "100001"):
            self.assertEqual(self.call(2, value), "wrong_order")
        self.assertEqual(self.call(2, {}, status=503), "503")
        self.assertEqual(self.call(2, {"code": "PGRST003", "message": "secret"}, status=504), "504/PGRST003")
        self.assertEqual(self.call(1, {"code": "PGRST003 secret"}, status=504), "504")
