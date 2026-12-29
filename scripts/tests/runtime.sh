#!/usr/bin/env bash
# Fixture-only checks: no Go build, public downloads or Azure requests.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/config" "$tmp/fixture" "$tmp/tools" "$tmp/source/jdk/bin" "$tmp/source/spark/bin" "$tmp/source/spark/sbin" "$tmp/source/spark/jars"
cd "$tmp"
for f in source/jdk/bin/java source/spark/bin/spark-submit source/spark/sbin/start-master.sh source/spark/sbin/start-worker.sh; do
    printf '#!/bin/bash\nexit 0\n' > "$f"
    chmod 0755 "$f"
done
printf original > source/spark/jars/base.jar
jdk=microsoft-jdk-17.0.21.1-1-linux-x64.tar.gz
spark=spark-3.5.0-bin-hadoop3.tgz
other=spark-3.5.1-bin-hadoop3.tgz
tar -czf "fixture/$jdk" -C source jdk
tar -czf "fixture/$spark" -C source spark
tar -czf "fixture/$other" -C source spark
hash() {
    if command -v "sha${1}sum" >/dev/null; then "sha${1}sum" "$2" | awk '{print $1}'; else shasum -a "$1" "$2" | awk '{print $1}'; fi
}
printf '%s  %s\n' "$(hash 256 "fixture/$jdk")" "$jdk" > "fixture/$jdk.sha256sum.txt"
# Apache checksum syntax may be BSD or bare-hash format.
printf 'SHA512 (%s) = %s\n' "$spark" "$(hash 512 "fixture/$spark")" > "fixture/$spark.sha512"
printf '%s\n' "$(hash 512 "fixture/$other")" > "fixture/$other.sha512"
cat > tools/curl <<'CURL'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$1" >> "$FIXTURE_CALLS"
[[ "${DENY_DOWNLOAD:-}" != yes ]] || exit 7
out= url=
while (( $# )); do
    case "$1" in
        -o) out=$2; shift ;;
        https://*) url=$1 ;;
    esac
    shift
done
cp -- "$FIXTURE_DIR/${url##*/}" "$out"
CURL
chmod 0755 tools/curl
export PATH="$tmp/tools:$PATH" FIXTURE_CALLS="$tmp/calls" FIXTURE_DIR="$tmp/fixture"
# No legacy environment override may change this fixture.
unset JDK_VERSION SPARK_VERSION SPARK_REVISION AZURE_CLOUD SAS_TTL_HOURS AZURE_STORAGE_AUTH_MODE
cat > config/runtime.conf <<'CONFIG'
STAGE_DIR=../work with spaces
JDK_VERSION=17.0.21.1-1
SPARK_VERSION=3.5.0
SPARK_REVISION=v1
AZURE_CLOUD=china
STORAGE_ACCOUNT=fakeaccount
STORAGE_CONTAINER=runtime
SAS_TTL_HOURS=2
CONFIG
config="$tmp/config/runtime.conf"
stage="$tmp/work with spaces"
download() { bash "$root/scripts/download-runtime.sh" --config "$config"; }
pack() { bash "$root/scripts/upload-runtime.sh" --config "$config" package; }
download
test "$(wc -l < calls | tr -d ' ')" = 4
test -x "$stage/java/bin/java"
test -x "$stage/spark/bin/spark-submit"
test ! -e "$stage/.runtime.lock"
printf customized > "$stage/spark/jars/custom.jar"
: > calls
DENY_DOWNLOAD=yes download
test ! -s calls
test -f "$stage/spark/jars/base.jar"
test ! -e "$stage/spark/jars/custom.jar"
test -f "$(find "$stage/backups" -name custom.jar -print -quit)"
grep -qx 'SPARK_VERSION=3.5.0' "$stage/.runtime-versions"
# Runtime package can be produced without az/azcopy or account key.
printf customized > "$stage/spark/jars/custom.jar"
artifact=$(pack)
test -f "$artifact/java.tar.gz"
test -f "$artifact/spark.tar.gz"
test ! -e "$stage/.runtime.lock"
test "$(pack)" = "$artifact"
# A changed Spark version must not relabel the old stage or download Java again.
sed 's/^SPARK_VERSION=3.5.0$/SPARK_VERSION=3.5.1/' "$config" > "$config.new"
mv "$config.new" "$config"
if pack; then echo 'Expected stale runtime version to fail' >&2; exit 1; fi
test ! -e "$stage/.runtime.lock"
: > calls
download
test "$(wc -l < calls | tr -d ' ')" = 2
grep -qx 'SPARK_VERSION=3.5.1' "$stage/.runtime-versions"
# A corrupt archive must not destroy the current working directory if offline.
printf customized > "$stage/spark/jars/preserve.jar"
printf corrupted > "$stage/downloads/$other"
if DENY_DOWNLOAD=yes download; then echo 'Expected corrupt offline cache to fail' >&2; exit 1; fi
test -f "$stage/spark/jars/preserve.jar"
test ! -e "$stage/.runtime.lock"
download
test ! -e "$stage/spark/jars/preserve.jar"
# Inject a failure in the second promotion. The former Java and Spark
# working trees must both be restored and the version marker must remain.
printf prior-java > "$stage/java/custom-java"
printf prior-spark > "$stage/spark/jars/prior.jar"
export REAL_MV="$(command -v mv)"
cat > tools/mv <<'MV'
#!/usr/bin/env bash
if [[ "${FAIL_PROMOTE:-}" == yes && "${2:-}" == */.download.*/spark ]]; then exit 9; fi
exec "$REAL_MV" "$@"
MV
chmod 0755 tools/mv
if FAIL_PROMOTE=yes download; then echo 'Expected promotion failure' >&2; exit 1; fi
test -f "$stage/java/custom-java"
test -f "$stage/spark/jars/prior.jar"
grep -qx 'SPARK_VERSION=3.5.1' "$stage/.runtime-versions"
test ! -e "$stage/.runtime.lock"
rm tools/mv
# Confirm SAS and upload use the configured destination and chosen revision.
artifact=$(pack)
# Exercise the shell entry point's routing and credentials in both modes.
# The actual Python helper is tested separately with mocked HEAD/AzCopy.
cat > tools/python3 <<'PYMOCK'
#!/usr/bin/env bash
set -euo pipefail
[[ "${1##*/}" == blob_runtime.py && "$3" == fakeaccount && "$4" == china && "$5" == runtime && "$6" == 2 ]]
[[ "$9" == jdk/17.0.21.1-1/linux-amd64/java.tar.gz && "${10}" == spark/3.5.1/v1/linux-amd64/spark.tar.gz ]]
case "$7" in
    key) [[ "$AZURE_STORAGE_KEY" == synthetic-key ]] ;;
    sas) [[ "$AZURE_STORAGE_SAS_TOKEN" == synthetic-sas ]] ;;
    *) exit 4 ;;
