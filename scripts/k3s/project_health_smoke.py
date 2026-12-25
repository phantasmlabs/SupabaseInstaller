"""One disposable mixed pair. No election, restart, failover or traffic loop."""
import copy
import json
import os
from types import SimpleNamespace

import starter_evolve
import v3_smoke


def run(call,args,journal,join):
    join("mixed")
    starter_evolve.start(call,journal,args.replica_node[0],None,role="mixed")
    import project_health
    r = journal.read()
    ids = r["identity"]
    cfg = SimpleNamespace(project=r["name"],namespace=r["namespace"],operation=r["operation"],
                          cluster=ids["cluster"],namespace_uid=ids["namespaceUID"],server=ids["db"]["ip"])
    def sample(record):
        import p8_control
        def read():
            return p8_control.docker("exec",args.database_node,"wget","-T2","-qO-","http://127.0.0.1:2381/readyz/linearizable_read").strip()=="ok"
        return project_health.sample(cfg,call,record,read=read)
    result = sample(r)
    print(json.dumps(result),flush=True)
    assert result["writer"] == args.database_node and result["sync"] == 1
    assert result["quorum"] == "ready" and result["voters"] == 2
    assert result["controller"] == "disabled" and result["gateway"] == "absent"
    assert result["external"] == "unknown"
    changed = copy.deepcopy(r)
    changed["evolution"]["ha"]["database"]["failover"]["serviceUID"] = "foreign"
    try:
        sample(changed)
    except ValueError:
        pass
    else:
        raise AssertionError("foreign writer accepted")
    assert journal.read() == r
    print("PASS: pair observed, conflicting writer rejected, journal unchanged",flush=True)


if __name__ == "__main__":
    os.umask(0o077)
    v3_smoke.run(run,evolving=True,starter=True)
