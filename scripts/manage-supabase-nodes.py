#!/usr/bin/env python3
"""Manage enrolled nodes and their standalone projects through Manager's session API."""

import argparse
import getpass
import http.client
import json
import math
import os
import re
import ssl
import stat
import sys
import warnings
from http.cookies import SimpleCookie
from urllib.parse import urlsplit


MAX_DRAFT_BYTES = 2 << 20  # Manager's JSON project creation limit.


def draft_object(pairs):
    result, seen = {}, set()
    for key, value in pairs:
        # The Go decoder also matches field names case-insensitively.
        field = key.casefold()
        identity = field.replace("_", "").replace("-", "")
        if field in seen or identity.startswith(("target", "node")) or identity in (
                "projectid", "operationid", "generation", "placement"):
            raise ValueError("duplicate or server-owned field")
        seen.add(field)
        result[key] = value
    return result


def finite_number(text):
    value = float(text)
    if not math.isfinite(value):
        raise ValueError("non-finite number")
    return value


def read_draft(path):
    # Verify and read the same descriptor. Nonblocking open also prevents
    # an accidentally supplied FIFO from hanging the credential prompt.
    def private_file(name, flags):
        return os.open(name, flags | os.O_NOFOLLOW | os.O_NONBLOCK)

    try:
        with open(path, "rb", opener=private_file) as source:
            info = os.fstat(source.fileno())
            if (not stat.S_ISREG(info.st_mode) or stat.S_IMODE(info.st_mode) != 0o600
                    or info.st_nlink != 1 or info.st_size > MAX_DRAFT_BYTES):
                raise ValueError
            raw = source.read(MAX_DRAFT_BYTES + 1)
            if len(raw) > MAX_DRAFT_BYTES:
                raise ValueError
    except (OSError, ValueError):
        raise ValueError("--draft requires a regular 0600 file of at most 2 MiB without symbolic or hard links") from None
    try:
        draft = json.loads(raw.decode("utf-8"), object_pairs_hook=draft_object,
                           parse_constant=finite_number, parse_float=finite_number)
        fields = {"name", "slug", "preset", "configuration"}
        if (not isinstance(draft, dict) or draft.keys() not in (fields, fields | {"deployment"})
                or not isinstance(draft["configuration"], dict)
                or ("deployment" in draft and draft["deployment"] != {"mode": "standalone"})):
            raise ValueError
    except (ValueError, RecursionError, OverflowError):
        raise ValueError("--draft must contain a standalone project JSON object without duplicate or target fields") from None
    # Preserve the validated UTF-8 bytes, including any non-ASCII settings.
    return raw


def project_reference(value, *fields):
    # Do not print any additional fields, even if a proxy echoes the draft.
    if not isinstance(value, dict) or any(
            not isinstance(value.get(key), str) or not value[key] for key in fields):
        raise ValueError("invalid project reference from Manager")
    return {key: value[key] for key in fields}


def arguments():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--manager", required=True, help="Manager HTTPS origin")
    parser.add_argument("--username", default="admin")
    parser.add_argument("--ca-file", help="Trusted Manager CA in PEM format")
    actions = parser.add_subparsers(dest="action", required=True)
    actions.add_parser("list")
    for action in ("invite", "rotate", "revoke", "heartbeat", "resources", "port", "projects", "create"):
        cmd = actions.add_parser(action)
        cmd.add_argument("--id", required=True)
        if action == "invite":
            cmd.add_argument("--address", required=True)
            cmd.add_argument("--failure-domain", required=True)
        elif action != "projects":
            cmd.add_argument("--generation", required=True, type=int)
        if action in ("rotate", "invite"):
            cmd.add_argument("--fingerprint", required=True)
        if action == "port":
            cmd.add_argument("--port", required=True, type=int)
        if action == "create":
            cmd.add_argument("--draft", required=True, metavar="PATH",
                             help="Standalone project JSON in a private 0600 file (maximum 2 MiB)")
    args = parser.parse_args()
    if args.action != "list" and (args.id == "local" or not re.fullmatch("[a-z0-9][a-z0-9_-]{0,62}", args.id)):
        parser.error("invalid node ID")
    if hasattr(args, "generation") and not 1 <= args.generation < 2**63:
        parser.error("invalid node generation")
    url = urlsplit(args.manager)
    if (url.scheme != "https" or not url.hostname or url.username is not None
            or url.path not in ("", "/") or url.query or url.fragment):
        parser.error("--manager must be an HTTPS origin")
    args.manager = "https://" + url.netloc
    if args.action == "create":
        args.draft = read_draft(args.draft)
    return args


