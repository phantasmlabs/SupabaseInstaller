"""Remote half of a project drain. No cloud actions, data removal or uninstallation."""
import re
import shlex

import cluster_join as join
import ssh_deploy as ssh
from ssh_deploy import require


def _run(args, target, key, worker, action):
    require(set(target) == {"host", "port", "fingerprint", "user"})
    join._private(args.server)
    join._private(target["host"])
    ssh.destination(target["host"], target["port"], getattr(args, "excluded", ()))
    require(target["host"] == worker["ip"] != args.server
            and re.fullmatch(r"[a-z_][a-z0-9_-]{0,31}", target["user"])
            and re.fullmatch(ssh.FINGERPRINT, target["fingerprint"])
            and re.fullmatch(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?", worker["name"])
            and re.fullmatch(r"[a-z0-9-]{1,64}", worker["uid"])
            and re.fullmatch(r"[0-9a-f]{64}", args.digest)
            and re.fullmatch(r"[0-9a-f]{32}", args.operation))
    params = shlex.join([action, worker["name"], worker["ip"], worker["uid"],
                         args.server, args.operation, args.digest])
    with ssh.connect(target, key, args.runtime) as run:
        result = run("set -- " + params + "\n" + COMMAND, timeout=150)
    require(result == "verified", "Worker state unconfirmed")
    return True


def preflight(args, target, key, worker):
    return _run(args, target, key, worker, "check")


def stop(args, target, key, worker):
    """Run only after the guarded cluster-side drain and before node deletion."""
    return _run(args, target, key, worker, "stop")


def resume(args, target, key, worker):
    """Caller must confirm that deletion has not occurred before rolling back."""
    return _run(args, target, key, worker, "resume")


# Recheck identity inside the same SSH command as each mutation. The bootstrap
# audit files and the kubelet's own API view must agree with the manager.
COMMAND = r"""
action=$1 node=$2 ip=$3 uid=$4 server=$5 owner=$6 digest=$7
state=/var/lib/supabase-manager-k3s
data=/var/lib/rancher/k3s
unit=k3s-agent.service
marker=$state/retiring
test "$(id -u)" = 0
exec 9>/run/sbi-install.lock
flock -n 9
exec 8>/run/supabase-manager-k3s.lock
flock -n 8
test "$(hostname | tr A-Z a-z)" = "$node"
test "$(stat -c %u:%a "$state")" = 0:700 && test ! -L "$state" || exit 1
test -d "$data/agent"
test ! -e "$data/server"
test ! -e /etc/rancher/k3s/k3s.yaml
test -f "$state/ready"
test ! -L "$marker"
grep -Eq '^[a-f0-9]{64}$' /opt/sbi/.ssh-release
id=()
while IFS= read -r line; do id+=("$line"); done < "$state/identity"
test "${#id[@]}" = 5
test "${id[0]}" = join-agent
if test -e "$state/parent-digest" || test -L "$state/parent-digest"; then
    test -f "$state/parent-digest" && test ! -L "$state/parent-digest" || exit 1
    test "$(cat "$state/parent-digest")" = "$digest"
    [[ ${id[1]} =~ ^[a-f0-9]{64}$ ]]
    test "$(sha256sum /opt/sbi/offline/manifest.json | cut -d' ' -f1)" = "${id[1]}"
else
    test "${id[1]}" = "$digest"
fi
test "${id[2]}" = "https://$server:6443"
test "${id[3]}" = "$node"
[[ ${id[4]} =~ ^guard=[a-f0-9]{32}$ ]]
test "$(systemctl show -p FragmentPath --value "$unit")" = "/etc/systemd/system/$unit"
test -z "$(systemctl show -p DropInPaths --value "$unit")"
sha256sum --status -c "$state/installed"
pin="$uid $owner $node $ip ${id[4]}"
active() {
    test "$(systemctl is-enabled "$unit")" = enabled
    test "$(systemctl show -p ActiveState --value "$unit")" = active
}
if test "$action" = resume; then
    if test -e "$marker"; then
        test "$(cat "$marker")" = "$pin"
        timeout 110 systemctl enable --now "$unit" >/dev/null
        active
        rm -- "$marker"
    else
        active
    fi
else
    active
    test ! -e "$marker"
    dir=$(mktemp -d "$state/check.XXXXXXXX")
    trap 'rm -f -- "$dir/kubectl"; rmdir "$dir"' EXIT
    ln -s /usr/local/bin/k3s "$dir/kubectl"
    "$dir/kubectl" --kubeconfig="$data/agent/kubelet.kubeconfig" --request-timeout=8s get node "$node" -o json |
        python3 -I -B -c '
import json, sys
n = json.load(sys.stdin)
m = n["metadata"]
name, uid, ip, owner, action = sys.argv[1:]
if not (m["name"] == name and m["uid"] == uid and not m.get("deletionTimestamp")
        and m["labels"].get("supabase-manager.io/project") == owner
        and any(a["type"] == "InternalIP" and a["address"] == ip for a in n["status"]["addresses"])
        and (action == "check" or n["spec"].get("unschedulable") is True)):
    sys.exit(1)
' "$node" "$uid" "$ip" "$owner" "$action"
    if test "$action" = stop; then
        printf '%s\n' "$pin" >"$marker"
        timeout 110 systemctl disable --now "$unit" >/dev/null
        test "$(systemctl is-enabled "$unit")" = disabled
        test "$(systemctl show -p ActiveState --value "$unit")" = inactive
    fi
fi
echo verified
"""
