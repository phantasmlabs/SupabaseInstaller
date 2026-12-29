# The controller and host reconciler use the same explicit allowlist.
# Values are (GoTrue suffix, default, optional inclusive integer bounds).
AUTH_FIELDS = {
    'manualLinking': ('SECURITY_MANUAL_LINKING_ENABLED', False),
    'anonymousSignIn': ('EXTERNAL_ANONYMOUS_USERS_ENABLED', False),
    'jwtExpiry': ('JWT_EXP', 3600, 1, 604800),
    'email.enabled': ('EXTERNAL_EMAIL_ENABLED', True),
    'email.secureEmailChange': ('MAILER_SECURE_EMAIL_CHANGE_ENABLED', False),
    'email.securePasswordChange': ('SECURITY_UPDATE_PASSWORD_REQUIRE_REAUTHENTICATION', False),
    'email.requireCurrentPassword': ('SECURITY_UPDATE_PASSWORD_REQUIRE_CURRENT_PASSWORD', False),
    'email.preventLeakedPasswords': ('PASSWORD_HIBP_ENABLED', False),
    'email.minimumPasswordLength': ('PASSWORD_MIN_LENGTH', 6, 6, 72),
    'email.emailOtpExpiration': ('MAILER_OTP_EXP', 3600, 60, 86400),
    'email.emailOtpLength': ('MAILER_OTP_LENGTH', 8, 6, 10),
    'rateLimits.smsSent': ('RATE_LIMIT_SMS_SENT', 30, 1, 1000000),
    'rateLimits.tokenRefresh': ('RATE_LIMIT_TOKEN_REFRESH', 150, 1, 1000000),
    'rateLimits.tokenVerification': ('RATE_LIMIT_VERIFY', 30, 1, 1000000),
    'rateLimits.anonymousUsers': ('RATE_LIMIT_ANONYMOUS_USERS', 30, 1, 1000000),
    'rateLimits.signupsAndSignins': ('RATE_LIMIT_OTP', 30, 1, 1000000),
    'mfa.totpVerifyEnabled': ('MFA_TOTP_VERIFY_ENABLED', True),
    'mfa.phoneEnrollEnabled': ('MFA_PHONE_ENROLL_ENABLED', False),
    'mfa.phoneVerifyEnabled': ('MFA_PHONE_VERIFY_ENABLED', False),
    'mfa.maxEnrolledFactors': ('MFA_MAX_ENROLLED_FACTORS', 10, 1, 100),
    'mfa.phoneOtpLength': ('MFA_PHONE_OTP_LENGTH', 6, 4, 10),
}

OAUTH = set('apple azure bitbucket discord facebook figma github gitlab google kakao keycloak linkedin_oidc notion slack_oidc snapchat spotify twitch twitter workos zoom'.split())
PHONE = {'twilio': ('AUTH_TOKEN', {'accountSid':'ACCOUNT_SID','messageServiceSid':'MESSAGE_SERVICE_SID','verifySid':'VERIFY_MESSAGE_SERVICE_SID'}),
         'messagebird': ('ACCESS_KEY',{'originator':'ORIGINATOR'}),'textlocal': ('API_KEY',{'sender':'SENDER'})}
SPECIAL = {'azure':'tenantUrl','github':'enterpriseUrl','gitlab':'selfHostedUrl','keycloak':'realmUrl'}

