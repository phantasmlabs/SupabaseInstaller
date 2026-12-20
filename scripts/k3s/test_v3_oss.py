import unittest

import test_v3
import test_v3_apps
import v3


class OSSStorage(unittest.TestCase):
    def setUp(self):
        self.fixture = test_v3.V3()
        self.fixture.setUp()
        self.addCleanup(self.fixture.doCleanups)

    def render(self, endpoint, region="cn-wulanchabu", bucket="sbi-test"):
        inputs = v3.encode(dict(GLOBAL_S3_ENDPOINT=endpoint.encode(), REGION=region.encode(),
                                GLOBAL_S3_BUCKET=bucket.encode()))
        config = v3.plan(self.fixture.call, self.fixture.args, storage=inputs)["config"]
        app = test_v3_apps.IndependentApps()
        app.setUp()
        app.config = config
        app.render()
        pod = app.objects["Deployment", "shop-storage"]["spec"]["template"]["spec"]
        env = pod["containers"][0]["env"]
        return [x["value"] for x in env if x["name"] == "GLOBAL_S3_FORCE_PATH_STYLE"]

    def test_oss_uses_virtual_host(self):
        self.assertEqual(self.render("https://s3.oss-cn-wulanchabu-internal.aliyuncs.com"), ["false"])

    def test_different_backends_preserve_path_style(self):
        for endpoint in ("https://minio.test:9000", "https://s3.oss-cn-wulanchabu-internal.aliyuncs.com.test",
                         "https://s3.oss-cn-wulanchabu.aliyuncs.com"):
            with self.subTest(endpoint=endpoint):
                self.assertEqual(self.render(endpoint), ["true"])

    def test_wrong_oss_region_or_dotted_bucket_rejected(self):
        endpoint = "https://s3.oss-cn-wulanchabu-internal.aliyuncs.com"
        with self.assertRaisesRegex(ValueError, "region mismatch"):
            self.render(endpoint, region="cn-beijing")
        with self.assertRaisesRegex(ValueError, "invalid OSS bucket"):
            self.render(endpoint, bucket="a.bucket")
