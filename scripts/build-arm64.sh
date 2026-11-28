#!/usr/bin/env bash
#
# Out-of-band build and publish of a service image for linux/arm64.
#
# This is no longer the normal route for arm64: CI builds every architecture in
# lockstep and publishes one multi-architecture manifest under the unsuffixed
# tag. The script is kept as an escape hatch - a workstation build when the
# pipeline itself is unavailable, or a deliberate single-architecture release.
#
# Tags published:
#   <YYYY>.<MM>.<DD>.<N>-arm64   immutable, arm64-only
#   <upstream>[.<N>]-arm64       Nextcloud's immutable, arm64-only release
#   latest-arm64                 moving alias, convenience only - never deploy it
#
# The arch suffix is what makes this safe to run: a single-architecture build
# must never advance the unsuffixed tag that mixed-architecture consumers track,
# or a node of the other architecture would be handed an image it cannot run.
# The suffixed stream is also versioned independently of the multi-arch one, so
# a release made here does not consume a sequence number CI would otherwise use.
#
# Package inventory is not queried from an independent container before the
# build (that could drift from what actually gets installed, since Alpine's
# package index is mutable). Instead the build enables a BuildKit SBOM
# attestation, which reflects the exact image that gets pushed; inspect it with
# `docker buildx imagetools inspect --format '{{ json .SBOM }}' <repo>:<tag>`.
#
# Usage:
#   scripts/build-arm64.sh <service>
#
# Examples:
#   scripts/build-arm64.sh tinyproxy
#   scripts/build-arm64.sh postfix
#
# Environment:
#   DOCKERHUB_NAMESPACE   DockerHub namespace (default: anthonysautomations)
#   DOCKERHUB_USERNAME    optional; if set together with DOCKERHUB_TOKEN the
#                         script logs in, otherwise an existing `docker login`
#                         session is assumed
#   DOCKERHUB_TOKEN       optional access token, read from the environment and
#                         piped to `docker login` so it never appears in argv
#   ALLOW_DIRTY           set to 1 to publish despite uncommitted changes in the
#                         service directory (the recorded revision will then not
#                         match what was actually built - avoid for real releases)
#
# Requires a buildx builder able to produce linux/arm64 (a native arm64 host, or
# qemu registered via `docker run --privileged --rm tonistiigi/binfmt --install arm64`).
#
# Run only one instance at a time per service. The version is checked to be
# unused when it is allocated, not when it is pushed, so two genuinely
# overlapping runs could still settle on the same version and have one overwrite
# the other. That is accepted here because these builds are manual and
# infrequent; it is not defended against.

set -euo pipefail

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
repo_root=$(cd -- "${script_dir}/.." && pwd)

usage() {
    echo "usage: $(basename "$0") <service>" >&2
    local services=()
    local candidate
    for candidate in "${repo_root}"/*/Dockerfile; do
        [[ -f ${candidate} ]] || continue
        candidate=${candidate%/Dockerfile}
        services+=("${candidate##*/}")
    done
    echo "       services: ${services[*]}" >&2
}