def channel_config(config,key,value):
    import json
    from urllib.parse import urlsplit
    data=json.loads(value)
    require(isinstance(data,dict) and type(data.get('enabled')) is bool)
    enabled=data['enabled']
    secret='password' if key=='smtp' else 'secret'
    saved=config.setdefault('private',{})
    command=data.get(secret,{})
    action=command.get('action','')
    require(action in ('','retain','replace','remove'))
    if action=='replace':
        replacement=command['value']
        require(isinstance(replacement,str) and 0<len(replacement)<=3072 and '\x00' not in replacement)
        saved[key]=replacement
    elif action=='remove':saved.pop(key,None)
    def field(name,source=data):
        v=source.get(name,'')
        require(isinstance(v,str) and len(v)<=512 and not any(ord(c)<32 for c in v))
        return v
    public={'enabled':enabled,secret+'Set':key in saved,secret:{'action':''}}
    if key=='smtp':
        public.update({k:field(k) for k in ['host','username','senderEmail','senderName']})
        port=data.get('port',587)
        require(type(port) is int and 1<=port<=65535)
        public['port']=port
        require(not enabled or (public['host'] and '@' in public['senderEmail']))
    elif key=='captcha':
        import re
        provider,site=field('provider'),field('siteKey')
        require(provider in ('turnstile','hcaptcha'))
        require((not enabled and not site) or re.fullmatch('[A-Za-z0-9_-]{1,256}',site))
        previous=json.loads(config['values'].get(key,'{}'))
        if key in saved and action!='replace':
            require(previous.get('provider',provider)==provider)
        if key in saved:
            require(saved[key].strip() and len(saved[key])<=2048 and not any(x in saved[key] for x in '\n\r') and saved[key]!=site)
        require(not enabled or key in saved)
        public.update(provider=provider,siteKey=site)
    elif key=='phone':
        provider=field('provider')
        require(provider in PHONE or (not enabled and not provider))
        fields={k:field(k,data.get('fields',{})) for k in PHONE[provider][1]} if provider else {}
        require(not enabled or (key in saved and any(fields.values())))
        public.update(provider=provider,fields=fields)
    else:
        require(key.startswith('oauth.') and key[6:] in OAUTH)
        public.update(clientId=field('clientId'),fields={})
        require(not enabled or (public['clientId'] and key in saved))
        special=SPECIAL.get(key[6:])
        if special:
            url=field(special,data.get('fields',{}))
            if url:require(urlsplit(url).scheme=='https' and urlsplit(url).hostname)
            public['fields'][special]=url
    config['values'][key]=json.dumps(public)

MAIL = {'templates.'+k for k in ['confirmation','invite','magicLink','emailChange','recovery','reauthentication']} | {'notifications.'+k for k in ['passwordChanged','emailChanged','phoneChanged','identityLinked','identityUnlinked','mfaFactorEnrolled','mfaFactorUnenrolled']}

def mail_config(config,key,value):
    require(key[7:] in MAIL)
    raw=json.loads(value)
    tmpl=raw
    if key.startswith('mailer.notifications.'):
        require(type(raw['enabled']) is bool)
        tmpl=raw['template']
    require(len(tmpl['subject'])<=255 and not re.search(r'[\r\n]',tmpl['subject']) and 0<len(tmpl['body'])<=32768)
    for field in ['subject','body']:
        clean=re.sub(r'{{\s*\.(ConfirmationURL|Token|TokenHash|SiteURL|Email|Data|RedirectTo)\s*}}','',tmpl[field])
        require('{{' not in clean and '}}' not in clean)
    config['values'][key]=value

def channel_environment(state):
    import json
    result={}
    for key,value in state['values'].items():
        if key.startswith('mailer.') and key[7:] in MAIL:
            import re
            field=re.sub(r'([A-Z])',r'_\1',key.split('.')[2]).upper()
            data=json.loads(value)
            if key.startswith('mailer.notifications.'):
                result['MAILER_NOTIFICATIONS_'+field+'_ENABLED']=str(data['enabled']).lower()
                data=data['template']
                field+='_NOTIFICATION'
            result['MAILER_SUBJECTS_'+field]=data['subject']
            result['MAILER_TEMPLATES_'+field]='http://controller:9157/mail/'+key[7:]
            continue
        if key not in ('phone','smtp','captcha') and not key.startswith('oauth.'):continue
        data=json.loads(value)
        if not data['enabled']:continue
        secret=state.get('private',{}).get(key,'')
        if key=='smtp':
            result.update(SMTP_HOST=data['host'],SMTP_PORT=str(data['port']),SMTP_SENDER_NAME=data['senderName'],SMTP_ADMIN_EMAIL=data['senderEmail'],SMTP_USER=data['username'],SMTP_PASS=secret)
        elif key=='captcha':
            result.update(SECURITY_CAPTCHA_ENABLED='true',SECURITY_CAPTCHA_PROVIDER=data['provider'],SECURITY_CAPTCHA_SECRET=secret)
        elif key=='phone':
            provider=data['provider']
            suffix,fields=PHONE[provider]
            prefix='SMS_'+provider.upper()+'_'
            result.update(EXTERNAL_PHONE_ENABLED='true',SMS_PROVIDER=provider)
            result[prefix+suffix]=secret
            for name,suffix in fields.items():result[prefix+suffix]=data['fields'][name]
        else:
            prefix='EXTERNAL_'+key[6:].upper()+'_'
            result.update({prefix+'ENABLED':'true',prefix+'CLIENT_ID':data['clientId'],prefix+'SECRET':secret,prefix+'REDIRECT_URI':state['values'].get('publicBase','http://127.0.0.1:18089')+'/auth/v1/callback'})
            for url in data['fields'].values():
                if url:result[prefix+'URL']=url
    return {'GOTRUE_'+k:v.replace('$','$$') for k,v in result.items()}

