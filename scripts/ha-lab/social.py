"""Disposable strict-sync OAuth exercise with optional control-plane faults."""
import argparse
from contextlib import nullcontext
import base64
import hashlib
import hmac
import json
import os
from pathlib import Path
import secrets
import signal
import subprocess
import sys
import tempfile
import time
from urllib.parse import parse_qs, urlencode, urlsplit

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
from fixture import AUTH, AUTH_ID, REST, Docker, archive, dependencies, inputs
from scenarios import Lab, require, wait


STANDARD = "supabase/gotrue:v2.189.0"
STANDARD_ID = "sha256:385184459f57569c54c25209f51f3b2be99ddd7c4ce9e3555b5d3eea8447b7cf"


class SocialDocker(Docker):
    control = None

    def command(self, *args, **kwargs):
        if self.control and args[0]=="create" and self.name+"-social-login" in args:
            ctl=self.control
            require(ctl.d.owned_volume(ctl.ipc),"invalid temporary Manager socket volume")
            args=("create","--mount","type=volume,src="+ctl.ipc+",dst=/run/social,readonly",*args[1:])
        if args[0] == "create" and any(self.name + "-" + role in args for role in ("social-auth","social-peer")):
            args = ("create", "--add-host=login.example.test:192.0.2.10", *args[1:])
        return super().command(*args, **kwargs)


def enc(data):
    return base64.urlsafe_b64encode(data).decode().rstrip("=")


PLATFORMS = {"wechat":"open.weixin.qq.com", "weibo":"api.weibo.com",
             "alipay":"openauth.alipay.com", "taobao":"oauth.taobao.com", "douyin":"open.douyin.com", "tiktok":"www.tiktok.com"}


