import json
import re
import tempfile
import unittest
from pathlib import Path
import settings

class RuntimeSettingsTest(unittest.TestCase):
    def setUp(self):
        root=tempfile.TemporaryDirectory()
        self.addCleanup(root.cleanup)
        self.repo=Path(root.name)
        def require(ok):
            if not ok: raise ValueError('invalid')
        settings.require=require
        settings.json=json
        settings.re=re
        settings.repo=self.repo
        settings.read=lambda p,default: json.loads(p.read_text()) if p.exists() else default
        settings.save=lambda p,data:p.write_text(json.dumps(data))

    def submit(self,edits):
        return settings.runtime_settings({'change':dict(revision=1,key='batch',value=json.dumps(edits))})['settings']

    def test_captcha(self):
        data=dict(enabled=True,provider="turnstile",siteKey="public",secret=dict(action="replace",value="test-secret"))
        result=self.submit({"captcha":json.dumps(data)})
        self.assertNotIn("test-secret",json.dumps(result))
        state=json.loads((self.repo/"runtime.json").read_text())
        env=settings.channel_environment(state)
        self.assertEqual(env["GOTRUE_SECURITY_CAPTCHA_SECRET"],"test-secret")
        self.assertEqual(env["GOTRUE_SECURITY_CAPTCHA_PROVIDER"],"turnstile")
        data.update(provider="hcaptcha",secret=dict(action="retain"))
        with self.assertRaises(ValueError):settings.channel_config(state,"captcha",json.dumps(data))

    def test_secrets_redacted_and_mapped(self):
        secret=dict(action='replace',value='test-secret')
        edits={'smtp':json.dumps(dict(enabled=True,host='smtp.example.test',port=587,password=secret,senderEmail='test@example.test')),
               'phone':json.dumps(dict(enabled=True,provider='twilio',fields=dict(accountSid='test'),secret=secret))}
        for provider in settings.OAUTH:
            edits['oauth.'+provider]=json.dumps(dict(clientId='test',secret=secret,enabled=True))
        result=self.submit(edits)
        self.assertNotIn('test-secret',json.dumps(result))
        env=settings.channel_environment(json.loads((self.repo/'runtime.json').read_text()))
        for key in ['SMTP_PASS','SMS_TWILIO_AUTH_TOKEN']+['EXTERNAL_'+k.upper()+'_SECRET' for k in settings.OAUTH]:
            self.assertEqual(env['GOTRUE_'+key],'test-secret')

    def test_mail_templates(self):
        template=dict(subject='Example',body='{{ .ConfirmationURL }}')
        edits={'mailer.'+key:json.dumps(template if key.startswith('templates.') else dict(enabled=True,template=template)) for key in settings.MAIL}
        self.submit(edits)
        env=settings.channel_environment(json.loads((self.repo/'runtime.json').read_text()))
        for key in settings.MAIL:
            self.assertIn('http://controller:9157/mail/'+key,env.values())

    def test_invalid_batch_never_partially_committed(self):
        for bad in [{'services.gateway':'false'},{'database.maxConnections':'0'},{'secret:HA_VERIFY_JWT':'1'},{'mfa.phoneOtpLength':'20'},{'mailer.templates.confirmation':json.dumps(dict(subject='test',body='{{ .Unexpected }}'))}]:
            with self.assertRaises(ValueError):self.submit({'signup':'true',**bad})
            self.assertFalse((self.repo/'runtime.json').exists())

    def test_object_store_rollout(self):
        for backend,endpoint in [('aws-s3',''),('r2',''),('s3','https://oss-cn-hangzhou.aliyuncs.com')]:
            data=dict(backend=backend,endpoint=endpoint,accountId='a'*32,bucket='test-bucket',region='cn-hangzhou',accessKeyId='example',secretAccessKey=dict(action='replace',value='private-test'))
            result=self.submit({'objectStore':json.dumps(data)})
            self.assertNotIn('private-test',json.dumps(result))
            state=json.loads((self.repo/'runtime.json').read_text())
            env={}
            settings.storage_environment(state,env)
            self.assertEqual(env['AWS_SECRET_ACCESS_KEY'],'private-test')
            self.assertEqual(env['STORAGE_BACKEND'],'s3')
            if backend=='r2':
                self.assertEqual(env['REGION'],'auto')
                self.assertEqual(env['GLOBAL_S3_ENDPOINT'],'https://'+'a'*32+'.r2.cloudflarestorage.com')
            if backend=='s3':
                self.assertEqual(env['GLOBAL_S3_ENDPOINT'],endpoint)
                self.assertEqual(env['GLOBAL_S3_FORCE_PATH_STYLE'],'false')
                data.update(endpoint='https://other.example.test',secretAccessKey=dict(action='retain'))
                with self.assertRaises(ValueError):settings.configure_storage(state,json.dumps(data))
            settings.configure_storage(state,json.dumps(dict(backend='local')))
            settings.storage_environment(state,env)
            self.assertNotIn('AWS_SECRET_ACCESS_KEY',env)
            self.assertNotIn('storageKey',state)
            self.assertEqual(env['STORAGE_BACKEND'],'file')
            (self.repo/'runtime.json').unlink()

    def test_project_settings(self):
        edits={'site':'https://app.example.test/welcome','publicBase':'https://api.example.test',
               'services.directDb':'true','services.imgproxy':'true','services.studio':'false','services.postgresMeta':'false'}
        values=self.submit(edits)['values']
        self.assertEqual(values['apiOrigin'],edits['publicBase'])
        for key,val in edits.items():self.assertEqual(values[key],val)

    def test_bad_dependencies_and_origins_rejected(self):
        for edits in [{'services.postgresMeta':'false'},{'services.imgproxy':'true','services.storage':'false'},
                      {'publicBase':'https://example.test/path'},{'publicBase':'http://example.test'},
                      {'networkTLS':json.dumps(dict(certificateName='../test',certificate='',privateKey=''))}]:
            with self.assertRaises(ValueError):self.submit(edits)
            self.assertFalse((self.repo/'runtime.json').exists())

    def test_key_lifecycle(self):
        self.submit({'site':'http://localhost:18089'})
        def applied(n): (self.repo/'applied.json').write_text(str(n))
        def change(kind,id):
            values=dict(supabasePublishableKey='public'+id,supabaseSecretKey='private'+id,jwtKeys='sign'+id)
            return settings.cluster_keys(dict(action='changeKeys',change=dict(key=kind,value=json.dumps(values))))
        applied(2)
        self.assertEqual(change('migrate','a')['operationId'],'keys-3')
        with self.assertRaises(ValueError):change('rotate-api','b')
        applied(3)
        with self.assertRaises(ValueError):change('migrate','b')
        change('rotate-api','b')
        applied(4)
        self.assertEqual(settings.cluster_keys(dict(action='readKey',name='secret-api-key'))['secret'],'privateb')
        self.assertEqual(json.loads((self.repo/'runtime.json').read_text())['authBundle']['jwtKeys'],'signa')
        change('rotate-signing','c')
        applied(5)
        self.assertEqual(json.loads((self.repo/'runtime.json').read_text())['authBundle']['jwtKeys'],'signc')
        self.assertNotIn('privatec',json.dumps(settings.runtime_settings({})))

    def test_reject_invalid_capacity_and_gateway(self):
        for edits in [{'network.gateway':'unknown'},{'services.vector':'true'},
                      {'database.capacity':json.dumps(dict(operations=0))}]:
            with self.assertRaises(ValueError):self.submit(edits)
