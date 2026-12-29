#!/usr/bin/env bash
set -euo pipefail
# Run on Linux. Downloads Linux amd64 regardless of the controller's CPU.
JDK_VERSION=17.0.21.1-1
SPARK_VERSION=3.5.0
JDK_FILE="microsoft-jdk-${JDK_VERSION}-linux-x64.tar.gz"
SPARK_FILE="spark-${SPARK_VERSION}-bin-hadoop3.tgz"
JDK_URL="https://aka.ms/download-jdk/$JDK_FILE"
SPARK_URL="https://archive.apache.org/dist/spark/spark-$SPARK_VERSION/$SPARK_FILE"
mkdir -- "${1:-spark-runtime-stage}"
cd "${1:-spark-runtime-stage}"
mkdir downloads java spark
fetch(){ curl -fSL --proto '=https' --retry 5 --connect-timeout 15 -o "$2" "$1"; }
fetch "$JDK_URL" "downloads/$JDK_FILE"
fetch "$JDK_URL.sha256sum.txt" "downloads/$JDK_FILE.sha256"
fetch "$SPARK_URL" "downloads/$SPARK_FILE"
fetch "$SPARK_URL.sha512" "downloads/$SPARK_FILE.sha512"
(cd downloads; printf '%s  %s\n' "$(awk 'NR==1 {print $1}' "$JDK_FILE.sha256")" "$JDK_FILE" | sha256sum -c -; printf '%s  %s\n' "$(awk 'NR==1 {print $1}' "$SPARK_FILE.sha512")" "$SPARK_FILE" | sha512sum -c -)
tar -xzf "downloads/$JDK_FILE" -C java --strip-components=1
tar -xzf "downloads/$SPARK_FILE" -C spark --strip-components=1
printf 'Customize %s/spark, then manually package java/ and spark/\n' "$PWD"
