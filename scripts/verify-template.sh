#!/bin/sh
set -eu

repository_root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
if [ "$#" -gt 1 ]; then
  echo "usage: $0 [path-to-unmodified-v0.8.0-docker-directory]" >&2
  exit 2
fi
template_dir=${1:-"$repository_root/internal/templates/self-hosted-v0.8.0"}
expected="af4f6b1589fbf5efe57a4679f33f7f3b8d8c46b33a36c733ce77c4581ce25a81"

actual=$(
  CDPATH= cd -- "$template_dir"
  find . -type f -print0 | LC_ALL=C sort -z | xargs -0 shasum -a 256 | shasum -a 256 | awk '{print $1}'
)

if [ "$actual" != "$expected" ]; then
  echo "official template checksum mismatch: expected $expected, got $actual" >&2
  exit 1
fi

echo "official Supabase self-hosted/v0.8.0 template verified"
