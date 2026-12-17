#!/usr/bin/env bash
# Migrate only the previous SBI per-version profile. Preserve Ubuntu's rules.
set -euo pipefail
umask 077
cd /etc/apparmor.d
bin=$(readlink -e /var/lib/rancher/k3s/data/current/bin/runc)
[[ $bin =~ ^/var/lib/rancher/k3s/data/[a-f0-9]{64}/bin/runc$ && -x $bin ]]
[[ $(stat -c %u "$bin") == 0 && ! -L runc ]]
if grep -Fq ",${bin#/}}" runc && [[ ! -e sbi-k3s-runc ]]; then
  echo "K3s runc already mapped"
  exit 0
fi
grep -Fxq "profile sbi-k3s-runc $bin flags=(unconfined) {" sbi-k3s-runc
grep -Fxq 'profile runc /usr/{bin,sbin}/runc flags=(unconfined) {' runc
backup=$(mktemp -d /etc/sbi/runc-backup.XXXXXXXX)
echo "backup=$backup"
cp -p runc sbi-k3s-runc "$backup/"
sed "s@^profile runc /usr/{bin,sbin}/runc @profile runc /{usr/bin/runc,usr/sbin/runc,${bin#/}} @" runc > "$backup/new"
grep -Fq ",${bin#/}}" "$backup/new"
apparmor_parser -Q -T "$backup/new"
rollback() {
  cp -p "$backup/runc" "$backup/sbi-k3s-runc" .
  apparmor_parser -r -T runc
  apparmor_parser -r -T sbi-k3s-runc
}
trap rollback ERR
apparmor_parser -R sbi-k3s-runc
mv sbi-k3s-runc "$backup/previous"
install -m 644 "$backup/new" runc
apparmor_parser -r -T runc
grep -Fx 'runc (unconfined)' /sys/kernel/security/apparmor/profiles
grep -Fx 'cri-containerd.apparmor.d (enforce)' /sys/kernel/security/apparmor/profiles
trap - ERR
