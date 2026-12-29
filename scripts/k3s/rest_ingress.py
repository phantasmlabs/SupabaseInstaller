"""Switch a pinned V3 REST location to a loopback dispatcher. Preview by default."""
import argparse
import ipaddress
import json
import re

import v3_auth_gateway as gateway


def require(condition):
    if not condition:
        raise ValueError("unrecognized V3 REST route or binding")


def render(site, binding, upstream, port, rollback=False):
    """Preserve existing path handling and authentication directives verbatim."""
    require(gateway.render(site, binding) == site)
    ip, separator, remote_port = upstream.partition(":")
    require(separator and remote_port == "3000" and str(ipaddress.IPv4Address(ip)) == ip)
    require(ip.startswith(("10.", "192.168.")) or ipaddress.IPv4Address(ip) in ipaddress.ip_network("172.16.0.0/12"))
    require(type(port) is int and 1024 <= port <= 65535)
    start, = re.finditer(r"(?m)^ location (?:\^~ )?/rest/v1/ \{\n", site)
    end = site.index("\n }", start.end())
    block = site[start.end():end] + "\n"
    require(gateway.HEADER + "  proxy_set_header apikey $sbi_forward_key;\n" in block)
    require(block.count("proxy_pass ") == 1 and "location " not in block)
    original = "  proxy_pass http://" + upstream + "/;\n"
    marker = f"  # sbi-rest-dispatch {upstream}\n"
    off = "  proxy_next_upstream off;\n"
    # Do not remove a pre-existing no-retry policy when reverting a switch.
    existing = block.replace(marker + off, marker)
    keep = off in existing
    require(existing.count("proxy_next_upstream") == int(keep))
    name = f"sbi_rest_{port}"
    prefix = (f"upstream {name} {{\n  server 127.0.0.1:{port};\n"
              "  keepalive 32;\n  keepalive_timeout 2s;\n}\n")
    require(block.count("proxy_http_version 1.1;") == 1)
    require(len(re.findall(r"(?i)proxy_set_header\s+connection\b", block)) == int(marker in block))
    managed = (marker + ("" if keep else off)
               + '  proxy_set_header Connection "";\n'
               + f"  proxy_pass http://{name}/;\n")
    if marker in block:
        require(block.count(managed) == 1)
        location = block.replace(managed, original) if rollback else block
    else:
        require(block.count(original) == 1 and "sbi-rest-dispatch" not in block)
        location = block if rollback else block.replace(original, managed)
    require(location.count("proxy_next_upstream") == int(keep or not rollback))
    result = site[:start.end()] + location + site[end+1:]
    if marker in block:
        require(site.startswith(prefix) and site.count(name) == 2)
        if rollback:
            result = result[len(prefix):]
    else:
        require(name not in site)
        if not rollback:
            result = prefix + result
    require(gateway.render(result, binding) == result)
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--upstream", required=True, help="existing REST Service IPv4:3000")
    parser.add_argument("--port", type=int, required=True, help="local dispatcher port")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--apply", action="store_true")
    mode.add_argument("--rollback", action="store_true")
    args = parser.parse_args()
    gateway.check(gateway.SITE)
    binding = json.loads(gateway.BINDING.read_bytes())
    before = gateway.SITE.read_bytes()
    after = render(before.decode(), binding, args.upstream, args.port, args.rollback).encode()
    if args.apply or args.rollback:
        gateway.update(gateway.SITE, before, after)
    print(json.dumps(dict(changed=before != after, preview=not (args.apply or args.rollback))))


if __name__ == "__main__":
    main()
