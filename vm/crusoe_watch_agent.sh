#!/usr/bin/env bash
# Crusoe Watch Agent 2.0 — VM installer.
#
# Supports Docker (default) and native (--no-docker) installation modes.
# Auto-detects GPU type (NVIDIA / AMD / CPU-only).

set -euo pipefail

###############################################################################
# Constants & defaults
###############################################################################
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# Version pins are stamped at release time from dependencies.yaml.
AGENT_VERSION="@@AGENT_VERSION@@"
CWA_MANAGER_VERSION="@@CWA_MANAGER_VERSION@@"
REPORT_RUNNER_VERSION="@@REPORT_RUNNER_VERSION@@"
VECTOR_VERSION="@@VECTOR_VERSION@@"
CME_VERSION="@@CRUSOE_METRICS_EXPORTER_VERSION@@"
AMD_EXPORTER_VERSION="@@AMD_EXPORTER_VERSION@@"
for v in AGENT_VERSION CWA_MANAGER_VERSION REPORT_RUNNER_VERSION VECTOR_VERSION CME_VERSION AMD_EXPORTER_VERSION; do
    case "${!v}" in @@*@@) printf -v "$v" '%s' "dev" ;; esac
done

CMS_BASE_URL="https://cms-monitoring.crusoecloud.com"

# Where a named version's assets live, and whatever holds the "latest" pointer.
# CWA_RELEASE_BASE_URL points the first at an internal mirror (configure-updater's
# download_url_base). "latest" stays on GitHub: a mirror has no such alias.
RELEASE_BASE_URL="${CWA_RELEASE_BASE_URL:-https://github.com/crusoecloud/crusoe-watch-agent-v2/releases/download}"
GITHUB_LATEST_RELEASE_URL="https://github.com/crusoecloud/crusoe-watch-agent-v2/releases/latest/download"
if [[ "$AGENT_VERSION" == "dev" ]]; then
    GITHUB_RELEASE_URL="$GITHUB_LATEST_RELEASE_URL"
else
    GITHUB_RELEASE_URL="${RELEASE_BASE_URL}/vm/${AGENT_VERSION}"
fi
# Release fetches retry on the same schedule as the Kubernetes registry calls:
# a transient failure would otherwise fail a whole upgrade round.
DOWNLOAD_ATTEMPTS=5
DOWNLOAD_DELAY_SEC=2
DOWNLOAD_MAX_DELAY_SEC="${CWA_DOWNLOAD_BACKOFF_MAX_SEC:-300}"
DOWNLOAD_TIMEOUT=30
INSTALL_DIR="/usr/local/bin"
CONFIG_DIR="/etc/crusoe/crusoe_watch_agent"
SECRETS_DIR="/etc/crusoe/secrets"
ENV_FILE="${CONFIG_DIR}/.env"
# The crusoe-metrics-exporter release installed natively.
CME_VERSION_FILE="${CONFIG_DIR}/CME_VERSION"
# Exists while a move may have left VERSION stale. Read by cwa-updater.
UPGRADE_PENDING_FILE="${CONFIG_DIR}/.upgrade-pending"
# Written as the last step of a successful install. The agent's cmsBootstrap.sh reads it; do not move.
INSTALL_COMPLETE_MARKER="${CONFIG_DIR}/.install-complete"
# Verified release assets per version, so a rollback needs no network.
RELEASES_DIR="${CONFIG_DIR}/releases"
# The installed version and the one a rollback would restore.
RELEASES_KEEP=2
VECTOR_CONFIG="/etc/crusoe/shared/vector.yaml"
SYSTEMCTL_DIR="/etc/systemd/system"

# CA roots removed from the host trust store (CVE-2026-113470).
DISTRUSTED_CA_CERT_FILES=(
  "mozilla/emSign_ECC_Root_CA_-_G3.crt"
  "mozilla/Comodo_AAA_Services_root.crt"
)
CA_CERTIFICATES_CONF="/etc/ca-certificates.conf"

# Docker's apt signing key, pinned so a substituted key fails the install instead
# of being trusted. Published at docs.docker.com/engine/install/ubuntu.
DOCKER_APT_KEY_FPR="9DC858229FC7DD38854AE2D88D81803C0EBFCD88"

# Vector's apt signing key, pinned the same way. Published by setup.vector.dev.
VECTOR_APT_KEY_URL="https://install.datadoghq.com/vector/keys/vector-packages.asc"
VECTOR_APT_KEY_FPR="FBC83025C7F26E39DBCCDCD9ED518768DAA61968"

DCGM_EXPORTER_PORT=9400
AMD_EXPORTER_PORT=5000
CME_PORT=9500

# dcgm-exporter release, as <DCGM version>-<exporter version>.
DCGM_EXPORTER_RELEASE="@@DCGM_EXPORTER_RELEASE@@"
# Unrendered dev script: use the latest versions.
case "$DCGM_EXPORTER_RELEASE" in @@*@@) DCGM_EXPORTER_RELEASE="" ;; esac
DCGM_EXPORTER_GIT_TAG="${DCGM_EXPORTER_RELEASE#*-}"
DCGM_VERSION="${DCGM_EXPORTER_RELEASE%%-*}"

# dcgm-exporter Docker image by supported Ubuntu version.
declare -A DCGM_EXPORTER_VERSION_MAP=(
  ["22.04"]="${DCGM_EXPORTER_RELEASE:-dev}"
  ["24.04"]="${DCGM_EXPORTER_RELEASE:-dev}"
)

###############################################################################
# Configurable via flags
###############################################################################
INSTALL_MODE="docker"   # "docker" or "native"
MONITORING_TOKEN=""
INGRESS_URL=""
# Image registry prefixes for the docker-compose files.
IMAGE_REGISTRY_GHCR="ghcr.io"
IMAGE_REGISTRY_DOCKERHUB="docker.io"
DCGM_EXPORTER_SKIP="false"   # set in dcgm_setup; leaves an existing Docker exporter untouched
DCGM_REINSTALLED="false"     # set in dcgm_apt_install; the hostengine restarted, so exporters must too

# cwa-updater is upgraded out of band and is never replaced by an agent upgrade.
CWA_UPDATER_SKIP="false"
if [[ "${CWA_UPGRADE:-}" == "1" ]]; then
    CWA_UPDATER_SKIP="true"
fi

###############################################################################
# Helpers
###############################################################################
status()     { echo "==> $1"; }
error_exit() { echo "ERROR: $1" >&2; exit 1; }

command_exists() { command -v "$1" &>/dev/null; }
service_exists() { systemctl list-unit-files --no-legend "$1" 2>/dev/null | grep -q .; }

# Returns 0 (true) if $1 < $2 using version sort.
version_lt() {
    local a="$1" b="$2"
    [ "$a" != "$b" ] && [ "$(printf '%s\n%s\n' "$a" "$b" | sort -V | tail -n1)" = "$b" ]
}

get_ubuntu_version() {
    lsb_release -r -s
}

read_vm_id() {
    dmidecode -s system-uuid
}

# Crusoe VMs have a hostname domain like "us-east1-a.compute.internal"; the
# first dot-separated segment is the region.
detect_region() {
    local domain
    domain=$(hostname -d 2>/dev/null || true)
    if [[ -n "$domain" ]]; then
        echo "${domain%%.*}"
    fi
}

detect_gpu() {
    if command_exists nvidia-smi && nvidia-smi &>/dev/null; then
        echo "nvidia"
    elif [[ -d /sys/module/amdgpu ]]; then
        echo "amd"
    else
        echo "none"
    fi
}

# Place an asset from the release bundle, which fetch_bundle has already
# verified and pointed SCRIPT_DIR at. A miss is a packaging bug.
copy_asset() {
    local asset_path="$1"
    local dest="$2"

    # Callers name assets by their repo path; the bundle mirrors vm/.
    local src="${SCRIPT_DIR}/${asset_path#vm/}"
    [[ -f "$src" ]] || error_exit "${asset_path} is missing from the release bundle."

    cp "$src" "$dest"
}

# Public half of the release signing key, whose private half lives in CI.
# Spliced in from ci/cosign.pub at render time so there is only one copy to rotate.
cosign_public_key() {
    cat <<'PUBKEY'
@@COSIGN_PUBLIC_KEY@@
PUBKEY
}

# Download the release bundle for this install mode, verify it, and extract it.
# SCRIPT_DIR is repointed at the result so copy_asset and install_release_binary
# resolve every asset from a bundle whose signature has already been checked.
fetch_bundle() {
    # A repo checkout already has everything laid out next to the script.
    if [[ -d "${SCRIPT_DIR}/systemctl" ]]; then
        status "Running from a checkout; using local assets."
        return
    fi

    # One bundle per install mode and architecture.
    local arch bundle
    arch=$(dpkg --print-architecture)
    bundle="cwa-${INSTALL_MODE}-${arch}.tar.gz"

    fetch_verified "$GITHUB_RELEASE_URL" "$bundle" "$AGENT_VERSION"

    status "Extracting ${bundle}..."
    tar -xzf "${DOWNLOAD_DIR}/${bundle}" -C "$DOWNLOAD_DIR" \
        || error_exit "Failed to extract ${bundle}."

    SCRIPT_DIR="$DOWNLOAD_DIR"
}

