#!/usr/bin/env bash
# Container smoke test for the wazuh-exporter image (docs/wazuh-exporter.md).
# The default entrypoint runs the way the manager-metrics sidecar runs it:
# read-only root, no capabilities, 128 MiB. It collects from the synthetic fakes
# in tests/, which run in a second container from the same image. The two share
# a loopback interface and have no other network. Needs python3 and openssl on
# the host for the synthetic certificates.
set -euo pipefail

image=${1:?usage: test-image.sh IMAGE}
here=$(cd "$(dirname "$0")" && pwd)
temp=$(mktemp -d)
containers=()
cleanup() {
    for container in "${containers[@]}"; do
        docker rm -f -v "${container}" >/dev/null
    done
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

python3 "${here}/tests/fakes.py" certs "${temp}/certs"
chmod -R a+rX "${temp}"
read -r api_password indexer_password < <(python3 -c "
import sys; sys.path.insert(0, sys.argv[1]); import fakes
print(fakes.API_PASSWORD, fakes.INDEXER_PASSWORD)" "${here}/tests")

hardening=(--read-only --cap-drop ALL --security-opt no-new-privileges --memory 128m --memory-swap 128m)
credentials=(-e "API_PASSWORD=${api_password}" -e "INDEXER_PASSWORD=${indexer_password}")
ca=(-v "${temp}/certs/trusted/ca.pem:/certs/root-ca.pem:ro")

# GET http://127.0.0.1:9500$2 from inside container $1: status, Content-Type, then the body.
probe() {
    docker exec "$1" python3 -B -c '
import sys, urllib.error, urllib.request
try:
    r = urllib.request.urlopen("http://127.0.0.1:9500" + sys.argv[1], timeout=5)
except urllib.error.HTTPError as e:
    r = e
print(r.status, r.headers.get("Content-Type"), sep="\n", flush=True)
sys.stdout.buffer.write(r.read())
' "$2"
}

# Waits until /metrics in container $1 shows a completed collection.
wait_collected() {
    for _ in {1..100}; do
        grep -q '^wazuh_exporter_last_collect_timestamp_seconds ' <<< "$(probe "$1" /metrics 2>/dev/null)" && return
        sleep 0.2
    done
    docker logs "$1" >&2 || true
    fail "no completed collection after 20 s"
}

expect_line() {
    grep -qxF "$2" <<< "$1" || fail "missing line: $2"
}

inspect='{{json .Config.Entrypoint}} {{json .Config.Cmd}} {{.Config.User}}'
[[ $(docker image inspect -f "${inspect}" "${image}") == '["python3","-u","-B","/app/wazuh_exporter.py"] null 65534:65534' ]] \
    || fail "unexpected entrypoint or user: $(docker image inspect -f "${inspect}" "${image}")"
pass "entrypoint runs Python directly, as 65534:65534"

# Valid settings with no reachable upstream: HTTP still serves, both sources fail.
alone=$(docker run -d --network none "${hardening[@]}" "${credentials[@]}" "${ca[@]}" "${image}")
containers+=("${alone}")
wait_collected "${alone}"
metrics=$(probe "${alone}" /metrics)
expect_line "${metrics}" 'wazuh_exporter_collect_success{source="api"} 0'
expect_line "${metrics}" 'wazuh_exporter_collect_success{source="indexer"} 0'
[[ $(probe "${alone}" /healthz) == $'200\ntext/plain; charset=utf-8\nok' ]] || fail "/healthz without upstreams"
pass "unreachable upstreams: HTTP up, both sources report failure"

fakes=$(docker run -d --network none "${hardening[@]}" -v "${here}/tests:/tests:ro" -v "${temp}/certs:/certs:ro" \
    --entrypoint python3 "${image}" -B /tests/fakes.py serve /certs)
containers+=("${fakes}")
for _ in {1..50}; do
    grep -q 'fakes ready' <<< "$(docker logs "${fakes}" 2>&1)" && break
    sleep 0.2
done
grep -q 'fakes ready' <<< "$(docker logs "${fakes}" 2>&1)" || fail "the fakes did not start: $(docker logs "${fakes}" 2>&1)"

exporter=$(docker run -d --network "container:${fakes}" "${hardening[@]}" "${credentials[@]}" "${ca[@]}" \
    -e COLLECT_INTERVAL=2 "${image}")
containers+=("${exporter}")
wait_collected "${exporter}"

[[ $(probe "${exporter}" /healthz) == $'200\ntext/plain; charset=utf-8\nok' ]] || fail "/healthz"
[[ $(probe "${exporter}" '/healthz?probe=1') == $'200\ntext/plain; charset=utf-8\nok' ]] || fail "/healthz?probe=1"
pass "/healthz: 200 ok"

metrics=$(probe "${exporter}" '/metrics?x=1')
[[ $(head -n 2 <<< "${metrics}") == $'200\ntext/plain; version=0.0.4; charset=utf-8' ]] \
    || fail "/metrics status or content type: $(head -n 2 <<< "${metrics}")"
expect_line "${metrics}" 'wazuh_exporter_collect_success{source="api"} 1'
expect_line "${metrics}" 'wazuh_exporter_collect_success{source="indexer"} 1'
expect_line "${metrics}" 'wazuh_manager_info{version="v4.14.1",type="server"} 1'
expect_line "${metrics}" 'wazuh_agent_up{agent_id="001",agent_name="node-a"} 1'
expect_line "${metrics}" 'wazuh_alerts_recent_window_seconds 3600'
[[ $(probe "${exporter}" /metrics | tail -c 1 | od -An -c | tr -d ' ') == '\n' ]] || fail "/metrics does not end in a newline"
pass "/metrics: complete exposition, both sources collected over verified TLS"

[[ $(probe "${exporter}" /other | head -n 1) == 404 ]] || fail "/other is not 404"
pass "other paths: 404"

cmdline=$(docker exec "${exporter}" cat /proc/1/cmdline | tr '\0' ' ')
[[ ${cmdline} == 'python3 -u -B /app/wazuh_exporter.py ' ]] || fail "PID 1 is: ${cmdline}"
status=$(docker exec "${exporter}" cat /proc/1/status)
grep -qP '^Uid:\t65534\t65534\t65534\t65534$' <<< "${status}" || fail "PID 1 UID: $(grep ^Uid: <<< "${status}")"
grep -qP '^CapEff:\t0+$' <<< "${status}" || fail "PID 1 has capabilities: $(grep ^CapEff: <<< "${status}")"
docker exec "${exporter}" touch /app/probe 2>/dev/null && fail "the root filesystem is writable"
docker exec "${exporter}" sh -c 'test -n "${GIT_COMMIT}" && test "${PYTHONDONTWRITEBYTECODE}" = 1' \
    || fail "GIT_COMMIT or PYTHONDONTWRITEBYTECODE is not set"
pass "PID 1 is Python as UID 65534, no capabilities, read-only root ($(docker exec "${exporter}" printenv GIT_COMMIT))"

echo "memory: exporter peak RSS $(grep ^VmHWM: <<< "$(docker exec "${exporter}" cat /proc/1/status)" | tr -s '\t ' ' ')"

logs=$(docker logs "${exporter}" 2>&1)
for secret in "${api_password}" "${indexer_password}"; do
    grep -qF "${secret}" <<< "${logs}" && fail "a password reached the logs"
done
pass "no password in the logs"

start_ns=$(date +%s%N)
docker stop -t 10 "${exporter}" >/dev/null
elapsed=$(( ($(date +%s%N) - start_ns) / 1000000 ))
code=$(docker inspect -f '{{.State.ExitCode}} {{.State.OOMKilled}}' "${exporter}")
[[ ${code} == '0 false' ]] || fail "exit code and OOM kill after SIGTERM: ${code}"
(( elapsed < 5000 )) || fail "SIGTERM took ${elapsed} ms"
pass "SIGTERM: exit 0 after ${elapsed} ms"

set +e
output=$(docker run --rm --network none "${hardening[@]}" -e "INDEXER_PASSWORD=${indexer_password}" "${ca[@]}" \
    "${image}" 2>&1)
code=$?
set -e
(( code == 2 )) || fail "missing API_PASSWORD: exit ${code}, expected 2"
grep -q 'configuration error: API_PASSWORD: is required' <<< "${output}" || fail "missing API_PASSWORD: ${output}"
grep -qF "${indexer_password}" <<< "${output}" && fail "the configuration error printed a password"
set +e
output=$(docker run --rm --network none "${hardening[@]}" "${credentials[@]}" "${image}" 2>&1)
code=$?
set -e
(( code == 2 )) || fail "missing CA: exit ${code}, expected 2"
grep -q 'configuration error: INDEXER_CA: ' <<< "${output}" || fail "missing CA: ${output}"
pass "invalid configuration: exit 2 naming the input, no password printed"

echo "All wazuh-exporter smoke tests passed"
