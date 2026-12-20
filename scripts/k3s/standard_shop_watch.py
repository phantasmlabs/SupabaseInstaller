"""Run in an ephemeral lab controller container only, using a disposable K3s config."""
import json
import os
import sys
import time

import compute_reads
import release
import starter_controller


class ObservedMember(starter_controller.Member):
    """Record time and CPU only. Never include command arguments or the journal."""
    def step(self, transport=None):
        import traceback
        try:
            return super().step(transport)
        except Exception as error:
            frame = traceback.extract_tb(error.__traceback__)[-1]
            print('probe error', type(error).__name__, os.path.basename(frame.filename),
                  frame.name, frame.lineno, flush=True)
            raise
        finally:
            with open('/tmp/usage', 'a') as samples:
                print(time.time(), sum(os.times()[:4]), file=samples)


def main():
    binding, name = json.load(sys.stdin)
    cli = release.kubectl(str(compute_reads.LOCAL), 'lab')
    member = ObservedMember(cli, binding, name)
    # Same GETs and certificates on an actual API. No results retained.
    for mode, call in [('cli', cli), ('reuse', member.call)]:
        start = time.monotonic()
        before = sum(os.times()[:4])
        for _ in range(4):
            assert call('get', '--raw=/readyz').strip() == b'ok'
            assert json.loads(call('get', 'namespace/lab', '-o', 'json'))['metadata']['name'] == 'lab'
            assert json.loads(call('get', 'secret/shop-controller', '-o', 'json'))['metadata']['uid'] == binding['uid']
        print(mode, '12 reads, CPU seconds', round(sum(os.times()[:4])-before, 3),
              'elapsed', round(time.monotonic()-start, 3), flush=True)
    starter_controller.watch(member)


if __name__ == '__main__':
    main()