EXTRA_FIELDS = {
    'realtime.maxConnections':('rt','MAX_CONNECTIONS',200,100000),
    'realtime.databasePoolSize':('rt','DB_POOL_SIZE',5,15),
    'realtime.logLevel':('rt','LOG_LEVEL','info',None),
    'pooler.poolSize':('pool','POOLER_DEFAULT_POOL_SIZE',10,25),
    'pooler.maxClientConnections':('pool','POOLER_MAX_CLIENT_CONN',100,10000),
    'pooler.internalDbPoolSize':('pool','DB_POOL_SIZE',3,10),
}

def configure_storage(config, raw):
    from urllib.parse import urlsplit
    data=json.loads(raw)
    require(isinstance(data,dict))
    backend=data.get('backend')
    require(backend in ('local','aws-s3','s3','r2'))
    fields=('bucket','region','endpoint','accountId','accessKeyId')
    public={k:data.get(k,'') for k in fields}
    require(all(isinstance(v,str) and len(v)<=512 and not re.search(r'[\s$\x00-\x1f]',v) for v in public.values()))
    public.update(backend=backend,forcePathStyle=data.get('forcePathStyle',False),s3CompatibleApi=data.get('s3CompatibleApi',False))
    require(type(public['forcePathStyle']) is bool and type(public['s3CompatibleApi']) is bool)
    key=data.get('secretAccessKey',{})
    require(isinstance(key,dict))
    old=json.loads(config['values'].get('storage','{}'))
    if backend=='local':
        require(not any(public[k] for k in fields))
        config.pop('storageKey',None)
    else:
        require(re.fullmatch('[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]',public['bucket']) and '..' not in public['bucket'])
        require(public['accessKeyId'])
        if backend=='r2':
            require(re.fullmatch('[a-fA-F0-9]{32}',public['accountId']))
            public.update(region='auto',forcePathStyle=True,endpoint='')
        else:
            require(re.fullmatch('[a-z0-9-]+',public['region']))
            public['accountId']=''
            if backend=='s3':
                u=urlsplit(public['endpoint'])
                require(u.scheme=='https' and u.hostname and not u.username and not u.password and not u.query and not u.fragment and u.path in ('','/'))
                if u.hostname.endswith('.aliyuncs.com'):require(not public['forcePathStyle'])
            else:public['endpoint']=''
        if key.get('action')=='replace':
            secret=key.get('value')
            require(isinstance(secret,str) and secret and not re.search(r'[\s\x00-\x1f]',secret))
            config['storageKey']=secret
        else:
            require(key.get('action','') in ('','retain') and config.get('storageKey'))
            require(all(old.get(k)==public[k] for k in ('backend','endpoint','accountId','accessKeyId','region')))
    public.update(secretAccessKeySet=bool(config.get('storageKey')),secretAccessKey=dict(action=''))
    config['values']['storage']=json.dumps(public)

