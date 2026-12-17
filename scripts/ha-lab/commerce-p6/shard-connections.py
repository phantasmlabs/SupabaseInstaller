"""Prepare second-writer connections inside an isolated, disposable P6 lab."""
import os
from pathlib import Path
import secrets
import subprocess
from urllib.parse import urlsplit


def replace_endpoint(raw, role, host, target):
    u = urlsplit(raw.strip())
    if u.username != role or u.hostname != host or u.port != 5432 or u.path != "/postgres":
        raise ValueError("unexpected P6 test endpoint")
    if "sslmode=verify-full" not in u.query.split("&"):
        raise ValueError("require verify-full")
    return u._replace(netloc=u.netloc.rsplit("@", 1)[0]+"@"+target+":5432").geturl()


if __name__ == "__main__":
    if os.getenv("SBI_COMMERCE_LAB") != "on":
        raise SystemExit("disposable lab only")
    os.umask(0o077)
    root = Path("p1sec")
    db = replace_endpoint((root/"database-url").read_text(), "authenticator", "pg-a", "writer-b")
    batch = replace_endpoint(Path("batch-url").read_text(), "sbi_batch_writer", "pg-a", "writer-b")
    password = secrets.token_hex(22)
    readers = "\n".join(f"postgresql://sbi_order_reader:{password}@{host}:5432/postgres?"
                         "sslmode=verify-full&sslrootcert=/run/cache/pg-ca.crt"
                         for host in ["writer-c", "writer-a"])
    if any((root / name).exists() for name in ["db2","batch2","order2"]):
        raise SystemExit("use a fresh P6 fixture")
    subprocess.run(["./sql", "d"], input="CREATE ROLE sbi_order_reader LOGIN NOINHERIT PASSWORD "
                   f"'{password}'; GRANT authenticated TO sbi_order_reader;", text=True, check=True)
    for n in "def":
        subprocess.run(["docker","exec","pg-ab16-"+n,"sh","-ec",
                        'echo "hostssl postgres sbi_order_reader samenet scram-sha-256" >>/tmp/lab/pg_hba.conf'],
                       check=True)
        subprocess.run(["./sql",n,"-c","SELECT pg_reload_conf()"],check=True)
    for name,value in [("db2",db),("batch2",batch),("order2",readers)]:
        with (root/name).open("x") as f:
            f.write(value)
