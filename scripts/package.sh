#!/usr/bin/env bash
# Build a local deployment archive or a template-only CI archive.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"
go_bin="${GO:-go}"
target_os="${1:-$("$go_bin" env GOOS)}"
target_arch="${2:-$("$go_bin" env GOARCH)}"
version="${3:-dev}"
mode="${4:-deployment}"

case "$mode" in
  deployment|template) ;;
  *) echo "Unsupported package mode: $mode (deployment or template)" >&2; exit 2 ;;
esac
if [[ "$mode" == deployment && "${GITHUB_ACTIONS:-}" == true ]]; then
  echo "Local deployment packaging is not allowed in GitHub Actions; use make package-template." >&2
  exit 2
fi
# Deployment archives can contain private keys and production configuration.
umask 077
# Suppress macOS tar's automatically generated AppleDouble metadata.
export COPYFILE_DISABLE=1
unset TAR_OPTIONS GZIP
# COPYFILE_DISABLE handles AppleDouble files but not libarchive PAX xattrs
# (e.g. com.apple.provenance). Suppress filesystem-specific metadata both
# during config staging and on the final archive, without changing file modes.
tar_bin=tar
if command -v gtar >/dev/null; then tar_bin=gtar; fi
case "$("$tar_bin" --version)" in
  *"GNU tar"*) tar_metadata=(--no-xattrs --no-acls --no-selinux) ;;
  *bsdtar*|*libarchive*)
    tar_metadata=(--no-xattrs --no-acls --no-fflags)
    if [[ "$(uname -s)" == Darwin ]]; then tar_metadata+=(--no-mac-metadata); fi
    ;;
  *) echo "Unsupported tar implementation; use GNU tar or bsdtar." >&2; exit 2 ;;
esac
mac_metadata=(.DS_Store '._*' __MACOSX .AppleDouble .Spotlight-V100 .Trashes .fseventsd .TemporaryItems .DocumentRevisions-V100 .VolumeIcon.icns .LSOverride)
mac_excludes=()
mac_find_match=(-name "${mac_metadata[0]}")
for pattern in "${mac_metadata[@]}"; do
  mac_excludes+=(--exclude="$pattern" --exclude="*/$pattern")
done
for pattern in "${mac_metadata[@]:1}"; do
  mac_find_match+=(-o -name "$pattern")
done

case "$target_os/$target_arch" in
  linux/amd64|linux/arm64|darwin/amd64|darwin/arm64) ;;
  *) echo "Unsupported package target: $target_os/$target_arch" >&2; exit 2 ;;
esac
if [[ ! "$version" =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$ ]]; then
  echo "Invalid package version (expected 1-80 safe filename characters)" >&2
  exit 2
fi

# Check local inputs before starting an expensive build. Do not follow links
# outside the deployment configuration or copy sockets/devices.
local_conf=()
if [[ "$mode" == deployment ]]; then
  if [[ ! -f cluster.yaml || -L cluster.yaml ]]; then
    echo "Missing regular local cluster.yaml; copy and configure cluster.example.yaml first." >&2
    exit 2
  fi
  if [[ ! -d conf || -L conf ]]; then
    echo "Missing regular local conf/ directory." >&2
    exit 2
  fi
  shopt -s dotglob nullglob
  for entry in conf/*; do
    case "${entry##*/}" in spark.example|runtime.example) continue ;; esac
    for pattern in "${mac_metadata[@]}"; do
      [[ "${entry##*/}" == $pattern ]] && continue 2
    done
    local_conf+=("$entry")
    unsupported="$(find "$entry" \( "${mac_find_match[@]}" \) -prune -o \( ! -type d ! -type f \) -print -quit)"
    if [[ -n "$unsupported" ]]; then
      echo "Unsupported non-regular entry in local conf/; replace links or special files with regular files." >&2
      exit 2
    fi
  done
  shopt -u dotglob nullglob
  if [[ -z "${local_conf[0]:-}" ]]; then
    echo "Local conf/ contains no deployment files or directories." >&2
    exit 2
  fi
  # Deployments should carry the actual runtime config, not its example.
  # Validate its literal settings without requiring downloads or Azure access.
  (
    source "$root/scripts/lib/runtime-config.sh"
    runtime_load "$root/conf/runtime/runtime.conf"
    if [[ -e "$stage" || -L "$stage" ]]; then runtime_stage no; fi
  )
fi

name="azure-elastic-scheduler-${version}-${target_os}-${target_arch}"
mkdir -p dist
stage="$(mktemp -d "$root/dist/.package.XXXXXX")"
trap 'rm -rf "$stage"' EXIT
pkg="$stage/$name"
mkdir -p "$pkg/bin" "$pkg/docs" "$pkg/conf" "$pkg/scripts/init" "$pkg/scripts/lib"

# Explicit platform and static Go build, independent of the compiler host.
CGO_ENABLED=0 GOOS="$target_os" GOARCH="$target_arch" \
  "$go_bin" build -mod=readonly -trimpath -o "$pkg/bin/azure-elastic-scheduler" ./cmd/azure-elastic-scheduler
chmod 0755 "$pkg/bin/azure-elastic-scheduler"
install -m 0644 README.md LICENSE "$pkg/"
install -m 0644 docs/design.md "$pkg/docs/"
if [[ "$mode" == deployment ]]; then
  install -m 0600 cluster.yaml "$pkg/"
  "$tar_bin" "${tar_metadata[@]}" "${mac_excludes[@]}" -cf - "${local_conf[@]}" | "$tar_bin" "${tar_metadata[@]}" -xpf - -C "$pkg"
  # Keep executable init scripts executable, but only allow the owner to
  # access packaged config (including SSH private keys).
  chmod -R go-rwx "$pkg/conf"
else
  install -m 0644 cluster.example.yaml "$pkg/"
  mkdir -p "$pkg/conf/spark.example" "$pkg/conf/runtime.example"
  install -m 0644 conf/spark.example/spark-defaults.conf "$pkg/conf/spark.example/"
  install -m 0644 conf/runtime.example/runtime.conf "$pkg/conf/runtime.example/"
fi
install -m 0644 scripts/init/cloud-init.yaml "$pkg/scripts/init/"
install -m 0755 scripts/init/master.sh scripts/init/worker.sh scripts/init/vm-bootstrap.sh "$pkg/scripts/init/"
install -m 0755 scripts/download-runtime.sh scripts/upload-runtime.sh "$pkg/scripts/"
install -m 0644 scripts/lib/runtime-config.sh scripts/lib/blob_runtime.py "$pkg/scripts/lib/"

# Only the explicit configuration paths above are included; never copy state, logs or environment files from the repository root.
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
  printf 'version=%s\ncommit=%s\nos=%s\narch=%s\npackage_mode=%s\n' "$version" "$commit" "$target_os" "$target_arch" "$mode"
  "$go_bin" version
} > "$pkg/BUILD_INFO"

archive="$name.tar.gz"
"$tar_bin" "${tar_metadata[@]}" "${mac_excludes[@]}" -C "$stage" -czf "$stage/$archive" "$name"
(
  cd "$stage"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$archive" > "$archive.sha256"
  else
    shasum -a 256 "$archive" > "$archive.sha256"
  fi
)
chmod 0600 "$stage/$archive" "$stage/$archive.sha256"
mv "$stage/$archive" "$stage/$archive.sha256" dist/
printf 'Created dist/%s and dist/%s.sha256\n' "$archive" "$archive"
