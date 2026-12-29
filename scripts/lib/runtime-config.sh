#!/usr/bin/env bash
# Shared strict, literal runtime settings. Never source a user config as shell.
runtime_fail() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }
runtime_log() { printf '[runtime] %s\n' "$*" >&2; }
runtime_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
runtime_config_default="${RUNTIME_CONFIG:-$runtime_root/conf/runtime/runtime.conf}"

runtime_trim() {
    local v=$1
    v="${v#"${v%%[![:space:]]*}"}"
    v="${v%"${v##*[![:space:]]}"}"
    printf '%s' "$v"
}

runtime_load() {
    local config=$1 line key value seen=' ' dir
    [[ -f "$config" && ! -L "$config" ]] ||
        runtime_fail 'Runtime config missing. Copy conf/runtime.example/runtime.conf to conf/runtime/runtime.conf first.'
    dir="$(cd "$(dirname "$config")" && pwd -P)"
    stage= jdk_version= spark_version= revision=
    cloud=china account= container=runtime ttl=2 auth_mode=key
    while IFS= read -r line || [[ -n "$line" ]]; do
        line=$(runtime_trim "$line")
        [[ -n "$line" && "$line" != \#* ]] || continue
        [[ "$line" == *=* ]] || runtime_fail 'Invalid runtime config line (expected KEY=value)'
        key=$(runtime_trim "${line%%=*}")
        value=$(runtime_trim "${line#*=}")
        [[ "$seen" != *" $key "* ]] || runtime_fail "Duplicate runtime setting: $key"
        case "$key" in
            STAGE_DIR) stage=$value ;;
            JDK_VERSION) jdk_version=$value ;;
            SPARK_VERSION) spark_version=$value ;;
            SPARK_REVISION) revision=$value ;;
            AZURE_CLOUD) cloud=$value ;;
            AUTH_MODE) auth_mode=$value ;;
            STORAGE_ACCOUNT) account=$value ;;
            STORAGE_CONTAINER) container=$value ;;
            SAS_TTL_HOURS) ttl=$value ;;
            *) runtime_fail 'Unknown runtime config key; secrets must not be configured here' ;;
        esac
        seen="$seen$key "
    done < "$config"
    [[ -n "$stage" && -n "$jdk_version" && -n "$spark_version" && -n "$revision" ]] ||
        runtime_fail 'STAGE_DIR, JDK_VERSION, SPARK_VERSION and SPARK_REVISION are required'
    # Legacy explicit environment overrides remain supported. Prefer editing
    # the one config file so download, publish and SAS select the same versions.
    [[ -z "${JDK_VERSION:-}" ]] || { jdk_version=$JDK_VERSION; runtime_log 'JDK_VERSION overridden by environment'; }
    [[ -z "${SPARK_VERSION:-}" ]] || { spark_version=$SPARK_VERSION; runtime_log 'SPARK_VERSION overridden by environment'; }
    [[ -z "${SPARK_REVISION:-}" ]] || { revision=$SPARK_REVISION; runtime_log 'SPARK_REVISION overridden by environment'; }
    [[ -z "${AZURE_CLOUD:-}" ]] || { cloud=$AZURE_CLOUD; runtime_log 'AZURE_CLOUD overridden by environment'; }
    [[ -z "${AZURE_STORAGE_AUTH_MODE:-}" ]] || { auth_mode=$AZURE_STORAGE_AUTH_MODE; runtime_log 'AUTH_MODE overridden by environment'; }
    [[ -z "${SAS_TTL_HOURS:-}" ]] || { ttl=$SAS_TTL_HOURS; runtime_log 'SAS_TTL_HOURS overridden by environment'; }
    for value in "$jdk_version" "$spark_version" "$revision"; do
        [[ "$value" =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$ ]] || runtime_fail 'Invalid version or revision'
    done
    # Guest installer supports this release family, not arbitrary major versions.
    [[ "$jdk_version" =~ ^17[.][0-9] && "$spark_version" =~ ^3[.]5[.][0-9]+$ ]] ||
        runtime_fail 'Runtime guest supports JDK 17 and Spark 3.5.x'
    [[ "$auth_mode" == key || "$auth_mode" == sas ]] || runtime_fail 'AUTH_MODE must be key or sas'
    [[ "$cloud" == china || "$cloud" == public ]] || runtime_fail 'AZURE_CLOUD must be china or public'
    [[ "$ttl" =~ ^([1-9]|1[0-9]|2[0-4])$ ]] || runtime_fail 'SAS_TTL_HOURS must be 1-24'
    [[ "$stage" != *$'\n'* && "$stage" != *$'\r'* ]] || runtime_fail 'Invalid STAGE_DIR'
    [[ "$stage" == /* ]] || stage="$dir/$stage"
}

# Resolve a dedicated stage directory without allowing work under source/config
# trees or at an ancestor containing the scheduler. SAS does not need a stage.
runtime_stage() {
    local create=$1 path part
    [[ "$stage" != /* ]] && stage="$PWD/$stage"
    [[ ! -L "$stage" ]] || runtime_fail 'Runtime stage must not be a symbolic link'
    if [[ "$create" == yes ]]; then mkdir -p -- "$stage"; fi
    [[ -d "$stage" ]] || runtime_fail "Runtime stage does not exist: $stage"
    path="$(cd "$stage" && pwd -P)"
    [[ "$path" != / && "$runtime_root" != "$path" && "$runtime_root" != "$path/"* ]] ||
        runtime_fail 'STAGE_DIR must be a dedicated work directory, not the repository or an ancestor'
    for part in conf scripts cmd pkg internal docs bin dist .git; do
        [[ "$path" != "$runtime_root/$part" && "$path" != "$runtime_root/$part/"* ]] ||
            runtime_fail 'STAGE_DIR must not be inside source, configuration or package output directories'
    done
    stage=$path
}

runtime_lock() {
    mkdir -- "$stage/.runtime.lock" 2>/dev/null ||
        runtime_fail "Runtime stage is locked: $stage/.runtime.lock; inspect any previous operation before removing a stale lock"
}
runtime_versions() {
    printf 'JDK_VERSION=%s\nSPARK_VERSION=%s\n' "$jdk_version" "$spark_version"
}
runtime_check_versions() {
    if [[ -e "$stage/.runtime-versions" || -L "$stage/.runtime-versions" ]]; then
        [[ -f "$stage/.runtime-versions" && ! -L "$stage/.runtime-versions" ]] ||
            runtime_fail 'Invalid runtime version marker'
        [[ "$(cat "$stage/.runtime-versions")" == "$(runtime_versions)" ]] ||
            runtime_fail 'Stage base versions differ from runtime config; download the configured versions first, then customize again'
    else
        # The previous downloader only prepared these two fixed versions.
        [[ "$jdk_version" == 17.0.21.1-1 && "$spark_version" == 3.5.0 ]] ||
            runtime_fail 'Unmarked legacy stage; download the configured versions first and restore custom files from backup'
        runtime_log 'Legacy stage has no version marker; verify existing Java/Spark files before publishing the original default versions'
    fi
}
