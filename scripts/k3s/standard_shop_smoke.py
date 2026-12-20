"""Isolated Docker lab only. Three K3s voters, TLS, two gateways and audited writes."""
import argparse
from functools import partial
from pathlib import Path
import sys
sys.path.insert(0, str(Path(__file__).resolve().parent))
import starter_manager_smoke
import standard_entry_smoke
import v3_smoke


def drill(call, args, journal, join, *, recovery_only=False):
    starter_manager_smoke.verify(call, args, journal, join, pause_witness=not recovery_only)
    import standard_shop_lab
    if recovery_only:
        standard_shop_lab.STAGES = [(32, 30, 800)]
    standard_entry_smoke.exercise(call, args, journal, 'cache', workload=standard_shop_lab.exercise)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--recovery-only', action='store_true', help='short load for recovery timing only')
    v3_smoke.run(partial(drill, recovery_only=parser.parse_args().recovery_only),
                 evolving=True, starter=True, mixed_mib=4096, witness_mib=2048, version=v3_smoke.lab.NEW)