if [[ $# -ne 1 ]]; then
    usage
    exit 2
fi

service=$1
namespace=${DOCKERHUB_NAMESPACE:-anthonysautomations}
repo="${namespace}/${service}"
arch=arm64
platform="linux/${arch}"

context_dir="${repo_root}/${service}"
dockerfile="${context_dir}/Dockerfile"

if [[ ! -f ${dockerfile} ]]; then
    echo "error: no Dockerfile found for service '${service}' (${dockerfile})" >&2
    usage
    exit 1
fi

for dep in docker curl jq git; do
    if ! command -v "${dep}" >/dev/null 2>&1; then
        echo "error: required dependency '${dep}' is not installed" >&2
        exit 1
    fi
done

if ! docker buildx version >/dev/null 2>&1; then
    echo "error: 'docker buildx' is not available; it is required for --platform builds" >&2
    exit 1
fi

# ---------------------------------------------------------------------------
# Source integrity
# ---------------------------------------------------------------------------
# The commit recorded in the image (GIT_COMMIT / image.revision) is only
# meaningful for audit if it actually matches what was built. Check tracked AND
# untracked changes within the build context, since an untracked file would
# still be picked up by COPY.
dirty=$(git -C "${repo_root}" status --porcelain -- "${service}")
if [[ -n ${dirty} ]]; then
    if [[ ${ALLOW_DIRTY:-} == 1 ]]; then
        echo "warning: ${service}/ has uncommitted changes; ALLOW_DIRTY=1 set, proceeding anyway" >&2
        echo "${dirty}" >&2
    else
        echo "error: ${service}/ has uncommitted changes; refusing to publish an image whose" >&2
        echo "       recorded revision would not match its actual content:" >&2
        echo "${dirty}" >&2
        echo "       re-run with ALLOW_DIRTY=1 to override (not recommended for audited releases)" >&2
        exit 1
    fi
fi

# ---------------------------------------------------------------------------
# Authentication
# ---------------------------------------------------------------------------
if [[ -n ${DOCKERHUB_USERNAME:-} && -n ${DOCKERHUB_TOKEN:-} ]]; then
    echo "==> logging in to DockerHub as ${DOCKERHUB_USERNAME}"
    printf '%s' "${DOCKERHUB_TOKEN}" | docker login --username "${DOCKERHUB_USERNAME}" --password-stdin
else
    echo "==> DOCKERHUB_USERNAME/DOCKERHUB_TOKEN not set, assuming an existing docker login session"
fi

# ---------------------------------------------------------------------------
# Release identity
# ---------------------------------------------------------------------------
if [[ ${service} == nextcloud ]]; then
    base_image=$(awk '$1 == "FROM" { print $2; exit }' "${dockerfile}")
    version=$("${script_dir}/next-version.sh" "${repo}" "${arch}" --upstream "${base_image##*:}")
else
    version=$("${script_dir}/next-version.sh" "${repo}" "${arch}")
fi
tag="${version}-${arch}"

# ---------------------------------------------------------------------------
# Provenance metadata
# ---------------------------------------------------------------------------
# Record the source-pinned base rather than querying a mutable registry.
base_image=$(awk '$1 == "FROM" { print $2; exit }' "${dockerfile}")
if [[ -z ${base_image} ]]; then
    echo "error: could not determine the pinned base image from ${dockerfile}" >&2
    exit 1
fi

revision=$(git -C "${repo_root}" rev-parse HEAD)
created=$(date -u +'%Y-%m-%dT%H:%M:%SZ')

# Derive the source URL from the checkout so the label stays correct if the
# repository is ever moved or forked.
source_url=$(git -C "${repo_root}" remote get-url origin 2>/dev/null || true)
source_url=${source_url%.git}
source_url=${source_url/git@github.com:/https://github.com/}

# ---------------------------------------------------------------------------
# Build and push
# ---------------------------------------------------------------------------
cat <<EOF
==> building ${repo}
    platform         ${platform}
    release tag      ${tag}
    moving alias     latest-${arch}
    base image       ${base_image}
    revision         ${revision}
EOF

docker buildx build \
    --platform "${platform}" \
    --file "${dockerfile}" \
    --tag "${repo}:${tag}" \
    --tag "${repo}:latest-${arch}" \
    --build-arg "GIT_COMMIT=${revision}" \
    --label "org.opencontainers.image.title=${service}" \
    --label "org.opencontainers.image.version=${version}" \
    --label "org.opencontainers.image.revision=${revision}" \
    --label "org.opencontainers.image.source=${source_url}" \
    --label "org.opencontainers.image.created=${created}" \
    --label "io.anthonysautomations.base.image=${base_image}" \
    --sbom=true \
    --push \
    "${context_dir}"

echo "==> published ${repo}:${tag} and ${repo}:latest-${arch}"
# Same DockerHub link the CI build summary emits, so a manual arm64 release is
# just as easy to open and verify.
echo "==> https://hub.docker.com/layers/${repo}/${tag}/"