def storage_environment(state,env):
    import json
    if 'storage' not in state['values']:return
    data=json.loads(state['values']['storage'])
    for k in ('AWS_ACCESS_KEY_ID','AWS_SECRET_ACCESS_KEY','GLOBAL_S3_ENDPOINT','GLOBAL_S3_PROTOCOL','GLOBAL_S3_FORCE_PATH_STYLE','TUS_ALLOW_S3_TAGS'):
        env.pop(k,None)
    env.update(STORAGE_BACKEND='file',REGION='local',GLOBAL_S3_BUCKET='local',S3_PROTOCOL_ENABLED=str(data['s3CompatibleApi']).lower())
    if data['backend']=='local':
        from pathlib import Path
        if Path('objects-enabled').exists():
            secret=json.loads(Path('object-pool.json').read_text())
            env.update(STORAGE_BACKEND='s3',REGION='us-east-1',GLOBAL_S3_BUCKET='lab-files-ha',
                GLOBAL_S3_ENDPOINT='http://127.0.0.1:9900',GLOBAL_S3_PROTOCOL='http',
                AWS_ACCESS_KEY_ID=secret['accessKeyId'],AWS_SECRET_ACCESS_KEY=secret['secretAccessKey'],
                GLOBAL_S3_FORCE_PATH_STYLE='true',TUS_ALLOW_S3_TAGS='false')
        return
    endpoint=data['endpoint']
    if data['backend']=='r2':endpoint='https://'+data['accountId']+'.r2.cloudflarestorage.com'
    if endpoint:env.update(GLOBAL_S3_ENDPOINT=endpoint,GLOBAL_S3_PROTOCOL='https')
    env.update(STORAGE_BACKEND='s3',REGION=data['region'],GLOBAL_S3_BUCKET=data['bucket'],
        AWS_ACCESS_KEY_ID=data['accessKeyId'],AWS_SECRET_ACCESS_KEY=state['storageKey'].replace('$','$$'),
        GLOBAL_S3_FORCE_PATH_STYLE=str(data['forcePathStyle']).lower(),TUS_ALLOW_S3_TAGS='false')

def cluster_keys(req):
    path=repo/'runtime.json'
    state=read(path,None)
    if not state and req['action']=='readKey' and req['name']=='databasePassword':return dict(secret='')
    require(state and state['revision']==read(repo/'applied.json',1))
    if req['action']=='readKey' and req['name']=='databasePassword':
        return dict(secret=state.get('databaseCredential',''))
    if req['action']=='changeKeys' and req['change']['key']=='database':
        import secrets
        state.update(databaseCredential=secrets.token_hex(32),dbUpdate=False,revision=state['revision']+1)
        state['credentialRevision']=state['revision']
        save(path,state)
        return dict(operationId='database-'+str(state['revision']))
    bundle=state.get('authBundle')
    if req['action']=='readKey':
        field={'publishable-api-key':'supabasePublishableKey','secret-api-key':'supabaseSecretKey'}[req['name']]
        require(bundle)
        return dict(secret=bundle[field])
    change=req['change']
    kind=change['key']
    require(kind in ('migrate','rotate-api','rotate-signing'))
    require((kind=='migrate')==(not bundle))
    generated=json.loads(change['value'])
    if kind=='rotate-api':
        for k in ['supabasePublishableKey','supabaseSecretKey']:bundle[k]=generated[k]
    else:bundle=generated
    state.update(authBundle=bundle,dbUpdate=False,revision=state['revision']+1)
    save(path,state)
    return dict(operationId='keys-'+str(state['revision']))

def apply_auth_bundle(services,bundle):
    import json
    if not bundle:return
    public=next(k for k in json.loads(bundle['jwtJwks'])['keys'] if k['kty']=='EC')
    for i in range(1,4):
        def env(name):return services[f'{name}-{i}']['environment']
        env('auth')['GOTRUE_JWT_KEYS']=bundle['jwtKeys']
        env('rest')['PGRST_JWT_SECRET']=bundle['jwtJwks']
        env('storage')['JWT_JWKS']=bundle['jwtJwks']
        env('edge')['HA_EDGE_EC_PUBLIC']=json.dumps(public)
        if i<=2:env('rt')['API_JWT_JWKS']=bundle['jwtJwks']
        services[f'upstream-{i}'].update(
            environment=dict(PUBLIC_API_KEY=bundle['supabasePublishableKey'],PRIVATE_API_KEY=bundle['supabaseSecretKey'],
                PUBLIC_TOKEN=bundle['anonKeyAsymmetric'],PRIVATE_TOKEN=bundle['serviceRoleKeyAsymmetric']),
            volumes=['./upstream-keys.cfg:/usr/local/etc/haproxy/haproxy.cfg:ro'])
    services['studio']['environment'].update(SUPABASE_PUBLISHABLE_KEY=bundle['supabasePublishableKey'],SUPABASE_SECRET_KEY=bundle['supabaseSecretKey'])

