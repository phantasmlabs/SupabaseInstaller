"""Offline Docker drill. Real K3s voters, PostgreSQL and HAProxy. Managed HTTPS, externally probed VIP and controller handoff."""
from contextlib import ExitStack
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import time

sys.path.insert(0,str(Path(__file__).resolve().parent))
import p8_control as lab
import starter_manager_smoke
import starter_evolve
import v3_smoke


def drill(call,args,journal,join):
    starter_manager_smoke.verify(call,args,journal,join)
    exercise(call,args,journal,"all")


def exercise(call,args,journal,action,*,workload=None,deployer=None,faults=None):
    if action=="control":
        import starter_controller_smoke
        return starter_controller_smoke.verify(call,args,journal)
    import standard_entry as entry
    import standard_gateway as gateway
    record = journal.read()
    layout = record['evolution']['ha']['identity']
    starter_evolve.guard(call,layout,record['operation'])
    a,b,c = [n['name'] for n in (layout['db'],layout['replicas'][0],layout['witness'])]
    with ExitStack() as stack:
        root = Path(stack.enter_context(tempfile.TemporaryDirectory()))
        image = 'haproxy:3.0'
        extra = []
        if faults or action=="isolation":
            import standard_vip
            import standard_vip_smoke
            extra.append(standard_vip.IMAGE)
        lab.docker('save','-o',str(root/'image'),image,'nginx:alpine',*extra)
        for node in (a,b,c):
            with (root/'image').open('rb') as f:
                lab.docker('exec','-i',node,'ctr','images','import','-',stdin=f)
        subprocess.run(['openssl','req','-x509','-newkey','rsa:2048','-nodes','-days','1',
                        '-subj','/CN=shop.test','-addext','subjectAltName=DNS:shop.test',
                        '-keyout',str(root/'key'),'-out',str(root/'crt')],stderr=subprocess.PIPE,check=True)
        cache=action=='cache'
        if cache:
            import standard_cache_smoke
            standard_cache_smoke.prepare(call,record,root)
        vip = standard_vip_smoke.reserve(record,root)[1] if faults or action=="isolation" else None
        if action in ('all','vip','havip'):
            if action=='havip':
                import standard_havip_smoke as vip_test
            else:
                import standard_vip_smoke as vip_test
            vip=vip_test.prepare(record,root)
        client=lab.docker('run','-d','--pull=never','--network',a.removesuffix('-db'),
                          'nginx:alpine','sleep','1800')
        stack.callback(lab.docker,'rm','-fv',client)
        (root/'auth').write_text('apikey: '+gateway.legacy_keys(call,record)[0]+'\n')
        for name in ('auth','crt'):
            lab.docker('cp',str(root/name),client+':/tmp/'+name)
        options = dict(image=image, api_host='shop.test',port=gateway.PORT)
        def check(test, seconds=90):
            try:
                lab.wait(test,seconds)
            except Exception:
                print(entry.status(call,record),flush=True)
                for slot in 'abc':
                    try:
                        print(call('logs','deploy/shop-entry-'+slot,'--tail=8').decode(),flush=True)
                    except RuntimeError:
                        pass
                raise
        # Docker nodes do not run systemd. Substitute only the host binding,
        # command transport and unit liveness, retaining live SQL and Lease checks.
        import cluster_join
        import project_starter
        import project_node_guard
        import v3_auth_gateway
        from types import SimpleNamespace
        from unittest.mock import patch
        binding = root/'binding'
        binding.write_text(json.dumps(dict(api='https://shop.test',name='shop',namespace='lab',
                                           operation=record['operation'],**{'entryHaVip' if action=='havip' else 'entryVIP':vip})))
        if cache:
            binding.write_text(json.dumps(dict(json.loads(binding.read_bytes()),cachePublicTable='products')))
        cfg=SimpleNamespace(project='shop',namespace='lab',cluster=record['identity']['cluster'],
            namespace_uid=record['identity']['namespaceUID'],server=layout['db']['ip'],
            operation=record['operation'],kubeconfig='lab')
        with patch.object(gateway,'certificate',return_value=((root/'crt').read_bytes(),(root/'key').read_bytes())), patch.object(v3_auth_gateway,'BINDING',binding), patch.object(
                project_starter,'_state',return_value=journal.path), patch.object(
                cluster_join.release,'kubectl',return_value=call), patch.object(
                cluster_join,'starter_config',return_value={}), patch.object(
                project_starter,'subprocess',SimpleNamespace(run=lambda *a,**kw: SimpleNamespace(returncode=0),
                        SubprocessError=subprocess.SubprocessError)):
            status=project_node_guard.handle(cfg,dict(action='starterStatus'))
            print('manager preflight',status,flush=True)
            assert status['entry']['phase'] in ('available','ready','degraded')
            assert deployer() if deployer else project_node_guard.handle(cfg,dict(action="entryDeploy",uid=layout["witness"]["uid"]))
            options_cache={}
            if cache:
                import standard_redis
                options_cache['cache']=dict(table='products',redis=standard_redis.deploy(call,record))
            assert not gateway.deploy(call,record,api_host='shop.test',**options_cache)['changed']
        print('manager entryDeploy confirmed',flush=True)
        assert not entry.deploy(call,record,**options)['changed']
        check(lambda: entry.status(call,record)['phase']=='ready')
        addr=entry.status(call,record)['address']
        def request(address, *extra):
            return lab.docker('exec',client,'curl','--silent','--max-time','5','--cacert','/tmp/crt',
                    '--resolve','shop.test:443:'+address,
                    'https://shop.test/rest/v1/starter_orders?order=id.desc&limit=1',*extra)
        def probe(address, label=None):
            response=request(address,'-i','-H','@/tmp/auth')
            head,_,body=response.replace('\r','').partition('\n\n')
            return bool(body and ' 200 ' in head and json.loads(body)==[{'id':102}] and
                        (not label or 'X-Gate: '+label in head))
        def preferred():
            pods = json.loads(call('get','pods','-l',entry.ENTRY+'='+record['operation'],'-o','json'))['items']
            ips = [pod['status']['podIP'] for pod in pods if
                   pod['metadata'].get('labels',{}).get(entry.SLOT) in ('a','b')
                   and pod['status'].get('podIP') and not pod['metadata'].get('deletionTimestamp')]
            return len(ips)==2 and all(lab.docker('exec',a,'wget','-qO-','-T','3',
                                                  'http://'+ip+':8404/preferred')=='preferred' for ip in ips)
        check(preferred)
        # A separate Docker client cannot route a ClusterIP. Use the VIP for
        # external requests and the same request in A's network for local checks.
        outside=client
        client=lab.docker('run','-d','--pull=never','--network','container:'+a,
                          'nginx:alpine','sleep','1800')
        stack.callback(lab.docker,'rm','-fv',client)
        for name in ('auth','crt'):
            lab.docker('cp',str(root/name),client+':/tmp/'+name)
        assert probe(addr)
        for headers in [(),('-H','apikey: invalid')]:
            assert request(addr,*headers,'-o','/dev/null','-w','%{http_code}')=='401'
        print('TLS verified, missing and invalid credentials rejected, latest order 102',flush=True)
        if cache:
            standard_cache_smoke.verify(call,record,client,addr)
            if workload:
                workload(call,record,root,addr)
            return
        if action=="isolation":
            client=outside
            check(lambda: standard_vip.status(call,record,vip)["phase"]=="ready" and probe(vip))
            return workload(call,record,root,outside,vip,lambda:probe(vip))
        if faults:
            import v3_fault_entry
            import starter_controller_smoke
            inside,client = client,outside
            v3_fault_entry.exercise(call,record,faults,root,outside,inside,vip,probe)
            starter_controller_smoke.verify(call,args,journal,faults=faults)
            v3_fault_entry.final(call,journal.read(),faults,outside,vip)
            return
        if vip:
            inside,client=client,outside
            try:
                vip_test.verify(call,record,root,probe)
            finally:
                client=inside
        call('scale','deployment/shop-gateway-a','--replicas=0')
        try:
            time.sleep(8)
            assert all(probe(addr,'b') for _ in range(8))
            print('A gateway stopped, B serving',flush=True)
        finally:
            call('scale','deployment/shop-gateway-a','--replicas=1')
        check(lambda: entry.status(call,record)['phase']=='ready')
        check(preferred)
        assert probe(addr)
        print('recovered on same address',addr,flush=True)
    if action=='all':
        import starter_controller_smoke
        starter_controller_smoke.verify(call,args,journal)


if __name__=='__main__':
    v3_smoke.run(drill,evolving=True,starter=True,mixed_mib=2048)
