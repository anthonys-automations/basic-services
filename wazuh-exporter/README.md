# wazuh-exporter

A Prometheus exporter for a Wazuh 4.x single-node deployment. It runs as the
`manager-metrics` sidecar of the Wazuh manager pod and exports:

- the manager API: manager and daemon state, analysisd, remoted and wazuh-db
  statistics, the agent inventory, and per-agent details;
- the Wazuh indexer: rolling-window alert aggregates and open vulnerabilities.

It is a single Python file, [wazuh_exporter.py](wazuh_exporter.py), using only
the standard library. It was imported from the k8s-infra script
`apps/wazuh/config/wazuh-exporter.py` (commit 083094a). This repository now
owns the program. The spec is [docs/wazuh-exporter.md](../docs/wazuh-exporter.md).

## How it works

One background thread collects every `COLLECT_INTERVAL` seconds. Cycles never
overlap. After an overrun, the next cycle waits at least one second. Each
cycle builds a complete snapshot and then replaces the published one in a
single step. `/metrics` only serves that snapshot. Scrapes never reach Wazuh,
so two Prometheus replicas cost the same upstream work as one. This matters
because the Wazuh API rate-limits requests per minute.

| Endpoint | Response |
| --- | --- |
| `GET /metrics` (query string allowed) | 200, `text/plain; version=0.0.4; charset=utf-8`, the last complete snapshot. Before the first one: `# no collection yet` |
| `GET /healthz` | 200, `ok`. Never probes the upstreams, so a slow Wazuh start does not fail liveness |
| anything else | 404 |

The process listens on TCP 9500 on all interfaces (dual-stack when IPv6 is
available). It runs as `65534:65534` with Python as PID 1. SIGTERM stops it
promptly with exit 0. If the collector thread dies, the exporter logs the
error and exits 1, so Kubernetes restarts it instead of serving stale data.

## Inputs

| Variable | Default | Meaning |
| --- | --- | --- |
| `WAZUH_API_URL` | `https://127.0.0.1:55000` | Manager API. Must be a loopback address: its self-signed certificate is not verified |
| `API_USERNAME` | `wazuh-wui` | Manager API user |
| `API_PASSWORD` | required | Manager API password |
| `INDEXER_URL` | `https://localhost:9200` | Indexer (OpenSearch), `https://` only, certificate always verified |
| `INDEXER_USERNAME` | `admin` | Indexer user |
| `INDEXER_PASSWORD` | required | Indexer password |
| `INDEXER_CA` | `/certs/root-ca.pem` | CA bundle the indexer certificate must chain to |
| `LISTEN_PORT` | `9500` | Integer 1 through 65535 |
| `COLLECT_INTERVAL` | `60` | Seconds between cycle starts, positive |
| `REQUEST_TIMEOUT` | `20` | Seconds per upstream request, positive |
| `AGENT_DETAILS` | `true` | `false` skips the four per-agent sections (`true/false`, `1/0`, `yes/no`, `on/off`) |
| `AGENT_WORKERS` | `4` | Maximum concurrent per-agent requests |
| `ALERT_WINDOW` | `1h` | Alert look-back window: a positive integer followed by `s`, `m`, `h` or `d` |
| `TOP_N` | `20` | Size of the ranked alert aggregations (agents, rules, tactics, groups) |

The passwords come from Kubernetes Secret references, never from the image.
They are never logged, and neither are API tokens or request and response
bodies. The image needs no writable filesystem, no capabilities and no
Kubernetes API access.

An invalid setting stops startup with exit code 2 and one line naming the
input. Examples are a missing password, an out-of-range number, a
non-loopback manager URL, or a CA file that cannot be read or parsed:

```text
2026-12-14T16:15:18 configuration error: API_PASSWORD: is required
2026-12-14T16:15:18 configuration error: INDEXER_CA: cannot load CA certificates from '/certs/root-ca.pem': No such file or directory
```

Unreachable upstreams are not a configuration error. The exporter starts,
serves `/healthz`, and reports the failed sources (see below).

## Sample output

