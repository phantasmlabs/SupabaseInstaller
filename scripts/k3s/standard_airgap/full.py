"""Build the Linux/amd64 all-in-one distribution using local dependencies only."""
import argparse
import hashlib
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
import tempfile

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import installer
import bundle
from installer import ROOT

ARCHIVE = "sbi-linux-amd64.tar"


def build_manager(work, arch="amd64", root=ROOT):
    """Build UI in a private tree so go:embed never picks up stale assets."""
    machine = {"amd64": b">\x00", "arm64": b"\xb7\x00"}[arch]
    stage = work / 'module'
    stage.mkdir()
    for module in ('go.mod', 'go.sum'):
        shutil.copyfile(root/module, stage/module)
    for directory in ('apps/manager', 'internal'):
        shutil.copytree(root/directory, stage/directory,
                        ignore=shutil.ignore_patterns('dist', '.git', '__pycache__', '*_test.go'))
    web = root / 'apps/web'
    dist = stage / 'apps/manager/webdist/dist'
    env = {k:v for k,v in os.environ.items() if not k.startswith('VITE_')}
    env.update(CGO_ENABLED='0', GOOS='linux', GOARCH=arch,
               GOFLAGS='', GOWORK='off', GOPROXY='off', GOSUMDB='off',
               npm_config_offline='true')
    subprocess.run(['npm','run','build','--','--outDir',str(dist)], cwd=web, env=env, check=True)
    if not (dist/'index.html').is_file() or not any((dist/'assets').glob('*.js')):
        raise ValueError('Missing production Manager assets')
    output = work/'manager'
    subprocess.run(['go','build','-trimpath','-mod=readonly','-buildvcs=false',
                    '-ldflags=-s -w','-o',str(output),'./apps/manager/cmd/manager'],
                   cwd=stage, env=env, check=True)
    binary = output.read_bytes()
    if binary[:6] != b'\x7fELF\x02\x01' or binary[18:20] != machine or (dist/'index.html').read_bytes() not in binary:
        raise ValueError(f'Expected Linux {arch} Manager with embedded UI')
    return output


def combine(base, extra, dest):
    """Add the generic VIP image to a previous HaVip-only Docker/OCI bundle."""
    import re
    manifests, index, blobs = [], [], set()
    with tarfile.open(dest, 'x:') as out:
        for src in (base, extra):
            with tarfile.open(src, 'r:') as archive:
                manifests.extend(json.load(archive.extractfile('manifest.json')))
                index.extend(json.load(archive.extractfile('index.json'))['manifests'])
                for member in archive:
                    if not member.isfile() or not member.name.startswith('blobs/'):
                        continue
                    if not re.fullmatch(r'blobs/sha256/[0-9a-f]{64}', member.name):
                        raise ValueError('Unrecognized blob path')
                    if member.name in blobs:
                        continue
                    blobs.add(member.name)
                    info = tarfile.TarInfo(member.name)
                    info.size = member.size
                    with archive.extractfile(member) as contents:
                        out.addfile(info, contents)
        emit(out, 'manifest.json', bundle.encode(manifests))
        emit(out, 'index.json', bundle.encode(dict(schemaVersion=2,
             mediaType='application/vnd.oci.image.index.v1+json', manifests=index)))
        emit(out, 'oci-layout', b'{"imageLayoutVersion":"1.0.0"}')


def emit(archive, name, content):
    info = tarfile.TarInfo(name)
    info.size = len(content)
    archive.addfile(info, io.BytesIO(content))


