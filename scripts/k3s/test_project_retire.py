"""Run the production shell against an isolated bootstrap tree and fake systemd."""
import json
from pathlib import Path
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import project_retire as retire


class Retire(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.state = self.root/'state'
        self.state.mkdir()
        self.marker = self.state/'retiring'
        (self.state/'ready').touch()
        (self.root/'data/agent').mkdir(parents=True)
        (self.root/'release').write_text('a'*64)
        self.args = SimpleNamespace(server='10.1.0.1',digest='b'*64,operation='a'*32,runtime=self.root)
        self.target = dict(host='10.1.0.2',user='root',port=22,fingerprint='SHA256:'+'A'*43)
        self.worker = dict(name='worker',ip='10.1.0.2',uid='uid-123')
        self.params = [self.args,self.target,'sensitive',self.worker]
        (self.state/'identity').write_text('join-agent\n'+'b'*64+'\nhttps://10.1.0.1:6443\nworker\nguard='+'f'*32+'\n')
        self.obj = dict(metadata=dict(name='worker',uid='uid-123',labels={retire.join.PROJECT:'a'*32}),
                        spec=dict(unschedulable=True),status=dict(addresses=[dict(type='InternalIP',address='10.1.0.2')]))
        (self.root/'k3s').write_text('#!/bin/bash\ncat node.json\n')
        (self.root/'k3s').chmod(0o700)
        mock=patch.object(retire.ssh,'connect')
        self.connect=mock.start()
        self.addCleanup(mock.stop)
        self.connect.return_value.__enter__.return_value.side_effect=self.run_remote

    def run_remote(self, command, timeout):
        self.assertNotIn('sensitive',command)
        (self.root/'node.json').write_text(json.dumps(self.obj))
        script = command.replace('/var/lib/supabase-manager-k3s','state').replace('/var/lib/rancher/k3s','data')
        script = script.replace('/run/','./').replace('/opt/sbi/.ssh-release','release').replace('/etc/rancher','etc')
        script = script.replace('/usr/local/bin/k3s',str(self.root/'k3s'))
        code = r"""
set -euo pipefail
id(){ echo 0; }
stat(){ echo 0:700; }
flock(){ :; }
hostname(){ echo worker; }
sha256sum(){
    test ! -f corrupt
    if [[ $1 == /opt/sbi/offline/manifest.json ]]; then printf '%064d  manifest.json\n' 42; fi
}
timeout(){ shift; "$@"; }
systemctl(){
    case "$1:$2" in
        show:-p)
            case "$3" in
                FragmentPath) echo /etc/systemd/system/k3s-agent.service ;;
                ActiveState) if test -f off; then echo inactive; else echo active; fi ;;
                DropInPaths) : ;;
            esac ;;
        is-enabled:*) if test -f off; then echo disabled; return 1; else echo enabled; fi ;;
        disable:--now) touch off; test ! -f interrupt ;;
        enable:--now) rm -f off ;;
        *) exit 1 ;;
    esac
}
"""
        proc = subprocess.run(['bash','-c',code+script], cwd=self.root, capture_output=True, timeout=5)
        if proc.returncode:
            raise ValueError(proc.stderr)
        return proc.stdout.decode().strip()

    def test_derived_worker_needs_parent_and_verified_worker_digest(self):
        identity = self.state/'identity'
        identity.write_text(identity.read_text().replace('b'*64, '%064d'%42))
        parent = self.state/'parent-digest'
        parent.write_text(self.args.digest)
        self.assertTrue(retire.preflight(*self.params))
        parent.write_text('d'*64)
        with self.assertRaises(ValueError):
            retire.preflight(*self.params)
        parent.write_text(self.args.digest)
        identity.write_text(identity.read_text().replace('%064d'%42, '%064d'%43))
        with self.assertRaises(ValueError):
            retire.preflight(*self.params)

    def test_block_changed_bootstrap_or_operation(self):
        self.args.operation='d'*32
        with self.assertRaises(ValueError):
            retire.stop(*self.params)
        self.args.operation='a'*32
        (self.root/'corrupt').touch()
        with self.assertRaises(ValueError):
            retire.stop(*self.params)
        self.assertFalse(self.marker.exists())

    def test_stop_rejects_foreign_rollback_marker(self):
        self.assertTrue(retire.preflight(*self.params))
        self.assertTrue(retire.stop(*self.params))
        self.assertTrue((self.root/'off').exists())
        self.marker.write_text('different operator')
        with self.assertRaises(ValueError):
            retire.resume(*self.params)
        self.assertTrue((self.root/'off').exists())

    def test_stop_interruption_recovers(self):
        (self.root/'interrupt').touch()
        with self.assertRaises(ValueError):
            retire.stop(*self.params)
        self.assertTrue(self.marker.exists())
        self.assertTrue(retire.resume(*self.params))
        self.assertFalse(self.marker.exists())
        self.assertTrue(retire.resume(*self.params))
        self.assertFalse((self.root/'off').exists())

    def test_replaced_or_different_cluster(self):
        self.worker['uid']='replaced'
        with self.assertRaises(ValueError):
            retire.preflight(*self.params)
        self.worker['uid']='uid-123'
        self.obj['spec']['unschedulable']=False
        with self.assertRaises(ValueError):
            retire.stop(*self.params)
        self.args.server='10.1.0.3'
        with self.assertRaises(ValueError):
            retire.preflight(*self.params)
        self.assertFalse(self.marker.exists())

    def test_guard_against_bad_targets(self):
        self.target['user']='--proxy'
        with self.assertRaises(ValueError):
            retire.preflight(*self.params)
        self.target['user']='root'
        self.target['host']=self.worker['ip']=self.args.server
        with self.assertRaises(ValueError):
            retire.stop(*self.params)
        self.connect.assert_not_called()
