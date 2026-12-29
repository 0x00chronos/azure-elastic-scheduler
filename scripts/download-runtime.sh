#!/usr/bin/env bash
# Download official Linux amd64 archives, reuse checked caches, reset work trees.
set -euo pipefail
umask 077
export COPYFILE_DISABLE=1
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib/runtime-config.sh"
usage() {
    printf 'Usage: download-runtime.sh [--config FILE] [STAGE_DIR]\n'
    printf 'Re-extract pristine Java/Spark on each run; previous work trees are retained in backups/.\n'
}
if [[ "${1:-}" == -h || "${1:-}" == --help ]]; then usage; exit 0; fi
config=$runtime_config_default
if [[ "${1:-}" == --config ]]; then [[ $# -ge 2 ]] || runtime_fail 'Missing --config file'; config=$2; shift 2; fi
[[ $# -le 1 ]] || { usage >&2; exit 2; }
runtime_load "$config"
if [[ $# -eq 1 ]]; then stage=$1; fi
runtime_stage yes
runtime_lock
work=
backup=
committed=false
swapping=false
cleanup() {
    local rc=$? component
    trap - EXIT
    if [[ "$swapping" == true && "$committed" != true ]]; then
        # Both clean extracts existed before swapping. Recover prior trees if
        # a rename failed, keeping the backup directory for manual recovery.
        for component in java spark; do
            if [[ ! -e "$work/$component" && -d "$stage/$component" ]]; then
                mv -- "$stage/$component" "$work/$component.failed" || runtime_log "Inspect $stage/$component manually"
            fi
            if [[ -d "$backup/$component" && ! -e "$stage/$component" ]]; then
                mv -- "$backup/$component" "$stage/$component" || runtime_log "Restore $backup/$component manually"
            fi
        done
        if [[ -f "$backup/.runtime-versions" ]]; then
            cp -- "$backup/.runtime-versions" "$stage/.runtime-versions" || runtime_log 'Restore prior version marker manually'
        else
            rm -f -- "$stage/.runtime-versions"
        fi
        runtime_log "Reset incomplete; inspect backup: $backup"
    fi
    [[ -z "$work" ]] || rm -rf -- "$work"
    rmdir -- "$stage/.runtime.lock" || true
    exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
for component in downloads backups java spark .runtime-versions; do
    [[ ! -L "$stage/$component" ]] || runtime_fail "Unexpected symbolic link in stage: $component"
done
for component in downloads backups java spark; do
    [[ ! -e "$stage/$component" || -d "$stage/$component" ]] || runtime_fail "Expected directory: $component"
done
[[ ! -e "$stage/.runtime-versions" || -f "$stage/.runtime-versions" ]] || runtime_fail 'Invalid runtime version marker'
mkdir -p -- "$stage/downloads" "$stage/backups"
work=$(mktemp -d "$stage/.download.XXXXXX")
mkdir -- "$work/java" "$work/spark"

JDK_FILE="microsoft-jdk-${jdk_version}-linux-x64.tar.gz"
SPARK_FILE="spark-${spark_version}-bin-hadoop3.tgz"
JDK_URL="https://aka.ms/download-jdk/$JDK_FILE"
SPARK_URL="https://archive.apache.org/dist/spark/spark-$spark_version/$SPARK_FILE"

fetch() { curl -fSL --proto '=https' --proto-redir '=https' --retry 5 --connect-timeout 15 -o "$2" "$1"; }
digest() {
    if command -v "sha${1}sum" >/dev/null; then "sha${1}sum" "$2" | awk '{print $1}'
    else shasum -a "$1" "$2" | awk '{print $1}'; fi
}
checksum() {
    # Handle both bare hashes and GNU/BSD hash-plus-filename formats.
    awk -v n="$(( $1 / 4 ))" '{for(i=1;i<=NF;i++) if(length($i)==n && $i ~ /^[0-9a-fA-F]+$/) {print tolower($i); count++}} END {if(count!=1) exit 1}' "$2"
}
matches() {
    local expected actual
    [[ -f "$2" && ! -L "$2" && -f "$3" && ! -L "$3" ]] || return 1
    expected=$(checksum "$1" "$3") || return 1
    actual=$(digest "$1" "$2") || return 1
    [[ "$expected" == "$actual" ]]
}
ensure_archive() {
    local file=$1 url=$2 checksum_url=$3 bits=$4 archive side path
    archive="$stage/downloads/$file"
    side="$archive.sha$bits"
    for path in "$archive" "$side"; do
        [[ ! -L "$path" && ( ! -e "$path" || -f "$path" ) ]] || runtime_fail 'Unsafe cache file type'
    done
    if matches "$bits" "$archive" "$side"; then
        runtime_log "Using verified cache: $file"
        return
    fi
    runtime_log "Refreshing checksum: $file"
    fetch "$checksum_url" "$work/$file.sha$bits"
    checksum "$bits" "$work/$file.sha$bits" >/dev/null || runtime_fail "Invalid upstream checksum: $file"
    if ! matches "$bits" "$archive" "$work/$file.sha$bits"; then
        runtime_log "Downloading: $file"
        fetch "$url" "$work/$file"
        matches "$bits" "$work/$file" "$work/$file.sha$bits" || runtime_fail "Checksum mismatch: $file"
        mv -f -- "$work/$file" "$archive"
    fi
    mv -f -- "$work/$file.sha$bits" "$side"
}
ensure_archive "$JDK_FILE" "$JDK_URL" "$JDK_URL.sha256sum.txt" 256
ensure_archive "$SPARK_FILE" "$SPARK_URL" "$SPARK_URL.sha512" 512
tar -xzf "$stage/downloads/$JDK_FILE" -C "$work/java" --strip-components=1
tar -xzf "$stage/downloads/$SPARK_FILE" -C "$work/spark" --strip-components=1
[[ -x "$work/java/bin/java" && -x "$work/spark/bin/spark-submit" &&
   -x "$work/spark/sbin/start-master.sh" && -x "$work/spark/sbin/start-worker.sh" ]] ||
    runtime_fail 'Extracted archive lacks expected executable files'

backup=$(mktemp -d "$stage/backups/reset.XXXXXX")
if [[ -f "$stage/.runtime-versions" ]]; then cp -- "$stage/.runtime-versions" "$backup/"; fi
runtime_versions > "$work/.runtime-versions"
swapping=true
for component in java spark; do
    if [[ -d "$stage/$component" ]]; then mv -- "$stage/$component" "$backup/"; fi
done
for component in java spark; do mv -- "$work/$component" "$stage/"; done
mv -f -- "$work/.runtime-versions" "$stage/.runtime-versions"
committed=true
if [[ -d "$backup/java" || -d "$backup/spark" ]]; then
    runtime_log "Prior work trees retained: $backup (including custom JARs)"
else
    rmdir "$backup" 2>/dev/null || true
fi
printf 'Customize %s/spark/jars, then run scripts/upload-runtime.sh publish\n' "$stage"