def offline(source, work, vip):
    from standard_images import required_images
    import v3_metrics
    src = source / 'offline-amd64'
    digest = bundle.small(source/'digest').decode().strip()
    args = argparse.Namespace(arch='amd64', digest=digest, bundle=src)
    bundle.verify(args)
    paths = {p.name:p for p in src.iterdir()}
    tags = bundle.check_workloads(paths['workloads.tar'], 'amd64')
    if vip:
        if 'sbi/standard-vip:v1' in tags or bundle.check_workloads(vip,'amd64') != {'sbi/standard-vip:v1'}:
            raise ValueError('Expected a single additional generic VIP image')
        combine(paths['workloads.tar'], vip, work/'workloads.tar')
        paths['workloads.tar'] = work/'workloads.tar'
        tags = bundle.check_workloads(paths['workloads.tar'], 'amd64')
        doc = json.loads(bundle.small(paths[bundle.MANIFEST]))
        doc['files']['workloads.tar'] = bundle.transfer(paths['workloads.tar'])
        paths[bundle.MANIFEST] = work/bundle.MANIFEST
        paths[bundle.MANIFEST].write_bytes(bundle.encode(doc))
        digest = bundle.transfer(paths[bundle.MANIFEST])
    expected = required_images(dict(entryVIP=True, entryHaVip=True, cachePublicTable=True)) | {v3_metrics.PROMETHEUS}
    if expected - tags:
        raise ValueError('Missing workload images: ' + ', '.join(sorted(expected-tags)))
    (work/'digest').write_text(digest + '\n')
    result = {'offline-amd64/'+name:path for name,path in paths.items()}
    return dict(result, digest=work/'digest')


def write_archive(output, files, expected=None):
    """Hash the bytes actually streamed into the archive, including the embedded web UI."""
    sums = []
    expected = expected or {}
    with tarfile.open(output, 'x:') as archive:
        for directory in sorted({str(d) for name in files for d in Path(name).parents if str(d) != "."}):
            entry = tarfile.TarInfo(directory+'/')
            entry.type, entry.mode = tarfile.DIRTYPE, 0o755
            archive.addfile(entry)
        for name, path in sorted(files.items()):
            if path != path.resolve(strict=True) or not path.is_file():
                raise ValueError('Expected a regular release file: '+name)
            info = tarfile.TarInfo(name)
            info.size = path.stat().st_size
            if name in ('bin/manager', 'bin/provisioner', 'metrics-adapter/adapter') or (name.endswith('.sh') and not name.startswith('offline-amd64/')):
                info.mode = 0o755
            with bundle.regular(path) as src:
                digest = hashlib.sha256()
                def read(size):
                    data = src.read(size)
                    digest.update(data)
                    return data
                archive.addfile(info, argparse.Namespace(read=read))
                if name in expected and digest.hexdigest() != expected[name]:
                    raise ValueError('Source changed during packaging: ' + name)
                sums.append(f'{digest.hexdigest()}  {name}\n')
        emit(archive, 'SHA256SUMS', ''.join(sums).encode())


def package(source, output, vip=None):
    output.mkdir(parents=True, exist_ok=True)
    target = output/ARCHIVE
    checksum = output/(ARCHIVE+'.sha256')
    if target.exists() or checksum.exists():
        raise FileExistsError('Use an empty release directory')
    with tempfile.TemporaryDirectory(dir=output) as tmp:
        work = Path(tmp)
        files = offline(source, work, vip)
        files.update(installer.release_files())
        files['install.sh'] = HERE/'install.sh'
        files['bin/manager'] = build_manager(work)
        files['README.md'] = HERE/'README.md'
        expected = {'offline-amd64/'+name:sha for name,sha in json.loads(
            bundle.small(files['offline-amd64/manifest.json']))['files'].items()}
        expected['offline-amd64/manifest.json'] = (work/'digest').read_text().strip()
        write_archive(work/ARCHIVE, files, expected)
        digest = bundle.transfer(work/ARCHIVE)
        (work/checksum.name).write_text(f'{digest}  {ARCHIVE}\n')
        os.link(work/ARCHIVE, target)
        os.link(work/checksum.name, checksum)
    print(target, digest)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--source', required=True, type=Path, help='Directory with digest and offline-amd64/')
    parser.add_argument('--output', required=True, type=Path)
    parser.add_argument('--vip', type=Path, help='Additional local Docker save archive for older HaVip-only bundles')
    args = parser.parse_args()
    package(args.source.absolute(), args.output.absolute(), args.vip)
