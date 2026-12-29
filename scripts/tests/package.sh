#!/usr/bin/env bash
# Exercise package contents with a stub compiler; no real Go build or cloud access.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"
mkdir -p scripts/init scripts/lib conf/spark.example conf/runtime.example docs
cp "$root/Makefile" "$root/README.md" "$root/LICENSE" "$root/cluster.example.yaml" .
cp "$root/docs/design.md" docs/
cp "$root/scripts/"{package,download-runtime,upload-runtime}.sh scripts/
cp "$root/scripts/init/"* scripts/init/
cp "$root/scripts/lib/runtime-config.sh" scripts/lib/
cp "$root/conf/runtime.example/runtime.conf" conf/runtime.example/
cp "$root/conf/spark.example/spark-defaults.conf" conf/spark.example/

# Add benign fixture xattrs to both the source config and the stub build output.
# The latter checks the final tar operation, not just config staging.
cat > fixture-xattr <<'PYATTR'
#!/usr/bin/env python3
import os, subprocess, sys
path = sys.argv[1]
try:
    if sys.platform == "darwin":
        subprocess.run(["xattr", "-w", "com.example.aes.fixture", "fixture", path], check=True)
    elif hasattr(os, "setxattr"):
        os.setxattr(path, b"user.aes-fixture", b"fixture")
except OSError as e:
    # Some temporary filesystems do not support extended attributes.
    print(f"Fixture xattr unavailable: {e}", file=sys.stderr)
PYATTR
chmod 0755 fixture-xattr
export FIXTURE_XATTR="$tmp/fixture-xattr"

cat > fake-go <<'GO'
#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  build)
    touch build-called
    while (( $# )); do
      if [[ "$1" == -o ]]; then
        printf 'stub compiler output\n' > "$2"
        "$FIXTURE_XATTR" "$2"
        exit 0
      fi
      shift
    done
    exit 2
    ;;
  version) echo 'go version stub' ;;
  *) exit 2 ;;
esac
GO
chmod 0755 fake-go

package() {
  GITHUB_ACTIONS=false make "$@" GO="$tmp/fake-go" TARGET_OS=linux TARGET_ARCH=amd64
}
# Missing deployment inputs must fail before compilation.
if package package VERSION=missing; then
  echo 'Expected missing deployment inputs to fail' >&2; exit 1
fi
test ! -e build-called

printf 'local configuration\n' > cluster.yaml
touch conf/.DS_Store
if package package VERSION=missing-conf; then
  echo 'Expected template-only conf to fail' >&2; exit 1
fi
test ! -e build-called

mkdir -p conf/spark conf/ssh conf/init conf/runtime
cp conf/runtime.example/runtime.conf conf/runtime/runtime.conf
printf 'local Spark settings\n' > conf/spark/spark-defaults.conf
touch conf/spark/.DS_Store conf/spark/._core-site.xml
mkdir -p conf/spark/__MACOSX conf/init/.AppleDouble
touch conf/spark/__MACOSX/junk conf/init/.AppleDouble/junk
ln -s /not-a-real-file conf/spark/._link
printf 'legitimate hidden config\n' > conf/init/.custom
printf '<configuration/>\n' > conf/spark/core-site.xml
"$FIXTURE_XATTR" conf/spark/core-site.xml
printf 'synthetic key fixture\n' > conf/ssh/id_ed25519
printf 'synthetic public key fixture\n' > conf/ssh/id_ed25519.pub
printf '#!/bin/bash\nexit 0\n' > conf/init/custom.sh
chmod 0755 conf/init/custom.sh
printf 'never package root environment\n' > .env
mkdir .aes-state
printf 'never package state\n' > .aes-state/state.json

package package VERSION=local
name=azure-elastic-scheduler-local-linux-amd64
mkdir extracted
tar -xzf "dist/$name.tar.gz" -C extracted
dest="extracted/$name"
cmp cluster.yaml "$dest/cluster.yaml"
cmp conf/spark/core-site.xml "$dest/conf/spark/core-site.xml"
cmp conf/spark/spark-defaults.conf "$dest/conf/spark/spark-defaults.conf"
cmp conf/ssh/id_ed25519 "$dest/conf/ssh/id_ed25519"
cmp conf/ssh/id_ed25519.pub "$dest/conf/ssh/id_ed25519.pub"
cmp conf/init/custom.sh "$dest/conf/init/custom.sh"
test -x "$dest/conf/init/custom.sh"
test ! -e "$dest/cluster.example.yaml"
test ! -e "$dest/conf/.DS_Store"
test ! -e "$dest/conf/spark/.DS_Store"
test ! -e "$dest/conf/spark/._core-site.xml"
test ! -L "$dest/conf/spark/._link"
test ! -e "$dest/conf/spark/__MACOSX"
test ! -e "$dest/conf/init/.AppleDouble"
cmp conf/init/.custom "$dest/conf/init/.custom"
test -e conf/spark/.DS_Store
test -L conf/spark/._link
test ! -e "$dest/conf/spark.example"
test ! -e "$dest/conf/runtime.example"
cmp conf/runtime/runtime.conf "$dest/conf/runtime/runtime.conf"
test -f "$dest/scripts/lib/runtime-config.sh"
test ! -e "$dest/.env"
test ! -e "$dest/.aes-state"
grep -qx 'package_mode=deployment' "$dest/BUILD_INFO"
assert_no_platform_metadata() {
  python3 - "$1" <<'PYTAR'
import sys, tarfile
with tarfile.open(sys.argv[1], "r:gz") as archive:
    for member in archive:
        for key in member.pax_headers:
            if any(token in key.lower() for token in ("xattr", "acl", "fflags", "mac.metadata")):
                raise SystemExit(f"Unexpected platform-specific PAX header: {key}")
PYTAR
}
assert_no_platform_metadata "dist/$name.tar.gz"
# Check archive and extracted configuration have no group/other permissions.
for path in "dist/$name.tar.gz" "dist/$name.tar.gz.sha256" "$dest/cluster.yaml" "$dest/conf/ssh/id_ed25519"; do
  # All individual group/other bits must be clear.
  test -z "$(find "$path" \( -perm -0040 -o -perm -0020 -o -perm -0010 -o -perm -0004 -o -perm -0002 -o -perm -0001 \))"
