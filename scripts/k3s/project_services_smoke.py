"""Opt-in isolated K3s release test. Only launches disposable Docker nodes."""
from pathlib import Path
import tempfile
from unittest.mock import patch

import elastic_pg
import elastic_services
import starter_evolve
import v3_smoke

OLD_PG = "supabase/postgres:17.6.1.136"
OLD_AUTH = "public.ecr.aws/supabase/gotrue:v2.194.0"
TARGET = ("public.ecr.aws/supabase/postgres:17.6.1.156", "supabase/gotrue:v2.199.0",
          "public.ecr.aws/supabase/storage-api:v1.67.20", "supabase/realtime:v2.120.3")


def drill(call, args, journal, join, mode="pair"):
    if mode in ("pair","witness"):
        join("mixed")
        starter_evolve.start(call, journal, args.replica_node[0], None, role="mixed")
        if mode=="witness":
            join("witness")
            starter_evolve.start(call,journal,*args.replica_node,role="mixed")
    elif mode=="expanded":
        import v3_evolve
        join()
        v3_evolve.run(call,args,journal)
    print("Ready",mode,flush=True)
    # Kubelet publishes offline digest aliases on its next node status report.
    import topology
    import runtime_catalog
    from standard_images import SERVICE_BUILDS
    def published():
        nodes = topology._items(call,"nodes")
        seats = {args.database_node}
        if mode!="single":
            seats.update(args.replica_node[:2 if mode=="expanded" else 1])
        nodes = [n for n in nodes if n["metadata"]["name"] in seats]
        return len(nodes)==len(seats) and all(all(any(runtime_catalog.canonical(tag) in row["names"]
            and any("@sha256:" in alias for alias in row["names"]) for row in n["status"].get("images",[]))
            for tag in SERVICE_BUILDS) for n in nodes)
    v3_smoke.lab.wait(published,seconds=330)
    from project_services_verify import exercise
    exercise(call, args, journal, coordinated=mode!="pair")


if __name__ == "__main__":
    import argparse
    from functools import partial
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--topology",choices=("single","pair","witness","expanded"),default="pair")
    mode=parser.parse_args().topology
    with tempfile.TemporaryDirectory() as root:
        fn = Path(root)/"customer"
        fn.mkdir()
        (fn/"index.ts").write_text('Deno.serve(() => new Response("customer-ok"))')
        # Boot the previous release using its real offline images, never aliases.
        with patch.object(elastic_pg, "IMAGE", OLD_PG), patch.object(elastic_services, "SOCIAL_AUTH", OLD_AUTH):
            v3_smoke.run(partial(drill,mode=mode),evolving=True,starter=mode!="expanded",
                         ssh_hosts={},register_images=True,extra_images=TARGET,functions_dir=root,
                         version=v3_smoke.lab.NEW if mode!="pair" else v3_smoke.lab.OLD,
                         cpu_metrics="rancher/mirrored-metrics-server:v0.8.0" if mode!="pair" else None)
