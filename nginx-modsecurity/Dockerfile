# syntax=docker/dockerfile:1.29

# Source pins. Renovate moves each *_VERSION tag together with the commit it
# points at (*_COMMIT); the build refuses a tag that resolves to another commit.
# renovate: datasource=github-tags depName=owasp-modsecurity/ModSecurity
ARG MODSECURITY_VERSION=v3.0.18
ARG MODSECURITY_COMMIT=98f35453fc7e555bf7e2a1ed663e4b908bbada55
# renovate: datasource=github-tags depName=owasp-modsecurity/ModSecurity-nginx
ARG MODSECURITY_NGINX_VERSION=v1.0.5
ARG MODSECURITY_NGINX_COMMIT=8fc992d721b82261831f986d76187aa57d84ec95
# renovate: datasource=github-tags depName=coreruleset/coreruleset
ARG CRS_VERSION=v4.31.0
ARG CRS_COMMIT=af4996c059bb1bdfc269f685b5c816d33027f242
# renovate: datasource=github-tags depName=coreruleset/nextcloud-rule-exclusions-plugin
ARG NEXTCLOUD_PLUGIN_VERSION=v1.8.1
ARG NEXTCLOUD_PLUGIN_COMMIT=7a61167690fd69af95b64e34d39c8737f4ddca96

# The NGF data plane image. Its tag is also the release version of this image,
# and it must stay the first FROM: the release workflow reads it from there.
FROM ghcr.io/nginx/nginx-gateway-fabric/nginx:2.9.2@sha256:e9b59a26f1aabc542ab363f4142911f0a631f20d53fbf385f78fcee636cdb389 AS base

# Everything is compiled inside the base image itself, so the module and
# libmodsecurity always match its exact NGINX version, configure arguments,
# Alpine release and musl, including after Renovate moves the base.
FROM base AS build
USER root
RUN apk add --no-cache autoconf automake curl g++ gcc git gnupg libtool libxml2-dev linux-headers make \
    musl-dev openssl-dev pcre2-dev pkgconf yajl-dev zlib-dev

ARG MODSECURITY_VERSION MODSECURITY_COMMIT MODSECURITY_NGINX_VERSION MODSECURITY_NGINX_COMMIT CRS_VERSION CRS_COMMIT \
    NEXTCLOUD_PLUGIN_VERSION NEXTCLOUD_PLUGIN_COMMIT
WORKDIR /src
RUN <<'EOF'
set -eu
fetch() {
    git -c advice.detachedHead=false clone --quiet --depth 1 --branch "$2" "https://github.com/$1.git" "$4"
    actual=$(git -C "$4" rev-parse HEAD)
    if [ "${actual}" != "$3" ]; then
        echo "error: $1 $2 is commit ${actual}, expected $3" >&2
        exit 1
    fi
}
fetch owasp-modsecurity/ModSecurity "${MODSECURITY_VERSION}" "${MODSECURITY_COMMIT}" modsecurity
fetch owasp-modsecurity/ModSecurity-nginx "${MODSECURITY_NGINX_VERSION}" "${MODSECURITY_NGINX_COMMIT}" modsecurity-nginx
fetch coreruleset/coreruleset "${CRS_VERSION}" "${CRS_COMMIT}" coreruleset
fetch coreruleset/nextcloud-rule-exclusions-plugin "${NEXTCLOUD_PLUGIN_VERSION}" "${NEXTCLOUD_PLUGIN_COMMIT}" \
    nextcloud-plugin
# Only the vendored sources the library compiles; the pinned commit fixes
# their exact revisions.
git -C modsecurity submodule --quiet update --init --recursive --depth 1 others/libinjection others/mbedtls
EOF

# patches/ keeps large uploads inspectable: only the first SecRequestBodyLimit
# bytes are read into memory, and a multipart body truncated there is still
# parsed instead of failing as "Final boundary missing" (see README.md). A
# Renovate update the patches no longer apply to fails here.
# Optional backends stay off: no Lua, GeoIP, SecRemoteRules (curl), fuzzy
# hashing, or LMDB-backed persistent collections (CRS v4 does not need them).
COPY patches/ /src/patches/
RUN <<'EOF'
set -eu
cd modsecurity
for patch in /src/patches/modsecurity-*.patch; do
    git apply --verbose "${patch}"
done
./build.sh
./configure --prefix=/usr/local --disable-examples --with-libxml --with-pcre2 --with-yajl \
    --without-curl --without-geoip --without-lmdb --without-lua --without-maxmind --without-ssdeep
make -j"$(nproc)"
make install
install -D -s -m 755 "$(readlink -f /usr/local/lib/libmodsecurity.so.3)" /out/libmodsecurity.so.3
EOF

