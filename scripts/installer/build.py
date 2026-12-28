"""Build a standalone Linux upgrade directory from a clean Git checkout."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[2]
MODULES = ("host", "upgrade", "compose", "source", "recovery", "history", "preserve")


def revision():
    commit = subprocess.check_output(["git", "rev-parse", "--verify", "HEAD"], cwd=ROOT, text=True).strip()
    subprocess.run(["git", "diff", "--exit-code", "--quiet", commit, "--"], cwd=ROOT, check=True)
    return commit


def build(source, output, arch, commit):
    # No runtime images, project directories, environment files or local web assets.
    subprocess.run(["npm", "ci", "--offline", "--no-audit", "--no-fund"], cwd=source, check=True)
    subprocess.run(["npm", "run", "build", "--workspace", "apps/web"], cwd=source, check=True)
    shutil.copytree(source/"apps/web/dist", source/"apps/manager/webdist/dist", dirs_exist_ok=True)
    env = dict(os.environ, GOOS="linux", GOARCH=arch, CGO_ENABLED="0", GOFLAGS="", GOWORK="off", GOPROXY="off")
    (output/"bin").mkdir()
    for program in ("manager", "provisioner"):
        subprocess.run(["go", "build", "-trimpath", "-mod=readonly", "-buildvcs=false",
                        "-ldflags=-s -w", "-o", output/"bin"/program,
                        f"./apps/{program}/cmd/{program}"], env=env, cwd=source, check=True)
    (output/"scripts/installer").mkdir(parents=True)
    for name in MODULES:
        path = f"scripts/installer/installer_{name}.py"
        shutil.copyfile(source/path, output/path)
    release = dict(commit=commit, platform="linux/"+arch, sourceSchema=64, managerSchema=68, runtimeUpgrade=False)
    (output/"release.json").write_text(json.dumps(release, sort_keys=True)+"\n")
    sums = "".join(f"{hashlib.sha256(p.read_bytes()).hexdigest()}  {p.relative_to(output)}\n"
                   for p in sorted(output.rglob("*")) if p.is_file())
    (output/"SHA256SUMS").write_bytes(sums.encode())
    return hashlib.sha256(sums.encode()).hexdigest()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--arch", choices=("amd64", "arm64"), required=True)
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    commit = revision()
    dest = args.output.absolute()
    if dest.exists() or dest.is_symlink():
        parser.error("choose a new directory")
    with tempfile.TemporaryDirectory(dir=dest.parent) as temp:
        source, kit = Path(temp)/"source", Path(temp)/"kit"
        source.mkdir()
        kit.mkdir()
        with subprocess.Popen(["git", "archive", commit, "apps/web", "apps/manager", "apps/provisioner",
                               "scripts/installer", "internal", "go.mod", "go.sum", "package.json",
                               "package-lock.json"], cwd=ROOT, stdout=subprocess.PIPE) as archive:
            subprocess.run(["tar", "--no-same-owner", "-xf", "-"], stdin=archive.stdout, cwd=source, check=True)
            if archive.wait():
                raise RuntimeError("failed to read committed sources")
        digest = build(source, kit, args.arch, commit)
        if revision() != commit or dest.exists() or dest.is_symlink():
            raise RuntimeError("checkout or destination changed")
        kit.rename(dest)
        print(commit, args.arch, "SHA256SUMS", digest)


if __name__ == "__main__":
    main()
