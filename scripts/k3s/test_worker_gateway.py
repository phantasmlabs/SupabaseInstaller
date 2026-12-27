"""Only a reviewed direct route may acquire a timeout budget."""
from pathlib import Path
import sys
import unittest
from unittest.mock import patch, Mock

sys.path.insert(0,str(Path(__file__).resolve().parent))
import worker_gateway as gw

BINDING = dict(api="https://api.example.org",operation="a"*32)
UPSTREAM = "10.43.1.2:9000"


def site():
    header = gw.auth.HEADER+"  proxy_set_header apikey $sbi_forward_key;\n"
    return ("""server {
 listen 80;
 server_name api.example.org;
}
server {
 listen 443 ssl;
 server_name api.example.org;
 set $sbi_valid 0;
"""+gw.auth.MARK+" include "+str(gw.auth.include_path(BINDING))+";\n"+
        "".join(" location /"+role+"/v1/ {\n"+header+" }\n" for role in ("auth","rest","storage","realtime"))+
        gw.LOCATION+"""  if ($request_method = OPTIONS) { return 204; }
  if ($sbi_valid = 0) { return 401; }
  proxy_hide_header Access-Control-Allow-Origin;
  add_header Access-Control-Allow-Origin "*" always;
  proxy_http_version 1.1;
  proxy_set_header X-Forwarded-For $remote_addr;
"""+header+"""  proxy_next_upstream off;
  proxy_set_header Host $host;
  proxy_pass http://10.43.1.2:9000/;
 }
}
""").encode()


class Gateway(unittest.TestCase):
    def test_only_three_local_timeouts_and_no_adoption(self):
        original = site()
        after = gw.candidate(original,BINDING,UPSTREAM)
        self.assertEqual(after,original.replace(gw.LOCATION.encode(),(gw.LOCATION+gw.TIMEOUTS).encode()))
        for invalid in (after,original+original,original.replace(b"return 401",b"return 200"),
                        original.replace(b"proxy_next_upstream off",b"proxy_next_upstream error"),
                        original.replace(b"proxy_http_version",b"include other;\n  proxy_http_version"),
                        original.replace(b"proxy_pass",b"proxy_read_timeout 10s;\n  proxy_pass"),
                        original.replace(b"$sbi_forward_key",b"$http_apikey"),
                        original.replace(b"10.43.1.2",b"10.43.1.3"),
                        original.replace(b"location /rest/",b"location = /functions/v1/health"),
                        original.replace(b"listen 443 ssl;",b"listen 443;")):
            with self.assertRaises(gw.host.Stop):
                gw.candidate(invalid,BINDING,UPSTREAM)

    def test_strict_budget_and_return_to_defaults(self):
        resources = dict(requests=dict(memory="256Mi"))
        pod = dict(terminationGracePeriodSeconds=65,containers=[dict(resources=resources)])
        dep = dict(metadata=dict(annotations={}),spec=dict(template=dict(spec=pod)))
        self.assertEqual(gw.bounds(dep),dict(memoryLimitMb=160,workerTimeoutMs=60000))
        pod["terminationGracePeriodSeconds"] = 64
        with self.assertRaises(gw.host.Stop):
            gw.bounds(dep)
        pod["terminationGracePeriodSeconds"] = 65
        resources["limits"] = dict(memory="245Mi")
        with self.assertRaises(ValueError):
            gw.bounds(dep)
        resources["limits"]["memory"] = "256Mi"
        for key,value in (("parallelism",2),("totalMs",60000),("idleMs",60000)):
            with patch.dict(gw.BUDGET,{key:value}), self.assertRaises(ValueError):
                gw.bounds(dep)

    def test_candidate_parser_keeps_the_other_site_and_main_bytes(self):
        path = gw.auth.SITE
        other = path.with_name("default")
        backup = gw.MAIN.parent/".sbi-original"
        main = b"http {\n include /etc/nginx/sites-enabled/*;\n}\n"
        expected = b"http {\n include "+bytes(other)+b";\ninclude "+bytes(backup)+b";\n}\n"
        self.assertEqual(gw.staged_config(main,[path,other],path,backup),expected)
        for body,sites in [(main,[other]),(main*2,[path]),(main,[path,path.with_name("bad;")])]:
            with self.assertRaises(gw.host.Stop):
                gw.staged_config(body,sites,path,backup)

    def test_exchange_and_restore_preserve_other_sites_and_stop_on_drift(self):
        site_path,backup = Path("live"),Path("outside")
        state = {site_path:b"old",backup:b"new"}
        def swap(a,b):
            state[a],state[b] = state[b],state[a]
        def dump():
            return b"unrelated\n"+state[site_path]
        with patch.object(gw,"site_bytes",side_effect=state.__getitem__), \
             patch.object(gw,"process",return_value="master"), \
             patch.object(gw,"validate_staged") as staged, \
             patch.object(gw,"dump",side_effect=dump), \
             patch.object(gw.host,"sync_dir"),patch.object(gw.upgrade,"atomic_swap",side_effect=swap) as exchange, \
             patch.object(gw,"reload_nginx",return_value="master") as reload:
            def apply(check=Mock(),config=b"unrelated\nold"):
                gw.exchange(site_path,backup,b"old",b"new",config,"master",check)
            with self.assertRaises(gw.host.Stop):
                apply(config=b"changed\nold")
            staged.side_effect = gw.host.Stop("invalid candidate")
            with self.assertRaises(gw.host.Stop):
                apply()
            staged.assert_called_once_with(site_path,backup,b"unrelated\nnew")
            staged.side_effect = None
            with self.assertRaises(gw.host.Stop):
                apply(check=lambda:state.update({site_path:b"changed"}))
            exchange.assert_not_called()
            state[site_path] = b"old"
            apply()
            self.assertEqual(state,{site_path:b"new",backup:b"old"})
            gw.exchange(site_path,backup,b"new",b"old",dump(),"master",Mock())
            self.assertEqual(state,{site_path:b"old",backup:b"new"})
            self.assertEqual(reload.call_count,2)
            def conflict(a,b):
                swap(a,b)
                state[b] = b"foreign"
            exchange.side_effect = conflict
            with self.assertRaises(gw.host.Stop):
                apply()
            self.assertEqual(state[backup],b"foreign")
            self.assertEqual(reload.call_count,2)

    def test_public_resolution_must_match(self):
        with patch.object(gw.socket,"getaddrinfo",return_value=[(0,0,0,0,("1.2.3.5",443))]), \
             patch.object(gw.socket,"create_connection") as connect, self.assertRaises(gw.host.Stop):
            gw.direct("api.example.org","1.2.3.4")
        connect.assert_not_called()


if __name__=="__main__":
    unittest.main()
