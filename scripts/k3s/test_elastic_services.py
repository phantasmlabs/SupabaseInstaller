from argparse import Namespace
from pathlib import Path
import tempfile
import unittest

import elastic_services as services


class Applications(unittest.TestCase):
    def pod(self, config=None, restoring=False):
        pod = dict(containers=[{}],volumes=[])
        services.attach(pod,"shop-pg-keys","shop","https://api.example.test",config,restoring)
        return {c["name"]:c for c in pod["containers"]}

    def test_legacy_and_no_empty_storage_on_restore(self):
        normal = self.pod()
        self.assertEqual(normal["auth"]["image"],services.IMAGES["auth"])
        self.assertEqual(normal["storage"]["volumeMounts"][0]["subPath"],"objects")
        self.assertEqual(set(self.pod(restoring=True)),{"auth","realtime"})

    def test_shared_credentials_are_references_and_social_binding_is_stable(self):
        config = services.options(Namespace(init_supabase=True,project_origin="https://api.example.test",
            social_site_origin="https://site.example.test",manual_linking=True,s3_files=Path("/private")))
        initial = self.pod(config)
        self.assertEqual(initial,self.pod(config,True))
        self.assertEqual(initial["auth"]["image"],services.SOCIAL_AUTH)
        env = {e["name"]:e.get("value") for e in initial["auth"]["env"]}
        self.assertEqual(env["GOTRUE_DISABLE_SIGNUP"],"true")
        self.assertEqual(env["API_EXTERNAL_URL"],"https://api.example.test/auth/v1")
        self.assertEqual(env["GOTRUE_SITE_URL"],"https://site.example.test")
        self.assertEqual(env["GOTRUE_SECURITY_MANUAL_LINKING_ENABLED"],"true")
        self.assertIn("https://site.example.test/auth/link/callback",env["GOTRUE_URI_ALLOW_LIST"])
        secret = next(v for v in initial["storage"]["env"] if v["name"]=="AWS_SECRET_ACCESS_KEY")
        self.assertEqual(secret["valueFrom"]["secretKeyRef"]["name"],"shop-s3")
        self.assertNotIn("volumeMounts",initial["storage"])

    def test_invalid_origins_and_implicit_signup(self):
        for site in ("http://example.com","https://site/a","https://user@site",None):
            with self.assertRaises(ValueError):
                services.options(Namespace(init_supabase=True,social_site_origin=site,allow_signup=True))

    def test_s3_files(self):
        with tempfile.TemporaryDirectory() as td:
            directory = Path(td)
            for key,value in dict(GLOBAL_S3_ENDPOINT="https://s3.example.com",GLOBAL_S3_BUCKET="shop",
                    REGION="us-east-1",AWS_ACCESS_KEY_ID="test",AWS_SECRET_ACCESS_KEY="secret").items():
                (directory/key).write_text(value)
                (directory/key).chmod(0o600)
            self.assertEqual(len(services.shared_files(directory)),5)
            (directory/"AWS_SECRET_ACCESS_KEY").chmod(0o644)
            with self.assertRaises(ValueError):
                services.shared_files(directory)