def run(d, lab, root, standard, provider, browser, sdk, multi):
    print("Testing", provider, flush=True)
    lab.start_database()
    wait("strict synchronous replication", lambda: lab.sync("pg-a"))
    probe = d.command("inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", d.containers["probe"])
    cert = (root / "server.crt").read_bytes()
    files = {"tmp/server.crt": cert}
    d.command("cp", "-", d.containers["probe"] + ":/", payload=archive(files))
    secret = secrets.token_hex(24)
    sig = enc(b'{"alg":"HS256","typ":"JWT"}')+"."+enc(json.dumps({"role":"service_role","exp":int(time.time())+300}).encode())
    token = sig+"."+enc(hmac.new(lab.jwt.encode(),sig.encode(),hashlib.sha256).digest())
    bundle = {**files, "tmp/server.key": (root / "server.key").read_bytes(), "tmp/lab": (root / "lab").read_bytes()}
    launch = "chmod 700 /tmp/lab; exec /tmp/lab"
    d.create("social-login", launch, bundle, env={"LAB_PROVIDER":"multi" if multi else provider,"USE_MANAGER":"1" if d.control else "0","SSL_CERT_FILE":"/tmp/server.crt","PROBE_JWT":token,"SECRET":secret})
    login_ip = d.command("inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", d.containers["social-login"])
    def edge(role):
        d.create(role,launch,bundle,env={"EDGE":"1","PROBE":probe,"LOGIN":login_ip},aliases=("social-edge",))
    edge("edge-a")
    auth_env = {"GOTRUE_API_HOST": "0.0.0.0", "GOTRUE_API_PORT": "9999",
             "GOTRUE_DB_DRIVER": "postgres", "GOTRUE_DB_DATABASE_URL": "postgres://supabase_auth_admin:" +
             lab.password + "@writer:5432/postgres?sslmode=disable&target_session_attrs=read-write",
             "GOTRUE_JWT_SECRET": lab.jwt, "GOTRUE_JWT_DEFAULT_GROUP_NAME": "authenticated",
             "GOTRUE_JWT_AUD": "authenticated", "GOTRUE_JWT_ADMIN_ROLES": "service_role",
             "GOTRUE_SITE_URL": "https://app.example.test", "API_EXTERNAL_URL": "https://api.example.test/auth/v1",
             "SSL_CERT_FILE": "/tmp/server.crt", "HTTPS_PROXY": "http://social-edge:3128"}
    if standard or multi:
        auth_env.update(GOTRUE_SECURITY_MANUAL_LINKING_ENABLED="true", GOTRUE_EXTERNAL_EMAIL_ENABLED="true",
                        GOTRUE_MAILER_AUTOCONFIRM="true", GOTRUE_EXTERNAL_GITHUB_ENABLED="true",
                        GOTRUE_EXTERNAL_GITHUB_CLIENT_ID="fixture-existing", GOTRUE_EXTERNAL_GITHUB_SECRET=secrets.token_urlsafe(24),
                        GOTRUE_EXTERNAL_GITHUB_REDIRECT_URI="https://api.example.test/auth/v1/callback")
    if browser:
        auth_env["GOTRUE_URI_ALLOW_LIST"] = ",".join(f"http://127.0.0.1:{browser.server_port}/auth/{path}" for path in ("callback","link/callback"))
    roles = ("social-auth",) if standard else ("social-auth", "social-peer")
    for role in roles:
        d.create(role, "exec auth", files, image=STANDARD if standard else AUTH, env=auth_env)
        wait(role, lambda: d.run("probe", "curl", "-fsS", "http://"+role+":9999/health", optional=True), limit=25)
    auth = "http://social-auth:9999"
    peer = auth if standard else "http://social-peer:9999"
    login = "https://login.example.test/"+provider+"/ha.0123456789abcdef0123456789abcdef"
    admin = "https://admin.example.test/auth/v1/admin/custom-providers"
    def call(url, port=443, headers=(), data=None, status=(200,201,302,303), method=None):
        host = urlsplit(url).hostname
        require(host in ("social-auth","social-peer","rest","login.example.test","admin.example.test"), "unexpected destination")
        backend = "social-edge" if port==8443 else "social-login"
        opts = ["--connect-to", f"{host}:443:{backend}:{port}", "--cacert", "/tmp/server.crt"]
        if method:
            opts += ["-X", method]
        if data is not None:
            opts += ["-H", "Content-Type: application/json", "--data-binary", "@-"]
        result = d.run("probe", "curl", "-sS", "--max-time", "100", *opts, *headers,
                       "-w", "\\n%{http_code} %{redirect_url}", url,
                       payload=json.dumps(data).encode() if data is not None else None,timeout=105)
        body, meta = result.rsplit("\n",1) if "\n" in result else ("",result)
        code, _, dest = meta.partition(" ")
        if not code.isdigit() or int(code) not in status:
            print("Stage",urlsplit(url).path,"status",code[:3],flush=True)
            for msg in ["private network addresses","validation_failed","invalid_client","invalid_request","unexpected_failure","invalid_grant","not allowed"]:
                if msg in body:
                    print(msg,flush=True)
        require(int(code) in status, f"unexpected {host} status {code}")
        return dest or body

    # Check GoTrue's redirect only. Never follow it to an external provider.
    def builtin(endpoint):
        dest=urlsplit(call(endpoint+"/authorize?provider=github",status=(302,303)))
        params=parse_qs(dest.query)
        require(dest.scheme=="https" and dest.netloc=="github.com" and dest.path=="/login/oauth/authorize"
                and params.get("client_id")==["fixture-existing"] and params.get("state")
                and params.get("redirect_uri")==["https://api.example.test/auth/v1/callback"],"built-in OAuth redirect changed")
    if standard or multi:
        credentials={"email":"owner@example.test","password":secrets.token_urlsafe(24)}
        account=json.loads(call(auth+"/signup",data=credentials))
        owner=account["user"]["id"]
        builtin(auth)

    call(admin,8443,status=(403,))
    call(admin.replace("custom-providers","users"),8443,("-H","Authorization: Bearer invalid"),status=(403,))
    sig = enc(b'{"alg":"HS256","typ":"JWT"}')+"."+enc(json.dumps({"role":"service_role","exp":int(time.time())+60}).encode())
    jwt = sig+"."+enc(hmac.new(lab.jwt.encode(),sig.encode(),hashlib.sha256).digest())
    header = ("-H","Authorization: Bearer "+jwt)
    for name in (PLATFORMS if multi else [provider]):
        base=login.replace("/"+provider+"/","/"+name+"/")
        call(admin,8443,header,dict(identifier="custom:"+name,name=name,provider_type="oauth2",
             client_id="client",client_secret=secret,authorization_url=base+"/authorize",token_url=base+"/token",
             userinfo_url=base+"/userinfo",email_optional=True,enabled=True))
        require(json.loads(call(admin+"/custom:"+name,8443,header))["client_id"]=="client","provider mismatch")
    print("Private admin registration verified",flush=True)

    def authorize(query):
        loc = call(auth+"/authorize?"+query)
        require(loc.startswith(login+"/authorize?"), "unexpected authorization URL")
        qr = call(loc,4443)
        require(urlsplit(qr).hostname==PLATFORMS[provider], "unexpected mock flow")
        return parse_qs(urlsplit(qr).query)["state"][0]

    def begin():
        verifier = secrets.token_urlsafe(48)
        query = "provider=custom:"+provider+"&code_challenge_method=s256&code_challenge="+enc(hashlib.sha256(verifier.encode()).digest())
        return verifier,authorize(query)

    def callback(state, code="fixture", expected="https://app.example.test"):
        cb=login+"/callback?"+urlencode({"auth_code" if provider=="alipay" else "code":code,"state":state})
        dest=call(cb,4444)
        call(cb,4444,status=(400,))
        require(dest.startswith("https://api.example.test/auth/v1/callback?"),"invalid callback")
        redirect=call(peer+"/callback?"+urlsplit(dest).query)
        parts=parse_qs(urlsplit(redirect).query)
        if "code" not in parts:
            # Only print known categories. Descriptions and server logs may contain credentials.
            detail = " ".join(parts.get("error_description", [])).lower()
            categories = ("database", "connection", "flow state", "exchange", "provider",
                          "oauth", "timeout", "user", "expired", "unexpected failure")
            print("Callback failure", [name for name in categories if name in detail],
                  "gateway code present", "code" in parse_qs(urlsplit(dest).query),
                  "tunnel",d.run("edge-b","cat","/tmp/tunnel",optional=True),flush=True)
        require(redirect.split("?")[0].rstrip("/")==expected and "code" in parts,"GoTrue did not issue PKCE code")
        return redirect

    def finish(flow,code="fixture",allow_email=False):
        verifier,state=flow
        parts=parse_qs(urlsplit(callback(state, code)).query)
        session=json.loads(call(auth+"/token?grant_type=pkce",data=dict(auth_code=parts["code"][0],code_verifier=verifier)))
        user=json.loads(call(auth+"/user",headers=("-H","Authorization: Bearer "+session["access_token"])))
        require(user["id"]==session["user"]["id"],"user mismatch")
        require(allow_email or not user.get("email"),"mock login unexpectedly assigned an email")
        if code != "no-profile":
            name = provider + "-" + code
            avatar = "https://cdn.example.test/" + name + ".jpg"
            identity = next(i for i in user["identities"] if i["provider"] == "custom:" + provider)
            for profile in (session["user"]["user_metadata"], user["user_metadata"], identity["identity_data"]):
                require(all(profile.get(key) == name for key in ("name", "nickname", "full_name")),
                        "missing or mismatched nickname")
                require(all(profile.get(key) == avatar for key in ("picture", "avatar_url")),
                        "missing or mismatched avatar")
            require("mock-" not in json.dumps(user), "platform token reached user data")
        return session
    if provider == "douyin":
        original = finish(begin(), "no-profile")["user"]
        require(not original["user_metadata"].get("nickname"), "unexpected initial profile")
    first=finish(begin())
    uid,refresh=first["user"]["id"],first["refresh_token"]
    if provider == "douyin":
        require(uid == original["id"], "profile backfill created a new account")
        degraded = finish(begin(), "no-profile")["user"]
        require(degraded["id"] == uid and degraded["user_metadata"].get("avatar_url") == first["user"]["user_metadata"]["avatar_url"],
                "temporary profile failure lost the account or avatar")
        print("Douyin profile backfill and unavailable profile verified", flush=True)
    d.run("edge-a","test","-f","/tmp/tunnel")
    lab.sql("pg-a", """
    CREATE TABLE public.social_rows (id int PRIMARY KEY, owner_id uuid NOT NULL, note text NOT NULL);
    ALTER TABLE public.social_rows ENABLE ROW LEVEL SECURITY;
    GRANT SELECT,INSERT,UPDATE,DELETE ON public.social_rows TO authenticated;
    CREATE POLICY own ON public.social_rows FOR ALL TO authenticated
       USING(owner_id=auth.uid()) WITH CHECK(owner_id=auth.uid());
    """)
    d.create("rest",[],env={
        "PGRST_DB_URI":"postgres://authenticator:"+lab.password+"@writer-a:5432,writer-b:5432/postgres?target_session_attrs=read-write",
        "PGRST_DB_ANON_ROLE":"anon","PGRST_DB_SCHEMAS":"public","PGRST_DB_POOL":"3",
        "PGRST_JWT_SECRET":lab.jwt,"PGRST_DB_USE_LEGACY_GUCS":"false","PGRST_LOG_LEVEL":"warn"
    },image=REST,entry="postgrest",memory=192)
    def rows(session,query="",data=None,method=None,status=(200,201)):
        return json.loads(call("http://rest:3000/social_rows"+query,headers=("-H","Authorization: Bearer "+session["access_token"],
            "-H","Prefer: return=representation"),data=data,method=method,status=status))
    edge("edge-b")
    ips = [d.command("inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}",
                     d.containers[role]) for role in ("edge-a", "edge-b")]
    d.command("cp","-",d.containers["social-login"]+":/",payload=archive({"tmp/edges":",".join(ips).encode()}))
    d.act("kill","edge-a")
    require(d.state("edge-a")=="exited","first edge still running")
    second=finish(begin(),"second")
    d.run("edge-b","test","-f","/tmp/tunnel")
    other=second["user"]["id"]
    require(uid!=other,"mock identities merged")
    one=dict(id=1,owner_id=uid,note="first")
    two=dict(id=2,owner_id=other,note="second")
    require(rows(first,data=one)==[one] and rows(second,data=two)==[two],"own inserts")
    require(rows(first)==[one] and rows(second)==[two],"read isolation")
    rows(second,data=dict(one,id=3),status=(403,))
    rows(first,"?id=eq.1",{"owner_id":other},"PATCH",(403,))
    require(rows(second,"?id=eq.1",{"note":"wrong"},"PATCH")==[],"cross update")
    require(rows(first,"?id=eq.2",method="DELETE")==[],"cross delete")
    require(d.run("social-login","test","!","-e","/tmp/blocked",optional=True) is not None,"unexpected pre-election outage")
    print("Two-user RLS and edge takeover verified",flush=True)
    if browser:
        from social_browser import check
        check(browser, sdk, provider, uid,
              lambda query, expected: callback(authorize(query), expected=expected),
              lambda grant, data: call(auth+"/token?grant_type="+grant,data=data), root,
              (call, auth, login, callback) if standard or multi else None)
    if standard or multi:
        require(finish(begin())["user"]["id"]==uid,"identity changed after repeat login")
        renewed=json.loads(call(auth+"/token?grant_type=refresh_token",data={"refresh_token":refresh}))
        require(renewed["user"]["id"]==uid and rows(renewed)==[one],"refresh isolation")
        builtin(peer)
        require(rows(account)==[], "existing email session lost isolation")
        bearer=("-H","Authorization: Bearer "+account["access_token"])
        def identities():
            user=json.loads(call(auth+"/user",headers=bearer))
            require(user["id"]==owner,"owner changed")
            return user["identities"]
        def link(code):
            verifier=secrets.token_urlsafe(48)
            challenge=enc(hashlib.sha256(verifier.encode()).digest())
            loc=json.loads(call(auth+"/user/identities/authorize?provider=custom:"+provider+
                         "&skip_http_redirect=true&code_challenge_method=s256&code_challenge="+challenge,headers=bearer))["url"]
            require(loc.startswith(login+"/authorize?"),"bad link destination")
            qr=call(loc,4443)
            state=parse_qs(urlsplit(qr).query)["state"][0]
            dest=call(login+"/callback?"+urlencode({"auth_code" if provider=="alipay" else "code":code,"state":state}),4444)
            redirect=call(peer+"/callback?"+urlsplit(dest).query)
            result=parse_qs(urlsplit(redirect).query)

            if "code" in result:
                linked=json.loads(call(auth+"/token?grant_type=pkce",data=dict(auth_code=result["code"][0],code_verifier=verifier)))
                require(linked["user"]["id"]==owner,"link changed owner")
            return result
        denied=link("fixture")
        require(denied.get("error_code")==["identity_already_exists"] and len(identities())==1,"identity conflict not rejected")
        original, original_login = provider, login
        selected = list(PLATFORMS) if multi else [provider]
        for provider in selected:
            login=original_login.replace("/"+original+"/","/"+provider+"/")
            require("code" in link("link"),"link callback failed")
        after=identities()
        require(sorted(i["provider"] for i in after)==sorted(["email"]+["custom:"+c for c in selected]),
                "linked provider set mismatch")
        if multi:
            for provider in selected:
                login=original_login.replace("/"+original+"/","/"+provider+"/")
                session=finish(begin(),"link",allow_email=True)
                require(session["user"]["id"]==owner and rows(session)==[],"linked identity or RLS mismatch")
            print("Six providers concurrently linked to one email owner, login and RLS verified",flush=True)
        for provider in selected:
            linked=next(i for i in after if i["provider"]=="custom:"+provider)
            call(auth+"/user/identities/"+linked["identity_id"],headers=bearer,method="DELETE",status=(200,204))
            require({i["provider"] for i in identities()}=={"email"}|{"custom:"+c for c in selected[selected.index(provider)+1:]},"unlink changed unrelated identity")
        provider,login=original,original_login
        require([i["provider"] for i in identities()]==["email"],"unlink changed primary identity")
        require(finish(begin())["user"]["id"]==uid,"conflict transferred original user")
        for grant, payload in (("refresh_token", {"refresh_token":account["refresh_token"]}), ("password", credentials)):
            existing=json.loads(call(peer+"/token?grant_type="+grant,data=payload))
            require(existing["user"]["id"]==owner and rows(existing)==[], "existing email account changed")
        builtin(peer)
        print("Pre-existing email session, password login, refresh, RLS and built-in OAuth redirect verified",flush=True)
        print("Identity conflict, link and unlink verified",flush=True)
        report=(HERE.parents[1]/"apps/web/src/features/authentication/social-audit.sql").read_text()
        wrapped="BEGIN READ ONLY; SET LOCAL statement_timeout='5s'; SELECT coalesce(json_agg(report),'[]'::json) FROM ("+report.strip().removesuffix(";")+") report; COMMIT;"
        aggregate=json.loads(lab.sql("pg-a",wrapped))
        require({row["provider"] for row in aggregate}=={"custom:"+name for name in selected},"unexpected aggregate channels")
        metrics=lab.sql("pg-a",report)
        totals=[row.split("|") for row in metrics.splitlines()]
        require(totals and all(len(row)==6 and row[1] in ["custom:"+c for c in selected] for row in totals),
                "audit report scope")
        require(sum(int(row[2]) for row in totals)>=3 and sum(int(row[5]) for row in totals)>=1,
                "missing login or unlink events")
        print("GoTrue audit report verified",flush=True)
        print("GoTrue PKCE, repeat login, refresh and RLS verified",flush=True)
        return
    pending=begin()
    target=wait("synchronous standby",lambda:lab.sync("pg-a"))
    start=time.monotonic()
    if d.control:
        d.control.fault(d)
    else:
        d.act("kill","pg-a")
    require(d.state("pg-a")=="exited","old primary not fenced")
    require(lab.role(target)!="primary","promotion finished before callback")
    recovered=finish(pending)
    d.run("social-login","test","-f","/tmp/blocked")
    print("Election callback resumed",flush=True)
    wait("promotion",lambda:lab.stable(target,("pg-b","pg-c")) and lab.sync(target),limit=110)
    require(recovered["user"]["id"]==uid,"identity changed after promotion")
    renewed=json.loads(call(peer+"/token?grant_type=refresh_token",data={"refresh_token":refresh}))
    require(renewed["user"]["id"]==uid,"old session failed to refresh after promotion")
    require(rows(renewed)==[one] and rows(second)==[two],"RLS after promotion")
    require(lab.sql(target,f"SELECT count(*) FROM auth.identities WHERE provider='custom:{provider}';")=="2","duplicate identity")
    print(json.dumps({"leader":target,"elapsedSeconds":round(time.monotonic()-start,2),"refreshed":True,"sameUser":True,"replayDenied":True,"rls":True,"edgeFailover":True,"callbackResumed":True}))


