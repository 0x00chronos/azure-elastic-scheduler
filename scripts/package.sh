#!/usr/bin/env bash
# Build a single, self-contained distribution archive from explicitly listed files.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"
go_bin="${GO:-go}"
target_os="${1:-$("$go_bin" env GOOS)}"
target_arch="${2:-$("$go_bin" env GOARCH)}"
version="${3:-dev}"

case "$target_os/$target_arch" in
  linux/amd64|linux/arm64|darwin/amd64|darwin/arm64) ;;
  *) echo "Unsupported package target: $target_os/$target_arch" >&2; exit 2 ;;
esac
if [[ ! "$version" =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$ ]]; then
  echo "Invalid package version (expected 1-80 safe filename characters)" >&2
  exit 2
fi

name="azure-elastic-scheduler-${version}-${target_os}-${target_arch}"
mkdir -p dist
stage="$(mktemp -d "$root/dist/.package.XXXXXX")"
trap 'rm -rf "$stage"' EXIT
pkg="$stage/$name"
mkdir -p "$pkg/bin" "$pkg/docs" "$pkg/conf/spark.example" "$pkg/scripts/init"

# Explicit platform and static Go build, independent of the compiler host.
CGO_ENABLED=0 GOOS="$target_os" GOARCH="$target_arch" \
  "$go_bin" build -mod=readonly -trimpath -o "$pkg/bin/azure-elastic-scheduler" ./cmd/azure-elastic-scheduler
chmod 0755 "$pkg/bin/azure-elastic-scheduler"
install -m 0644 README.md LICENSE "$pkg/"
install -m 0644 docs/design.md "$pkg/docs/"
install -m 0644 cluster.example.yaml "$pkg/"
install -m 0644 conf/spark.example/spark-defaults.conf "$pkg/conf/spark.example/"
install -m 0644 scripts/init/cloud-init.yaml "$pkg/scripts/init/"
install -m 0755 scripts/init/master.sh scripts/init/worker.sh scripts/init/vm-bootstrap.sh "$pkg/scripts/init/"
install -m 0755 scripts/download-runtime.sh scripts/upload-runtime.sh "$pkg/scripts/"

# Do not package caller-specific YAML, keys, credentials, logs, or state.
commit="${GITHUB_SHA:-}"
if [[ ! "$commit" =~ ^[0-9a-fA-F]{40}$ ]]; then
  if [[ "$(git -C "$root" rev-parse --show-toplevel 2>/dev/null || true)" == "$root" ]]; then
    commit="$(git -C "$root" rev-parse --verify HEAD 2>/dev/null || true)"
  else
    commit=""
  fi
fi
if [[ ! "$commit" =~ ^[0-9a-fA-F]{40}$ ]]; then commit="unknown"; fi
{
  printf 'version=%s\ncommit=%s\nos=%s\narch=%s\n' "$version" "$commit" "$target_os" "$target_arch"
  "$go_bin" version
} > "$pkg/BUILD_INFO"

archive="$name.tar.gz"
tar -C "$stage" -czf "$stage/$archive" "$name"
(
  cd "$stage"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$archive" > "$archive.sha256"
  else
    shasum -a 256 "$archive" > "$archive.sha256"
  fi
)
mv "$stage/$archive" "$stage/$archive.sha256" dist/
printf 'Created dist/%s and dist/%s.sha256\n' "$archive" "$archive"