def check_capacity(values):
    if not values.get('database.capacity'):return
    cap=json.loads(values['database.capacity'])
    def number(obj,name,low=0,high=100000):
        v=obj[name]
        require(type(v) is int and low<=v<=high)
        return v
    def enabled(role):return values['services.'+role]=='true'
    total=sum(number(cap,k,low) for k,low in [('operations',10),('reconnect',1),('otherDirect',0),('directClients',0)])
    if enabled('realtime'):total+=int(values['realtime.databasePoolSize'])
    clients=0
    for name in ('auth','rest','storage','functions','gateway','supavisor'):
        c=cap[name]
        replicas=number(c,'replicas',1,64)
        surge=number(c,'surge',0,64)
        cpu=number(c,'cpuMillis',0,128000)
        memory=number(c,'memoryMiB',0,1048576)
        require((not cpu or cpu>=10) and (not memory or memory>=6))
        if name in ('gateway','supavisor'):pool=number(c,'pool',0,0)
        else:pool=number(c,'pool',1)
        if not enabled(name):continue
        if name=='supavisor':
            pool=2*int(values['pooler.poolSize'])+int(values['pooler.internalDbPoolSize'])
            clients=replicas*int(values['pooler.maxClientConnections'])
        total+=pool*(replicas+surge)
    require(number(cap,'externalClients')<=clients and total<int(values['database.maxConnections']))

def apply_capacity(services,values):
    import json
    cap=json.loads(values.get('database.capacity') or '{}')
    for role,name in [('auth','auth'),('rest','rest'),('storage','storage'),('edge','functions'),('gateway','gateway'),('pool','supavisor')]:
        for i in range(1,3 if role=='pool' else 4):
            service=services[f'{role}-{i}']
            limit=cap.get(name,{})
            service.pop('cpus',None)
            service.pop('mem_limit',None)
            if limit.get('cpuMillis'):service['cpus']=limit['cpuMillis']/1000
            mem=limit.get('memoryMiB') or (420 if role=='edge' else 0)
            if mem:service['mem_limit']=str(mem)+'m'
            pool={'auth':'GOTRUE_DB_MAX_POOL_SIZE','rest':'PGRST_DB_POOL','storage':'DB_POOL_SIZE'}.get(role)
            if pool:
                service['environment'].pop(pool,None)
                if limit:service['environment'][pool]=str(limit['pool'])

def runtime_settings(req):
    from urllib.parse import urlsplit
    path=repo/'runtime.json'
    config=read(path,dict(revision=1,values=dict(signup='false',site='http://127.0.0.1:18089',redirect='',emailConfirm='true',totp='true',emailRate='2',fileLimit='50'),secrets={}))
    for key,field in AUTH_FIELDS.items():
        config['values'].setdefault(key,str(field[1]).lower())
    config['values'].setdefault('verifyJWT','true')
    config['values'].setdefault('email.passwordRequirements','')
    config['values'].setdefault('network.gateway','envoy')
    config['values'].setdefault('publicBase','http://127.0.0.1:18089')
    for service in ['imgproxy','directDb','logs','vector']:
        config['values'].setdefault('services.'+service,'false')
    for service in ['studio','postgresMeta','auth','storage','gateway','rest','functions','realtime','supavisor']:
        config['values'].setdefault('services.'+service,'true')
    config['values'].setdefault('database.maxConnections','140')
    config['values'].setdefault('database.sharedBuffers','96MB')
    for k,field in EXTRA_FIELDS.items():
        config['values'].setdefault(k,str(field[2]))
    rev=config['revision']
    applied=read(repo/'applied.json',1)
    change=req.get('change')
    if change:
        require(rev==applied==change['revision'])
        key,value=change['key'],change['value']
        edits=json.loads(value) if key=='batch' else {key:value}
        require(isinstance(edits,dict) and 0<len(edits)<=100)
        config['dbUpdate']=any(k in ('database.maxConnections','database.sharedBuffers') for k in edits)
        for key,value in edits.items():
            apply_setting(config,key,value)
        enabled=lambda role:config['values']['services.'+role]=='true'
        require(enabled('gateway') or not any(enabled(k) for k in ['auth','storage','rest','functions','realtime']))
        require(not enabled('studio') or (enabled('postgresMeta') and enabled('gateway')))
        require(enabled('logs')==enabled('vector'))
        require(not enabled('imgproxy') or enabled('storage'))
        require(not enabled('storage') or enabled('rest'))
        check_capacity(config['values'])
        require(len(json.dumps(config))<96000)
        config['revision']+=1
        save(path,config)
    return dict(settings=dict(revision=config['revision'],applied=applied,values=dict(config['values'],apiOrigin=config['values']['publicBase']),secrets=sorted(config['secrets'])))

