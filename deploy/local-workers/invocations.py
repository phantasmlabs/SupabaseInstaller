# Only record invocation metadata. Never copy headers, URLs, or bodies.
import base64, collections, http.server
invocations=collections.deque(maxlen=2000)
class InvocationReceiver(http.server.BaseHTTPRequestHandler):
    def setup(self):
        super().setup()
        self.connection.settimeout(1)
    def log_message(self,*args):pass
    def do_GET(self):
        key=self.path[6:]
        if not self.path.startswith('/mail/') or key not in MAIL:
            self.send_error(404)
            return
        data=read(repo/'runtime.json',{}).get('values',{}).get('mailer.'+key)
        if not data:
            self.send_error(404)
            return
        doc=json.loads(data)
        body=doc.get('template',doc)['body'].encode()
        self.send_response(200)
        self.send_header('Content-Type','text/plain; charset=utf-8')
        self.send_header('Content-Length',str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def do_POST(self):
        match=re.fullmatch(r'/([a-zA-Z0-9_-]{1,64})/([1-5][0-9]{2})',self.path)
        if not match or match[1] not in registry:
            self.send_error(404)
            return
        name,status=match.groups()
        ts=now()
        ident=uuid.uuid4().hex
        with lock:
            invocations.appendleft(dict(id=ident,functionName=name,projectId=project,executionId=ident,
                timestamp=ts,ingestedAt=ts,eventType='Invocation',truncated=False,
                level='error' if status[0]=='5' else 'warn' if status[0]=='4' else 'info',
                message=name+' · HTTP '+status))
        if read(repo/'runtime.json',{}).get('values',{}).get('services.logs')=='true':
            import socket
            try:
                with socket.socket(socket.AF_INET,socket.SOCK_DGRAM) as sock:
                    payload=dict(event_message=name+' HTTP '+status,metadata=dict(project_ref='default',execution_id=ident))
                    sock.sendto(json.dumps(payload).encode(),('vector',9158))
            except OSError:pass
        self.send_response(204)
        self.end_headers()

receiver=http.server.HTTPServer(('0.0.0.0',9157),InvocationReceiver)
threading.Thread(target=receiver.serve_forever,daemon=True).start()
def log_page(req):
    name=req['name']
    require(name in registry)
    q=req['logQuery']
    def cursor(row):
        data=json.dumps(dict(timestamp=row['timestamp'],id=row['id'])).encode()
        return base64.urlsafe_b64encode(data).decode().rstrip('=')
    rows=[r for r in invocations if r['functionName']==name and (not q['level'] or q['level']==r['level']) and q['search'].lower() in r['message'].lower()]
    for key in ['before','after']:
        if q[key]:
            point=json.loads(base64.urlsafe_b64decode(q[key]+'==='))
            rows=[r for r in rows if (r['timestamp'],r['id'])!=(point['timestamp'],point['id']) and ((r['timestamp'],r['id'])<(point['timestamp'],point['id']))==(key=='before')]
    n=q['limit']
    page=rows[-n:] if q['after'] else rows[:n]
    return dict(logPage=dict(logs=page,olderCursor=cursor(page[-1]) if page and len(rows)>n and not q['after'] else '',
        newerCursor=cursor(page[0]) if page else q['after'],hasMoreNewer=bool(q['after'] and len(rows)>n),
        health=dict(status='healthy',dropped=0,rejected=0,detail='Recent invocations'),serverTime=now()))
