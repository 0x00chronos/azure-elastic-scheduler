#!/bin/bash
set -euo pipefail
umask 077
# The CLI prepends quoted URL/hash variables via encrypted SSH stdin.
exec >>/var/log/spark-init.log 2>&1
chmod 600 /var/log/spark-init.log
umask 022
[[ $(id -u) == 0 && $(uname -m) == x86_64 ]]
install -d -m 0755 /opt /var/lib/spark-bootstrap
marker=/var/lib/spark-bootstrap/runtime
if [[ -f $marker ]]; then
    [[ $(cat "$marker") == "$JAVA_SHA $SPARK_SHA $RUN_AS" && -x /opt/java/bin/java && -x /opt/spark/bin/spark-submit ]]
    exit
fi
for p in /opt/java /opt/spark; do
    [[ ! -e $p && ! -L $p ]] || { echo 'Existing installation; refusing overwrite'; exit 1; }
done
if ! command -v curl >/dev/null; then
    export DEBIAN_FRONTEND=noninteractive
    apt-get update
    apt-get -o DPkg::Lock::Timeout=180 install -y curl ca-certificates
fi
work=$(mktemp -d /opt/.spark-init.XXXXXX)
trap 'rm -rf -- "$work"' EXIT
fetch() {
    local url=$1 name=$2 hash=$3
    echo "Downloading $name"
    printf 'url = "%s"\n' "$url" | curl --config - --proto '=https' --fail --silent --show-error --retry 5 --connect-timeout 15 --max-time 900 -o "$work/$name"
    printf '%s  %s\n' "$hash" "$work/$name" | sha256sum -c -
}
fetch "$JAVA_URL" java.tar.gz "$JAVA_SHA"
fetch "$SPARK_URL" spark.tar.gz "$SPARK_SHA"
tar --no-same-owner -xzf "$work/java.tar.gz" -C "$work"
tar --no-same-owner -xzf "$work/spark.tar.gz" -C "$work"
[[ -x $work/java/bin/java && -x $work/spark/bin/spark-submit && -x $work/spark/sbin/start-master.sh && -x $work/spark/sbin/start-worker.sh ]]
"$work/java/bin/java" -version 2>&1 | grep -E 'version "17[.]'
install -d -m 0755 "$work/spark/conf" "$work/spark/logs" "$work/spark/work"
# Validate the supported Spark release family before moving anything into /opt.
# Exact artifact identity is still pinned by the configured SHA256.
JAVA_HOME="$work/java" SPARK_HOME="$work/spark" SPARK_CONF_DIR="$work/spark/conf" \
    "$work/spark/bin/spark-submit" --version 2>&1 | grep -E 'version 3[.]5[.][0-9]+([[:space:]]|$)'
if [[ $RUN_AS == spark ]]; then
    if ! id spark >/dev/null 2>&1; then useradd --system --user-group --home-dir /opt/spark --no-create-home --shell /usr/sbin/nologin spark; fi
    [[ $(id -u spark) != 0 && $(id -gn spark) == spark ]]
    chown spark:spark "$work/spark/logs" "$work/spark/work"
fi
mv -T "$work/java" /opt/java
mv -T "$work/spark" /opt/spark
cat > /etc/profile.d/spark.sh <<'ENV'
export JAVA_HOME=/opt/java
export SPARK_HOME=/opt/spark
export SPARK_CONF_DIR=/opt/spark/conf
export HADOOP_CONF_DIR=/opt/spark/conf
export PATH="$JAVA_HOME/bin:$SPARK_HOME/bin:$SPARK_HOME/sbin:$PATH"
ENV
chmod 644 /etc/profile.d/spark.sh
source /etc/profile.d/spark.sh
printf '%s %s %s\n' "$JAVA_SHA" "$SPARK_SHA" "$RUN_AS" > "$marker"
echo 'Runtime ready'
