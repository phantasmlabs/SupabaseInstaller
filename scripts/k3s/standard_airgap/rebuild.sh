#!/usr/bin/env bash
set -euo pipefail
dir="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$dir/../../.." && pwd)"
node="$root/scripts/install-supabase-node.sh"
export PYTHONPATH="$root/scripts/k3s"
cd "$root"
python3 -B scripts/k3s/supabase_sql.py
mkdir -p "$root/output/dist"
stage=$(mktemp -d "$root/output/dist/build.XXXXXXXX")
echo "Building in $stage/bundle"
mkdir -p "$stage"/{cache,empty,bundle/images,bundle/release}
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$stage/cache/cache" ./scripts/k3s/standard_cache_agent
cp scripts/k3s/standard_cache_agent/Dockerfile "$stage/cache/"
docker buildx build --network=none --platform=linux/amd64 -t sbi/standard-cache:v1 --output "type=docker,dest=$stage/cache-amd64.tar" "$stage/cache"
docker buildx build --platform=linux/amd64 -t sbi/standard-havip:v1 --output "type=docker,dest=$stage/havip-amd64.tar" scripts/k3s/standard_havip_agent
mkdir -p "$stage/vip"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$stage/vip/vip" ./scripts/k3s/standard_vip_agent
cp scripts/k3s/standard_vip_agent/Dockerfile "$stage/vip/"
docker buildx build --network=none --platform=linux/amd64 -t sbi/standard-vip:v1 --output "type=docker,dest=$stage/vip-amd64.tar" "$stage/vip"
cd "$stage/bundle"
while read -r src; do
    tag=${src%@*}
    tag=${tag#docker.io/}
    tag=${tag#library/}
    case "$tag" in
        redis:*|haproxy:*|nginx:*) file="$stage/${tag%:*}-amd64.tar" ;;
        *) file="$PWD/images/$(echo "$tag"|tr '/:' '__').tar" ;;
    esac
    printf 'FROM %s\n' "$src" | docker buildx build --network=none --platform=linux/amd64 -t "$tag" --output "type=docker,dest=$file" -f - "$stage/empty"
done < "$dir/sources.lock"
python3 -B "$dir/merge.py" --entry
python3 -B "$dir/merge.py"
for f in sha256sum-amd64.txt k3s k3s-airgap-images-amd64.tar.zst; do
    curl -fsSL --retry 3 "https://github.com/k3s-io/k3s/releases/download/v1.35.2%2Bk3s1/$f" -o "release/$f"
done
curl -fsSL --retry 3 https://raw.githubusercontent.com/k3s-io/k3s/v1.35.2%2Bk3s1/install.sh -o release/install.sh
"$node" k3s pack --source "$PWD/release" --version v1.35.2+k3s1 --arch amd64 \
    --installer-sha256 8598e002e61d658fed7b7542fc6d2c66d8da6eae69e088830105d2ee1ffb6d91 \
    --checksums-sha256 730a5832f22a46ccfc63de5e85eb2d249b793067699ddcc2466a6c48a20d192d \
    --workloads "$PWD/workloads.tar" --bundle "$PWD/offline-amd64" > digest
"$node" k3s verify --bundle "$PWD/offline-amd64" --arch amd64 --digest "$(cat digest)"
python3 -IB "$dir/installer.py" standard-installer.tar.gz
shasum -a 256 standard-installer.tar.gz entry-amd64.tar offline-amd64/* > SHA256SUMS
shasum -a 256 -c SHA256SUMS
cat digest
python3 -IB "$dir/full.py" --source "$PWD" --output "$PWD/distribution"
