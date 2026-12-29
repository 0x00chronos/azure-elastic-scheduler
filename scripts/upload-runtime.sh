#!/usr/bin/env bash
# Upload separately prepared Java/Spark archives, or issue fresh read-only URLs.
set +x
set -euo pipefail

usage() {
    cat <<'USAGE'
Usage:
  upload-runtime.sh upload ACCOUNT CONTAINER [STAGE_DIR]
  upload-runtime.sh sas    ACCOUNT CONTAINER

Optional environment:
  AZURE_STORAGE_KEY  Storage account key (otherwise prompt privately)
  AZURE_CLOUD        china (default) or public
  JDK_VERSION        17.0.21.1-1 (matches download-runtime.sh)
  SPARK_VERSION      3.5.0
  SPARK_REVISION     v1 (increment for each changed custom package)
  SAS_TTL_HOURS      2 (1-24)

Local archives: STAGE_DIR/java.tar.gz and STAGE_DIR/spark.tar.gz
The container must already exist. Existing blobs are never intentionally overwritten.
The sas command emits shell exports for short-lived, blob-specific read-only URLs.
USAGE
}
fail() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }
log() { printf '[runtime] %s\n' "$*" >&2; }

if [[ ${1:-} == -h || ${1:-} == --help ]]; then usage; exit 0; fi
[[ $# -ge 3 && $# -le 4 ]] || { usage >&2; exit 2; }
mode=$1 account=$2 container=$3
stage=${4:-spark-runtime-stage}
case "$mode" in
    upload) ;;
    sas) [[ $# -eq 3 ]] || fail 'sas does not take a staging directory' ;;
    *) usage >&2; exit 2 ;;
esac

jdk_version=${JDK_VERSION:-17.0.21.1-1}
spark_version=${SPARK_VERSION:-3.5.0}
revision=${SPARK_REVISION:-v1}
ttl=${SAS_TTL_HOURS:-2}
[[ "$account" =~ ^[a-z0-9]{3,24}$ ]] || fail 'Invalid storage account name'
[[ "$container" =~ ^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$ && "$container" != *--* ]] || fail 'Invalid container name'
for component in "$jdk_version" "$spark_version" "$revision"; do
    [[ "$component" =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$ ]] || fail 'Invalid version or revision'
done
[[ "$ttl" =~ ^([1-9]|1[0-9]|2[0-4])$ ]] || fail 'SAS_TTL_HOURS must be 1-24'
case "${AZURE_CLOUD:-china}" in
    china) suffix=blob.core.chinacloudapi.cn ;;
    public) suffix=blob.core.windows.net ;;
    *) fail 'AZURE_CLOUD must be china or public' ;;
esac
endpoint="https://$account.$suffix"
base="$endpoint/$container"
java_blob="jdk/$jdk_version/linux-amd64/java.tar.gz"
spark_blob="spark/$spark_version/$revision/linux-amd64/spark.tar.gz"
command -v az >/dev/null || fail 'Azure CLI is required'
if [[ "$mode" == upload ]]; then
    command -v azcopy >/dev/null || fail 'AzCopy v10 is required'
    for file in "$stage/java.tar.gz" "$stage/spark.tar.gz"; do
        [[ -f "$file" && -s "$file" ]] || fail "Missing or empty archive: $file"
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
