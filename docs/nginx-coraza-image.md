# NGINX Gateway Fabric data plane image with Coraza WAF: build spec

> **Status:** implemented as [nginx-modsecurity/](../nginx-modsecurity/README.md), with ModSecurity v3 in
> place of Coraza: libcoraza is a Go `c-shared` library, which cannot be `dlopen()`ed on the musl-based NGF
> image ([golang/go#54805](https://github.com/golang/go/issues/54805)). Read `coraza` as `modsecurity` in
> the directives below. Renovate keeps the base image, ModSecurity, the connector, CRS and the Nextcloud
> plugin current, and the image is published to Docker Hub rather than an internal registry. The README
> describes the other differences (body-limit patch, Nextcloud plugin, tag scheme, no automated Trivy scan).

Hand-off spec for building a drop-in replacement of NGINX Gateway Fabric's (NGF) data plane image
(`ghcr.io/nginx/nginx-gateway-fabric/nginx`) that adds the [Coraza](https://coraza.io) WAF NGINX module and
the [OWASP Core Rule Set](https://coreruleset.org) (CRS). The build itself belongs in a separate image repo
(this repo only consumes published images); this document is everything that repo needs. Facts were checked on
2026-12-13 against NGF 2.8.1 as deployed on devcloud.

The image adds a capability only. Whether the WAF is on, in which mode, and for which routes is decided by this
repo through NGF `SnippetsPolicy`/`SnippetsFilter` resources (see [Consumption](#consumption-in-k8s-infra-not-part-of-the-build)).
With no `coraza on` anywhere, the gateway must behave exactly like the stock image.

## Pinned inputs

| Input | Version | Source |
|---|---|---|
| Base image | `ghcr.io/nginx/nginx-gateway-fabric/nginx:2.8.1@sha256:20682e5ea9263d914ffd032bea14bf83a5c284f23f079647b269205297bbc3e6` | NGF release; tag must equal the NGF chart version in [apps/nginx-gateway/kustomization.yaml](../apps/nginx-gateway/kustomization.yaml) |
| NGINX source | 1.31.7 (`nginx -V` of the base image) | `https://nginx.org/download/nginx-1.31.7.tar.gz` (+ `.asc`) |
| Base OS / libc | Alpine 3.24.3, musl, x86_64 | base image `/etc/os-release` |
| coraza-nginx connector | v0.23.0 | `https://github.com/corazawaf/coraza-nginx` (labelled "Experimental" upstream) |
| libcoraza | v1.8.1 (connector floor: 1.8.0) | `https://github.com/corazawaf/libcoraza`; embeds Coraza v3.8.1, needs Go >= 1.26 |
| Coraza base config | `coraza.conf-recommended` at Coraza v3.8.1 | `https://github.com/corazawaf/coraza/blob/v3.8.1/coraza.conf-recommended` |
| OWASP CRS | v4.31.0 | `https://github.com/coreruleset/coreruleset/releases` |
| Go toolchain | 1.26.x on Alpine 3.24 (`golang:1.26-alpine3.24`, or Alpine's `go` 1.26.12) | |

Verify every downloaded tarball against a recorded sha256 (and the NGINX PGP signature). Pin all build stages by
digest. Only amd64 is needed (all devcloud nodes are amd64).

## What the base image looks like (do not break)

- NGINX 1.31.7 from nginx.org's Alpine packages, built `--with-compat`, modules in `/usr/lib/nginx/modules`
  (already has `ngx_http_js_module.so`, `ngx_otel_module.so`, ...). Full configure arguments: `nginx -V`.
- Entrypoint `/agent/entrypoint.sh` (starts NGINX Agent, which receives config from the NGF control plane and
  runs/reloads NGINX). Keep `ENTRYPOINT`, `CMD` (`null`) and `USER 101:1001` identical to the base.
- `/etc/nginx/nginx.conf` is baked into the image (not mounted). It starts with
  `load_module modules/ngx_http_js_module.so;` then `include /etc/nginx/main-includes/*.conf;`.
- Runtime pod (see `kubectl -n gateway get deploy gateway-nginx -o yaml`): UID 101 / GID 1001,
  `readOnlyRootFilesystem: true`, all capabilities dropped, `allowPrivilegeEscalation: false`, seccomp
  `RuntimeDefault`. The only writable paths are emptyDirs mounted over: `/etc/nginx/conf.d`,
  `/etc/nginx/stream-conf.d`, `/etc/nginx/main-includes`, `/etc/nginx/events-includes`, `/etc/nginx/secrets`,
  `/etc/nginx/includes`, `/var/run/nginx`, `/var/cache/nginx`, `/etc/nginx-agent`, `/var/log/nginx-agent`,
  `/var/lib/nginx-agent`. There is no writable `/tmp`.
  **Anything the image adds must live outside those mount points**, or the mount hides it.
- NGF writes `error_log stderr info;` and `worker_processes auto;` (4 workers on w1amer, 4 CPU / 16 GiB).
  The access log (`combined` format) goes to stdout and is collected by Wazuh
  ([apps/wazuh/README.md](../apps/wazuh/README.md)); do not change it.

## Build

Multi-stage; all compile stages must be Alpine 3.24 (musl) so the outputs load into the musl NGINX.

1. **libcoraza** (`golang:1.26-alpine3.24` + `autoconf automake libtool make gcc musl-dev`):
   `./build.sh && ./configure && make`, collect `libcoraza.so*` and `coraza/coraza.h`. The connector `dlopen()`s
   `libcoraza.so` by name at runtime, so it must be found by the musl loader (`/usr/local/lib` is on musl's
   default path; check that `ldd` resolves it).
2. **Module** (`alpine:3.24` + `build-base pcre2-dev openssl-dev zlib-dev linux-headers`, libcoraza headers from
   step 1 under `/usr/local/include/coraza`): unpack nginx-1.31.7 and coraza-nginx v0.23.0, then
   ```sh
   ./configure --with-compat --add-dynamic-module=/src/coraza-nginx \
       --with-cc-opt='-Os -fstack-clash-protection -Wformat -Werror=format-security -fno-plt -g -Wno-unused-function' \
       <remaining arguments from the base image's `nginx -V`>
   make modules   # -> objs/ngx_http_coraza_module.so
   ```
   `-Wno-unused-function` is required (libcoraza's header carries unused cgo shims and NGINX builds with
   `-Werror`). With `--with-compat` the module only has to match the NGINX version, so if `configure` rejects
   an argument copied from `nginx -V`, drop it and note it in the build README. Do not use the connector repo's
   own `Dockerfile` as-is: it is Debian/glibc and pins an old libcoraza.
3. **Rules**: CRS v4.31.0 `rules/` (`*.conf` and `*.data`), `crs-setup.conf.example` saved as `crs-setup.conf`,
   and Coraza's `coraza.conf-recommended` saved as `coraza.conf` with the changes below.
4. **Final** `FROM` the pinned base image:
   - `/usr/lib/nginx/modules/ngx_http_coraza_module.so`
   - `/usr/local/lib/libcoraza.so` (+ symlinks the loader needs)
   - `/etc/nginx/coraza/` (root-owned, world-readable): `main.conf`, `coraza.conf`, `crs-setup.conf`, `rules/`
   - In `/etc/nginx/nginx.conf`, insert `load_module modules/ngx_http_coraza_module.so;` directly after the
     `ngx_http_js_module.so` line (fail the build if that anchor line is missing, so an NGF change is noticed).
     It is baked in because `main-includes` is an emptyDir the NGF init container fills.
   - Switch back to `USER 101:1001`; leave `ENTRYPOINT`/`CMD` untouched.
   - Labels: `org.opencontainers.image.source` (the image repo), `.version` (the tag), `.base.name` and
     `.base.digest` (the NGF image), plus the connector/libcoraza/CRS versions.

### `/etc/nginx/coraza/main.conf`

The single file the cluster points `coraza_rules_file` at:

```
Include /etc/nginx/coraza/coraza.conf
Include /etc/nginx/coraza/crs-setup.conf
Include /etc/nginx/coraza/rules/*.conf
```

### Changes to `coraza.conf` (from `coraza.conf-recommended`)

| Directive | Value | Why |
|---|---|---|
| `SecRuleEngine` | `DetectionOnly` (keep) | Safe default; the cluster switches to `On` per Gateway/route with `coraza_rules 'SecRuleEngine On'` |
| `SecRequestBodyLimit` / `SecRequestBodyLimitAction` | keep 13107200 / change to `ProcessPartial` | The gateway allows 1 GiB uploads (`ClientSettingsPolicy`); `Reject` would turn every upload over 12.5 MiB into a 413 |
| `SecResponseBodyAccess` | `Off` | Response inspection delays headers and buffers bodies (MythTV/ZoneMinder streams, SSE, websockets); not needed for request attacks |
| `SecDataDir`, `SecTmpDir` | `/var/cache/nginx` | `/tmp` is read-only in the pod; `/var/cache/nginx` is a writable emptyDir (a subdirectory would not exist after the mount) |
| `SecAuditEngine` | `RelevantOnly` (keep) | |
| `SecAuditLogRelevantStatus` | keep | |
| `SecAuditLog` | `/dev/stderr` | Coraza-nginx v0.23.0 does not register libcoraza's error callback, so rule matches never reach the NGINX error log; the audit log is the only record of them. stderr keeps it off the access-log stream (stdout) that Wazuh already parses |
| `SecAuditLogType` / `SecAuditLogFormat` | `Serial` / `JSON` | One JSON object per line, for Wazuh's JSON decoder |
| `SecAuditLogParts` | `AHZ` | A = client/URI/transaction id, H = matched rules. Leave out B/C/I/E/F: request headers and bodies carry session cookies, `Authorization` headers and passwords, which must not be copied into Wazuh |

CRS: keep `crs-setup.conf` defaults (paranoia level 1, anomaly scoring, inbound threshold 5). Exclusions for
Grafana, Argo CD and the Wazuh dashboard are cluster policy and stay out of the image.

## Known risks to settle first (go/no-go)

1. **Go shared library inside a musl NGINX.** The connector's CI only covers Ubuntu/glibc; Alpine is untested
   upstream. libcoraza is a Go `c-shared` library loaded with `dlopen()` in each worker after fork. Before
   doing anything else, build steps 1-2 and run the image with the test config below. Pass criteria: workers
   start, requests are inspected, 20 consecutive `nginx -s reload` leave exactly 4 workers and no hung
   requests. If this fails and cannot be fixed with a newer Go/libcoraza, stop and report. The fallback is
   ModSecurity v3 (libmodsecurity, C++) with the `ModSecurity-nginx` connector built the same way against
   nginx-1.31.7; it reads the same CRS. Do not switch engines without saying so in the report.
2. **Memory.** Every worker holds its own Go runtime and compiled CRS, and an NGF config change reloads NGINX,
   so old and new workers coexist until old connections drain (websockets keep them alive). Measure and report
   per-worker RSS with the WAF off, and on with full CRS, idle and after a reload. Go's `GOMAXPROCS`/`GOMEMLIMIT`
   only reach workers if the main context has `env GOMAXPROCS;` lines; report whether they help.
3. **Reload time.** Report how long a reload takes with CRS loaded. NGF reloads on every route or certificate
   change.

## Acceptance tests (run on the build host, no cluster needed)

Run the image the way the pod does: `--read-only --user 101:1001 --cap-drop ALL --security-opt no-new-privileges`,
with tmpfs mounts for the emptyDir paths listed above, `--entrypoint nginx` and a test `nginx.conf` mounted
over `/etc/nginx/nginx.conf` that keeps the image's `load_module` lines. Proxy to a backend like the gateway
does: a `return` answers in the rewrite phase, before Coraza reads the request body.

```nginx
server {
    listen 8081;
    location / { return 200 "ok\n"; }
}
server {
    listen 8080;
    client_max_body_size 1024m;
    coraza on;
    coraza_rules_file /etc/nginx/coraza/main.conf;
    location / { proxy_pass http://127.0.0.1:8081; }
    location /block {
        coraza_rules 'SecRuleEngine On';
        proxy_pass http://127.0.0.1:8081;
    }
    location /off {
        coraza off;
        proxy_pass http://127.0.0.1:8081;
    }
}
```

| # | Test | Expected |
|---|---|---|
| 1 | `nginx -V` | Same version and configure arguments as the base image |
| 2 | Stock `nginx.conf` of the image + `nginx -t` | OK (module loads with the WAF unused) |
| 3 | `GET /` | 200, no audit line |
| 4 | `GET /?id=1%20union%20select%201` | 200 (DetectionOnly), one JSON audit line on stderr with CRS 942xxx rule ids, client IP and URI, and no request headers or body |
| 5 | `GET /block?id=1%20union%20select%201` | 403, audit line |
| 6 | `POST /block` with JSON body `{"q":"1' OR '1'='1"}` | 403 (body inspection works) |
| 7 | `GET /block?file=../../../../etc/passwd`, `GET /block?q=<script>alert(1)</script>` (URL-encoded) | 403 each |
| 8 | `POST /block` with a 100 MiB body | Not 413 (ProcessPartial) |
| 9 | `GET /off?id=1%20union%20select%201` | 200, no audit line |
| 10 | 20 x `nginx -s reload` under light load | No failed requests, 4 workers afterwards, no zombie workers |
| 11 | `docker inspect` | `Entrypoint`, `Cmd`, `User` equal to the base image |
| 12 | Trivy (or similar) scan | No new critical CVEs compared to the base image |

Optional: run CRS's go-ftw regression suite against `/block` and report the pass rate.

## Deliverables

- Image repo: Dockerfile, a versions file (all pins + sha256), a build script, a test script for the table
  above, and a README with the upgrade procedure.
- Image pushed to the internal registry as `<REGISTRY_HOST>/nginx-gateway-fabric/nginx-coraza:<tag>`
  (devcloud registry host and pull credentials: [apps/docker-registry/README.md](../apps/docker-registry/README.md)).
  Tag: `<NGF version>-coraza<connector>-crs<CRS>`, e.g. `2.8.1-coraza0.23.0-crs4.31.0`; never `latest`.
- Report: pushed digest, test results, one sample audit JSON line (exact text, client IP anonymised), memory
  and reload measurements, and anything that deviated from this spec.

## Upgrades

The module is tied to the exact NGINX version, so the image must be rebuilt for every NGF release before the
chart is bumped here: read the new base image's `nginx -V` and Alpine version, rebuild, run the tests, push,
then bump the chart and the image tag together. CRS and libcoraza updates only need a rebuild and the tests.
The image comes from the internal registry, so Renovate will not propose these updates.

## Consumption in k8s-infra (not part of the build)

For orientation only; done in this repo once the image exists:

- Image: set `spec.kubernetes.deployment.container.image` on the GatewayClass `NginxProxy` for one cluster
  (patch in `clusters/<cluster>/apps/nginx-gateway.yaml`) rather than the chart-wide `nginx.image`, so other
  clusters keep the stock image. Pull secret: `nginx.imagePullSecrets` (Secret in namespace `gateway`).
- Enable snippets: Helm value `nginxGateway.snippets.enable: true`.
- `SnippetsPolicy` on the Gateway, context `http.server`: `coraza on;
  coraza_rules_file /etc/nginx/coraza/main.conf;`; per-route `SnippetsFilter` for exclusions or
  `coraza_rules 'SecRuleEngine On'` once tuned.
- Wazuh: a second `localfile` for the gateway pod's `stderr` JSON lines and rules keyed on the CRS rule ids
  ([apps/wazuh/config/agent.conf](../apps/wazuh/config/agent.conf)).