# Download $1 to $2, retrying with exponential backoff (DOWNLOAD_DELAY_SEC up to
# DOWNLOAD_MAX_DELAY_SEC) and full jitter. A Retry-After, capped the same, sets the shortest wait.
download_with_retry() {
    local url="$1" dest="$2" delay="$DOWNLOAD_DELAY_SEC" attempt headers wait retry_after
    ((delay > DOWNLOAD_MAX_DELAY_SEC)) && delay="$DOWNLOAD_MAX_DELAY_SEC"
    for ((attempt = 1; attempt <= DOWNLOAD_ATTEMPTS; attempt++)); do
        # -S keeps the headers for Retry-After.
        headers=$(wget -q -S --tries=1 --timeout="$DOWNLOAD_TIMEOUT" -O "$dest" "$url" 2>&1) && return 0
        ((attempt == DOWNLOAD_ATTEMPTS)) && break
        wait=$((RANDOM % (delay + 1)))
        # Seconds form only; the last response is the one that failed.
        retry_after=$(sed -n 's/^ *Retry-After: *\([0-9][0-9]*\).*/\1/Ip' <<< "$headers" | tail -n 1)
        [[ -n "$retry_after" ]] && ((retry_after > DOWNLOAD_MAX_DELAY_SEC)) && retry_after="$DOWNLOAD_MAX_DELAY_SEC"
        [[ -n "$retry_after" ]] && ((retry_after > wait)) && wait="$retry_after"
        status "Retrying ${url} in ${wait}s (attempt ${attempt}/${DOWNLOAD_ATTEMPTS})..."
        sleep "$wait"
        ((delay *= 2))
        ((delay > DOWNLOAD_MAX_DELAY_SEC)) && delay="$DOWNLOAD_MAX_DELAY_SEC"
    done
    return 1
}

# Download $2 and the signed manifest from release URL $1 into a fresh temp
# directory, verify $2 against the manifest, and leave the path in DOWNLOAD_DIR.
# $3 is the version the verified asset is cached under.
# Every artifact this installer fetches from a Crusoe release comes through here.
fetch_verified() {
    local base_url="$1" name="$2" version="$3"
    local cache="${RELEASES_DIR}/${version}"

    DOWNLOAD_DIR=$(mktemp -d)
    trap 'rm -rf "${DOWNLOAD_DIR}"' EXIT

    # Re-verified below like a fresh download: the cache saves the transfer, not the check.
    if cached_release_usable "$cache" "$name"; then
        status "Using the cached ${name} for ${version}."
        cp "${cache}/${name}" "${cache}/SHA256SUMS" "${cache}/SHA256SUMS.sig" "${DOWNLOAD_DIR}/"
        verify_download "$DOWNLOAD_DIR" "$name"

        return
    fi

    status "Downloading ${name}..."
    local f
    for f in "$name" SHA256SUMS SHA256SUMS.sig; do
        download_with_retry "${base_url}/${f}" "${DOWNLOAD_DIR}/${f}" \
            || error_exit "Failed to download ${base_url}/${f}"
    done

    verify_download "$DOWNLOAD_DIR" "$name"
    cache_release_asset "$version" "$name"
}

# Present, and still matching its signed digest. A half-written entry is
# downloaded again rather than blocking a rollback.
cached_release_usable() {
    local cache="$1" name="$2" digest_line

    [[ -f "${cache}/${name}" && -f "${cache}/SHA256SUMS" && -f "${cache}/SHA256SUMS.sig" ]] || return 1

    digest_line=$(awk -v n="$name" '$2 == n { print; found = 1 } END { exit !found }' \
        "${cache}/SHA256SUMS") || return 1

    ( cd "$cache" && printf '%s\n' "$digest_line" | sha256sum -c --status - ) || return 1
}

# Keep the asset with the manifest and signature that vouch for it.
cache_release_asset() {
    local version="$1" name="$2"
    local cache="${RELEASES_DIR}/${version}"

    mkdir -p "$cache"
    chmod 0700 "$RELEASES_DIR" "$cache"
    cp "${DOWNLOAD_DIR}/${name}" "${DOWNLOAD_DIR}/SHA256SUMS" "${DOWNLOAD_DIR}/SHA256SUMS.sig" "${cache}/"

    prune_release_cache "$version"
}

