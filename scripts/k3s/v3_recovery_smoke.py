"""Disposable V3 multi-node backup, PITR, load and fault drill."""
from pathlib import Path
import sys
import tempfile
sys.path.insert(0,str(Path(__file__).resolve().parent))
import v3_smoke


def verify(call,args,journal):
    from v3_drill import exercise
    with tempfile.TemporaryDirectory() as root:
        exercise(call,args,journal,Path(root))


if __name__=="__main__":
    v3_smoke.run(verify,recovery=True)
