#!/usr/bin/env bash
# Acceptance tests for the nginx-modsecurity image (docs/nginx-coraza-image.md,
# with ModSecurity in place of Coraza). The image runs the way the NGF pod runs
# it, against test/nginx.conf, and is probed from the host.
set -euo pipefail

image=${1:?usage: test-image.sh IMAGE}
here=$(cd "$(dirname "$0")" && pwd)
base=$(awk '$1 == "FROM" { print $2; exit }' "${here}/Dockerfile")
temp=$(mktemp -d)
containers=()
load_pid=
cleanup() {
    if [[ -n ${load_pid} ]]; then
        kill "${load_pid}" 2>/dev/null || true
    fi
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

# Read-only root, UID 101/GID 1001, no capabilities, and an emptyDir over every
# path the NGF pod mounts one on (they also hide anything the image puts there).
run_flags=(--read-only --user 101:1001 --cap-drop ALL --security-opt no-new-privileges)
for path in /etc/nginx/conf.d /etc/nginx/stream-conf.d /etc/nginx/main-includes \
    /etc/nginx/events-includes /etc/nginx/secrets /etc/nginx/includes /var/run/nginx \
    /var/cache/nginx /etc/nginx-agent /var/log/nginx-agent /var/lib/nginx-agent; do
    run_flags+=(--tmpfs "${path}:uid=101,gid=1001,mode=0755")
done

start() {
    local config=$1 container
    container=$(docker run -d "${run_flags[@]}" -p 127.0.0.1::8080 -p 127.0.0.1::8082 \
        -v "${config}:/etc/nginx/nginx.conf:ro" --entrypoint nginx "${image}" -g 'daemon off;')
    containers+=("${container}")
    echo "${container}"
}

port_of() {
    docker port "$1" "${2:-8080}/tcp" | head -n 1 | sed 's/.*://'
}

# A real host name: CRS flags a numeric Host header (920350) on every request.
# No `Expect: 100-continue` either, which curl adds to large bodies: CRS v4
# counts Expect as a restricted header (920450).
request() {
    curl --noproxy '*' -s -m 60 -o /dev/null -w '%{http_code}' -H 'Host: gateway.test' -H 'Expect:' "$@" || true
}

wait_ready() {
    for _ in {1..100}; do
        [[ $(request "$1/off") == 200 ]] && return
        sleep 0.2
    done
    docker logs "${container}" >&2 || true
    fail "NGINX did not start"
}

stderr_of() {
    docker logs "$1" 2>&1 >/dev/null
}

audit_lines() {
    stderr_of "$1" | grep '^{"transaction"' || true
}

# Prints the audit lines a request produced, after its status code.
probe() {
    local before status
    before=$(audit_lines "${container}" | wc -l)
    status=$(request "$@")
    sleep 0.5
    echo "${status}"
    audit_lines "${container}" | tail -n +"$((before + 1))"
}

expect() {
    local name=$1 want_status=$2 want_audit=$3 output status lines
    shift 3
    output=$(probe "$@")
    status=$(head -n 1 <<< "${output}")
    lines=$(tail -n +2 <<< "${output}" | grep -c . || true)
    [[ ${status} == "${want_status}" ]] || fail "${name}: status ${status}, expected ${want_status}"
    case ${want_audit} in
        none) (( lines == 0 )) || fail "${name}: ${lines} audit line(s), expected none" ;;
        some) (( lines >= 1 )) || fail "${name}: no audit line" ;;
    esac
    pass "${name}: ${status}, ${lines} audit line(s)"
    last_audit=$(tail -n +2 <<< "${output}")
}

workers() {
    docker exec "$1" ps -o pid,stat,args | awk '/nginx: worker process/ { print $1 }'
}

# The highest peak RSS (VmHWM) of any worker since it started, in KiB.
peak() {
    local pid
    for pid in $(workers "$1"); do
        docker exec "$1" awk '/^VmHWM:/ { print $2 }' "/proc/${pid}/status"
    done | sort -n | tail -n 1
}

# PSS splits pages shared with the master (where the rules are compiled) fairly.
memory() {
    local label=$1 container=$2 pid
    for pid in $(workers "${container}"); do
        docker exec "${container}" awk -v label="${label}" -v pid="${pid}" '
            /^Rss:/ { rss = $2 } /^Pss:/ { pss = $2 }
            END { printf "memory: %s worker %s RSS %d KiB, PSS %d KiB\n", label, pid, rss, pss }
        ' "/proc/${pid}/smaps_rollup"
    done
}

