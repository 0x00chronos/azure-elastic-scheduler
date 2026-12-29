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

AZURE_STORAGE_KEY comes from the environment or a private prompt, never config.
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
case "$cloud" in
    china) suffix=blob.core.chinacloudapi.cn ;;
    public) suffix=blob.core.windows.net ;;
esac
endpoint="https://$account.$suffix"
base="$endpoint/$container"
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
command -v az >/dev/null || fail 'Azure CLI is required'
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

if [[ -z ${AZURE_STORAGE_KEY:-} ]]; then
    [[ -r /dev/tty ]] || fail 'Set AZURE_STORAGE_KEY in the environment'
    read -rs -p 'Storage account key: ' AZURE_STORAGE_KEY </dev/tty
    printf '\n' >&2
fi
[[ -n "$AZURE_STORAGE_KEY" ]] || fail 'Storage account key must not be empty'
export AZURE_STORAGE_KEY
unset AZURE_STORAGE_CONNECTION_STRING AZURE_STORAGE_SAS_TOKEN
trap 'unset AZURE_STORAGE_KEY' EXIT
# Explicit data-plane endpoint avoids changing the Azure CLI default cloud.
az_args=(--account-name "$account" --blob-endpoint "$endpoint" --auth-mode key --container-name "$container" --only-show-errors)

expiry() {
    if date -u -d "+$ttl hours" +'%Y-%m-%dT%H:%MZ' 2>/dev/null; then return; fi
    date -u -v+"${ttl}"H +'%Y-%m-%dT%H:%MZ'
}
make_sas() {
    local blob=$1 permissions=$2 token until
    until=$(expiry) || return 1
    token=$(az storage blob generate-sas "${az_args[@]}" --name "$blob" \
        --permissions "$permissions" --expiry "$until" --https-only -o tsv) || return 1
    token=${token#\?}
    [[ -n "$token" && "$token" == *sig=* && "$token" != *$'\n'* ]] || return 1
    printf '%s' "$token"
}
hash_file() {
    local file=$1
    if command -v sha256sum >/dev/null; then
        sha256sum "$file" | awk '{print $1}'
    else
        shasum -a 256 "$file" | awk '{print $1}'
    fi
}
remote_hash() {
    az storage blob show "${az_args[@]}" --name "$1" --query metadata.sha256 -o tsv
}
remote_size() {
    az storage blob show "${az_args[@]}" --name "$1" --query properties.contentLength -o tsv
}
upload_one() {
    local file=$1 blob=$2 digest size found token actual actual_size
    digest=$(hash_file "$file") || fail "Cannot calculate SHA256: $file"
    [[ "$digest" =~ ^[0-9a-f]{64}$ ]] || fail 'Unexpected SHA256 output'
    size=$(wc -c < "$file" | tr -d '[:space:]')
    found=$(az storage blob exists "${az_args[@]}" --name "$blob" --query exists -o tsv) || fail "Cannot check blob: $blob"
    case "$found" in
        true) log "Already exists; validating metadata and size: $blob" ;;
        false)
            token=$(make_sas "$blob" rcw) || fail "Unable to generate upload SAS: $blob"
            log "Uploading: $blob"
            # Do not provide the account key to azcopy itself; it only needs SAS.
            ( unset AZURE_STORAGE_KEY; azcopy copy "$file" "$base/$blob?$token" \
                --overwrite=false --metadata "sha256=$digest" --put-md5 ) >&2 || fail "AzCopy failed: $blob"
            ;;
        *) fail "Unexpected blob existence result: $blob" ;;
    esac
    actual=$(remote_hash "$blob") || fail "Cannot inspect remote SHA256 metadata: $blob"
    actual_size=$(remote_size "$blob") || fail "Cannot inspect remote size: $blob"
    [[ "$actual" == "$digest" && "$actual_size" == "$size" ]] || fail "Existing blob metadata or size differs: $blob; choose a new version/revision"
    # Content integrity is checked against this SHA256 again on every VM download.
    log "Ready: $base/$blob"
    printf '%s' "$digest"
}

if [[ "$mode" == upload ]]; then
    java_hash=$(upload_one "$stage/java.tar.gz" "$java_blob")
    spark_hash=$(upload_one "$stage/spark.tar.gz" "$spark_blob")
    printf 'spark:\n  java_sha256: "%s"\n  spark_sha256: "%s"\n' "$java_hash" "$spark_hash"
else
    # No uploads and no local archives needed for refreshing read access.
    java_hash=$(remote_hash "$java_blob") || fail "Cannot inspect Java blob"
    spark_hash=$(remote_hash "$spark_blob") || fail "Cannot inspect Spark blob"
    [[ "$java_hash" =~ ^[0-9a-f]{64}$ && "$spark_hash" =~ ^[0-9a-f]{64}$ ]] || fail 'Missing SHA256 metadata; upload the runtime first'
    java_sas=$(make_sas "$java_blob" r) || fail 'Unable to generate Java read SAS'
    spark_sas=$(make_sas "$spark_blob" r) || fail 'Unable to generate Spark read SAS'
    # Intended for command substitution; do not tee or save the credentials.
    printf 'export AES_JAVA_BLOB_URL=%q\n' "$base/$java_blob?$java_sas"
    printf 'export AES_SPARK_BLOB_URL=%q\n' "$base/$spark_blob?$spark_sas"
    log "Read-only SAS created for $ttl hour(s)"
    log "java_sha256=$java_hash"
    log "spark_sha256=$spark_hash"
fi
