"""Run only in the disposable client container. Credentials arrive via stdin."""
from collections import Counter
import hashlib
import http.client
import json
import socket
import ssl
import sys
from threading import Lock

import shop_client


def main():
    cfg = json.load(sys.stdin)
    context = ssl.create_default_context(cafile='/tmp/crt')
    counts = Counter()
    lock = Lock()
    orders = []

    class Gateway(http.client.HTTPSConnection):
        def __init__(self):
            super().__init__('shop.test', timeout=5, context=context)
            self._create_connection = lambda *_: socket.create_connection((cfg['addr'], 443), timeout=4)

        def request(self, method, path, body, headers):
            return super().request(method, path, body, {**headers, 'apikey': cfg['anon']})

        def getresponse(self):
            response = super().getresponse()
            with lock:
                counts[response.getheader('X-Gate', '?')] += 1
            return response

    ok = shop_client.run('/rest/v1/rpc/sbi_shop_example', 443, cfg['tokens'], cfg['stages'],
                         connection=Gateway, on_order=lambda *row: orders.append(row))
    digest = hashlib.sha256()
    for row in sorted(orders):
        digest.update(('%d:%d:%d\n' % row).encode())
    print(json.dumps(dict(gates=counts, count=len(orders), digest=digest.hexdigest(), ok=ok)))


if __name__ == '__main__':
    try:
        main()
    except Exception as error:
        # Never log request headers, JWTs, response bodies or raw tracebacks.
        import traceback
        frame = traceback.extract_tb(error.__traceback__)[-1]
        print(json.dumps(dict(error=type(error).__name__, function=frame.name, line=frame.lineno)))
        sys.exit(1)
