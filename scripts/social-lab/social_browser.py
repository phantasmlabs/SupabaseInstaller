"""Loopback SDK harness. Relay browser requests to the private GoTrue and mock platform."""
from http.server import BaseHTTPRequestHandler
import json
import os
from pathlib import Path
import secrets
import re
import subprocess
import threading
from urllib.parse import parse_qs, urlsplit

from scenarios import require


PAGE = b"""<!doctype html><meta name="referrer" content="no-referrer">
<script src="/sdk.js"></script>
<script type="module">
import {createSocialLogin} from '/login.mjs'
try {
  const login = createSocialLogin(window.supabase.createClient, 'fixture-public-key')
  if (location.pathname === '/') {
    await login.start()
  } else if (location.pathname === '/auth/callback') {
    const [a,b] = await Promise.all([login.complete(),login.complete()])
    if (!a.user.id || a !== b || location.search) throw Error()
    location.replace('/restore')
  } else if (location.pathname === '/auth/link/callback') {
    const session = await login.complete()
    const target = session.user.identities.find(i => i.provider.startsWith('custom:'))
    const after = await login.unlink(target.identity_id)
    if (after.id !== session.user.id || after.identities.length !== 1 || after.identities[0].provider !== 'email') throw Error()
    await fetch('/done',{method:'POST',body:after.id})
  } else {
    const { data: {session} } = await login.client.auth.getSession()
    const { data, error } = await login.client.auth.refreshSession()
    if (error || session.user.id !== data.user.id) throw Error()
    if (LINK_TEST) {
      const signup = await login.client.auth.signUp({email:'sdk@example.test',password:crypto.randomUUID()})
      if (signup.error) throw signup.error
      await login.link()
    } else {
      await fetch('/done', {method:'POST', body:data.user.id})
    }
  }
} catch { await fetch('/failed', {method:'POST'}) }
</script>"""


def check(server, sdk, provider, uid, authorize, token, root, linking):
    origin = 'http://127.0.0.1:' + str(server.server_port)
    callback = origin + '/auth/callback'
    source = (Path(__file__).resolve().parents[2] / 'apps/web/src/features/authentication/social-login.mjs').read_text()
    module = source.replace('https://api.example.com', origin).replace('custom:wechat', 'custom:' + provider)
    files = {'/sdk.js':sdk.read_bytes(), '/login.mjs':module.encode()}
    result = threading.Event()
    stages = []
    owners = [uid]
    if linking:
        call, auth, login, callback_flow = linking
    link_url = origin + '/auth/link/callback'
    page = PAGE.replace(b'LINK_TEST', b'true' if linking else b'false')

    class Handler(BaseHTTPRequestHandler):
        # Chrome may open an idle connection before requesting scripts.
        timeout = 5

        def log_message(self, *args):
            pass

        def reply(self, data, kind='application/json', redirect=None):
            self.send_response(302 if redirect else 200)
            if redirect:
                self.send_header('Location', redirect)
            self.send_header('Content-Type', kind)
            self.send_header('Cache-Control', 'no-store')
            self.send_header('Content-Length', str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def dispatch(self):
            url = urlsplit(self.path)
            path = url.path
            query = parse_qs(url.query)
            require(self.headers.get('Host') == origin[7:], 'host')
            if linking and path.startswith('/auth/v1/user'):
                authz = self.headers.get('Authorization','')
                require(re.fullmatch(r'Bearer [a-zA-Z0-9_.-]+', authz), 'session')
                bearer = ('-H', 'Authorization: '+authz)
                if self.command == 'GET' and path == '/auth/v1/user':
                    return self.reply(call(auth+'/user',headers=bearer).encode())
                if self.command == 'GET' and path == '/auth/v1/user/identities/authorize':
                    require(query['redirect_to']==[link_url] and query['provider']==['custom:'+provider], 'link target')
                    loc=json.loads(call(auth+'/user/identities/authorize?'+url.query,headers=bearer))['url']
                    require(loc.startswith(login+'/authorize?'), 'link host')
                    qr=call(loc,4443)
                    state=parse_qs(urlsplit(qr).query)['state'][0]
                    dest=callback_flow(state,'link',link_url)
                    stages.append('link')
                    return self.reply(json.dumps({'url':dest}).encode())
                if self.command == 'DELETE' and re.fullmatch(r'/auth/v1/user/identities/[0-9a-f-]{36}',path):
                    call(auth+path[8:],headers=bearer,method='DELETE',status=(200,204))
                    stages.append('unlink')
                    return self.reply(b'{}')
                return self.send_error(404)
            if self.command == 'GET':
                if path in ('/', '/auth/callback', '/restore', '/auth/link/callback'):
                    return self.reply(page, 'text/html')
                if path in files:
                    return self.reply(files[path], 'text/javascript')
                if path == '/auth/v1/authorize':
                    require(query['provider'] == ['custom:'+provider] and query['redirect_to'] == [callback]
                            and query['code_challenge_method'][0].lower() == 's256', 'PKCE request')
                    redirect = authorize(url.query, callback)
                    stages.append('authorize')
                    return self.reply(b'', redirect=redirect)
                return self.send_error(404)
            require(self.headers.get('Origin') == origin, 'origin')
            size = int(self.headers.get('Content-Length', '0'))
            require(0 <= size <= 16384, 'body size')
            body = self.rfile.read(size)
            if linking and path == '/auth/v1/signup':
                data=json.loads(body)
                require(data['email']=='sdk@example.test','fixture email')
                response=call(auth+'/signup',data=data)
                owners.append(json.loads(response)['user']['id'])
                stages.append('signup')
                return self.reply(response.encode())
            if path == '/auth/v1/token':
                grant = query['grant_type'][0]
                require(grant in ('pkce','refresh_token'), 'grant type')
                response = token(grant, json.loads(body))
                require(json.loads(response)['user']['id'] == owners[-1], 'session identity')
                stages.append(grant)
                return self.reply(response.encode())
            require(path == '/done' and body.decode() == owners[-1], 'browser identity')
            stages.append('restored')
            self.reply(b'{}')
            result.set()

        def do_GET(self):
            try:
                self.dispatch()
            except Exception as error:
                # No request URLs, OAuth codes, tokens or exception messages in the output.
                print("Browser relay failed", type(error).__name__, flush=True)
                result.set()
                self.send_error(400)

        do_POST = do_GET
        do_DELETE = do_GET

    server.RequestHandlerClass = Handler
    worker = threading.Thread(target=server.serve_forever, daemon=True)
    worker.start()
    cmd = [os.environ.get('PLAYWRIGHT_CLI','playwright-cli'), '--session', 'social-'+secrets.token_hex(4)]

    def cli(*args):
        return subprocess.run([*cmd,*args], cwd=root, timeout=60, stdout=subprocess.DEVNULL,
                              stderr=subprocess.DEVNULL, check=False)

    try:
        require(cli('open',origin,'--browser=chrome').returncode == 0, 'Chrome startup')
        result.wait(45)
        expected = ['authorize','pkce','refresh_token']
        if linking:
            expected += ['signup','link','pkce','unlink']
        require(stages == expected+['restored'], 'browser failed after '+str(stages))
        print(provider, 'Chrome SDK PKCE, reload and refresh verified', flush=True)
    finally:
        server.shutdown()
        worker.join()
        cli('close')
