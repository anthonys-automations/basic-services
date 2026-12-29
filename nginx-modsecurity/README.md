# nginx-modsecurity

The NGINX Gateway Fabric (NGF) data plane image
(`ghcr.io/nginx/nginx-gateway-fabric/nginx`) with the
[ModSecurity v3](https://github.com/owasp-modsecurity/ModSecurity) WAF
module, the [OWASP Core Rule Set](https://coreruleset.org) (CRS), and the CRS
[Nextcloud rule exclusions plugin](https://github.com/coreruleset/nextcloud-rule-exclusions-plugin).
It is a drop-in replacement for the stock image of the same version: same
NGINX build (`nginx -V`), entrypoint, user and file layout. The module is
loaded, but does nothing until a configuration sets `modsecurity on`.

It implements [docs/nginx-coraza-image.md](../docs/nginx-coraza-image.md) with
ModSecurity in place of Coraza. Coraza's NGINX module needs libcoraza, a Go
`c-shared` library, and those cannot be loaded with `dlopen()` on musl, so not
on the Alpine-based NGF image
([golang/go#54805](https://github.com/golang/go/issues/54805)).

## Using it

Set the image on the GatewayClass `NginxProxy`
(`spec.kubernetes.deployment.container.image`) and enable NGF snippets. Then
choose one rules file:

| File | Rules |
|---|---|
| `/etc/nginx/modsecurity/main.conf` | ModSecurity settings + CRS |
| `/etc/nginx/modsecurity/nextcloud.conf` | ModSecurity settings + CRS + Nextcloud exclusions (WebDAV methods, content types, known false positives) |

For a gateway in front of Nextcloud, a `SnippetsPolicy` (context
`http.server`) loads the rules in detection-only mode for the whole gateway:

```nginx
modsecurity on;
modsecurity_rules_file /etc/nginx/modsecurity/nextcloud.conf;
```

A `SnippetsFilter` (context `http.server.location`) on the route then switches
blocking on once the audit log is clean:

```nginx
modsecurity_rules 'SecRuleEngine On';
```

Two ModSecurity merge rules matter here:

- Every server loads exactly one rules file. A location that adds a second one
  under a server that already has one fails `nginx -t` with "Rule id: 200000
  is duplicated".
- Within one context, the last value of a setting wins. Overrides such as
  `SecRuleEngine On` therefore go *after* `modsecurity_rules_file` when both
  sit in the same snippet. A location overrides its server either way.
  (libmodsecurity before v3.0.19 let the first value win; see
  [GHSA-rhq8-q449-6r57](https://github.com/owasp-modsecurity/ModSecurity/security/advisories/GHSA-rhq8-q449-6r57).)

The image defaults to `SecRuleEngine DetectionOnly`. The other changes from
`modsecurity.conf-recommended` are:

- `SecRequestBodyLimitAction ProcessPartial`
- `SecResponseBodyAccess Off`
- scratch directories in the `/var/cache/nginx` emptyDir
- a JSON audit log on stderr

[Dockerfile](Dockerfile) lists every value.

### Disabling ModSecurity

- **Whole gateway:** remove the snippet that sets `modsecurity on` (or the
  `SnippetsPolicy`). The module stays loaded but compiles no rules and sees no
  requests. NGINX behaves like the stock image: requests are untouched,
  nothing is logged, and an idle worker uses about 3.6 MB RSS (test 13 in
  [test-image.sh](test-image.sh)).
- **Single route or location:** `modsecurity off;`.
- **Stop blocking but keep logging:** remove the `SecRuleEngine On` filter.
  Everything returns to DetectionOnly.
- **Without the module at all:** point `NginxProxy` back to
  `ghcr.io/nginx/nginx-gateway-fabric/nginx` with the same tag. This image's
  tags start with the NGF version it is built on.

## Large uploads

The gateway accepts uploads up to 1 GiB. ModSecurity inspects the URI and
headers of every request, and the first 12.5 MiB (`SecRequestBodyLimit`) of
its body. Bodies over the limit are cut there and let through
(`ProcessPartial`) instead of being refused with 413. Two small patches to
libmodsecurity ([patches/](patches)) make this work for large uploads:

- **Bounded memory.** NGINX buffers large bodies to a temporary file, and
  libmodsecurity used to read that whole file into memory before applying the
  limit: about 1 GiB per concurrent 1 GiB upload, even in DetectionOnly. It
  now reads at most the limit plus one byte. A worker peaks at about 145 MB
  for a 100 MiB or a 400 MiB upload, against 164 MB for a 100 MiB upload
  before. RSS returns to idle afterwards.
- **Cut multipart bodies.** A multipart body cut at the limit has no final
  boundary. libmodsecurity treated that as a parse error: it dropped every
  form field from inspection, and in blocking mode rule 200002 answered 400.
  When the cut is the reason, the parts received so far are now inspected.
  That includes the name and file name of the part that was cut, so an
  upload named `shell.php` is still blocked. A multipart body that is
  malformed without being cut still gets 400. Form fields stay capped at
  128 KiB in total (`SecRequestBodyNoFilesLimit`), so a padded text field
  cannot hide an attack.

Nextcloud's WebDAV `PUT` uploads (including the desktop and mobile clients'
chunks) are not multipart. Their first 12.5 MiB is inspected as a raw body.

With `modsecurity on`, NGINX reads the whole request body before passing it
upstream, into `/var/cache/nginx/client_temp`. The emptyDir needs room for the
concurrent uploads; a memory-backed emptyDir counts them against the pod's
memory.

Everything after the first 12.5 MiB of a body is not inspected. The CRS
Nextcloud plugin's advice to raise the body limits to 10 GiB is for
`SecRequestBodyLimitAction Reject`, and is neither needed nor advisable here.

## Logging

- **Audit log.** Each request a rule flags writes one JSON line to stderr,
  with parts A, H and Z: client, request line, status and the matched rules.
  It carries no request headers or bodies, but the rule messages quote the
  matched value (for example `Matched Data: ... found within ARGS:id: 1 union
  select 1`).
- **Error log.** The connector also logs each match there at `info` level,
  the level NGF uses, with the matched value. Blocks are logged at `error`.

## Known CRS behaviour

- **`Expect` header (rule 920450).** CRS v4 treats `Expect` as a restricted
  header. Clients that send `Expect: 100-continue` with large bodies are
  blocked in blocking mode; curl does this above 1 MiB, and so does .NET's
  HttpClient.
- **Nextcloud iOS uploads.** The iOS app sends uploads with a wrong content
  type. The plugin's workaround for this is off, since it allows a bypass
  (see `nextcloud-rule-exclusions-config.conf`).
- **Numeric `Host` header (rule 920350).** A literal IP address in `Host` is
  flagged, so health checks should use a host name.

## Versions and updates

The Dockerfile pins everything:

- the NGF base image, by tag and digest;
- libmodsecurity, ModSecurity-nginx, CRS and the Nextcloud plugin, each by a
  git tag together with the commit it must resolve to.

Renovate (the `dockerfile` manager, plus the custom regex manager in
[renovate.json](../renovate.json)) moves each tag and commit together, in the
single grouped PR of its twice-weekly run.

Each Renovate branch is dispatched to `validate-build.yml`, which:

1. builds the image, including the in-build verify stage;
2. runs [test-image.sh](test-image.sh) against it.

Renovate merges once that passes. A new NGINX version in the base image is
picked up on its own: the module is compiled from the matching NGINX source,
and the configure arguments come from the base's `nginx -V`. A libmodsecurity
release that the patches no longer apply to fails the build; refresh the
patch from that release's sources. [test-renovate.mjs](test-renovate.mjs)
checks the extraction and replacement in the Renovate workflow.

Merges by Renovate do not trigger CI, so
[build-nginx-modsecurity.yml](../.github/workflows/build-nginx-modsecurity.yml)
releases in two ways:

- **Daily:** whenever `nginx-modsecurity/` differs from the commit the
  published `latest` was built from.
- **Weekly:** an unconditional rebuild for Alpine package fixes.

Images are published to `anthonysautomations/nginx-modsecurity` for amd64
and arm64. Tags follow the NGF version: `2.8.1`, then `2.8.1.1`, `2.8.1.2`,
and so on for rebuilds on the same base. The image labels and
`/etc/nginx/modsecurity/VERSIONS` record the component versions. For
downstream Renovate:

```
# renovate: datasource=docker depName=anthonysautomations/nginx-modsecurity versioning=regex:^(?<major>\d+)\.(?<minor>\d+)\.(?<patch>\d+)(?:\.(?<build>\d+))?$
```

## Tests

- **Every build** (the Dockerfile's `verify` stage):
  - the rules load;
  - SQLi is blocked in the query string and in a JSON body;
  - a 14 MiB multipart upload is cut and inspected;
  - Nextcloud WebDAV requests pass `nextcloud.conf` while attacks are blocked.
- **`bash nginx-modsecurity/test-image.sh IMAGE`**, run in `validate-build.yml`,
  runs the spec's acceptance tests. The image runs as in the NGF pod:
  read-only root filesystem, UID 101, no capabilities, and emptyDirs as tmpfs.
  The tests cover:
  - the same build and runtime contract as the base;
  - the audit log's content and destination;
  - blocking;
  - the large-upload cases above, with a memory bound;
  - Nextcloud;
  - 20 reloads under load;
  - ModSecurity disabled.

  It does not run the Trivy scan the spec asks for (its test 12).

Measured on amd64 with NGF 2.8.1, per worker of 4:

| State | RSS | PSS |
|---|---|---|
| CRS loaded | about 38 MB | about 8 MB |
| Both rules files loaded (the test config) | about 74 MB | about 15 MB |
| ModSecurity disabled | about 3.6 MB | |

The rules are compiled in the master and shared, which is why PSS is so much
lower. New workers are up about 1 s after a reload.
