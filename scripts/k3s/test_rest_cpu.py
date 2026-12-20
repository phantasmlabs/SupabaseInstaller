import unittest

from rest_cpu import sample, cores


class Cpu(unittest.TestCase):
    def setUp(self):
        self.nodes = {'a':2, 'b':4}
        self.items = [dict(metadata=dict(name=name), timestamp=f'1970-01-01T00:00:{t}Z',
                           usage=dict(cpu=value)) for name,t,value in
                      [('a',20,'2030000000n'), ('b',21,'1600m')]]

    def test_timestamp_capacity_and_saturation(self):
        self.assertEqual(sample(self.items, self.nodes, 25000),
                         dict(time=20000,nodes={'a':100,'b':40}))
        self.assertEqual(cores('300000u'), .3)

    def test_reject_untrusted_or_partial(self):
        for rows, now in [(self.items[:1],25000), (self.items*2,25000),
                          (self.items,51000), (self.items,20500)]:
            with self.assertRaises(ValueError):
                sample(rows,self.nodes,now)
        for value in ['NaN','Inf','-1','5k','']:
            with self.assertRaises(ValueError):
                cores(value)

    def test_queries_use_fixed_paths_and_reject_redirects(self):
        from unittest.mock import Mock, patch
        from rest_cpu import read_nodes
        import json
        connection = Mock()
        def response(items):
            r = Mock(status=200)
            r.read.return_value = json.dumps(dict(items=items)).encode()
            return r
        connection.getresponse.side_effect = [
            response([dict(endpoints=[dict(nodeName=n,conditions=dict(ready=True))
                                      for n in self.nodes])]),
            response([dict(metadata=dict(name=n),status=dict(capacity=dict(cpu=str(c))))
                      for n,c in self.nodes.items()]), response(self.items), Mock(status=302)]
        cfg = dict(namespace='sbi-demo',service='demo-rest')
        with patch('rest_cpu.time.time',return_value=25):
            self.assertEqual(read_nodes(connection,cfg)['nodes'], {'a':100,'b':40})
        with self.assertRaises(ValueError):
            read_nodes(connection,cfg)
        self.assertEqual(connection.request.call_count,4)
        self.assertTrue(all(c.args[0]=='GET' for c in connection.request.call_args_list))

    def test_install_rejects_invalid_anchor_before_access(self):
        from rest_install import install
        for node in ['', 'a..b', 'a.-b', 'x'*64, 'a\nb', '.a', 'A', 'a-.b']:
            with self.assertRaisesRegex(ValueError, 'node name'):
                install(18762, node)