class Session:
    def __init__(self, args):
        self.args = args
        self.context = ssl.create_default_context(cafile=args.ca_file)
        self.headers = {"Content-Type": "application/json", "Origin": args.manager}

    def request(self, method, path, payload=None, *, statuses=(200, 201, 204)):
        url = urlsplit(self.args.manager)
        conn = http.client.HTTPSConnection(url.hostname, url.port, context=self.context, timeout=15)
        try:
            body = payload if payload is None or isinstance(payload, bytes) else json.dumps(payload)
            conn.request(method, path, body, self.headers)
            response = conn.getresponse()
            if response.status not in statuses:
                raise RuntimeError(f"{method} {path} returned HTTP {response.status}")
            if response.status == 204:
                return None
            result = json.load(response)
            if path == "/api/session":
                cookie = SimpleCookie(response.getheader("Set-Cookie", ""))
                self.headers["Cookie"] = cookie["supabase_manager_session"].OutputString(attrs=[])
                self.headers["X-CSRF-Token"] = result["csrfToken"]
            return result
        finally:
            conn.close()

    def execute(self):
        args = self.args
        if args.action == "list":
            return self.request("GET", "/api/nodes")
        if args.action == "invite":
            return self.request("POST", "/api/nodes/invitations", {
                "id": args.id, "address": args.address,
                "failureDomain": args.failure_domain, "fingerprint": args.fingerprint,
            })
        path = f"/api/nodes/{args.id}"
        if args.action == "projects":
            result = self.request("GET", path + "/projects", statuses=(200,))
            if not isinstance(result, dict) or not isinstance(result.get("projects"), list):
                raise ValueError("invalid project list from Manager")
            return {"projects": [project_reference(p, "id", "slug") for p in result["projects"]]}
        if args.action == "create":
            result = self.request("POST", f"{path}/projects?generation={args.generation}",
                                  args.draft, statuses=(202,))
            return project_reference(result, "projectId", "operationId")
        if args.action in ("resources", "port"):
            suffix = "resources" if args.action == "resources" else f"ports/{args.port}"
            return self.request("GET", f"{path}/{suffix}?generation={args.generation}")
        data = {"generation": args.generation}
        if args.action == "rotate":
            data["fingerprint"] = args.fingerprint
        return self.request("POST", path + "/" + args.action, data)


def main():
    args = arguments()
    session = Session(args)
    # Fail closed on systems where getpass would echo the password on stdin.
    with warnings.catch_warnings():
        warnings.simplefilter("error", getpass.GetPassWarning)
        password = getpass.getpass("Manager password: ")
    session.request("POST", "/api/session", {"username": args.username, "password": password})
    try:
        result = session.execute()
        if args.action in ("invite", "rotate"):
            print(f"Generation {result['generation']}, expires {result['expiresAt']}. "
                  "Transfer this token privately.", file=sys.stderr)
            print(result["token"])
        elif result is not None:
            print(json.dumps(result, indent=2))
        else:
            print("OK")
    finally:
        try:
            session.request("DELETE", "/api/session")
        except (OSError, RuntimeError, http.client.HTTPException):
            print("Could not confirm Manager session logout.", file=sys.stderr)


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, KeyError, RuntimeError, getpass.GetPassWarning, http.client.HTTPException) as exc:
        sys.exit(f"Node administration failed. {exc}")
