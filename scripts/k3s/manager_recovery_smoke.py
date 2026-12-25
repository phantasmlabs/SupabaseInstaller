"""Opt-in disposable Manager backup and PITR drill for two or three data nodes."""
import argparse
import v3_smoke


def pair(call, args, journal, join):
    import starter_evolve
    join("mixed")
    starter_evolve.start(call,journal,args.replica_node[0],None,role="mixed")
    if hasattr(args,"restore_node"):
        join("witness")
        starter_evolve.start(call,journal,*args.replica_node,role="mixed")
        join("restore")
        layout = journal.read()["evolution"]["ha"]["identity"]
        starter_evolve.guard(call,layout,journal.read()["operation"])
        starter_evolve.live_witness(call,layout)
        print("K3 witness and independent restore agent ready",flush=True)
    exercise(call,args,journal)


def exercise(call,args,journal):
    from manager_recovery_verify import verify
    verify(call,args,journal)


if __name__ == "__main__":
    if not __debug__:
        raise RuntimeError("run with assertions enabled")
    parser = argparse.ArgumentParser()
    parser.add_argument("layout",choices=("K2","K3","K3D"))
    layout = parser.parse_args().layout
    if layout in ("K2","K3"):
        v3_smoke.run(pair,evolving=True,starter=True,recovery=layout=="K3",
                     mixed_mib=3072 if layout=="K3" else None)
    else:
        v3_smoke.run(exercise,recovery=True)
