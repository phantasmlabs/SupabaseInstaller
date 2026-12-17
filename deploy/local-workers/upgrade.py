"""Refresh the controller without replacing the active compose file or secrets."""
from pathlib import Path
p=Path('controller.py')
src=p.read_text()
start=src.index('def runtime_settings(req):')
if '# The controller and host reconciler' in src:
    start=src.index('# The controller and host reconciler')
src=src[:start]+Path('settings.py').read_text()+'\n'+src[src.index('def handle(req):'):]
src=src.replace("version=digest([reg,'settings-v1'])","version=digest([reg,'settings-v2'])")
if 'HA_VERIFY_JWT' not in src:
    src=src.replace("script=data['main.index.ts']", """script=data['main.index.ts'].replace('async function authorized(req){','async function authorized(req){ if(Deno.env.get("HA_VERIFY_JWT")==="false") return true;')""")
compile(src,'controller.py','exec')
p.write_text(src)
src=src.replace('def handle(req):',Path('invocations.py').read_text()+'\ndef handle(req):')
if 'log_page(req)' in src and 'return log_page(req)' not in src:
    src=src.replace("    if a=='settings':","    if a=='logs':return log_page(req)\n    if a=='settings':")
if 'controller:9157' not in src:
    src=src.replace("settings-v2","settings-v3")
    script="""script=script.replace(' if(!await authorized(req))', ''' const record = (response) => {
    fetch("http://controller:9157/"+name+"/"+response.status,{method:"POST",signal:AbortSignal.timeout(1000)}).catch(()=>{})
    return response
 }
 if(!await authorized(req))''').replace('return new Response("Unauthorized",{','return record(new Response("Unauthorized",{').replace('\\n })\\n try {','\\n }))\\n try {').replace('return await worker.fetch(req)','return record(await worker.fetch(req))').replace('return new Response(null,{status:502})','return record(new Response(null,{status:502}))')"""
    src=src.replace("            (tmp/'main/index.ts').write_text(script)",'            '+script+"\n            (tmp/'main/index.ts').write_text(script)")
compile(src,'controller.py','exec')
p.write_text(src)

if "def active_roles" not in src:
    src=src.replace('def handle(req):', """def active_roles():
    values=read(repo/'runtime.json',{}).get('values',{})
    return {name:values.get('services.'+name,'true')=='true' for name in ('auth','storage','rest','functions','gateway','database','manager','realtime','supavisor')}

def handle(req):""")
    src=src.replace("if a=='services':return dict(services=dict(database=True,auth=True,storage=True,functions=True,rest=True,gateway=True))","if a=='services':return dict(services=active_roles())")
    src=src.replace("    roles=dict(auth=", "    enabled=active_roles()\n    roles=dict(auth=").replace("if f'{k}-{i}' in up]", "if enabled[v] and f'{k}-{i}' in up]").replace("ready=len(workloads)==len(roles)", "ready=len(workloads)==sum(enabled[v] for v in roles.values())").replace("role=v,desired=desired,ready=sum","role=v,desired=desired if enabled[v] else 0,ready=sum")
src=src.replace("    if a=='logs':return log_page(req)", """    if a=='clearLogs':
        count=len(invocations)
        invocations.clear()
        return dict(cleared=dict(deletedLogs=count,deletedSnapshotFiles=0))
    if a=='logs':return log_page(req)""") if "if a=='clearLogs'" not in src else src
compile(src,'controller.py','exec')
p.write_text(src)
gateway=Path('gateway.cfg')
if 'monitor-uri' not in gateway.read_text():
    gateway.write_text(gateway.read_text().replace('  bind :8088','  bind :8088\n  monitor-uri /gateway-health'))
entry=Path('entry.cfg')
entry.write_text(entry.read_text().replace('GET /auth/v1/health','GET /gateway-health'))

src=src.replace("return dict(functions=[dict(name=", "return dict(services=active_roles(),functions=[dict(name=")
p.write_text(src)
if "for prefix,role in [('rt','realtime')" not in src:
    src=src.replace("    services.append(dict(role='database'", """    for prefix,role in [('rt','realtime'),('pool','supavisor')]:
        ready=0
        if enabled[role]:
            import socket
            for i in (1,2):
                try:
                    with socket.create_connection((prefix+'-'+str(i),4000),timeout=.35):ready+=1
                except OSError:pass
        services.append(dict(role=role,desired=2 if enabled[role] else 0,ready=ready,managed=False))
    services.append(dict(role='database'""")
compile(src,'controller.py','exec')
p.write_text(src)