esac
case "$2" in
    upload)
        test -f "$8/java.tar.gz"
        test -f "$8/spark.tar.gz"
        printf 'spark:\n  java_sha256: fixture\n  spark_sha256: fixture\n'
        ;;
    sas) printf 'export AES_JAVA_BLOB_URL=fixture\nexport AES_SPARK_BLOB_URL=fixture\n' ;;
    *) exit 5 ;;
esac
PYMOCK
chmod 0755 tools/python3
printf '#!/bin/bash\nexit 97\n' > tools/azcopy
chmod 0755 tools/azcopy
result=$(AZURE_STORAGE_KEY=synthetic-key bash "$root/scripts/upload-runtime.sh" --config "$config" upload)
grep -q 'java_sha256:' <<< "$result"
result=$(AZURE_STORAGE_KEY=synthetic-key bash "$root/scripts/upload-runtime.sh" --config "$config" sas)
grep -q 'AES_JAVA_BLOB_URL=' <<< "$result"
printf '\nAUTH_MODE=sas\n' >> "$config"
result=$(AZURE_STORAGE_SAS_TOKEN=synthetic-sas bash "$root/scripts/upload-runtime.sh" --config "$config" upload)
grep -q 'spark_sha256:' <<< "$result"
result=$(AZURE_STORAGE_SAS_TOKEN=synthetic-sas bash "$root/scripts/upload-runtime.sh" --config "$config" sas)
grep -q 'AES_SPARK_BLOB_URL=' <<< "$result"
rm tools/python3
# Stale lock blocks a concurrent writer; missing downloads aren't touched.
mkdir "$stage/.runtime.lock"
if download; then echo 'Expected stage lock to block download' >&2; exit 1; fi
rmdir "$stage/.runtime.lock"
# Literal config paths must not be interpreted as shell code.
printf '\nNOT_A_SETTING=$(touch %s/should-not-exist)\n' "$tmp" >> "$config"
if download; then echo 'Expected unknown config key to fail' >&2; exit 1; fi
test ! -e "$tmp/should-not-exist"
printf 'Runtime config, offline cache, reset/backup, version and lock tests passed.\n'