```text
# HELP wazuh_manager_info Wazuh manager build information.
# TYPE wazuh_manager_info gauge
wazuh_manager_info{version="v4.14.1",type="server"} 1
# HELP wazuh_agent_up Whether the agent is connected (status active).
# TYPE wazuh_agent_up gauge
wazuh_agent_up{agent_id="001",agent_name="node-a"} 1
wazuh_agent_up{agent_id="002",agent_name="win \"lab\"\\pc"} 1
...
# HELP wazuh_exporter_collect_success Whether the last collection from a source succeeded.
# TYPE wazuh_exporter_collect_success gauge
wazuh_exporter_collect_success{source="api"} 1
wazuh_exporter_collect_success{source="indexer"} 1
...
# HELP wazuh_alerts_recent Alerts in the look-back window by rule level.
# TYPE wazuh_alerts_recent gauge
wazuh_alerts_recent{level="3"} 812
...
# HELP wazuh_exporter_last_collect_timestamp_seconds When the cached snapshot was taken.
# TYPE wazuh_exporter_last_collect_timestamp_seconds gauge
wazuh_exporter_last_collect_timestamp_seconds 1765728918.204
```

[tests/fixtures/baseline.prom](tests/fixtures/baseline.prom) is a complete
example, produced from the synthetic fixtures. The `wazuh_alerts_recent*`
series are rolling-window **gauges**, not counters.

## Reading failures

The `api` and `indexer` sources are collected independently. One failing
never stops the other.

| Signal | Meaning |
| --- | --- |
| `wazuh_exporter_collect_success{source}` = 0 | That source failed this cycle. The samples it produced before failing are kept, but nothing is carried over from the last good cycle |
| `wazuh_exporter_collect_errors_total{source}` | Failed cycles per source since the process started |
| `wazuh_exporter_collect_duration_seconds{source}` | Time the source took in the last cycle. A value near `REQUEST_TIMEOUT` points at a hung upstream |
| `time() - wazuh_exporter_last_collect_timestamp_seconds` | Snapshot age. Updated after every cycle, even a partly failed one, so a value well above `COLLECT_INTERVAL` means the collector is stuck |
| `wazuh_exporter_agent_errors{agent_id,agent_name,section}` = 1 | One per-agent section failed. That agent's other sections, and all other agents, are still exported |
| `# no collection yet` | The first cycle has not finished |

Each failure logs one line to stderr with the source, the operation and a
classified cause. Typical lines:

```text
api: POST /security/user/authenticate: rejected (HTTP 401)              wrong API credentials
api: GET /manager/daemons/stats: timeout                                no answer within REQUEST_TIMEOUT
api: POST /security/user/authenticate: connection failed (Connection refused)   manager API not up yet
api: agent 006 agent_sca: GET /sca/006: rejected (HTTP 500)             one agent section failed
indexer: POST /wazuh-alerts-*/_search: TLS certificate verification failed (...)   wrong INDEXER_CA or certificate
indexer: POST /wazuh-alerts-*/_search: malformed response (invalid JSON)
```

An empty successful result is not an error. For example, no alerts in the
window or no vulnerability index yet: the families are simply absent, and
`collect_success` is 1. A 401 from the API triggers one re-authentication and
a single retry. API tokens are refreshed after 10 minutes. Partial manager
responses (HTTP 400 with a body, as for a disabled agent component) are used
as they are, like the original script did.

## Differences from the original script

Every metric name, type, unit, HELP text and label set is unchanged. The tests
compare the output line by line with the original program's output (see
Tests). The deliberate differences:

- **All log summary tags are exported.** Wazuh 4.x returns one object per tag
  from `/manager/logs/summary`. The script only read the first one, so
  `wazuh_manager_log_messages` now has series for every tag, not just one.
- `wazuh_db_query_time_seconds_total` is omitted when wazuh-db reports no
  execution time. The script exported 0 then.
- Agents returned twice while paging, for example when one enrolls mid-walk,
  are exported once. Prometheus would reject a scrape with duplicate series.
- Startup validates the configuration (see Inputs) instead of failing later or
  falling back silently. The manager URL must be loopback.
- Proxy environment variables are ignored and redirects are not followed, so
  credentials only ever go to the configured URLs.
- `/healthz` also answers with a query string. SIGTERM shuts down cleanly. A
  dead collector thread exits the process.
- Log lines carry a timestamp. Secrets and response bodies never reach them.

