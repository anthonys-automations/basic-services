#!/usr/bin/env bash
# Container smoke test for the local-storage-reconciler image
# (docs/local-storage-reconciler.md). Each case runs the job the way its CronJob
# does: read-only root, no capabilities, no privilege escalation, 128 MiB. With
# no network, it exercises every exit path short of a reachable API server; the
# Go tests cover the passes themselves. Needs jq and openssl on the host.
set -euo pipefail

image=${1:?usage: test-image.sh IMAGE}
temp=$(mktemp -d)
cleanup() {
    rm -rf "${temp}"
}
trap cleanup EXIT

fail() {
    echo "FAIL: $*" >&2
    exit 1
}
pass() {
    echo "ok: $*"
}

hardening=(--read-only --cap-drop ALL --security-opt no-new-privileges --memory 128m --memory-swap 128m --network none)
target=(-e NAMESPACE=monitoring -e STATEFULSET_NAME=prometheus-prometheus -e CLAIM_TEMPLATES=data)

inspect='{{json .Config.Entrypoint}} {{json .Config.Cmd}} {{.Config.User}}'
[[ $(docker image inspect -f "${inspect}" "${image}") == '["/local-storage-reconciler"] null 65534:65534' ]] \
    || fail "unexpected entrypoint or user: $(docker image inspect -f "${inspect}" "${image}")"
commit=$(docker image inspect -f '{{range .Config.Env}}{{println .}}{{end}}' "${image}" | sed -n 's/^GIT_COMMIT=//p')
[[ -n ${commit} ]] || fail "GIT_COMMIT is not set in the image"
pass "entrypoint is the binary, as 65534:65534, GIT_COMMIT=${commit}"

docker save -o "${temp}/image.tar" "${image}"
mkdir "${temp}/image"
tar -xf "${temp}/image.tar" -C "${temp}/image"
files=$(jq -r '.[0].Layers[]' "${temp}/image/manifest.json" | while read -r layer; do
    tar -tvf "${temp}/image/${layer}"
done)
[[ $(wc -l <<< "${files}") == 1 && ${files} =~ ^-r-xr-xr-x\ 0/0\ .*\ local-storage-reconciler$ ]] \
    || fail "the image must hold only a root-owned, read-only binary: ${files}"
pass "the image holds only the read-only binary"

# Runs the image with the hardening flags plus "$@" and waits for it to exit,
# leaving its output in ${output} and its exit code in ${code}.
run_job() {
    local container
    container=$(docker create "${hardening[@]}" "$@" "${image}")
    docker start "${container}" >/dev/null
    code=$(docker wait "${container}")
    output=$(docker logs "${container}" 2>&1)
    [[ $(docker inspect -f '{{.State.OOMKilled}}' "${container}") == false ]] || fail "OOM killed: ${output}"
    docker rm -v "${container}" >/dev/null
    [[ $(jq -s 'length > 0 and all(.[]; .time | type == "string" and endswith("Z"))' <<< "${output}" 2>/dev/null) == true ]] \
        || fail "every output line must be JSON with a UTC time: ${output}"
    [[ $(jq -s --arg commit "${commit}" 'map(select(.event | IN("config_error", "client_error", "summary")))
        | length == 1 and all(.[]; .git_commit == $commit)' <<< "${output}") == true ]] \
        || fail "expected one final line carrying git_commit: ${output}"
}

# event $1's field $2, from the single line carrying that event.
field() {
    jq -rs --arg event "$1" --arg field "$2" \
        'map(select(.event == $event)) | if length == 1 then .[0][$field] | tostring else error("not exactly one \($event)") end' \
        <<< "${output}" || fail "expected exactly one $1 line: ${output}"
}

run_job
(( code == 2 )) || fail "no configuration: exit ${code}, expected 2: ${output}"
error=$(field config_error error)
for name in NAMESPACE STATEFULSET_NAME CLAIM_TEMPLATES; do
    grep -qF "${name}: is required" <<< "${error}" || fail "the configuration error does not name ${name}: ${error}"
done
run_job "${target[@]}" -e DRY_RUN=yes -e CLAIM_TEMPLATES=data,wal
(( code == 2 )) || fail "invalid configuration: exit ${code}, expected 2: ${output}"
error=$(field config_error error)
grep -qF 'DRY_RUN: must be exactly "true" or "false", got "yes"' <<< "${error}" || fail "DRY_RUN is not named: ${error}"
grep -qF 'CLAIM_TEMPLATES: must be exactly "data"' <<< "${error}" || fail "CLAIM_TEMPLATES is not named: ${error}"
pass "invalid configuration: exit 2, naming every invalid variable, before any API access"

run_job "${target[@]}"
(( code == 1 )) || fail "outside a cluster: exit ${code}, expected 1: ${output}"
[[ $(field client_error exit_code) == 1 ]] || fail "client_error: ${output}"
pass "outside a cluster: exit 1 with client_error"

# A synthetic service account whose API server is unreachable under --network none.
account="${temp}/serviceaccount"
mkdir "${account}"
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 -subj /CN=smoke-test-ca \
    -keyout "${temp}/ca.key" -out "${account}/ca.crt" 2>/dev/null
token="smoke-test-token-$(openssl rand -hex 16)"
printf '%s' "${token}" > "${account}/token"
printf monitoring > "${account}/namespace"
chmod -R a+rX "${account}"
cluster=(-e KUBERNETES_SERVICE_HOST=127.0.0.1 -e KUBERNETES_SERVICE_PORT=6443
    -v "${account}:/var/run/secrets/kubernetes.io/serviceaccount:ro")

for mode in true false; do
    run_job "${target[@]}" "${cluster[@]}" -e DRY_RUN="${mode}"
    (( code == 1 )) || fail "unreachable API server (DRY_RUN=${mode}): exit ${code}, expected 1: ${output}"
    [[ $(field api_failure verb) == get && $(field api_failure class) == transport ]] \
        || fail "unreachable API server (DRY_RUN=${mode}): ${output}"
    [[ $(field summary result) == api_failure && $(field summary dry_run) == "${mode}" ]] \
        || fail "unreachable API server (DRY_RUN=${mode}) summary: ${output}"
    jq -e 'select(.event == "request")' <<< "${output}" >/dev/null && fail "a write was attempted: ${output}"
    grep -qF "${token}" <<< "${output}" && fail "the service account token reached the logs"
done
pass "unreachable API server: exit 1 with api_failure in both modes, no write, no token in the logs"

echo "All local-storage-reconciler smoke tests passed"