# The NGINX source matches whatever version the base image runs. Only the
# committed release-signer keys are trusted, so the GitHub mirror is as safe a
# source as nginx.org.
COPY nginx-signing-keys.asc /tmp/nginx-signing-keys.asc
RUN <<'EOF'
set -eu
version=$(nginx -v 2>&1 | sed -n 's|^nginx version: nginx/||p')
test -n "${version}"
download() {
    for url in "https://nginx.org/download/$1" \
               "https://github.com/nginx/nginx/releases/download/release-${version}/$1"; do
        curl -fsSL --retry 3 --retry-all-errors -o "$1" "${url}" && return 0
    done
    return 1
}
download "nginx-${version}.tar.gz"
download "nginx-${version}.tar.gz.asc"
gpg --batch --dearmor < /tmp/nginx-signing-keys.asc > /tmp/nginx-signers.gpg
gpgv --keyring /tmp/nginx-signers.gpg "nginx-${version}.tar.gz.asc" "nginx-${version}.tar.gz"
tar -xzf "nginx-${version}.tar.gz"
mv "nginx-${version}" nginx

# Reuse the base image's own configure arguments.
eval "set -- $(nginx -V 2>&1 | sed -n 's/^configure arguments: //p')"
case " $* " in
    *" --with-compat "*) ;;
    *) echo "error: the base NGINX is not built --with-compat" >&2; exit 1 ;;
esac
cd nginx
MODSECURITY_INC=/usr/local/include MODSECURITY_LIB=/usr/local/lib \
    ./configure "$@" --add-dynamic-module=/src/modsecurity-nginx
make -j"$(nproc)" modules
install -D -s -m 755 objs/ngx_http_modsecurity_module.so /out/ngx_http_modsecurity_module.so
EOF

