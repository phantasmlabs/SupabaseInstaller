"""CLI client of the same project-bound deployment service used by Manager."""
import argparse
import json
import os
from pathlib import Path
import re
import socket
import stat
import sys
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
import aliyun_host
import checkpoint
from ssh_deploy import NAME, require

SOCKET = '/run/sbi-project-join/control.sock'


def private_file(path, limit):
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), 'rb') as stream:
        info = os.fstat(stream.fileno())
        require(stat.S_ISREG(info.st_mode) and info.st_uid == os.geteuid()
                and not info.st_mode & 0o077 and 0 < info.st_size <= limit)
        return stream.read(limit).decode()


def targets(path):
    items = json.loads(private_file(path, 16384))
    require(isinstance(items, list) and len(items) in (1, 2))
    for item in items:
        require(set(item) == {'role','user','host','port','keyFile','fingerprint'})
        key = Path(item.pop('keyFile'))
        require(key.is_absolute())
        item['privateKey'] = private_file(key, 32767)
    return items


def rpc(binding, request):
    payload = json.dumps(dict(binding, request=request)).encode() + b'\n'
    require(len(payload) <= 131072)
    with socket.socket(socket.AF_UNIX) as client:
        client.settimeout(600)
        client.connect(SOCKET)
        client.sendall(payload)
        with client.makefile('rb') as reader:
            result = json.loads(reader.readline(1048576))
    require(result['cluster'] == binding['cluster'])
    if result.get('error'):
        raise SystemExit(result['error'])
    return result


def deploy(record, hosts, apply, approve_network=False):
    binding = dict(project=record['name'], namespace=record['namespace'],
                   cluster=record['identity']['cluster'], id='ha.k3s-' + record['operation'])
    def send(action, **data):
        return rpc(binding, dict(action=action, **data))
    result = send('status')
    if result.get('starter', {}).get('phase') == 'protected':
        live = result['starter']
        for host in hosts:
            role = 'standby' if host['role']=='mixed' else 'witness'
            require(any(n['name']==live[role] and n['ready'] and n['ip']==host['host'] for n in result['nodes']))
        require(live['automatic'] and live['synchronous'] and live['entry']['phase']=='ready')
        print('Elastic HA already protected. No changes.')
        return
    plan = send('haPlan', targets=hosts)
    expected = [{k:v for k,v in h.items() if k != 'privateKey'} for h in hosts]
    require(plan['phase']=='planned' and plan['haPlan']['targets']==expected)
    print(json.dumps(expected), flush=True)
    if plan.get('progress'):
        print(plan['progress'], flush=True)
        if apply and not approve_network:
            raise SystemExit('Review private network changes before using --approve-network.')
    if not apply:
        return
    state = send('haApply', targets=hosts, approval=plan['haPlan']['approval'])
    deadline = time.monotonic() + 3600
    stage = None
    while state['phase']=='joining':
        if state.get('haStage') != stage:
            stage = state['haStage']
            print(stage, state.get('progress',''), flush=True)
        if time.monotonic() >= deadline:
            raise SystemExit('Polling timed out. Check the active task in Manager before retrying.')
        time.sleep(4)
        state = send('status')
    require(state['phase']=='joined' and state.get('haStage')=='complete')
    print('Elastic HA deployment verified.')


def main():
    parser = argparse.ArgumentParser(allow_abbrev=False)
    parser.add_argument('--project', required=True)
    parser.add_argument('--targets', type=Path, required=True)
    parser.add_argument('--apply', action='store_true')
    parser.add_argument('--approve-network', action='store_true')
    args = parser.parse_args()
    require(re.fullmatch(NAME, args.project))
    record = checkpoint.snapshot(aliyun_host.STATES / args.project)
    require(record['name']==args.project and record['installed'])
    deploy(record, targets(args.targets), args.apply, args.approve_network)


if __name__ == '__main__':
    try:
        main()
    except (ValueError, TypeError, KeyError, OSError, RuntimeError):
        sys.exit('Deployment stopped. Check project identity, protected input files and Manager task status.')
