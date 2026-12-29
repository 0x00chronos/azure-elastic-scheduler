#!/usr/bin/env bash
# Package and upload customized Java/Spark archives, or issue fresh read-only URLs.
set +x
set -euo pipefail
umask 077

source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib/runtime-config.sh"

usage() {
    cat <<'USAGE'
Usage:
  upload-runtime.sh [--config FILE] package [STAGE_DIR]
  upload-runtime.sh [--config FILE] publish [ACCOUNT CONTAINER [STAGE_DIR]]
  upload-runtime.sh [--config FILE] upload  [ACCOUNT CONTAINER [STAGE_DIR]]
  upload-runtime.sh [--config FILE] sas     [ACCOUNT CONTAINER]

Default config: conf/runtime/runtime.conf (or RUNTIME_CONFIG).
package: build local versioned Java/Spark archives only; no Azure access.
publish: build then upload using configured account/container.
upload: upload the configured versioned archives (or explicit legacy STAGE_DIR).
sas: emit fresh shell exports for short-lived, blob-specific read-only URLs.

AUTH_MODE=key or sas in runtime config. Provide AZURE_STORAGE_KEY or
AZURE_STORAGE_SAS_TOKEN via environment/private prompt, never in config.
Uploads use AzCopy v10; local signing/properties checks use Python 3 stdlib.
The container must already exist. Existing blobs are never intentionally overwritten.
USAGE
}
fail() { runtime_fail "$@"; }
log() { runtime_log "$@"; }