def main():
    os.umask(0o077)
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("cache",type=Path)
    modes=parser.add_mutually_exclusive_group()
    modes.add_argument("--joint",action="store_true",help="stop the database, Manager, one frontend and the independent grant leader together")
    modes.add_argument("--standard",action="store_true",help="single standard Auth against the same database fixture, without a database fault")
    parser.add_argument("--provider",choices=PLATFORMS,default="wechat")
    parser.add_argument("--browser-sdk",type=Path,help="path to the local Supabase JS UMD bundle")
    parser.add_argument("--multi",action="store_true",help="bind all providers to one owner without injecting a database fault")
    args=parser.parse_args()
    if args.multi and args.joint:
        parser.error("choose either multi-identity or joint fault mode")
    if args.browser_sdk:
        from http.server import ThreadingHTTPServer
        if not args.browser_sdk.is_file():
            parser.error("SDK bundle not found")
    pg,etcd=inputs(dependencies(args.cache))
    images={STANDARD:STANDARD_ID} if args.standard else {AUTH:AUTH_ID}
    d=SocialDocker("sbi-ha-"+secrets.token_hex(12),images)
    d.verify()
    with tempfile.TemporaryDirectory() as tmp:
        root=Path(tmp)
        subprocess.run(["go","build","-tags","sociallab","-o",str(root/"lab"),"./apps/manager/cmd/social-lab"],
                       cwd=HERE.parents[1],env={**os.environ,"GOOS":"linux","GOARCH":"arm64","CGO_ENABLED":"0"},check=True)
        subprocess.run(["openssl","req","-x509","-newkey","rsa:2048","-nodes","-days","1","-subj","/CN=login.example.test",
                        "-addext","subjectAltName=DNS:login.example.test,DNS:admin.example.test,DNS:manager.example.test","-keyout","server.key","-out","server.crt"],
                       cwd=root,stderr=subprocess.DEVNULL,check=True)
        signal.signal(signal.SIGTERM,lambda *_:sys.exit(1))
        try:
            if args.joint:
                from manager_joint import Control
                d.control=Control(pg,etcd)
                d.control.start(root)
            with (ThreadingHTTPServer(("127.0.0.1",0),None) if args.browser_sdk else nullcontext()) as browser:
                run(d,Lab(d,pg,etcd,policy="strict_sync"),root,args.standard,args.provider,browser,args.browser_sdk,args.multi)
        finally:
            try:
                d.cleanup()
            finally:
                if d.control:
                    d.control.d.cleanup()

if __name__=="__main__":
    main()
