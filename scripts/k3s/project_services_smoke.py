"""Opt-in two-voter K3s release test. Only launches disposable Docker nodes."""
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


def drill(call, args, journal, join):
    join("mixed")
    starter_evolve.start(call, journal, args.replica_node[0], None, role="mixed")
    print("Synchronous pair ready", flush=True)
    # Kubelet publishes offline digest aliases on its next node status report.
    import topology
    import runtime_catalog
    from standard_images import SERVICE_BUILDS
    def published():
        nodes = topology._items(call,"nodes")
        return len(nodes)==2 and all(all(any(runtime_catalog.canonical(tag) in row["names"]
            and any("@sha256:" in alias for alias in row["names"]) for row in n["status"].get("images",[]))
            for tag in SERVICE_BUILDS) for n in nodes)
    v3_smoke.lab.wait(published,seconds=330)
    from project_services_verify import exercise
    exercise(call, args, journal)


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as root:
        fn = Path(root)/"customer"
        fn.mkdir()
        (fn/"index.ts").write_text('Deno.serve(() => new Response("customer-ok"))')
        # Boot the previous release using its real offline images, never aliases.
        with patch.object(elastic_pg, "IMAGE", OLD_PG), patch.object(elastic_services, "SOCIAL_AUTH", OLD_AUTH):
            v3_smoke.run(drill, evolving=True, starter=True, ssh_hosts={}, register_images=True, extra_images=TARGET, functions_dir=root)
