from pathlib import Path
import tarfile,hashlib,json,io,re
import sys
import runtime_catalog
catalog = runtime_catalog.catalog()[0]
import bundle,metrics,keda,standard_images,workloads
all_options=dict(cachePublicTable=True,entryHaVip=True,entryVIP=True)
expected=standard_images.required_images(all_options)|{metrics.ENVOY,metrics.PROMETHEUS,*keda.IMAGES}
expected |= standard_images.SERVICE_BUILDS
expected |= {tag for pair in workloads.APP_PAIRS.values() for tag in pair}
seen=set(); idx=[]; manifests=[]
sources=sorted(Path('..').glob('*-amd64.tar'))+sorted(Path('images').glob('*.tar'))
if '--entry' in sys.argv:
    sources=sorted(Path('..').glob('*-amd64.tar'))
    expected=standard_images.entry_images(all_options,"mixed")
archive_name='entry-amd64.tar' if '--entry' in sys.argv else 'workloads.tar'
assert len(sources)==len(expected),(len(sources),len(expected))
with tarfile.open(archive_name,'w:') as out:
    def emit(name,data):
        info=tarfile.TarInfo(name)
        info.size=len(data)
        out.addfile(info,io.BytesIO(data))
    for fn in sources:
        print(fn,flush=True)
        bundle.check_workloads(fn,'amd64')
        with tarfile.open(fn,'r:') as archive:
            def read(name):return json.load(archive.extractfile(name))
            refs=read('index.json')['manifests']; items=read('manifest.json')
            assert len(refs)==len(items)==1
            ref=refs[0]; item=items[0]
            assert ref['platform']['architecture']=='amd64' and ref['platform']['os']=='linux'
            name=ref['annotations']['io.containerd.image.name'].removeprefix('docker.io/').removeprefix('library/')
            image=read('blobs/'+ref['digest'].replace(':','/'))
            if name in catalog["platforms"]["linux/amd64"]:
                pin = runtime_catalog.pin(catalog,"linux/amd64",name)
                bundle.require(ref["digest"]==pin["manifest"] and image["config"]["digest"]==pin["config"],
                               "Image differs from reviewed release: "+name)
            assert [name]==item['RepoTags'],(name,item['RepoTags'])
            assert ['blobs/'+e['digest'].replace(':','/') for e in [image['config'],*image['layers']]]==[item['Config'],*item['Layers']]
            for m in archive:
                if not m.isfile() or not m.name.startswith('blobs/'):continue
                assert re.fullmatch('blobs/sha256/[a-f0-9]{64}',m.name)
                digest=hashlib.sha256()
                with archive.extractfile(m) as src:
                    for b in iter(lambda:src.read(1024*1024),b''):digest.update(b)
                assert digest.hexdigest()==m.name.split('/')[-1]
                if m.name not in seen:
                    info=tarfile.TarInfo(m.name); info.size=m.size
                    with archive.extractfile(m) as src:out.addfile(info,src)
                    seen.add(m.name)
            idx.extend(refs);manifests.extend(items)
    emit('manifest.json',bundle.encode(manifests))
    emit('index.json',bundle.encode(dict(schemaVersion=2,mediaType='application/vnd.oci.image.index.v1+json',manifests=idx)))
    emit('oci-layout',b'{"imageLayoutVersion":"1.0.0"}')
tags=bundle.check_workloads(Path(archive_name),'amd64')
assert tags==expected,expected.symmetric_difference(tags)
Path(archive_name+'.images.json').write_bytes(bundle.encode({m['RepoTags'][0]:r['digest'] for m,r in zip(manifests,idx)}))
print(len(tags),'images',len(seen),'blobs verified')
