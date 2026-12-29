#!/usr/bin/env bash
# The host paths and service manager are replaced only in this test process.
set -euo pipefail
script_dir=$(cd "$(dirname "$0")" && pwd)
source "$script_dir/bootstrap.sh"
sandbox=$(mktemp -d)
sandbox=$(cd "$sandbox" && pwd -P)
trap 'rm -rf -- "$sandbox"' EXIT
assets=$sandbox/assets
package=$sandbox/bundle
mkdir "$assets"

case $(uname -m) in
  arm64|aarch64) cpu=arm64 ;;
  x86_64|amd64) cpu=amd64 ;;
  *) exit 1 ;;
esac
cat >"$assets/install.sh" <<'FAKE'
set -eu
test "$INSTALL_K3S_SKIP_DOWNLOAD:$INSTALL_K3S_SKIP_START:$INSTALL_K3S_SKIP_SELINUX_RPM" = true:true:true
test "$INSTALL_K3S_SKIP_ENABLE" = true
test -z "${K3S_TOKEN-}${K3S_URL-}${INSTALL_K3S_EXEC-}"
dir=${INSTALL_K3S_BIN_DIR%/*}
unit=k3s
if [ "$1" = agent ]; then unit=k3s-agent; fi
echo "$*" >"$dir/$unit.service"
: >"$dir/$unit.service.env"
echo install >>"$dir/calls"
if [ -e "$dir/fail-install" ]; then exit 4; fi
FAKE
python3 - "$assets" "$cpu" <<'PY'
import hashlib, io, json, pathlib, sys, tarfile
base = pathlib.Path(sys.argv[1])
arch = sys.argv[2]
binary, machine = ("k3s-arm64",183) if arch=="arm64" else ("k3s",62)
images = "k3s-airgap-images-"+arch+".tar.zst"
(base/binary).write_bytes(b"\x7fELF\x02\x01"+bytes(12)+machine.to_bytes(2,'little'))
(base/images).write_bytes(b"\x28\xb5\x2f\xfd")
(base/("sha256sum-"+arch+".txt")).write_text("".join(hashlib.sha256((base/n).read_bytes()).hexdigest()+"  "+n+"\n" for n in (binary,images)))
with tarfile.open(base/"workloads.tar","w") as tf:
    for name,obj in [("manifest.json",[dict(RepoTags=["test:v1"],Config="config",Layers=["layer"])]),
                     ("config",dict(os="linux",architecture=arch)),("layer",{})]:
        data=json.dumps(obj).encode()
        member=tarfile.TarInfo(name)
        member.size=len(data)
        tf.addfile(member,io.BytesIO(data))
PY
hash=$(python3 "$script_dir/bundle.py" pack --bundle "$package" --source "$assets" \
  --version v1.34.1+k3s1 --arch "$cpu" --workloads "$assets/workloads.tar" \
  --installer-sha256 "$(sha256sum "$assets/install.sh"|cut -d' ' -f1)")
printf 'K10%064d::server:private-secret\n' 1 >"$sandbox/token"
common=(--bundle "$package" --digest "$hash")
join=(--server https://10.0.0.5:6443 --token-file "$sandbox/token")

check_host() { :; }
map_k3s_runc() { :; }
check_new_host() { [[ ! -e $data ]] || fail 'already installed'; }
hostname() { echo Example; }
flock() { :; }
timeout() { shift; "$@"; }
systemctl() {
  echo "$*" >>"$units/actions"
  if [[ $1 == enable && -e $units/fail-start ]]; then return 5; fi
  if [[ $role != join-agent && $1 == enable ]]; then
    mkdir -p "$data/server/db/etcd/member"
    echo simulated >"$data/server/token"
  fi
}
env() {
  if [[ $5 == --version ]]; then
    echo "k3s version ${test_version:-v1.34.1+k3s1} (abcdef)"
    return
  fi
  if [[ $4 == "$tmp/kubectl" ]]; then
    [[ $(readlink "$4") == "$binary" ]] || exit 1
    if [[ $role != join-agent && $witness != true ]]; then [[ $5 == "--kubeconfig=$config/k3s.yaml" ]] || exit 1; fi
    [[ $* == *"get node example"* ]] || exit 1
    if [[ $role == join-agent ]]; then [[ $* == *kubelet.kubeconfig* ]] || exit 1; fi
    echo True
    return
  fi
  command env "$@"
}
sleep() { :; }
export K3S_TOKEN=fake K3S_URL=http://untrusted INSTALL_K3S_EXEC=bad

run_host() (
  set -e
  units=$sandbox/$1
  mkdir -p "$units"
  binary=$units/bin/k3s state=$units/state data=$units/data config=$units/config lock=$units/lock
  shift
  bootstrap "$@"
)
reject() {
  # Execute in a separate shell with errexit active in run_host.
  set +e
  run_host "$@" >"$sandbox/rejected" 2>&1
  rc=$?
  set -e
  [[ $rc != 0 ]] || fail 'unexpected success'
  if grep -q private-secret "$sandbox/rejected"; then fail 'leaked token'; fi
}
run_host a init "${common[@]}"
run_host a init "${common[@]}"
[[ $(wc -l <"$sandbox/a/calls") == 1 ]]
grep -q '^server --disable=traefik --disable=servicelb --cluster-init --node-name example$' "$sandbox/a/k3s.service"
cmp "$sandbox/a/data/agent/images/workloads.tar" "$assets/workloads.tar"
reject a join-server "${common[@]}" "${join[@]}"
mv "$sandbox/a/data/server/db" "$sandbox/a/data/server/db.offline"
reject a init "${common[@]}"
[[ ! -e $sandbox/a/data/server/db ]]
reject b join-agent "${common[@]}" --server http://bad:6443 --token-file "$sandbox/token"
chmod 0644 "$sandbox/token"
reject b join-agent "${common[@]}" "${join[@]}"
chmod 0600 "$sandbox/token"
echo short >"$sandbox/short"
reject b join-agent "${common[@]}" --server https://valid:6443 --token-file "$sandbox/short"
[[ ! -e $sandbox/b/calls ]]
ess_root=$(cd "$sandbox" && pwd -P)/ess
mkdir "$ess_root"
cp -R "$package" "$ess_root/offline"
echo "i-123-$hash" >"$ess_root/.ess-stage"
run_host signed join-agent --bundle "$ess_root/offline" --digest "$hash" "${join[@]}"
cmp "$sandbox/signed/data/agent/images/workloads.tar" "$assets/workloads.tar"
echo bad >>"$ess_root/offline/workloads.tar"
reject corrupt join-agent --bundle "$ess_root/offline" --digest "$hash" "${join[@]}"
[[ ! -e $sandbox/corrupt/calls && ! -e $sandbox/corrupt/state/identity ]]
run_host b join-agent "${common[@]}" "${join[@]}"
guard=1234567890abcdef1234567890abcdef
run_host guarded join-agent "${common[@]}" "${join[@]}" --join-guard "$guard"
grep -q -- "--node-taint supabase-manager.io/join=$guard:NoSchedule" "$sandbox/guarded/k3s-agent.service"
reject guarded join-agent "${common[@]}" "${join[@]}"
reject guarded-server join-server "${common[@]}" "${join[@]}" --join-guard "$guard"
reject guarded-invalid join-agent "${common[@]}" "${join[@]}" --join-guard bad
worker_images() {
  printf '%s\n' docker.io/rancher/mirrored-pause:3.6
  if [[ ! -f $units/missing ]]; then printf '%s\n' test:v1; fi
}
ess_root="$sandbox/ssh"
mkdir "$ess_root"
cp -R "$package" "$ess_root/offline"
parent=$(printf '%064d' 9)
echo "$parent" >"$ess_root/.ssh-release"
cleanup_args=(--bundle "$ess_root/offline" --digest "$hash" "${join[@]}" --join-guard "$guard" --cleanup-worker --parent-digest "$parent")
reject nonworker join-server "${cleanup_args[@]}"
reject unmarked join-agent "${common[@]}" "${join[@]}" --join-guard "$guard" --cleanup-worker --parent-digest "$parent"
reject bad-witness join-agent --witness "${cleanup_args[@]}"
reject mixed-agent join-agent --mixed "${cleanup_args[@]}"
reject mixed-witness join-server --mixed --witness --starter "${cleanup_args[@]}"
small_mixed_host() { [[ $member == mixed ]]; }
for member in standby witness mixed large; do
  original=$ess_root
  ess_root="$sandbox/ssh-$member"
  mkdir "$ess_root"
  cp -R "$package" "$ess_root/offline"
  echo "$parent" >"$ess_root/.ssh-release"
  profile=(--starter)
  if [[ $member == mixed || $member == large ]]; then profile+=(--mixed); fi
  if [[ $member == witness ]]; then
    profile+=(--witness)
    python3 - "$ess_root/offline" <<'PYTHON'
from pathlib import Path
import json,sys
root=Path(sys.argv[1])
manifest=root/'manifest.json'
doc=json.loads(manifest.read_bytes())
doc['files'].pop('workloads.tar')
(root/'workloads.tar').unlink()
manifest.write_text(json.dumps(doc,sort_keys=True,separators=(',',':'))+'\n')
PYTHON
  fi
  md=$(sha256sum "$ess_root/offline/manifest.json"|cut -d' ' -f1)
  run_host "$member" join-server "${profile[@]}" --bundle "$ess_root/offline" --digest "$md" "${join[@]}" --join-guard "$guard" --cleanup-worker --parent-digest "$parent"
  grep -q -- "--node-taint supabase-manager.io/join=$guard:NoSchedule" "$sandbox/$member/k3s.service"
  if [[ $member == witness ]]; then
    grep -q -- "--disable-apiserver" "$sandbox/$member/k3s.service"
    [[ ! -e $sandbox/$member/data/agent/images/workloads.tar ]]
  fi
  if [[ $member == mixed ]]; then
    grep -q -- 'compact-mixed=true' "$sandbox/$member/k3s.service"
    grep -q -- 'kube-reserved=memory=320Mi' "$sandbox/$member/k3s.service"
  else
    ! grep -q -- 'compact-mixed' "$sandbox/$member/k3s.service"
  fi
  ess_root=$original
done
mkdir "$sandbox/clean"
touch "$sandbox/clean/missing"
reject clean join-agent "${cleanup_args[@]}"
cmp "$ess_root/offline/workloads.tar" "$assets/workloads.tar"
mv "$sandbox/clean/missing" "$sandbox/clean/recovered"
run_host clean join-agent "${cleanup_args[@]}"
for name in workloads.tar "k3s-airgap-images-$cpu.tar.zst"; do
  [[ ! -e $ess_root/offline/$name ]]
  cmp "$sandbox/clean/data/agent/images/$name" "$assets/$name"
done
[[ ! -e $ess_root/offline/k3s && -f $ess_root/offline/manifest.json ]]
[[ $(cat "$sandbox/clean/state/parent-digest") == "$parent" ]]
touch "$ess_root/offline/user-file"
run_host clean join-agent "${cleanup_args[@]}"
[[ -e $ess_root/offline/user-file && $(wc -l <"$sandbox/clean/calls") == 1 ]]
ln -s "$sandbox/token" "$ess_root/offline/workloads.tar"
reject clean join-agent "${cleanup_args[@]}"
[[ -L $ess_root/offline/workloads.tar && -s $sandbox/token ]]
unlink "$ess_root/offline/workloads.tar"
echo corrupt >> "$sandbox/clean/data/agent/images/workloads.tar"
reject clean join-agent "${cleanup_args[@]}"
run_host small init --starter "${common[@]}"
grep -q -- 'node-monitor-grace-period=22s' "$sandbox/small/k3s.service"
grep -q '^GOGC=25$' "$sandbox/small/k3s.service.env"
reject small init "${common[@]}"
reject wrong join-agent --starter "${common[@]}" "${join[@]}"
run_host c join-server "${common[@]}" "${join[@]}"
grep -q '^agent --server https://10.0.0.5:6443 --token-file ' "$sandbox/b/k3s-agent.service"
grep -q '^server --disable=traefik --disable=servicelb --server ' "$sandbox/c/k3s.service"
cmp "$sandbox/b/state/token" "$sandbox/token"
if grep -q private-secret "$sandbox/b/k3s-agent.service"; then fail 'leaked token'; fi
echo changed >>"$sandbox/b/k3s-agent.service"
reject b join-agent "${common[@]}" "${join[@]}"
# An incorrectly labelled binary must not reserve the host or run the installer.
test_version=v1.34.2+k3s1 reject f init "${common[@]}"
[[ ! -e $sandbox/f/calls && ! -e $sandbox/f/state/identity ]]
mkdir "$sandbox/g" "$sandbox/h"
touch "$sandbox/g/fail-install" "$sandbox/h/fail-start"
reject g init "${common[@]}"
[[ ! -e $sandbox/g/state/installed && ! -e $sandbox/g/actions ]]
mv "$sandbox/g/fail-install" "$sandbox/g/retry-install"
run_host g init "${common[@]}"
[[ $(wc -l <"$sandbox/g/calls") == 2 ]]
reject h join-agent "${common[@]}" "${join[@]}"
[[ -e $sandbox/h/state/installed && ! -e $sandbox/h/state/ready ]]
mv "$sandbox/h/fail-start" "$sandbox/h/retry-start"
run_host h join-agent "${common[@]}" "${join[@]}"
[[ $(wc -l <"$sandbox/h/calls") == 1 ]]
grep -q '^is-active --quiet k3s-agent$' "$sandbox/h/actions"
mkdir -p "$sandbox/d/data"
reject d init "${common[@]}"
echo corrupt >>"$package/install.sh"
reject e init "${common[@]}"
[[ ! -e $sandbox/e/calls ]]
echo 'K3s bootstrap simulation passed'
