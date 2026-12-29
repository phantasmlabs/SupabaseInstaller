"""Disposable, network-isolated integration checks. No kubeconfig or real project keys."""
from contextlib import contextmanager
import secrets
import subprocess
import time

import v3_rotation as rotation
import v3_auth_gateway as gateway
from v3_auth_keys_test import sample


@contextmanager
def container(image,*args):
    def docker(*cmd, data=None, check=True):
        return subprocess.run(['docker',*cmd],input=data,check=check,stdout=subprocess.PIPE,timeout=40)
    ident=docker('run','--rm','--pull=never','--network=none','-d',*args,image).stdout.decode().strip()
    try:
        def run(*cmd,**kw):
            return docker('exec','-i',ident,*cmd,**kw)
        yield run
    finally:
        docker('stop','-t','2',ident)


def database():
    with container('postgres:16','-e','POSTGRES_HOST_AUTH_METHOD=trust','--tmpfs','/var/lib/postgresql/data') as run:
        for _ in range(60):
            if run('pg_isready','-h','127.0.0.1','-U','postgres',check=False).returncode==0:
                break
            time.sleep(.25)
        def sql(query):
            return run('psql','-U','postgres','-XAtq','-v','ON_ERROR_STOP=1',data=query.encode()).stdout.decode().strip()
        db=object.__new__(rotation.Database)
        db.sql=sql
        db.writer={'system':sql("SELECT system_identifier FROM pg_control_system()")}
        first,second=[secrets.token_hex(32).encode() for _ in range(2)]
        sql("CREATE ROLE supabase_admin LOGIN PASSWORD '"+first.decode()+"'")
        original=db.verifier()
        assert rotation.matches(original,first)
        db.replace(original,second)
        assert rotation.matches(db.verifier(),second) and not rotation.matches(db.verifier(),first)
        db.replace(db.verifier(),first)
        assert rotation.matches(db.verifier(),first)
        print('PostgreSQL credential replacement and rollback passed')


def nginx():
    bundle=sample('a')
    with container('nginx:alpine') as run:
        conf=b'''events {}
http { server {
 listen 127.0.0.1:8099;
 set $sbi_key $http_apikey;
 set $sbi_valid 0;
'''+gateway.MARK.encode()+gateway.rules(bundle)+b'''
 location / {
  if ($sbi_valid = 0) { return 401; }
  return 200 "$sbi_forward_key|$sbi_auth";
 }
} }
'''
        run('sh','-c','cat >/tmp/check.conf && nginx -c /tmp/check.conf -p /tmp/ -g "pid /tmp/check.pid;"',data=conf)
        for name,token in [('supabasePublishableKey','anonKeyAsymmetric'),('supabaseSecretKey','serviceRoleKeyAsymmetric')]:
            for bearer,expected in [('',bundle[token]),(bundle[name],bundle[token]),('user-token','user-token')]:
                args=['wget','-qO-','--header','apikey: '+bundle[name]]
                if bearer:
                    args.extend(['--header','Authorization: Bearer '+bearer])
                assert run(*args,'http://127.0.0.1:8099/').stdout.decode()==bundle[token]+'|Bearer '+expected
        print('Nginx opaque API keys and user bearer precedence passed')


if __name__=='__main__':
    database()
    nginx()
