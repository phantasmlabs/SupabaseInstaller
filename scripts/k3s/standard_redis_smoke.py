"""Controlled loss of only a Redis workload in the isolated Docker K3s drill."""
import time

import p8_control as lab
import standard_redis


def verify(call,record,during=None):
    result=standard_redis.deploy(call,record)
    assert not result['changed']
    base=result['secret']
    data=[item.split(':')[0] for item in result['servers']]
    voters=[item.split(':')[0] for item in result['sentinels']]

    def cli(ip,port,*args):
        return call('exec','deployment/'+base+'-sc','--','sh','-ec',
                    'export REDISCLI_AUTH=$(cat /credentials/password); exec timeout 3 redis-cli --raw "$@"',
                    'cli','-h',ip,'-p',str(port),*args,timeout=10).decode().strip()

    def wait(fn,seconds=110):
        def attempt():
            try:
                return fn()
            except (RuntimeError, ValueError):
                return False
        lab.wait(attempt,seconds)

    def master():
        votes=[cli(ip,26379,'sentinel','get-master-addr-by-name','sbi').splitlines() for ip in voters]
        if all(vote==votes[0] for vote in votes) and len(votes[0])==2 and votes[0][1]=='6379':
            selected=votes[0][0]
            if selected in data and cli(selected,6379,'role').startswith('master'):
                return selected

    def healthy():
        owner=master()
        if not owner or not all(cli(ip,26379,'sentinel','ckquorum','sbi').startswith('OK')
                                and 'slaves=1,sentinels=3' in cli(ip,26379,'info','sentinel')
                                for ip in voters):
            return False
        peer=data[1-data.index(owner)]
        return 'connected' in cli(peer,6379,'role').splitlines() and 'connected_slaves:1' in cli(owner,6379,'info','replication')

    def voter_cpu():
        samples=[]
        for ip in voters:
            info=dict(line.split(':',1) for line in cli(ip,26379,'info','all').splitlines()
                      if ':' in line and not line.startswith('#'))
            samples.append((info['run_id'],time.monotonic(),
                            float(info['used_cpu_user'])+float(info['used_cpu_sys']),
                            int(info['instantaneous_eventloop_cycles_per_sec'])))
        return samples
    wait(healthy)
    owner=master()
    peer=data[1-data.index(owner)]
    dep='deployment/'+base+'-'+'ab'[data.index(owner)]
    key='sbi:smoke:'+record['operation']
    assert cli(owner,6379,'set',key,'before','EX','300')=='OK'
    wait(lambda:cli(peer,6379,'get',key)=='before')
    print('Redis authenticated 3 voters and synchronized primary/replica',flush=True)
    start=time.monotonic()
    call('scale',dep,'--replicas=0')
    try:
        wait(lambda:master()==peer)
        print('Redis promoted by Sentinel in seconds',round(time.monotonic()-start,1),flush=True)
        assert cli(peer,6379,'get',key)=='before'
        assert cli(peer,6379,'set',key,'after','EX','300')=='OK'
        if during:
            during()
    finally:
        call('scale',dep,'--replicas=1')
    wait(healthy)
    assert master()==peer and cli(owner,6379,'get',key)=='after'
    assert 'READONLY' in cli(owner,6379,'set',key,'forbidden')
    assert cli(peer,6379,'del',key)=='1'
    print('Redis former primary rejoined read-only, new cache value verified',flush=True)
    # A/B Sentinel stayed near a full core after promotion on live hosts.
    # Measure process CPU separately from the data servers and reject a
    # restart masquerading as low consumption.
    # One affected voter can be healed per 30 s. A cap alone can conceal
    # sustained spinning, so check event-loop frequency before CPU usage.
    initial=voter_cpu()
    def recovered():
        current=voter_cpu()
        assert [p[0] for p in initial]==[p[0] for p in current]
        return all(p[3]<5000 for p in current) and healthy()
    wait(recovered,130)
    before=voter_cpu()
    time.sleep(10)
    after=voter_cpu()
    for (run,t,cpu,_),(current,end,used,cycles) in zip(before,after):
        assert run==current and used>=cpu and cycles<5000
        milli=1000*(used-cpu)/(end-t)
        print('Sentinel post-failover CPU (m)',round(milli,1),flush=True)
        assert milli<=110
    assert healthy()
    def verify_outage():
        wait(recovered,130)
        print('Sentinel triad healthy after cache outage, original process identities, cycles/s below 5000',flush=True)
    return verify_outage
