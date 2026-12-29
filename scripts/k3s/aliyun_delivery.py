"""Cloud Assistant delivery. Scripts and offline archives must not contain credentials."""
import base64
import secrets
import time

import ecs
from ecs import matches, require


class Assistant:
    def __init__(self, p, run=None):
        self.profile, self.region = p["profile"], p["region"]
        require(matches(self.profile, ecs._FIELDS["profile"]) and matches(self.region, ecs._FIELDS["region"]),
                "invalid Cloud Assistant target")
        self.run = run or ecs._cli

    def _call(self, action, **params):
        argv = ["aliyun", "ecs", action, "--profile", self.profile, "--region", self.region,
                "--RegionId", self.region, "--ContentEncoding", "Base64"]
        for name, value in params.items():
            argv.extend(["--" + name, str(value)])
        try:
            result = self.run(argv)
        except Exception:
            raise ValueError("Cloud Assistant " + action + " failed or uncertain") from None
        require(isinstance(result, dict) and result.get("RequestId") and not result.get("Code"),
                "unconfirmed Cloud Assistant " + action)
        return result

    def execute(self, instance, script, timeout=300):
        ecs._instance_id(instance)
        require(isinstance(script, str) and script.strip() and "\0" not in script
                and type(timeout) is int and 0 < timeout <= 86400, "invalid Cloud Assistant command")
        body = base64.b64encode(script.encode()).decode()
        require(len(body) <= 24 * 1024, "Cloud Assistant command exceeds 24 KiB")
        response = self._call("RunCommand", Type="RunShellScript", CommandContent=body,
                              Timeout=timeout, KeepCommand="false", EnableParameter="false",
                              **{"InstanceId.1": instance})
        invoke, command = response.get("InvokeId"), response.get("CommandId")
        require(matches(invoke, r"t-[A-Za-z0-9-]{1,128}") and matches(command, r"c-[A-Za-z0-9-]{1,128}"),
                "invalid Cloud Assistant invocation")
        deadline = time.monotonic() + timeout + 60
        while time.monotonic() < deadline:
            result = self._call("DescribeInvocationResults", InvokeId=invoke, InstanceId=instance)
            invocation = result.get("Invocation")
            require(isinstance(invocation, dict) and not invocation.get("NextToken"),
                    "incomplete Cloud Assistant response")
            rows = ecs._rows(invocation, "InvocationResults", "InvocationResult")
            if rows:
                row = rows[0]
                require(row.get("InvokeId") == invoke and row.get("CommandId") == command
                        and row.get("InstanceId") == instance, "Cloud Assistant target mismatch")
                status = row.get("InvocationStatus")
                if status == "Success":
                    require(all(type(row.get(k)) is int and row[k] == 0 for k in ("ExitCode", "Dropped"))
                            and isinstance(row.get("Output"), str), "incomplete Cloud Assistant output")
                    try:
                        return base64.b64decode(row["Output"], validate=True).decode().strip()
                    except ValueError:
                        raise ValueError("invalid Cloud Assistant output") from None
                require(status in ("Pending", "Running"), "Cloud Assistant execution failed")
            time.sleep(2)
        raise ValueError("Cloud Assistant execution uncertain after timeout")


def upload(p, key, archive):
    """Stage one private object via HTTPS and sign GET for the same region's internal endpoint."""
    region, bucket, name = p["region"], p["bucket"], p["name"]
    require(matches(region, r"[a-z0-9][a-z0-9-]{1,50}") and
            matches(bucket, r"[a-z0-9][a-z0-9-]{1,61}[a-z0-9]") and
            matches(name, r"[a-z0-9][a-z0-9-]{0,19}"), "invalid OSS destination")
    require(not archive.is_symlink() and archive.is_file() and archive.stat().st_size > 0,
            "missing offline archive")
    try:
        import oss2
    except ImportError:
        raise ValueError("install oss2 with AuthV4 support for Aliyun delivery") from None
    path = "sbi-bootstrap/" + name + "/" + secrets.token_hex(20) + ".tar"
    try:
        auth = oss2.AuthV4(key["AccessKeyId"], key["AccessKeySecret"])
        remote = oss2.Bucket(auth, "https://oss-" + region + ".aliyuncs.com", bucket, region=region)
        result = remote.put_object_from_file(path, str(archive), headers={"x-oss-forbid-overwrite": "true"})
        if result.status != 200:
            raise ValueError()
        host = "oss-" + region + "-internal.aliyuncs.com"
        internal = oss2.Bucket(auth, "https://" + host, bucket, region=region)
        url = internal.sign_url("GET", path, 900, slash_safe=True)
        if not url.startswith("https://" + bucket + "." + host + "/" + path + "?"):
            raise ValueError()
        return url
    except Exception:
        raise ValueError("OSS upload or private URL signing failed") from None