# Drop the oldest cached releases. $1 survives however it sorts: a rollback
# caches an older version than the one installed.
prune_release_cache() {
    local keep="$1"
    local -a older=()
    local path version

    while IFS= read -r path; do
        [[ -d "$path" ]] || continue

        version=$(basename "$path")
        [[ "$version" == "$keep" ]] || older+=("$version")
    done < <(printf '%s\n' "${RELEASES_DIR}"/*/ | sort -V)

    # +1 for the kept version, which the list above excludes.
    local drop=$(( ${#older[@]} + 1 - RELEASES_KEEP ))
    (( drop > 0 )) || return 0

    local i
    for (( i = 0; i < drop; i++ )); do
        status "Dropping the cached release ${older[i]}."
        rm -rf "${RELEASES_DIR:?}/${older[i]:?}"
    done
}

# Check the release signature over SHA256SUMS in directory $1, then $2's digest
# against it. Both must pass before $2 is extracted or executed. $1 must already
# hold SHA256SUMS and SHA256SUMS.sig from the same release as $2.
verify_download() {
    local dir="$1" name="$2"

    ensure_openssl

    cosign_public_key > "${dir}/cosign.pub"
    grep -q "BEGIN PUBLIC KEY" "${dir}/cosign.pub" \
        || error_exit "This installer carries no signing key; it was not produced by the release pipeline."
    base64 -d < "${dir}/SHA256SUMS.sig" > "${dir}/SHA256SUMS.der" \
        || error_exit "Release signature is malformed."

    status "Verifying the signature on ${name}..."
    openssl dgst -sha256 \
        -verify "${dir}/cosign.pub" \
        -signature "${dir}/SHA256SUMS.der" \
        "${dir}/SHA256SUMS" > /dev/null \
        || error_exit "Release signature does not verify. Refusing to continue."

    # Exact filename match, not a regex.
    local digest_line
    digest_line=$(awk -v n="$name" '$2 == n { print; found = 1 } END { exit !found }' \
        "${dir}/SHA256SUMS") \
        || error_exit "${name} is not listed in SHA256SUMS. Refusing to continue."

    ( cd "$dir" && printf '%s\n' "$digest_line" | sha256sum -c --status - ) \
        || error_exit "${name} does not match its signed checksum. Refusing to continue."
}

###############################################################################
# Validation
###############################################################################
require_root() {
    [[ $EUID -eq 0 ]] || error_exit "Must run as root."
}

validate_flags() {
    # Native mode is NVIDIA-only. Fall back so the VM bootstrap can pass --no-docker on any GPU.
    if [[ "$GPU_TYPE" == "amd" && "$INSTALL_MODE" == "native" ]]; then
        status "AMD GPU is not supported in native mode. Installing with Docker."
        INSTALL_MODE="docker"
    fi
}

validate_os_support() {
    case "$GPU_TYPE" in
        nvidia)
            if [[ -z "${DCGM_EXPORTER_VERSION_MAP[$UBUNTU_VERSION]:-}" ]]; then
                error_exit "Ubuntu ${UBUNTU_VERSION} is not supported for NVIDIA GPUs. Supported: ${!DCGM_EXPORTER_VERSION_MAP[*]}."
            fi
            ;;
        amd)
            if version_lt "$UBUNTU_VERSION" "22.04"; then
                error_exit "Ubuntu ${UBUNTU_VERSION} is not supported for AMD GPUs. Requires 22.04 or newer."
            fi
            ;;
    esac
}

validate_nvidia_deps() {
    # nvidia-ctk is required for Docker GPU containers (DCGM exporter).
    if [[ "$INSTALL_MODE" == "docker" ]] && ! command_exists nvidia-ctk; then
        error_exit "nvidia-ctk not found. Install the NVIDIA Container Toolkit."
    fi
}

validate_amd_deps() {
    local rocm_ver=""
    if command_exists apt; then
        rocm_ver=$(apt show rocm-libs -a 2>/dev/null | sed -En 's/^Installed: ([0-9]+\.[0-9]+\.[0-9]+).*/\1/p' | head -n1)
        if [[ -z "$rocm_ver" ]]; then
            rocm_ver=$(apt show rocm-libs -a 2>/dev/null | sed -En 's/^Version: ([0-9]+\.[0-9]+\.[0-9]+).*/\1/p' | head -n1)
        fi
    fi
    if [[ -z "$rocm_ver" ]] && [[ -f /opt/rocm/.info/version ]]; then
        rocm_ver=$(sed -En 's/^ROCM_VERSION=([0-9]+\.[0-9]+\.[0-9]+).*/\1/p' /opt/rocm/.info/version | head -n1)
    fi
    if [[ -z "$rocm_ver" ]]; then
        error_exit "ROCm not detected. AMD GPU support requires ROCm 6.2.0+."
    fi
    if version_lt "$rocm_ver" "6.2.0"; then
        error_exit "ROCm $rocm_ver is not supported. Requires 6.2.0 or newer."
    fi
    status "ROCm $rocm_ver detected."
}

###############################################################################
# Dependency management
###############################################################################
# Remove DISTRUSTED_CA_CERT_FILES from the host trust store.
harden_ca_trust() {
    status "Hardening the host CA trust store."

    { apt-get update -qq && apt-get install -y -qq --only-upgrade ca-certificates; } \
        || echo "Warning: could not upgrade ca-certificates; relying on manual distrust."

    if [[ ! -f "$CA_CERTIFICATES_CONF" ]]; then
        echo "Warning: ${CA_CERTIFICATES_CONF} not found; skipping manual distrust."
        return
    fi

    local changed=false cert
    for cert in "${DISTRUSTED_CA_CERT_FILES[@]}"; do
        if grep -qxF "$cert" "$CA_CERTIFICATES_CONF"; then
            sed -i "s|^${cert//./\\.}\$|!${cert}|" "$CA_CERTIFICATES_CONF" \
                || error_exit "Failed to update ${CA_CERTIFICATES_CONF}."
            echo "Distrusted ${cert}."
            changed=true
        fi
    done

    if $changed; then
        update-ca-certificates --fresh || error_exit "Failed to rebuild the CA trust store."
    fi

    local base
    for cert in "${DISTRUSTED_CA_CERT_FILES[@]}"; do
        base=$(basename "$cert" .crt)
        if [[ -e "/etc/ssl/certs/${base}.pem" ]]; then
            echo "Warning: /etc/ssl/certs/${base}.pem is still present; the host still trusts ${base}."
        fi
    done
}

ensure_wget() {
    if ! command_exists wget; then
        status "Installing wget..."
        apt-get update -qq && apt-get install -y -qq wget
    fi
}

ensure_openssl() {
    if ! command_exists openssl; then
        status "Installing openssl..."
        { apt-get update -qq && apt-get install -y -qq openssl; } \
            || error_exit "Failed to install openssl, which is required to verify the release signature."
    fi
}

ensure_gpg() {
    if ! command_exists gpg; then
        status "Installing gnupg..."
        { apt-get update -qq && apt-get install -y -qq gnupg; } \
            || error_exit "Failed to install gnupg, which is required to verify apt signing keys."
    fi
}

# Confirms the armored key at $1 is the key we expect ($2, a 40-char fingerprint)
# and no other: signed-by trusts every primary key in the file.
verify_apt_key() {
    local keyfile="$1" expected="$2" name="$3"

    ensure_gpg

    # Keep gpg stderr: an unreadable key and a mismatched one need different fixes.
    local listing rc=0
    listing=$(gpg --show-keys --with-colons "$keyfile" 2>&1) || rc=$?
    (( rc == 0 )) \
        || error_exit "Could not read the ${name} apt signing key (gpg exit ${rc}): ${listing}"

    local primaries
    primaries=$(printf '%s\n' "$listing" | awk -F: '$1 == "pub"' | wc -l)
    (( primaries == 1 )) \
        || error_exit "${name} apt signing key file holds ${primaries} primary keys, expected 1. Refusing to continue."

    # The first fpr record follows the pub record, so it is the primary key's.
    local got
    got=$(printf '%s\n' "$listing" | awk -F: '$1 == "fpr" { print $10; exit }')
    [[ "$got" == "$expected" ]] \
        || error_exit "${name} apt signing key fingerprint is ${got:-unreadable}, expected ${expected}. Refusing to continue."
}

# Installs Docker from Docker's own apt repo, so apt verifies every package
# against the keyring. Piping get.docker.com into a root shell does not.
ensure_docker() {
    if command_exists docker; then
        status "Docker already installed: $(docker --version)"
        return
    fi
    status "Installing Docker..."

    install -m 0755 -d /etc/apt/keyrings
    wget --https-only --tries=3 --timeout=30 -qO /etc/apt/keyrings/docker.asc \
        https://download.docker.com/linux/ubuntu/gpg \
        || error_exit "Failed to download the Docker apt signing key."
    verify_apt_key /etc/apt/keyrings/docker.asc "$DOCKER_APT_KEY_FPR" "Docker"
    echo "deb [signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu $(lsb_release -cs) stable" \
        > /etc/apt/sources.list.d/docker.list

    apt-get update -qq || error_exit "Failed to update package lists after adding the Docker repo."
    apt-get install -y -qq docker-ce docker-ce-cli containerd.io docker-compose-plugin \
        || error_exit "Failed to install Docker."
    systemctl enable --now docker
}

###############################################################################
# Component installers
###############################################################################
# Installs a native-mode Go binary to INSTALL_DIR. $1 = binary name. The native
# bundle carries it at its root; a repo checkout falls back to a local build.
install_release_binary() {
    local name="$1" src=""

    for candidate in \
        "${SCRIPT_DIR}/${name}" \
        "${SCRIPT_DIR}/../dist/${name}"; do
        if [[ -f "$candidate" ]]; then
            src="$candidate"
            break
        fi
    done

    [[ -n "$src" ]] || error_exit "${name} is missing from the release bundle."

    status "Installing ${name} to ${INSTALL_DIR}/${name}"
    install -m 0755 "$src" "${INSTALL_DIR}/${name}"
}

install_vector_native() {
    local installed_ver=""
    if command_exists vector; then
        installed_ver=$(vector --version 2>/dev/null | awk '/^vector / {print $2}')
        if [[ "${CWA_UPGRADE:-}" != "1" ]] \
            || [[ "$installed_ver" == "$VECTOR_VERSION" ]] \
            || { [[ -n "$installed_ver" ]] && version_lt "$VECTOR_VERSION" "$installed_ver"; }; then
            echo "Vector ${installed_ver:-unknown} already present; leaving as-is."
            systemctl disable --now vector.service 2>/dev/null || true
            return
        fi
        status "Upgrading Vector ${installed_ver:-unknown} -> ${VECTOR_VERSION} via APT."
    else
        status "Installing Vector ${VECTOR_VERSION} via APT."
    fi

    # Vector ships from Datadog's apt repo. setup.vector.dev adds the same repo,
    # but only by running its own unverified body as root.
    # Verify before the key reaches the keyring path: on an upgrade, vector.list
    # from the earlier install already trusts whatever is at that path.
    install -m 0755 -d /etc/apt/keyrings
    local vector_key_tmp
    vector_key_tmp=$(mktemp)
    wget --https-only --tries=3 --timeout=30 -qO "$vector_key_tmp" \
        "$VECTOR_APT_KEY_URL" \
        || { rm -f "$vector_key_tmp"; error_exit "Failed to download the Vector apt signing key."; }
    verify_apt_key "$vector_key_tmp" "$VECTOR_APT_KEY_FPR" "Vector"
    install -m 0644 "$vector_key_tmp" /etc/apt/keyrings/vector.asc
    rm -f "$vector_key_tmp"
    echo "deb [signed-by=/etc/apt/keyrings/vector.asc] https://apt.vector.dev/ stable vector-0" \
        > /etc/apt/sources.list.d/vector.list

    # A source apt cannot verify fails every later apt-get update on the host, so remove it before giving up.
    apt-get update -qq || {
        rm -f /etc/apt/sources.list.d/vector.list
        error_exit "Failed to update package lists after adding the Vector repo."
    }
    apt-get install -y "vector=${VECTOR_VERSION}-1" || error_exit "Failed to install Vector ${VECTOR_VERSION}-1."
    systemctl disable --now vector.service 2>/dev/null || true
}

# DCGM subsystem

setup_nvidia_cuda_repo() {
    status "Setting up NVIDIA CUDA apt repository."

    local ubuntu_short="${UBUNTU_VERSION//./}"

    local keyring_url="https://developer.download.nvidia.com/compute/cuda/repos/ubuntu${ubuntu_short}/x86_64/cuda-keyring_1.1-1_all.deb"
    local keyring_deb="/tmp/cuda-keyring.deb"

    wget -q -O "$keyring_deb" "$keyring_url" || error_exit "Failed to download cuda-keyring from $keyring_url"
    dpkg -i "$keyring_deb" || error_exit "Failed to install cuda-keyring."
    rm -f "$keyring_deb"

    apt-get update || error_exit "Failed to update package lists after adding NVIDIA repo."
    status "NVIDIA CUDA apt repository configured."
}

# Detect for DCGM's proprietary profiling module.
dcgm_profiling_available() {
    local libs pkg_status

    libs=$(ldconfig -p 2>/dev/null || true)
    [[ "$libs" == *libdcgmmoduleprofiling* ]] && return 0

    compgen -G "/usr/lib/*/libdcgmmoduleprofiling.so*" >/dev/null && return 0

    pkg_status=$(dpkg-query -W -f='${Status}' datacenter-gpu-manager-4-proprietary 2>/dev/null || true)
    [[ "$pkg_status" == *"install ok installed"* ]]
}

# Purge old DCGM, detect CUDA version, install DCGM 4.x, start service.
dcgm_apt_install() {
    systemctl --now disable nvidia-dcgm 2>/dev/null || true

    # Purge first: apt only pulls the profiling module recommend for a package it considers new.
    local -a installed=()
    while IFS= read -r pkg; do
        [[ -n "$pkg" ]] && installed+=("$pkg")
    done < <(dpkg-query -W -f='${Package} ${Status}\n' 'datacenter-gpu-manager*' 2>/dev/null \
        | awk '$NF != "not-installed" { print $1 }')

    if (( ${#installed[@]} > 0 )); then
        status "Purging existing DCGM packages: ${installed[*]}"
        apt-get purge --yes "${installed[@]}" || true
    fi

    local cuda_version
    cuda_version=$(nvidia-smi 2>/dev/null | sed -E -n 's/.*CUDA Version: ([0-9]+)\..*/\1/p')
    [[ -z "$cuda_version" ]] && error_exit "Could not determine CUDA version from nvidia-smi."
    status "CUDA version: ${cuda_version}"

    setup_nvidia_cuda_repo

    # Pin all DCGM packages to the same version.
    local -a pkgs=(
        "datacenter-gpu-manager-4-cuda${cuda_version}"
        "datacenter-gpu-manager-4-core"
        "datacenter-gpu-manager-4-proprietary"
        "datacenter-gpu-manager-4-proprietary-cuda${cuda_version}"
    )
    if [[ -n "$DCGM_VERSION" ]]; then
        pkgs=("${pkgs[@]/%/=1:${DCGM_VERSION}-1}")
    fi
    apt-get install --yes --install-recommends "${pkgs[@]}" \
        || error_exit "Failed to install DCGM ${DCGM_VERSION:-latest} (datacenter-gpu-manager-4-cuda${cuda_version})."
    systemctl --now enable nvidia-dcgm || error_exit "Failed to start nvidia-dcgm service."
    DCGM_REINSTALLED="true"
}

dcgm_install() {
    if command_exists dcgmi; then
        status "DCGM already installed."
        # Upgrade if older than the pinned version.
        local installed
        installed=$(dcgmi --version 2>/dev/null | awk '/version:/{print $3; exit}')
        if [[ -n "$installed" ]] && ! version_lt "$installed" "${DCGM_VERSION:-4}"; then
            if dcgm_profiling_available; then
                status "DCGM ${installed} — no upgrade needed."
                return
            fi
            status "DCGM ${installed} has no profiling module — reinstalling for DCGM_FI_PROF_* metrics."
        else
            status "DCGM ${installed:-unknown} < ${DCGM_VERSION:-4} — upgrading..."
        fi
    else
        status "Installing DCGM (Data Center GPU Manager)..."
    fi
    dcgm_apt_install

    if dcgm_profiling_available; then
        status "DCGM ready."
    else
        echo "WARNING: DCGM profiling module still not found; DCGM_FI_PROF_* metrics will be empty." >&2
    fi
}

dcgm_setup() {
    status "Setting up NVIDIA DCGM..."

    # In Docker mode, leave an exporter deployed by a previous install running untouched on a plain re-install.
    if [[ "$INSTALL_MODE" == "docker" && "${CWA_UPGRADE:-}" != "1" ]] \
        && service_exists "crusoe-dcgm-exporter.service"; then
        DCGM_EXPORTER_SKIP="true"
        status "crusoe-dcgm-exporter.service already present; leaving it running (run 'upgrade' to redeploy)."
    fi

    dcgm_install

    if [[ "$DCGM_EXPORTER_SKIP" == "true" && "$DCGM_REINSTALLED" == "true" ]]; then
        DCGM_EXPORTER_SKIP="false"
        status "DCGM was reinstalled; redeploying crusoe-dcgm-exporter.service to reconnect."
    fi

    copy_asset "vm/config/dcp-metrics-included.csv" "${CONFIG_DIR}/dcp-metrics-included.csv"

    if [[ "$INSTALL_MODE" == "docker" ]]; then
        [[ "$DCGM_EXPORTER_SKIP" == "true" ]] \
            || copy_asset "vm/docker/docker-compose-dcgm-exporter.yaml" "${CONFIG_DIR}/docker-compose-dcgm-exporter.yaml"
    else
        install_dcgm_exporter_native
    fi
}

install_dcgm_exporter_native() {
    # Rebuild if not the pinned version.
    if command_exists dcgm-exporter && { [[ -z "$DCGM_EXPORTER_GIT_TAG" ]] \
        || [[ "$(dcgm-exporter --version 2>/dev/null | awk '{print $NF; exit}')" == "$DCGM_EXPORTER_GIT_TAG" ]]; }; then
        echo "dcgm-exporter ${DCGM_EXPORTER_GIT_TAG} is already installed."
        return
    fi

    status "Building dcgm-exporter from source."
    local BUILD_DIR
    BUILD_DIR=$(mktemp -d)

    # Ensure Git is installed
    if ! command_exists git; then
        { apt-get update && apt-get install -y git; } || error_exit "Failed to install git."
    fi

    # Ensure build tools are installed (make + gcc for CGo)
    if ! command_exists make || ! command_exists gcc; then
        { apt-get update && apt-get install -y build-essential; } || error_exit "Failed to install build-essential."
    fi

    # Ensure Go >= 1.27 is installed (Ubuntu apt packages are too old)
    local NEED_GO=false
    if ! command_exists go; then
        NEED_GO=true
    else
        local GO_VER
        GO_VER=$(go version | sed -E 's/.*go([0-9]+\.[0-9]+).*/\1/')
        if awk "BEGIN{exit !($GO_VER < 1.27)}"; then
            echo "Installed Go version ($GO_VER) is too old. Upgrading."
            NEED_GO=true
        fi
    fi
    if $NEED_GO; then
        status "Installing Go 1.27 from official tarball."
        local go_arch
        go_arch=$(dpkg --print-architecture)
        local GO_TAR="go1.27.1.linux-${go_arch}.tar.gz"
        wget -q -O "/tmp/$GO_TAR" "https://go.dev/dl/$GO_TAR" || error_exit "Failed to download Go."
        rm -rf /usr/local/go
        tar -C /usr/local -xzf "/tmp/$GO_TAR" || error_exit "Failed to extract Go."
        rm -f "/tmp/$GO_TAR"
        export PATH="/usr/local/go/bin:$PATH"
    fi

    # The boot-time systemd environment has no HOME, so go build fails with
    # "module cache not found" unless these are set.
    export HOME="${HOME:-/root}"
    export GOPATH="${GOPATH:-/root/go}"
    export GOMODCACHE="${GOMODCACHE:-$GOPATH/pkg/mod}"

    local clone_opts=(--depth 1)
    if [[ -n "$DCGM_EXPORTER_GIT_TAG" ]]; then
        clone_opts+=(--branch "$DCGM_EXPORTER_GIT_TAG")
    fi
    git clone "${clone_opts[@]}" https://github.com/NVIDIA/dcgm-exporter.git "$BUILD_DIR" \
        || error_exit "Failed to clone dcgm-exporter ${DCGM_EXPORTER_GIT_TAG:-default branch}."
    make -C "$BUILD_DIR" binary || error_exit "Failed to build dcgm-exporter."
    make -C "$BUILD_DIR" install || error_exit "Failed to install dcgm-exporter."
    rm -rf "$BUILD_DIR"
    status "dcgm-exporter installed successfully."
}

###############################################################################
# AMD exporter setup
###############################################################################
amd_setup() {
    status "Setting up AMD GPU exporter..."
    mkdir -p "${CONFIG_DIR}/config"
    copy_asset "vm/config/amd_metrics_config.json" "${CONFIG_DIR}/config/config.json"
    copy_asset "vm/docker/docker-compose-amd-exporter.yaml" "${CONFIG_DIR}/docker-compose-amd-exporter.yaml"
}

###############################################################################
# CME (Crusoe Metrics Exporter) setup
###############################################################################
cme_setup() {
    status "Setting up Crusoe Metrics Exporter..."
    if [[ "$INSTALL_MODE" == "docker" ]]; then
        copy_asset "vm/docker/docker-compose-crusoe-metrics-exporter.yaml" \
            "${CONFIG_DIR}/docker-compose-crusoe-metrics-exporter.yaml"
    else
        install_metrics_exporter_native
    fi
}

install_metrics_exporter_native() {
    local installed_ver=""
    [[ -f "$CME_VERSION_FILE" ]] && installed_ver=$(cat "$CME_VERSION_FILE")

    # Skip the download entirely when the pinned release is already on the host.
    if [[ "$installed_ver" == "$CME_VERSION" && -x "${INSTALL_DIR}/crusoe-metrics-exporter" ]]; then
        echo "crusoe-metrics-exporter ${CME_VERSION} already installed; leaving as-is."
        return
    fi

    local arch
    arch=$(dpkg --print-architecture)
    local tarball="crusoe-metrics-exporter-${CME_VERSION}-linux-${arch}.tar.gz"
    local url="https://github.com/crusoecloud/crusoe-metrics-exporter/releases/download/v${CME_VERSION}/${tarball}"
    local sha_url="https://github.com/crusoecloud/crusoe-metrics-exporter/releases/download/v${CME_VERSION}/SHA256SUMS"
    local tmpdir
    tmpdir=$(mktemp -d)

    status "Downloading crusoe-metrics-exporter v${CME_VERSION} (${arch})."
    wget -q -O "${tmpdir}/${tarball}" "$url" || error_exit "Failed to download ${url}"
    wget -q -O "${tmpdir}/SHA256SUMS" "$sha_url" || error_exit "Failed to download ${sha_url}"

    status "Verifying checksum."
    grep "${tarball}" "${tmpdir}/SHA256SUMS" > "${tmpdir}/${tarball}.sha256"
    (cd "$tmpdir" && sha256sum -c "${tarball}.sha256") || error_exit "Checksum verification failed for ${tarball}"

    status "Installing crusoe-metrics-exporter binary and systemd unit."
    tar -xzf "${tmpdir}/${tarball}" -C "$tmpdir"
    local stage="${tmpdir}/crusoe-metrics-exporter-${CME_VERSION}-linux-${arch}"
    install -m 0755 "${stage}/crusoe-metrics-exporter" "${INSTALL_DIR}/crusoe-metrics-exporter"
    install -m 0644 "${stage}/crusoe-metrics-exporter.service" "$SYSTEMCTL_DIR/crusoe-metrics-exporter.service"

    echo "$CME_VERSION" > "$CME_VERSION_FILE"
    rm -rf "$tmpdir"
}

###############################################################################
# Configuration
###############################################################################
write_token() {
    if [[ -z "$MONITORING_TOKEN" ]]; then
        error_exit "Monitoring token is required."
    fi
    if [[ ${#MONITORING_TOKEN} -ne 82 ]]; then
        error_exit "Token length is ${#MONITORING_TOKEN} (expected 82). Generate one with: crusoe monitoring tokens create"
    fi
    mkdir -p "$SECRETS_DIR"
    # Single-quote the token value to prevent $-interpolation by systemd/docker-compose.
    echo "CRUSOE_MONITORING_TOKEN='${MONITORING_TOKEN}'" > "${SECRETS_DIR}/.monitoring-token"
    chmod 600 "${SECRETS_DIR}/.monitoring-token"
}

handle_token() {
    # Priority: --token flag > CRUSOE_MONITORING_TOKEN env > existing file > interactive prompt.
    if [[ -n "$MONITORING_TOKEN" ]]; then
        status "Using token from --token flag."
    elif [[ -n "${CRUSOE_MONITORING_TOKEN:-}" ]]; then
        MONITORING_TOKEN="$CRUSOE_MONITORING_TOKEN"
        status "Using token from CRUSOE_MONITORING_TOKEN environment variable."
    elif [[ -s "${SECRETS_DIR}/.monitoring-token" ]]; then
        # CRUSOE_AUTH_TOKEN is the v1 name, also written by the hypervisor at VM create.
        MONITORING_TOKEN=$(sed -E "s/^(CRUSOE_MONITORING_TOKEN|CRUSOE_AUTH_TOKEN)=//; s/^'//; s/'$//" "${SECRETS_DIR}/.monitoring-token")
        status "Using existing token from ${SECRETS_DIR}/.monitoring-token"
    else
        echo "Enter monitoring token:"
        read -rs MONITORING_TOKEN
        echo ""
    fi
    write_token
}

# coordinator_addr_for prints the cwa-coordinator address for a CMS ingress URL.
coordinator_addr_for() {
    local host="${1#*://}"
    host="${host%%/*}"
    host="${host%%:*}"
    [[ "$host" == cms-monitoring.* && "$1" != "$CMS_BASE_URL" ]] || return 0
    echo "cwa-coordinator.${host#cms-monitoring.}:443"
}

write_env_file() {
    local vm_id="$1"
    local cms_url="${INGRESS_URL:-$CMS_BASE_URL}"

    mkdir -p "$CONFIG_DIR"
    status "Writing env file to ${ENV_FILE}"

    # Telemetry install-type tag. Mirrors the proto enum sent to the coordinator:
    # native systemd → "systemd", Docker → "docker". K8s ("kubernetes") is set in the daemonset.
    local install_type="docker"
    [[ "$INSTALL_MODE" == "native" ]] && install_type="systemd"

    cat > "$ENV_FILE" <<EOF
VM_ID='${vm_id}'
TELEMETRY_INGRESS_ENDPOINT='${cms_url}/ingest'
LOGS_INGRESS_ENDPOINT='${cms_url}/logs/ingest'
AGENT_VERSION='${AGENT_VERSION}'
CWA_MANAGER_VERSION='${CWA_MANAGER_VERSION}'
REPORT_RUNNER_VERSION='${REPORT_RUNNER_VERSION}'
VECTOR_VERSION='${VECTOR_VERSION}'
INSTALL_TYPE='${install_type}'
EOF

    # cwa-manager uses the coordinator in the same environment as the ingress.
    local coordinator_addr
    coordinator_addr=$(coordinator_addr_for "$cms_url")
    if [[ -n "$coordinator_addr" ]]; then
        echo "CWA_COORDINATOR_ADDR='${coordinator_addr}'" >> "$ENV_FILE"
    fi

    # Registry prefixes consumed by the docker-compose files.
    cat <<EOF >> "$ENV_FILE"
IMAGE_REGISTRY_GHCR='${IMAGE_REGISTRY_GHCR}'
IMAGE_REGISTRY_DOCKERHUB='${IMAGE_REGISTRY_DOCKERHUB}'
EOF

    # NODE_NAME mirrors the K8s downward-API var so cwa-manager can parse the
    # region (first dot-segment of the domain) the same way in both modes.
    local detected_fqdn
    detected_fqdn=$(hostname -f 2>/dev/null || true)
    if [[ -n "$detected_fqdn" ]]; then
        echo "NODE_NAME='${detected_fqdn}'" >> "$ENV_FILE"
    fi

    # GPU-specific vars.
    if [[ "$GPU_TYPE" == "nvidia" ]]; then
        echo "DCGM_EXPORTER_PORT='${DCGM_EXPORTER_PORT}'" >> "$ENV_FILE"
        if [[ "$INSTALL_MODE" == "docker" ]]; then
            local image_ver="${DCGM_EXPORTER_VERSION_MAP[$UBUNTU_VERSION]:-}"
            [[ -n "$image_ver" ]] || error_exit "no dcgm-exporter image pinned for Ubuntu ${UBUNTU_VERSION}"
            echo "DCGM_EXPORTER_VERSION='${image_ver}'" >> "$ENV_FILE"
        fi
    elif [[ "$GPU_TYPE" == "amd" ]]; then
        {
            echo "AMD_EXPORTER_PORT='${AMD_EXPORTER_PORT}'"
            echo "AMD_EXPORTER_VERSION='${AMD_EXPORTER_VERSION}'"
        } >> "$ENV_FILE"
    fi

    # CME vars.
    echo "CRUSOE_METRICS_EXPORTER_PORT='${CME_PORT}'" >> "$ENV_FILE"
    # Derive OBJSTORE_ENDPOINT_FQDN from the VM's hostname domain.
    local region
    region=$(detect_region)
    if [[ -n "$region" ]]; then
        echo "OBJSTORE_ENDPOINT_FQDN='object.${region}.crusoecloudcompute.com'" >> "$ENV_FILE"
        status "Derived OBJSTORE_ENDPOINT_FQDN from hostname (region: ${region})"
    fi
    if [[ "$INSTALL_MODE" == "docker" ]]; then
        echo "CME_VERSION='${CME_VERSION}'" >> "$ENV_FILE"
    fi

    chmod 640 "$ENV_FILE"
}

install_vector_compose() {
    copy_asset "vm/docker/docker-compose-vector.yaml" "${CONFIG_DIR}/docker-compose-vector.yaml"
}

###############################################################################
# Systemd units
###############################################################################

# Install a systemd unit file from the repo.
#   $1 = unit filename (e.g., cwa-manager.service)
#   $2 = ExecStart command (optional, replaces @@EXEC_START@@)
#   $3 = ExecStop command  (optional, replaces @@EXEC_STOP@@; line removed if empty)
install_unit() {
    local name="$1" exec_start="${2:-}" exec_stop="${3:-}"
    local dest="${SYSTEMCTL_DIR}/${name}"
    local d=$'\x01'

    copy_asset "vm/systemctl/${name}" "$dest"

    # Escape what sed treats as special in a replacement: \ and &.
    exec_start=${exec_start//\\/\\\\}; exec_start=${exec_start//&/\\&}
    exec_stop=${exec_stop//\\/\\\\}; exec_stop=${exec_stop//&/\\&}

    if [[ -n "$exec_start" ]]; then
        sed -i "s${d}@@EXEC_START@@${d}${exec_start}${d}" "$dest"
    fi
    if [[ -n "$exec_stop" ]]; then
        sed -i "s${d}@@EXEC_STOP@@${d}${exec_stop}${d}" "$dest"
    else
        sed -i '/@@EXEC_STOP@@/d' "$dest"
    fi
}

# Install a systemd unit whose ExecStart/ExecStop drive a Compose file.
#   $1 = unit filename; $2 = compose filename under CONFIG_DIR
# --no-log-prefix: the container's stdout is this unit's journal, and Vector parses it as logfmt.
install_compose_unit() {
    install_unit "$1" \
        "/usr/bin/docker compose -f ${CONFIG_DIR}/$2 up --no-log-prefix" \
        "/usr/bin/docker compose -f ${CONFIG_DIR}/$2 down"
}

install_systemd_units() {
    status "Installing systemd units..."

    # cwa-manager
    if [[ "$INSTALL_MODE" == "docker" ]]; then
        copy_asset "vm/docker/docker-compose-cwa-manager.yaml" \
            "${CONFIG_DIR}/docker-compose-cwa-manager.yaml"
        install_compose_unit "cwa-manager.service" "docker-compose-cwa-manager.yaml"
    else
        install_unit "cwa-manager.service" "${INSTALL_DIR}/cwa-manager"
    fi

    # cwa-updater runs on the host in both modes. Left alone during an upgrade: it is driving this install.
    if [[ "$CWA_UPDATER_SKIP" == "true" ]]; then
        status "Keeping the existing cwa-updater.service unit."
    else
        install_unit "cwa-updater.service" "${INSTALL_DIR}/cwa-updater"
    fi

    # Vector
    # shellcheck disable=SC2016 # literal $$ for systemd
    if [[ "$INSTALL_MODE" == "docker" ]]; then
        install_compose_unit "cwa-vector.service" "docker-compose-vector.yaml"
    else
        # VM ID from DMI and either token name, so an image clone works. Same as docker-compose-vector.yaml.
        local start='export VM_ID="$$(cat /sys/class/dmi/id/product_uuid 2>/dev/null || { echo level=warn msg=product_uuid_unreadable_using_VM_ID_from_env >&2; echo $$VM_ID; })"'
        start+=' CRUSOE_MONITORING_TOKEN="$${CRUSOE_MONITORING_TOKEN:-$$CRUSOE_AUTH_TOKEN}";'
        start+=" exec /usr/bin/vector --config ${VECTOR_CONFIG} --watch-config"
        install_unit "cwa-vector.service" "/bin/sh -c '${start}'"
    fi

    # DCGM exporter
    if [[ "$GPU_TYPE" == "nvidia" ]]; then
        if [[ "$INSTALL_MODE" != "docker" ]]; then
            install_unit "crusoe-dcgm-exporter.service" \
                "/usr/bin/dcgm-exporter -f ${CONFIG_DIR}/dcp-metrics-included.csv -r localhost:5555 -a :${DCGM_EXPORTER_PORT}"
        elif [[ "$DCGM_EXPORTER_SKIP" == "true" ]]; then
            status "Keeping existing crusoe-dcgm-exporter.service unit."
        else
            install_compose_unit "crusoe-dcgm-exporter.service" "docker-compose-dcgm-exporter.yaml"
        fi
    fi

    # Report runner: the bug-report collector. Native mode runs the binary.
    # Docker mode runs a sidecar container with the vendor bug-report tool.
    if [[ "$GPU_TYPE" != "none" ]]; then
        if [[ "$INSTALL_MODE" == "native" ]]; then
            install_unit "cwa-report-runner.service" "${INSTALL_DIR}/report-runner"
        else
            local runner_compose="docker-compose-cwa-report-runner.yaml"
            [[ "$GPU_TYPE" == "amd" ]] && runner_compose="docker-compose-cwa-report-runner-amd.yaml"
            copy_asset "vm/docker/${runner_compose}" "${CONFIG_DIR}/${runner_compose}"
            install_compose_unit "cwa-report-runner.service" "$runner_compose"
        fi
    fi

    # AMD exporter (Docker only, no placeholders)
    if [[ "$GPU_TYPE" == "amd" ]]; then
        install_unit "crusoe-amd-exporter.service"
    fi

    # CME Docker (native installs its own unit from tarball)
    if [[ "$INSTALL_MODE" == "docker" ]]; then
        install_unit "crusoe-metrics-exporter.service"
    fi
}

###############################################################################
# Container images & readiness
###############################################################################
# Pull images ($1 = label, $@ = compose files) so the units start instantly and
# the download stays outside wait_for_containers' deadline. Local images no-op.
pull_images() {
    local label="$1"; shift
    status "Pre-pulling ${label} images..."
    for cf in "$@"; do
        [[ -f "$cf" ]] || continue
        docker compose -f "$cf" pull || echo "WARNING: failed to pull $(basename "$cf")" >&2
    done
}

# Wait for the containers themselves to be active, under one shared deadline.
wait_for_containers() {
    status "Waiting for containers: $*"
    local deadline=$((SECONDS + 120)) c
    for c in "$@"; do
        until [[ "$(docker inspect -f '{{.State.Running}}' "$c" 2>/dev/null)" == "true" ]]; do
            (( SECONDS < deadline )) \
                || error_exit "container ${c} not running after 120s. Check: sudo docker ps -a; journalctl -u ${c}"
            sleep 2
        done
    done
}

###############################################################################
# Persistence (for upgrade)
###############################################################################
save_install_mode() {
    mkdir -p "$CONFIG_DIR"
    echo "$INSTALL_MODE" > "${CONFIG_DIR}/.install-mode"
}

# Keep a copy of this installer for cwa-updater to re-run. Root-only: it is then
# executed as root without being re-verified. Renamed rather than copied over,
# because during an upgrade this is the file the outer bash is still reading, and
# truncating a script bash reads as it goes leaves it executing garbage.
save_installer() {
    local dest="${CONFIG_DIR}/crusoe_watch_agent.sh"
    local src staged
    src="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/$(basename "${BASH_SOURCE[0]}")"

    mkdir -p "$CONFIG_DIR"
    staged=$(mktemp "${CONFIG_DIR}/.crusoe_watch_agent.sh.XXXXXX")
    cp "$src" "$staged"
    chmod 0700 "$staged"
    mv -f "$staged" "$dest"
}

save_install_args() {
    mkdir -p "$SECRETS_DIR"
    printf '%s\n' "$@" > "${SECRETS_DIR}/.install-args"
}

save_version() {
    echo "$AGENT_VERSION" > "${CONFIG_DIR}/VERSION"
}

# Save args for upgrade replay (exclude the command and --token value).
save_replay_args() {
    local -a replay=()
    local skip_next=false
    for arg in "${ORIGINAL_ARGS[@]:1}"; do
        if [[ "$skip_next" == "true" ]]; then
            skip_next=false
            continue
        fi
        if [[ "$arg" == "--token" ]]; then
            skip_next=true
            continue
        fi
        replay+=("$arg")
    done
    save_install_args "${replay[@]}"
}

###############################################################################
# v1 → v2 migration
###############################################################################
# Returns 0 if any v1-only artifact is on disk.
v1_installed() {
    [[ -f "${SYSTEMCTL_DIR}/crusoe-watch-agent.service" \
       || -f "${CONFIG_DIR}/vector.yaml" \
       || -f "${SYSTEMCTL_DIR}/crusoe-log-collector.service" \
       || -f "${SYSTEMCTL_DIR}/crusoe-amd-log-collector.service" \
       || -f "${SYSTEMCTL_DIR}/crusoe-nvidia-log-collector.service" ]]
}

# Tear down v1 artifacts that v2 won't replace in place.
migrate_from_v1() {
    v1_installed || return 0
    status "v1 install detected — cleaning up."

    for svc in crusoe-watch-agent crusoe-log-collector crusoe-amd-log-collector crusoe-nvidia-log-collector; do
        systemctl stop "${svc}.service" 2>/dev/null || true
        systemctl disable "${svc}.service" 2>/dev/null || true
        rm -f "${SYSTEMCTL_DIR}/${svc}.service"
    done

    if command_exists docker; then
        for cf in docker-compose-log-collector.yaml docker-compose-amd-log-collector.yaml; do
            [[ -f "${CONFIG_DIR}/${cf}" ]] || continue
            docker compose -f "${CONFIG_DIR}/${cf}" down --remove-orphans 2>/dev/null || true
            rm -f "${CONFIG_DIR}/${cf}"
        done
    fi

    rm -f "${CONFIG_DIR}/vector.yaml"
    rm -rf /opt/crusoe-log-collector /opt/crusoe-amd-log-collector

    # Keep a token that reads back as exactly 82 characters, otherwise discard.
    local token
    token=$(sed -E "s/^(CRUSOE_MONITORING_TOKEN|CRUSOE_AUTH_TOKEN)=//; s/^'//; s/'$//" \
        "${SECRETS_DIR}/.monitoring-token" 2>/dev/null || true)
    [[ ${#token} -eq 82 ]] || rm -f "${SECRETS_DIR}/.monitoring-token"

    systemctl daemon-reload
}

###############################################################################
# Commands
###############################################################################
do_install() {
    require_root

    # A repeat install is a no-op: after the first install, only the coordinator moves the version (with CWA_UPGRADE=1).
    # Checks a v2-only unit and VERSION. The marker is written last, so an install that failed partway is retried.
    if [[ "${CWA_UPGRADE:-}" != "1" && -f "$INSTALL_COMPLETE_MARKER" ]]; then
        status "Crusoe Watch Agent $(cat "${CONFIG_DIR}/VERSION") is already installed. Nothing to do."
        echo "To change the version, run 'upgrade'. To reinstall, run 'uninstall' first."
        # Exit, not return: the caller would otherwise overwrite the saved install args.
        exit 0
    fi

    migrate_from_v1
    UBUNTU_VERSION=$(get_ubuntu_version)

    # Auto-detect GPU.
    GPU_TYPE=$(detect_gpu)
    status "Detected GPU type: ${GPU_TYPE}"

    validate_flags
    validate_os_support

    # Validate GPU-specific deps.
    case "$GPU_TYPE" in
        nvidia) validate_nvidia_deps ;;
        amd)    validate_amd_deps ;;
    esac

    harden_ca_trust

    # Install base dependencies.
    ensure_wget
    if [[ "$INSTALL_MODE" == "docker" ]]; then
        ensure_docker
    fi

    # Everything installed below this line comes out of the verified bundle.
    fetch_bundle

    local vm_id
    vm_id=$(read_vm_id)
    status "VM ID: ${vm_id}"

    handle_token
    mkdir -p "$CONFIG_DIR"

    # Docker mode runs cwa-manager as a container (see install_systemd_units).
    if [[ "$INSTALL_MODE" == "native" ]]; then
        install_release_binary cwa-manager
        # report-runner collects GPU bug reports; native mode is NVIDIA-only.
        [[ "$GPU_TYPE" == "nvidia" ]] && install_release_binary report-runner
    fi

    # cwa-updater is a host binary in both modes.
    [[ "$CWA_UPDATER_SKIP" == "false" ]] && install_release_binary cwa-updater

    # Install Vector.
    if [[ "$INSTALL_MODE" == "docker" ]]; then
        install_vector_compose
    else
        install_vector_native
    fi

    # GPU-specific setup.
    case "$GPU_TYPE" in
        nvidia) dcgm_setup ;;
        amd)    amd_setup ;;
    esac

    cme_setup

    write_env_file "$vm_id"
    mkdir -p /var/lib/vector
    install_systemd_units

    save_install_mode
    save_version
    save_installer

    # Start services. cwa-manager owns Vector config generation, so it starts
    # first and must produce the config before Vector starts against it.
    status "Starting services..."
    systemctl daemon-reload

    if [[ "$INSTALL_MODE" == "docker" ]]; then
        pull_images "cwa-manager" "${CONFIG_DIR}/docker-compose-cwa-manager.yaml"
    fi

    # cwa-updater first: cwa-manager polls its health on every heartbeat, and
    # reads any result it is holding from an upgrade that just completed.
    if [[ "$CWA_UPDATER_SKIP" == "false" ]]; then
        systemctl enable cwa-updater.service
        systemctl restart cwa-updater.service
    fi

    systemctl enable cwa-manager.service
    systemctl restart cwa-manager.service

    # Gate on the containers first, so the config wait below times the manager, not Docker.
    if [[ "$INSTALL_MODE" == "docker" ]]; then
        wait_for_containers cwa-manager
    fi

    status "Waiting for cwa-manager to write ${VECTOR_CONFIG}..."
    for _ in $(seq 1 60); do
        [[ -f "$VECTOR_CONFIG" ]] && break
        sleep 1
    done
    [[ -f "$VECTOR_CONFIG" ]] || error_exit "cwa-manager did not write ${VECTOR_CONFIG}. Check: journalctl -u cwa-manager"

    # Exporters before Vector, so its first scrapes find them listening.
    local services=()
    [[ "$GPU_TYPE" == "nvidia" && "$DCGM_EXPORTER_SKIP" != "true" ]] && services+=("crusoe-dcgm-exporter.service")
    [[ "$GPU_TYPE" != "none" ]]   && services+=("cwa-report-runner.service")
    [[ "$GPU_TYPE" == "amd" ]]    && services+=("crusoe-amd-exporter.service")
    services+=("crusoe-metrics-exporter.service" "cwa-vector.service")

    if [[ "$INSTALL_MODE" == "docker" ]]; then
        pull_images "exporter and Vector" "${CONFIG_DIR}"/docker-compose-*.yaml
    fi

    for svc in "${services[@]}"; do
        systemctl enable "$svc"
        systemctl restart "$svc"
    done

    # Every compose container_name matches its unit name, so strip the suffix.
    if [[ "$INSTALL_MODE" == "docker" ]]; then
        wait_for_containers "${services[@]%.service}"
    fi

    touch "$INSTALL_COMPLETE_MARKER"

    echo ""
    status "Install complete. Check status:"
    echo "  systemctl status cwa-manager"
    echo "  systemctl status cwa-updater"
    echo "  systemctl status cwa-vector"
    [[ "$GPU_TYPE" == "nvidia" ]] && echo "  systemctl status crusoe-dcgm-exporter"
    [[ "$GPU_TYPE" == "amd" ]]    && echo "  systemctl status crusoe-amd-exporter"
    [[ "$GPU_TYPE" != "none" ]]   && echo "  systemctl status cwa-report-runner"
    echo "  systemctl status crusoe-metrics-exporter"
}

do_uninstall() {
    require_root

    # Sweep v1 leftovers first (no-op on a clean v2 install).
    migrate_from_v1

    status "Stopping and disabling services..."
    local all_services=(
        cwa-manager.service
        cwa-updater.service
        cwa-report-runner.service
        cwa-vector.service
        crusoe-dcgm-exporter.service
        crusoe-amd-exporter.service
        crusoe-metrics-exporter.service
    )
    for svc in "${all_services[@]}"; do
        systemctl stop "$svc" 2>/dev/null || true
        systemctl disable "$svc" 2>/dev/null || true
    done

    # Tear down Docker Compose services and clean up containers.
    if command_exists docker; then
        for cf in "${CONFIG_DIR}"/docker-compose-*.yaml; do
            [[ -f "$cf" ]] || continue
            status "Removing Docker containers: $(basename "$cf")"
            docker compose -f "$cf" down --remove-orphans 2>/dev/null || true
        done
    fi

    status "Removing files..."
    for svc in "${all_services[@]}"; do
        rm -f "${SYSTEMCTL_DIR}/${svc}"
    done
    rm -f "${INSTALL_DIR}/cwa-manager"
    rm -f "${INSTALL_DIR}/cwa-updater"
    rm -f "${INSTALL_DIR}/report-runner"
    rm -f "${VECTOR_CONFIG}"
    rm -rf "${CONFIG_DIR}"
    rm -rf /var/lib/vector

    # Remove native packages if installed.
    if dpkg -l vector &>/dev/null; then
        status "Removing Vector APT package..."
        apt-get remove -y vector 2>/dev/null || true
    fi
    if command -v dcgm-exporter &>/dev/null; then
        rm -f /usr/bin/dcgm-exporter || true
    fi
    if dpkg -l 'datacenter-gpu-manager-4-cuda*' 2>/dev/null | grep -q '^ii'; then
        status "Removing DCGM (datacenter-gpu-manager-4)."
        systemctl stop nvidia-dcgm || true
        systemctl disable nvidia-dcgm || true
        apt-get remove -y 'datacenter-gpu-manager-4-cuda*' || true
    fi
    rm -f "${INSTALL_DIR}/crusoe-metrics-exporter"

    systemctl daemon-reload

    status "Uninstall complete. Secrets at ${SECRETS_DIR} preserved."
}

# Move the installed agent to the release named on the command line, or to the
# newest published one. cwa-updater always names the version it was asked for.
do_upgrade() {
    require_root

    local installed_version=""
    if [[ -f "${CONFIG_DIR}/VERSION" ]]; then
        installed_version=$(cat "${CONFIG_DIR}/VERSION")
    fi

    if [[ -z "$installed_version" ]]; then
        error_exit "No installed version found. Run 'install' first."
    fi

    status "Installed version: ${installed_version}"

    local target_version="$TARGET_VERSION" release_url
    if [[ -n "$target_version" ]]; then
        release_url="${RELEASE_BASE_URL}/vm/${target_version}"
    else
        # Every release carries a VERSION asset naming its tag.
        release_url="$GITHUB_LATEST_RELEASE_URL"
        local version_file
        version_file=$(mktemp)
        download_with_retry "${release_url}/VERSION" "$version_file" \
            && target_version=$(tr -d '[:space:]' < "$version_file")
        rm -f "$version_file"
        [[ -n "$target_version" ]] \
            || error_exit "Could not fetch the latest version from ${release_url}/VERSION."
    fi

    status "Target version: ${target_version}"

    # A pending marker means VERSION may be stale, so install again.
    if [[ "$installed_version" == "$target_version" && ! -f "$UPGRADE_PENDING_FILE" ]]; then
        status "Already on ${target_version}. Nothing to do."
        return
    fi

    status "Moving ${installed_version} → ${target_version}..."

    # The new installer runs as root and is what verifies the bundle, so it is itself verified first.
    fetch_verified "$release_url" crusoe_watch_agent.sh "$target_version"
    chmod +x "${DOWNLOAD_DIR}/crusoe_watch_agent.sh"

    # Replay saved args.
    local -a saved_args=()
    if [[ -f "${SECRETS_DIR}/.install-args" ]]; then
        while IFS= read -r line; do
            [[ -n "$line" ]] && saved_args+=("$line")
        done < "${SECRETS_DIR}/.install-args"
    fi

    # The move is performed by the target version's installer, not this one.
    touch "$UPGRADE_PENDING_FILE"
    CWA_UPGRADE=1 "${DOWNLOAD_DIR}/crusoe_watch_agent.sh" install "${saved_args[@]}"
    rm -f "$UPGRADE_PENDING_FILE"

    status "Now on ${target_version}."
}

# Move back to an earlier version: the same path as an upgrade, as its own command
# so the intent shows in logs rather than being inferred from a flag.
do_rollback() {
    do_upgrade
}

do_refresh_token() {
    require_root

    if [[ -n "$MONITORING_TOKEN" ]]; then
        status "Using token from --token flag."
    else
        echo "Enter new monitoring token:"
        read -rs MONITORING_TOKEN
        echo ""
    fi

    write_token
    status "Token updated."
    echo "For the changes to take effect, restart the services:"
    echo "  sudo systemctl restart cwa-vector"
    echo "  sudo systemctl restart cwa-manager"
}

# Replace the cwa-updater binary and unit with the ones from the installed
# release. Out of band on purpose: an agent upgrade leaves cwa-updater alone
# because it is the process driving that upgrade, so this is how it moves.
do_update_updater() {
    require_root

    # Which bundle to fetch depends on how this host was installed.
    local mode_file="${CONFIG_DIR}/.install-mode"
    [[ -f "$mode_file" ]] || error_exit "No install found at ${CONFIG_DIR}. Run 'install' first."
    INSTALL_MODE=$(cat "$mode_file")

    # Restarting cwa-updater mid-upgrade would drop the in-flight state and the
    # result the control plane is waiting on.
    local state="${CONFIG_DIR}/upgrade-request.json"
    if [[ -f "$state" ]] && grep -Eq '"phase" *: *"(pending|in_progress|rolling_back)"' "$state"; then
        error_exit "cwa-updater has an upgrade in flight. Retry once it reports a result."
    fi

    status "Updating cwa-updater to ${AGENT_VERSION} (${INSTALL_MODE} mode)..."

    fetch_bundle
    install_release_binary cwa-updater
    install_unit "cwa-updater.service" "${INSTALL_DIR}/cwa-updater"

    systemctl daemon-reload
    systemctl enable cwa-updater.service
    systemctl restart cwa-updater.service

    status "cwa-updater updated. Check: systemctl status cwa-updater"
}

do_help() {
    cat <<'HELP'
Crusoe Watch Agent 2.0 — VM Installer

Usage:
  sudo ./crusoe_watch_agent.sh COMMAND [OPTIONS]

Commands:
  install            Install cwa-manager, Vector, and GPU exporters
  uninstall          Stop services and remove all files (preserves secrets)
  upgrade [VERSION]  Move in place to VERSION, older or newer, or to the latest release
  rollback VERSION   Move back to VERSION
  refresh-token      Update monitoring token and restart services
  update-updater     Move cwa-updater to the installed release
  help               Show this help message

Install Options:
  --no-docker                Use native Vector binary (default: Docker)
  --token TOKEN              Monitoring token (prompted if omitted; use single quotes)
  --ingress-url URL          Override CMS base URL
  --dcgm-exporter-port PORT  DCGM exporter port (default: 9400)
  --amd-exporter-port PORT   AMD exporter port (default: 5000)
  --ghcr-registry URL        ghcr.io pull-through cache or mirror for agent images (default: ghcr.io)
  --dockerhub-registry URL   docker.io pull-through cache or mirror for GPU exporter images (default: docker.io)

GPU type is auto-detected. NVIDIA and AMD GPUs are supported.
AMD GPUs require Docker mode (--no-docker is not supported with AMD).

Examples:
  sudo ./crusoe_watch_agent.sh install
  sudo ./crusoe_watch_agent.sh install --no-docker
  sudo ./crusoe_watch_agent.sh install --token "$(crusoe monitoring tokens create -f token)"
  sudo ./crusoe_watch_agent.sh upgrade
  sudo ./crusoe_watch_agent.sh upgrade v2.1.0
  sudo ./crusoe_watch_agent.sh rollback v2.0.0
  sudo ./crusoe_watch_agent.sh refresh-token
  sudo ./crusoe_watch_agent.sh update-updater
  sudo ./crusoe_watch_agent.sh uninstall
HELP
}

###############################################################################
# Argument parsing
###############################################################################
ORIGINAL_ARGS=("$@")

COMMAND="${1:-help}"
shift || true

# Both take the release as their operand; an upgrade without one moves to the
# newest published release. cwa-updater always names a version.
TARGET_VERSION=""
case "$COMMAND" in
    upgrade|rollback)
        if [[ $# -gt 0 && "$1" != -* ]]; then
            TARGET_VERSION="$1"
            shift
        elif [[ "$COMMAND" == "rollback" ]]; then
            error_exit "rollback requires a version, e.g. '$0 rollback v2.0.0'."
        fi
        ;;
esac

while [[ $# -gt 0 ]]; do
    case "$1" in
        --no-docker)
            INSTALL_MODE="native"
            shift
            ;;
        --token)
            MONITORING_TOKEN="${2:?Missing value for --token}"
            shift 2
            ;;
        --ingress-url)
            INGRESS_URL="${2:?Missing value for --ingress-url}"
            shift 2
            ;;
        --dcgm-exporter-port)
            DCGM_EXPORTER_PORT="${2:?Missing value for --dcgm-exporter-port}"
            shift 2
            ;;
        --amd-exporter-port)
            AMD_EXPORTER_PORT="${2:?Missing value for --amd-exporter-port}"
            shift 2
            ;;
        --ghcr-registry)
            IMAGE_REGISTRY_GHCR="${2:?Missing value for --ghcr-registry}"
            IMAGE_REGISTRY_GHCR="${IMAGE_REGISTRY_GHCR%/}"
            shift 2
            ;;
        --dockerhub-registry)
            IMAGE_REGISTRY_DOCKERHUB="${2:?Missing value for --dockerhub-registry}"
            IMAGE_REGISTRY_DOCKERHUB="${IMAGE_REGISTRY_DOCKERHUB%/}"
            shift 2
            ;;
        *)
            error_exit "Unknown option: $1. Run '$0 help' for usage."
            ;;
    esac
done

###############################################################################
# Dispatch
###############################################################################
case "$COMMAND" in
    install)
        do_install
        save_replay_args
        ;;
    uninstall)
        do_uninstall
        ;;
    upgrade)
        do_upgrade
        ;;
    rollback)
        do_rollback
        ;;
    refresh-token)
        do_refresh_token
        ;;
    update-updater)
        do_update_updater
        ;;
    help|--help|-h)
        do_help
        ;;
    *)
        echo "Unknown command: ${COMMAND}"
        echo ""
        do_help
        exit 1
        ;;
esac