if [[ ${1:-} == -h || ${1:-} == --help ]]; then usage; exit 0; fi
config=$runtime_config_default
if [[ "${1:-}" == --config ]]; then [[ $# -ge 2 ]] || fail 'Missing --config file'; config=$2; shift 2; fi
[[ $# -ge 1 ]] || { usage >&2; exit 2; }
mode=$1; shift
runtime_load "$config"
explicit_stage=false
case "$mode" in
    package)
        [[ $# -le 1 ]] || { usage >&2; exit 2; }
        if [[ $# -eq 1 ]]; then stage=$1; explicit_stage=true; fi
        ;;
    publish|upload|sas)
        case $# in
            0) ;;
            2) account=$1; container=$2 ;;
            3) [[ "$mode" != sas ]] || fail 'sas does not take a staging directory'
               account=$1; container=$2; stage=$3; explicit_stage=true ;;
            *) usage >&2; exit 2 ;;
        esac
        [[ "$account" =~ ^[a-z0-9]{3,24}$ ]] || fail 'Set STORAGE_ACCOUNT in runtime config or specify account and container'
        [[ "$container" =~ ^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$ && "$container" != *--* ]] || fail 'Invalid container name'
        ;;
    *) usage >&2; exit 2 ;;
esac
java_blob="jdk/$jdk_version/linux-amd64/java.tar.gz"
spark_blob="spark/$spark_version/$revision/linux-amd64/spark.tar.gz"
# Create deterministic tar archives in a versioned local artifacts directory.
# No source directory or prior archive is overwritten; a changed revision must
# use a new artifact path. Tar root names java/ and spark/ remain unchanged.
package_runtime() (
    set -euo pipefail
    local src=$1 release work='' tar_bin component target
    runtime_lock
    trap '[[ -z "$work" ]] || rm -rf -- "$work"; rmdir -- "$stage/.runtime.lock" || true' EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    runtime_check_versions
    for component in java spark; do
        [[ -d "$src/$component" && ! -L "$src/$component" ]] ||
            fail "Missing directory or unexpected symlink: $src/$component"
    done
    [[ -x "$src/java/bin/java" && -x "$src/spark/bin/spark-submit" &&
       -x "$src/spark/sbin/start-master.sh" && -x "$src/spark/sbin/start-worker.sh" ]] ||
        fail 'Java/Spark directories do not contain the expected executable files'
    if command -v gtar >/dev/null; then tar_bin=gtar; else tar_bin=tar; fi
    [[ "$("$tar_bin" --version)" == *"GNU tar"* ]] ||
        fail 'publish requires GNU tar (on macOS install gnu-tar)'
    command -v gzip >/dev/null || fail 'gzip is required'
    release="$src/artifacts/jdk-$jdk_version-spark-$spark_version-$revision"
    [[ ! -L "$src/artifacts" && ! -L "$release" ]] || fail 'Unexpected artifact directory symlink'
    mkdir -p -- "$release"
    [[ ! -L "$release" ]] || fail "Artifact directory is a symlink: $release"
    work=$(mktemp -d "$release/.publish.XXXXXX")
    unset TAR_OPTIONS GZIP
    # Explicitly disable platform metadata as well as Finder files; do not
    # filter legitimate hidden runtime files.
    export LC_ALL=C COPYFILE_DISABLE=1
    local pattern
    local -a mac_metadata=(.DS_Store '._*' __MACOSX .AppleDouble .Spotlight-V100 .Trashes .fseventsd .TemporaryItems .DocumentRevisions-V100 .VolumeIcon.icns .LSOverride)
    local -a mac_excludes=()
    for pattern in "${mac_metadata[@]}"; do
        mac_excludes+=(--exclude="$pattern" --exclude="*/$pattern")
    done
    for component in java spark; do
        log "Packaging $src/$component"
        "$tar_bin" --no-xattrs --no-acls --no-selinux "${mac_excludes[@]}" --sort=name --format=posix \
            --pax-option=delete=atime,delete=ctime,exthdr.name=%d/PaxHeaders/%f \
            --mtime=@0 --owner=0 --group=0 --numeric-owner \
            -C "$src" -cf - "$component" | gzip -n > "$work/$component.tar.gz"
    done
    # Inspect both existing paths before publishing either new archive.
    for component in java spark; do
        target="$release/$component.tar.gz"
        if [[ -e "$target" || -L "$target" ]]; then
            [[ -f "$target" && ! -L "$target" ]] && cmp -s "$target" "$work/$component.tar.gz" ||
                fail "Existing local artifact differs: $target; increase SPARK_REVISION or change JDK_VERSION"
        fi
    done
    for component in java spark; do
        target="$release/$component.tar.gz"
        if [[ ! -e "$target" ]]; then
            # Exclusive creation even if another process touches the path.
            ln -- "$work/$component.tar.gz" "$target" || fail "Cannot publish artifact: $target"
        fi
        log "Packaged: $target"
    done
    printf '%s' "$release"
)

if [[ "$mode" != sas ]]; then runtime_stage no; fi
if [[ "$mode" == package ]]; then
    package_runtime "$stage"
    printf '\n'
    exit 0
fi
command -v python3 >/dev/null || fail 'Python 3 is required for SAS and Blob properties (no Azure CLI needed)'
if [[ "$mode" == upload || "$mode" == publish ]]; then
    command -v azcopy >/dev/null || fail 'AzCopy v10 is required'
    if [[ "$mode" == publish ]]; then
        stage=$(package_runtime "$stage")
        mode=upload
    elif [[ "$explicit_stage" == false ]]; then
        versioned="$stage/artifacts/jdk-$jdk_version-spark-$spark_version-$revision"
        if [[ -e "$versioned" || -L "$versioned" ]]; then
            [[ -d "$versioned" && ! -L "$versioned" && ! -L "$stage/artifacts" ]] ||
                fail 'Unexpected versioned artifact directory type'
            stage=$versioned
        fi
    fi
    for file in "$stage/java.tar.gz" "$stage/spark.tar.gz"; do
        [[ -f "$file" && ! -L "$file" && -s "$file" ]] || fail "Missing or unsafe archive: $file"
    done
fi

prompt_secret() {
    local label=$1 name=$2
    [[ -t 0 || -r /dev/tty ]] || fail "Set $name in the environment"
    local value
    if ! read -rs -p "$label: " value </dev/tty; then
        fail "Set $name in the environment"
    fi
    printf '\n' >&2
    [[ -n "$value" ]] || fail "Missing credential: $name"
    printf -v "$name" '%s' "$value"
    export "$name"
}
case "$auth_mode/$mode" in
    key/*)
        [[ -n ${AZURE_STORAGE_KEY:-} ]] || prompt_secret 'Storage account key' AZURE_STORAGE_KEY
        export AZURE_STORAGE_KEY
        ;;
    sas/upload)
        [[ -n ${AZURE_STORAGE_SAS_TOKEN:-} ]] || prompt_secret 'Storage SAS token' AZURE_STORAGE_SAS_TOKEN
        export AZURE_STORAGE_SAS_TOKEN
        ;;
    sas/sas)
        # An existing upload SAS cannot mint a new, narrower SAS.
        if [[ -z ${AZURE_STORAGE_READ_SAS_TOKEN:-} && -z ${AZURE_STORAGE_SAS_TOKEN:-} &&
              -z ${AZURE_JAVA_READ_SAS_TOKEN:-} && -z ${AZURE_SPARK_READ_SAS_TOKEN:-} ]]; then
            prompt_secret 'Read-only container SAS token (sp=r)' AZURE_STORAGE_READ_SAS_TOKEN
        fi
        ;;
esac
unset AZURE_STORAGE_CONNECTION_STRING
exec python3 "$runtime_root/scripts/lib/blob_runtime.py" "$mode" "$account" "$cloud" \
    "$container" "$ttl" "$auth_mode" "$stage" "$java_blob" "$spark_blob"