def apply_setting(config,key,value):
        from urllib.parse import urlsplit
        if key=='networkTLS':
            import ssl,tempfile
            from pathlib import Path
            require(isinstance(value,str) and len(value)<40000)
            if not value:
                config.pop('tlsPair',None)
                config['values'].pop('tlsName',None)
                return
            pair=json.loads(value)
            require(isinstance(pair,dict) and set(pair)=={'certificateName','certificate','privateKey'})
            require(re.fullmatch('[a-z0-9][a-z0-9-]{0,62}',pair['certificateName']))
            with tempfile.TemporaryDirectory() as d:
                cert=Path(d)/'cert'
                keyfile=Path(d)/'key'
                cert.write_text(pair['certificate'])
                keyfile.write_text(pair['privateKey'])
                ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER).load_cert_chain(cert,keyfile,password=b'')
            config['tlsPair']=pair
            config['values']['tlsName']=pair['certificateName']
            return
        if key.startswith('mailer.'):
            mail_config(config,key,value)
            return
        require(isinstance(value,str) and len(value)<=4096 and '\x00' not in value)
        if key=='database.capacity':
            if value:config['values'][key]=value
            else:config['values'].pop(key,None)
        elif key=='network.gateway':
            require(value in ('envoy','kong'))
            config['values'][key]=value
        elif key=='publicBase':
            u=urlsplit(value)
            require(u.hostname and not u.username and not u.password and u.path in ('','/') and not u.query and not u.fragment)
            require(re.fullmatch(r'[a-zA-Z0-9.-]+(:[0-9]+)?',u.netloc) and (u.port is None or u.port>0))
            require(u.scheme=='https' or (u.scheme=='http' and u.hostname in ('localhost','127.0.0.1')))
            config['values'][key]=value.rstrip('/')
        elif key=='objectStore':
            configure_storage(config,value)
        elif key in EXTRA_FIELDS:
            limit=EXTRA_FIELDS[key][3]
            if limit:require(value.isascii() and value.isdigit() and 1<=int(value)<=limit)
            else:require(value in ('debug','info','warn','error'))
            config['values'][key]=value
        elif key=='database.maxConnections':
            require(value.isascii() and value.isdigit() and 100<=int(value)<=300)
            config['values'][key]=value
        elif key=='database.sharedBuffers':
            require(re.fullmatch(r'[0-9]+MB',value) and 64<=int(value[:-2])<=256)
            config['values'][key]=value
        elif key=='email.passwordRequirements':
            require(len(value)<=256 and not any(ord(c)<32 for c in value))
            config['values'][key]=value
        elif key in ('phone','smtp','captcha') or key.startswith('oauth.'):
            channel_config(config,key,value)
        elif key.startswith('secret:'):
            name=key[7:]
            require(re.fullmatch('[A-Z][A-Z0-9_]{0,62}',name) and not name.startswith(('SUPABASE_','DENO_','HA_')))
            if value:config['secrets'][name]=value
            else:config['secrets'].pop(name)
            require(len(json.dumps(config))<48000)
        else:
            require(key not in ('storage','tlsName') and key in config['values'])
            if key in AUTH_FIELDS:
                field=AUTH_FIELDS[key]
                if len(field)==2:require(value in ('true','false'))
                else:require(value.isascii() and value.isdigit() and field[2]<=int(value)<=field[3])
            elif key.startswith('services.') or key in ('signup','emailConfirm','totp','verifyJWT'):require(value in ('true','false'))
            elif key in ('site','redirect'):
                for url in value.split(',') if key=='redirect' else [value]:
                    if not url and key=='redirect':continue
                    u=urlsplit(url)
                    require(u.hostname and not u.username and not re.search(r'[\s,$]',url) and
                        (u.scheme=='https' or (u.scheme=='http' and u.hostname in ('localhost','127.0.0.1'))))
            else:require(value.isdigit() and 1<=int(value)<=(5120 if key=='fileLimit' else 1000000))
            config['values'][key]=value