# The base is compared against below, but a buildx container builder pulls it
# into BuildKit only. Pull it up front: an implicit pull from `docker run` would
# put its progress messages into the captured output.
docker pull -q "${base}" >/dev/null

# 1. Same NGINX build as the base.
[[ "$(docker run --rm --entrypoint nginx "${image}" -V 2>&1)" == "$(docker run --rm --entrypoint nginx "${base}" -V 2>&1)" ]] \
    || fail "nginx -V differs from ${base}"
pass "nginx -V matches the base image"

# 11. Same runtime contract as the base.
inspect='{{json .Config.Entrypoint}} {{json .Config.Cmd}} {{.Config.User}}'
[[ "$(docker image inspect -f "${inspect}" "${image}")" == "$(docker image inspect -f "${inspect}" "${base}")" ]] \
    || fail "Entrypoint, Cmd or User differ from ${base}"
pass "Entrypoint, Cmd and User match the base image"

# 2. The stock nginx.conf loads the module, with the WAF unused.
docker run --rm --entrypoint cat "${image}" /etc/nginx/nginx.conf \
    | grep -A 1 -xF 'load_module modules/ngx_http_js_module.so;' \
    | grep -qxF 'load_module modules/ngx_http_modsecurity_module.so;' \
    || fail "load_module line missing after the js module"
docker run --rm "${run_flags[@]}" --entrypoint nginx "${image}" -t >/dev/null 2>&1 \
    || fail "nginx -t with the stock nginx.conf"
pass "stock nginx.conf loads the module and passes nginx -t"

container=$(start "${here}/test/nginx.conf")
url="http://127.0.0.1:$(port_of "${container}")"
wait_ready "${url}"
memory "WAF on, idle" "${container}"

# 3-9.
sentinels=(-H 'Cookie: session=SENTINEL-COOKIE' -H 'Authorization: Bearer SENTINEL-AUTH')
expect "GET /" 200 none "${url}/"
expect "SQLi, DetectionOnly" 200 some "${sentinels[@]}" "${url}/?id=1%20union%20select%201"
jq -e '.transaction
        | (.client_ip | length > 0)
          and (.request.uri | contains("union"))
          and (.request | has("headers") | not)
          and (.request | has("body") | not)
          and any(.messages[]; .details.ruleId | startswith("942"))' <<< "${last_audit}" >/dev/null \
    || fail "audit line lacks client IP, URI or a 942xxx rule, or carries headers/body: ${last_audit}"
pass "audit line is JSON with client IP, URI and 942xxx rule ids, without headers or body"
expect "SQLi, blocking" 403 some "${url}/block?id=1%20union%20select%201"
expect "SQLi in a JSON body" 403 some -H 'Content-Type: application/json' \
    --data-raw "{\"q\":\"1' OR '1'='1\"}" "${url}/block"
expect "path traversal" 403 some --get --data-urlencode 'file=../../../../etc/passwd' "${url}/block"
expect "XSS" 403 some --get --data-urlencode 'q=<script>alert(1)</script>' "${url}/block"
# Uploads past SecRequestBodyLimit go through, with their first 12.5 MiB
# inspected: the URI, the headers, and the multipart fields and part headers
# before the cut (patches/).
multipart() {
    {
        printf -- '--b\r\n'
        if [[ -n $2 ]]; then
            printf 'Content-Disposition: form-data; name="q"\r\n\r\n%s\r\n--b\r\n' "$2"
        fi
        printf 'Content-Disposition: form-data; name="file"; filename="%s"\r\n' "$1"
        printf 'Content-Type: application/octet-stream\r\n\r\n'
        head -c 104857600 /dev/zero
        printf -- '\r\n--b--\r\n'
    } > "${temp}/upload"
}
form=(-H 'Content-Type: multipart/form-data; boundary=b' --data-binary "@${temp}/upload")
multipart photo.jpg ''
expect "100 MiB multipart upload, blocking" 200 none "${form[@]}" "${url}/block"
expect "SQLi in the URI of a 100 MiB upload" 403 some "${form[@]}" "${url}/block?id=1%20union%20select%201"
expect "SQLi in a header of a 100 MiB upload" 403 some -A "1' or '1'='1' --" "${form[@]}" "${url}/block"
multipart photo.jpg '1 union select 1'
expect "SQLi in a field before the cut" 403 some "${form[@]}" "${url}/block"
multipart shell.php ''
expect "PHP file name in the cut-off part" 403 some "${form[@]}" "${url}/block"
printf -- '--b\r\nContent-Disposition: form-data; name="q"\r\n\r\nhello\r\n' > "${temp}/upload"
expect "small multipart without its final boundary" 400 some "${form[@]}" "${url}/block"
expect "WAF off" 200 none "${url}/off?id=1%20union%20select%201"