COPY modsecurity/main.conf modsecurity/nextcloud.conf /out/modsecurity/
RUN <<'EOF'
set -eu
dst=/out/modsecurity
mkdir -p "${dst}/rules" "${dst}/plugins"
cp coreruleset/rules/*.conf coreruleset/rules/*.data "${dst}/rules/"
# Only nextcloud.conf includes the plugin; it enables itself when included.
# nextcloud.conf names these two files, so fail if a release adds another.
test "$(ls nextcloud-plugin/plugins | tr '\n' ' ')" \
    = 'nextcloud-rule-exclusions-before.conf nextcloud-rule-exclusions-config.conf '
cp nextcloud-plugin/plugins/*.conf "${dst}/plugins/"
cp coreruleset/crs-setup.conf.example "${dst}/crs-setup.conf"
cp modsecurity/modsecurity.conf-recommended "${dst}/modsecurity.conf"
cp modsecurity/unicode.mapping "${dst}/unicode.mapping"

# Replaces the active or commented-out directive, or appends it if missing.
set_directive() {
    awk -v name="$1" -v value="$2" '
        $0 ~ "^#?" name "([ \t]|$)" { if (seen++) dup = 1; else print name " " value; next }
        { print }
        END { if (dup) { print "error: " name " occurs more than once" > "/dev/stderr"; exit 1 }
              if (!seen) print name " " value }
    ' "${dst}/modsecurity.conf" > "${dst}/modsecurity.conf.new"
    mv "${dst}/modsecurity.conf.new" "${dst}/modsecurity.conf"
}
set_directive SecRuleEngine DetectionOnly
set_directive SecRequestBodyLimit 13107200
set_directive SecRequestBodyLimitAction ProcessPartial
set_directive SecResponseBodyAccess Off
# The pod's only writable scratch space is the /var/cache/nginx emptyDir; /tmp
# is read-only.
set_directive SecTmpDir /var/cache/nginx
set_directive SecDataDir /var/cache/nginx
set_directive SecUnicodeMapFile "/etc/nginx/modsecurity/unicode.mapping 20127"
set_directive SecAuditEngine RelevantOnly
set_directive SecAuditLog /dev/stderr
set_directive SecAuditLogType Serial
set_directive SecAuditLogFormat JSON
# A and H only: headers and bodies carry cookies, credentials and passwords.
set_directive SecAuditLogParts AHZ

find "${dst}" -type d -exec chmod 755 {} +
find "${dst}" -type f -exec chmod 644 {} +

nginx_version=$(nginx -v 2>&1 | sed -n 's|^nginx version: nginx/||p')
cat > "${dst}/VERSIONS" <<VERSIONS
nginx ${nginx_version}
modsecurity-nginx ${MODSECURITY_NGINX_VERSION} ${MODSECURITY_NGINX_COMMIT}
modsecurity ${MODSECURITY_VERSION} ${MODSECURITY_COMMIT}
coreruleset ${CRS_VERSION} ${CRS_COMMIT}
nextcloud-rule-exclusions-plugin ${NEXTCLOUD_PLUGIN_VERSION} ${NEXTCLOUD_PLUGIN_COMMIT}
$(g++ --version | head -n 1)
VERSIONS

# nginx.conf is baked into the base, and main-includes is an emptyDir the NGF
# init container fills, so load_module has to go into this file. Fail if the
# anchor moved, so an NGF layout change is noticed rather than silently missed.
anchor='load_module modules/ngx_http_js_module.so;'
test "$(grep -cxF "${anchor}" /etc/nginx/nginx.conf)" -eq 1
awk -v anchor="${anchor}" '{ print } $0 == anchor { print "load_module modules/ngx_http_modsecurity_module.so;" }' \
    /etc/nginx/nginx.conf > /out/nginx.conf
EOF

FROM base AS image
ARG MODSECURITY_VERSION MODSECURITY_NGINX_VERSION CRS_VERSION NEXTCLOUD_PLUGIN_VERSION
USER root
# libxml2, PCRE2 and libstdc++ already ship with the base; yajl parses JSON
# request bodies and writes the JSON audit log.
RUN apk add --no-cache yajl
COPY --from=build /out/libmodsecurity.so.3 /usr/local/lib/libmodsecurity.so.3
COPY --from=build /out/ngx_http_modsecurity_module.so /usr/lib/nginx/modules/ngx_http_modsecurity_module.so
COPY --from=build /out/modsecurity/ /etc/nginx/modsecurity/
COPY --from=build --chown=101:1001 --chmod=664 /out/nginx.conf /etc/nginx/nginx.conf
USER 101:1001
LABEL org.opencontainers.image.description="NGINX Gateway Fabric data plane with the ModSecurity v3 WAF module and OWASP CRS" \
      io.anthonysautomations.modsecurity.version="${MODSECURITY_VERSION}" \
      io.anthonysautomations.modsecurity-nginx.version="${MODSECURITY_NGINX_VERSION}" \
      io.anthonysautomations.coreruleset.version="${CRS_VERSION}" \
      io.anthonysautomations.nextcloud-rule-exclusions-plugin.version="${NEXTCLOUD_PLUGIN_VERSION}"

# Runs on every build and architecture: the module only parses the rules and
# inspects traffic inside running NGINX workers.
FROM image AS verify
USER root
# conf.d is an emptyDir in the pod, which hides the stock default.conf.
RUN apk add --no-cache curl \
    && rm -f /etc/nginx/conf.d/* \
    && install -d -o 101 -g 1001 /var/run/nginx
USER 101:1001
COPY test/nginx.conf /tmp/verify/nginx.conf
RUN <<'EOF'
set -eu
nginx -t -e stderr
nginx -e stderr -c /tmp/verify/nginx.conf
trap 'nginx -e stderr -c /tmp/verify/nginx.conf -s quit' EXIT
expect() {
    want=$1
    shift
    for _ in $(seq 50); do
        got=$(curl -s -m 5 -o /dev/null -w '%{http_code}' "$@" || true)
        [ "${got}" != 000 ] && break
        sleep 0.2
    done
    if [ "${got}" != "${want}" ]; then
        echo "error: expected ${want}, got ${got} for: $*" >&2
        exit 1
    fi
}
expect 200 'http://127.0.0.1:8080/'
expect 403 'http://127.0.0.1:8080/block?id=1%20union%20select%201'
expect 403 -H 'Content-Type: application/json' --data-raw "{\"q\":\"1' OR '1'='1\"}" 'http://127.0.0.1:8080/block'
# Multipart bodies over SecRequestBodyLimit are cut short (patches/): the
# fields before the cut are still inspected, and a clean upload goes through.
head -c 14680064 /dev/zero > /tmp/big.bin
expect 403 -H 'Expect:' -F 'q=1 union select 1' -F 'file=@/tmp/big.bin' 'http://127.0.0.1:8080/block'
expect 200 -H 'Expect:' -F 'q=hello' -F 'file=@/tmp/big.bin' 'http://127.0.0.1:8080/block'
# nextcloud.conf lets WebDAV through and still blocks attacks.
expect 200 -H 'Host: cloud.test' -X PROPFIND 'http://127.0.0.1:8082/remote.php/dav/files/user/'
expect 200 -H 'Host: cloud.test' -H 'Expect:' -H 'Content-Type: application/octet-stream' -T /tmp/big.bin \
    'http://127.0.0.1:8082/remote.php/dav/files/user/big.bin'
expect 403 -H 'Host: cloud.test' 'http://127.0.0.1:8082/index.php?id=1%20union%20select%201'
touch /tmp/verified
EOF

FROM image
# Makes the verify stage a dependency of the published image without copying
# anything out of it.
RUN --mount=type=bind,from=verify,source=/tmp/verified,target=/run/verified true

ARG GIT_COMMIT=unknown
ENV GIT_COMMIT=${GIT_COMMIT}