## Tests

```sh
# Unit and integration tests against local fakes (needs Python 3.10+ and openssl):
python3 -m unittest discover -s wazuh-exporter/tests -v

# Container smoke test (needs docker, python3 and openssl):
docker build -t wazuh-exporter:validate wazuh-exporter
bash wazuh-exporter/test-image.sh wazuh-exporter:validate
```

The unit tests run against TLS fakes of the manager API and the indexer
([tests/fakes.py](tests/fakes.py)), using synthetic certificates and the
synthetic fixtures in [tests/fixtures/](tests/fixtures/). They cover:

- the golden comparison with the original program;
- more than 500 agents;
- disabled details, the worker bound and isolated agent errors;
- scrapes during a blocked cycle;
- source failures and recovery;
- empty indices, top-N and windows;
- configuration errors, a wrong indexer certificate, token refresh and error classification;
- SIGTERM, and exit on collector death.

The Dockerfile's `verify` stage runs the same tests with the image's own Python
on every build and architecture. The published image never contains them.

[test-image.sh](test-image.sh) runs the default entrypoint with a read-only
root, all capabilities dropped and a 128 MiB limit. It uses no network beyond
a loopback shared with the fakes, which run in a second container from the
same image. It checks:

- the entrypoint, the UID and the capabilities;
- `/healthz`, `/metrics` and the 404 for other paths;
- a full collection over verified TLS;
- startup with unreachable upstreams;
- no passwords in the logs;
- SIGTERM;
- configuration errors.

On amd64 the peak RSS is about 31 MiB with the fixtures.

`tests/fixtures/baseline.prom` is the output of the **original** script on
the same fixtures. Regenerate it only when the fixtures change, from a
k8s-infra checkout. Never generate it from `wazuh_exporter.py`, and CI never
regenerates it:

```sh
python3 wazuh-exporter/tests/make_golden.py <k8s-infra>/apps/wazuh/config/wazuh-exporter.py
```

## Releases

- [build-wazuh-exporter.yml](../.github/workflows/build-wazuh-exporter.yml)
  runs the unit tests and the smoke test natively on amd64 and arm64.
- Only then does it publish through the shared `build-image.yml`, again
  passing the verify stage on each architecture.
- It runs on changes under `wazuh-exporter/` merged to `main` (via `ci.yml`),
  on the weekly rebuild and on demand.
- `validate-build.yml` runs the same build and tests without publishing.
  Renovate branches use it for the pinned Python base image.

Images go to `anthonysautomations/wazuh-exporter` with calendar tags
(`<YYYY>.<MM>.<DD>.<N>`, see the [root README](../README.md)). For downstream
Renovate:

```
# renovate: datasource=docker depName=anthonysautomations/wazuh-exporter versioning=regex:^(?<major>\d{4})\.(?<minor>\d{2})\.(?<patch>\d{2})\.(?<build>\d+)$
```

## Hand-off: k8s-infra cutover

The cutover is a separate change in k8s-infra
([spec](../docs/wazuh-exporter.md#consumer-cutover-separate-k8s-infra-change)):

1. On the `manager-metrics` container, pin
   `anthonysautomations/wazuh-exporter:<release tag>`. Remove its `command`,
   the script mount, and the `wazuh-exporter.py` entry in the `wazuh-config`
   ConfigMap.
2. Keep everything else: the other config files, the `/certs` CA mount, the
   `wazuh-creds` Secret references, the environment, port `metrics-manager`
   (9500), the `/healthz` probes, the security context and the resources
   (32Mi request, 128Mi limit).
3. Don't change the Elasticsearch exporter.
4. Render the app and confirm nothing references the old script. Changing a
   sidecar image restarts the whole StatefulSet pod, so plan for that.
5. After the upstreams start, wait two collection intervals, then check:
   - both `wazuh_exporter_collect_success` gauges are 1;
   - the snapshot age is below `COLLECT_INTERVAL`;
   - the scrape targets are up and the Wazuh dashboard is populated;
   - container memory is within the limits.
6. Expect new `wazuh_manager_log_messages` series for the other log tags (see
   Differences).
7. To roll back, revert the whole GitOps change together, including the script
   and its ConfigMap entry.
