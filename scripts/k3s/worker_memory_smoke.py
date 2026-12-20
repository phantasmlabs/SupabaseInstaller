"""Exercise application placement on a memory-limited, swap-free Docker K3s agent."""
import sys
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
import cluster_join
import p8_control as lab
import project_balance
import v3_smoke


def verify(call, args, journal, join):
    join()
    record = journal.read()
    cfg = SimpleNamespace(cluster=args.authorize_cluster, project=args.name, namespace=args.namespace,
                          namespace_uid=record["identity"]["namespaceUID"], operation=record["operation"],
                          server=record["identity"]["db"]["ip"], kubeconfig="lab")
    node = args.application_node
    with patch.object(cluster_join.release, "kubectl", return_value=call):
        peer, = [n for n in cluster_join.status(cfg) if n["name"] == node]
        project_balance.apply(cfg, peer)
    result = lab.docker("exec", node, "sh", "-ec",
                        "cd /sys/fs/cgroup; cat memory.max memory.peak; grep -E '^(anon|inactive_file) ' memory.stat; cat memory.events")
    print("REST + Functions on both nodes", result, sep="\n", flush=True)
    assert "oom_kill 0" in result.splitlines()


if __name__ == "__main__":
    v3_smoke.run(verify, evolving=True, worker_memory="1024m")
