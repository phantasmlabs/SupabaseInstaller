#!/usr/bin/env bash
# Single Docker engine, synthetic data, cached images, no project or target input.
set -euo pipefail
if (( $# )); then echo "This local drill accepts no arguments." >&2; exit 2; fi
cd "$(dirname "$0")/.."
unset PROJECT_ROOT PROVISIONER_MODE MANAGER_TOKEN PROVISIONER_TOKEN DATABASE_BACKUP_KEY_FILE DATABASE_BACKUP_ROOT
export GOCACHE="${GOCACHE:-/tmp/supabase-installer-go-cache}"
if [[ $(uname -s) == Darwin ]]; then export TMPDIR=/private/tmp; fi
pkg=./apps/provisioner/internal/dbbackup
go test -race -count=1 -run '^Test(RestorePoint|BackupExport|BackupRetention)' "$pkg" ./apps/provisioner/cmd/provisioner
for image in supabase/postgres:17.6.1.136 public.ecr.aws/supabase/postgres:17.6.1.156; do
  printf 'Offline recovery — %s\n' "$image"
  docker image inspect --format '{{.Id}}' "$image"
  SBI_TEST_BACKUP_IMAGE="$image" go test -tags=integration -count=1 -run '^TestRestorePointDocker$' -v "$pkg"
done