# Nextcloud: WebDAV gets through the blocking nextcloud.conf, attacks do not,
# and a large upload costs a worker no more than the inspected 12.5 MiB do.
nextcloud="http://127.0.0.1:$(port_of "${container}" 8082)"
head -c 314572800 /dev/zero > "${temp}/upload"
expect "Nextcloud PROPFIND" 200 none -X PROPFIND "${nextcloud}/remote.php/dav/files/user/"
expect "Nextcloud 300 MiB WebDAV PUT" 200 none -H 'Content-Type: application/octet-stream' \
    -T "${temp}/upload" "${nextcloud}/remote.php/dav/files/user/big.bin"
expect "Nextcloud SQLi" 403 some "${nextcloud}/index.php?id=1%20union%20select%201"
rm -f "${temp}/upload"
hwm=$(peak "${container}")
echo "memory: highest worker peak RSS after the uploads ${hwm} KiB"
(( hwm < 262144 )) || fail "a worker peaked at ${hwm} KiB: the upload was read into memory in full"

stdout=$(docker logs "${container}" 2>/dev/null)
grep -q '^{"transaction"' <<< "${stdout}" && fail "audit lines reach stdout (the access log stream)"
grep -q SENTINEL <<< "$(docker logs "${container}" 2>&1)" && fail "a request header value reached the logs"
pass "audit lines go to stderr only, and no header values were logged"

# 10. Reloads under light load: no failed requests, four workers afterwards.
for _ in {1..40}; do
    request "${url}/" >> "${temp}/load"
    echo >> "${temp}/load"
    sleep 0.05
done &
load_pid=$!
old=$(workers "${container}" | sort)
start_ns=$(date +%s%N)
docker exec "${container}" nginx -s reload
for _ in {1..200}; do
    new=$(comm -13 <(echo "${old}") <(workers "${container}" | sort) | grep -c . || true)
    (( new >= 4 )) && break
    sleep 0.05
done
echo "reload: new workers up after $(( ($(date +%s%N) - start_ns) / 1000000 )) ms"
for _ in {1..19}; do
    docker exec "${container}" nginx -s reload
    sleep 0.2
done
wait "${load_pid}"
load_pid=
for _ in {1..100}; do
    count=$(workers "${container}" | grep -c . || true)
    (( count == 4 )) && break
    sleep 0.2
done
(( count == 4 )) || fail "${count} workers after 20 reloads, expected 4"
# Old workers are zombies until the master, which first frees the old cycle's
# compiled rules, reaps them; only zombies that stay are a failure.
for _ in {1..50}; do
    zombies=$(docker exec "${container}" ps -o stat | grep -c '^Z' || true)
    (( zombies == 0 )) && break
    sleep 0.2
done
(( zombies == 0 )) || fail "${zombies} zombie processes 10 s after the last reload"
failed=$(grep -cvx 200 "${temp}/load" || true)
(( failed == 0 )) || fail "${failed} of 40 requests failed during reloads"
stderr_of "${container}" | grep -E '\[(alert|emerg)\]|exited on signal' && fail "worker crashes in the error log"
pass "20 reloads under load: 4 workers, no zombies, no failed requests"
memory "WAF on, after reloads" "${container}"

# 13. ModSecurity disabled: the module stays loaded, but no server enables it,
# as in a gateway without the snippets. NGINX then behaves like the base image.
sed '/^ *modsecurity/d' "${here}/test/nginx.conf" > "${temp}/waf-off.conf"
off=$(start "${temp}/waf-off.conf")
container=${off}
url="http://127.0.0.1:$(port_of "${off}")"
wait_ready "${url}"
memory "WAF off, idle" "${off}"
expect "disabled: SQLi" 200 none "${url}/block?id=1%20union%20select%201"
head -c 314572800 /dev/zero > "${temp}/upload"
expect "disabled: 300 MiB PUT" 200 none -T "${temp}/upload" "${url}/block/big.bin"
rm -f "${temp}/upload"
stderr_of "${off}" | grep -q 'ModSecurity: ' && fail "ModSecurity logged something while disabled"
hwm=$(peak "${off}")
(( hwm < 102400 )) || fail "a worker peaked at ${hwm} KiB with ModSecurity disabled"
pass "disabled: requests pass untouched, nothing logged, worker peak RSS ${hwm} KiB"

echo "All nginx-modsecurity acceptance tests passed"