done
(cd dist && if command -v sha256sum >/dev/null 2>&1; then sha256sum -c "$name.tar.gz.sha256"; else shasum -a 256 -c "$name.tar.gz.sha256"; fi)

# CI must never include local configuration even on a populated workspace.
GITHUB_ACTIONS=true make package-template GO="$tmp/fake-go" TARGET_OS=linux TARGET_ARCH=amd64 VERSION=ci
name=azure-elastic-scheduler-ci-linux-amd64
tar -xzf "dist/$name.tar.gz" -C extracted
dest="extracted/$name"
test -f "$dest/cluster.example.yaml"
test -f "$dest/conf/spark.example/spark-defaults.conf"
test ! -e "$dest/cluster.yaml"
test ! -e "$dest/conf/ssh"
test ! -e "$dest/conf/spark"
test ! -e "$dest/conf/init"
test ! -e "$dest/conf/runtime"
test -f "$dest/conf/runtime.example/runtime.conf"
grep -qx 'package_mode=template' "$dest/BUILD_INFO"
assert_no_platform_metadata "dist/$name.tar.gz"

rm build-called
if GITHUB_ACTIONS=true make package GO="$tmp/fake-go" TARGET_OS=linux TARGET_ARCH=amd64 VERSION=blocked; then
  echo 'Expected CI deployment packaging to fail' >&2; exit 1
fi
test ! -e build-called
ln -s ../../.env conf/spark/linked-env
if package package VERSION=linked; then
  echo 'Expected linked config to fail' >&2; exit 1
fi
test ! -e build-called
printf 'Package content and CI isolation tests passed.\n'

# Publish creates local runtime archives before accessing Azure. Stub both
# clients to ensure no network or upload is possible in this regression test.
mkdir -p fake-bin runtime/java/bin runtime/spark/bin runtime/spark/sbin runtime/spark/jars runtime/spark/__MACOSX
for path in runtime/java/bin/java runtime/spark/bin/spark-submit runtime/spark/sbin/start-master.sh runtime/spark/sbin/start-worker.sh; do
  printf '#!/bin/bash\nexit 0\n' > "$path"
  chmod 0755 "$path"
done
touch runtime/java/.DS_Store runtime/java/bin/._java runtime/spark/jars/.DS_Store runtime/spark/__MACOSX/junk
printf 'regular jar fixture\n' > runtime/spark/jars/custom.jar
"$FIXTURE_XATTR" runtime/spark/jars/custom.jar
printf 'legitimate hidden file\n' > runtime/spark/.custom
for cli in az azcopy; do
  printf '#!/bin/bash\nexit 1\n' > "fake-bin/$cli"
  chmod 0755 "fake-bin/$cli"
done
if PATH="$tmp/fake-bin:$PATH" AZURE_STORAGE_KEY=synthetic-key bash scripts/upload-runtime.sh publish fakeaccount runtime runtime; then
  echo 'Expected stubbed Azure operation to fail' >&2; exit 1
fi
mkdir extracted-runtime
for archive in runtime/artifacts/*/*.tar.gz; do
  assert_no_platform_metadata "$archive"
  tar -xzf "$archive" -C extracted-runtime
done
test -x extracted-runtime/java/bin/java
test -x extracted-runtime/spark/bin/spark-submit
cmp runtime/spark/jars/custom.jar extracted-runtime/spark/jars/custom.jar
cmp runtime/spark/.custom extracted-runtime/spark/.custom
test ! -e extracted-runtime/java/.DS_Store
test ! -e extracted-runtime/java/bin/._java
test ! -e extracted-runtime/spark/jars/.DS_Store
test ! -e extracted-runtime/spark/__MACOSX
test -e runtime/java/.DS_Store
printf 'Runtime macOS metadata exclusion tests passed.\n'
