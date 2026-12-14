#!/usr/bin/env python3
"""Prometheus exporter for the Wazuh manager API and the Wazuh alert/vulnerability indices.

Standard library only. One background thread collects every COLLECT_INTERVAL seconds and /metrics
serves the last complete snapshot, so the number of scrapers (two Prometheus replicas) never
multiplies the load on the Wazuh API, which rate-limits requests per minute.
"""
import base64
import http.client
import ipaddress
import json
import math
import os
import re
import signal
import socket
import socketserver
import ssl
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass, field
from datetime import datetime
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

NO_COLLECTION = b"# no collection yet\n"
METRICS_CONTENT_TYPE = "text/plain; version=0.0.4; charset=utf-8"
UNITS = {"s": 1, "m": 60, "h": 3600, "d": 86400}
TOKEN_MAX_AGE = 600  # API tokens expire after 900 s by default.
AGENT_PAGE = 500

# Values that must never reach the log, e.g. {"API_PASSWORD": "..."}.
_SECRETS = {}


def log(msg):
    text = str(msg)
    for secret in list(_SECRETS.values()):
        if secret:
            text = text.replace(secret, "[redacted]")
    text = "".join(c if c.isprintable() else " " for c in text)[:1000]
    print(f"{datetime.now().isoformat(timespec='seconds')} {text}", file=sys.stderr, flush=True)


# --- configuration -----------------------------------------------------------------------------

class ConfigError(Exception):
    def __init__(self, name, problem):
        super().__init__(f"{name}: {problem}")


@dataclass(frozen=True)
class Config:
    api_url: str
    api_username: str
    api_password: str = field(repr=False)
    indexer_url: str
    indexer_username: str
    indexer_password: str = field(repr=False)
    indexer_ca: str
    indexer_tls: ssl.SSLContext = field(repr=False, compare=False)
    listen_port: int
    collect_interval: float
    request_timeout: float
    agent_details: bool
    agent_workers: int
    alert_window: str
    alert_window_seconds: int
    top_n: int


def _text(env, name, default=None):
    value = env.get(name, default)
    if value is None or value == "":
        raise ConfigError(name, "is required" if value is None else "must not be empty")
    return value


def _number(env, name, default, integer, maximum=None):
    raw = env.get(name, default).strip()
    try:
        value = int(raw) if integer else float(raw)
    except ValueError:
        raise ConfigError(name, f"expected {'an integer' if integer else 'a number'}, got {raw!r}") from None
    if not math.isfinite(value) or value <= 0 or (maximum is not None and value > maximum):
        limit = f"1 through {maximum}" if maximum else "positive"
        raise ConfigError(name, f"must be {limit}, got {raw!r}")
    return value


def _boolean(env, name, default):
    raw = env.get(name, default).strip().lower()
    if raw in ("true", "1", "yes", "on"):
        return True
    if raw in ("false", "0", "no", "off"):
        return False
    raise ConfigError(name, f"expected true or false, got {raw!r}")


def _is_loopback(host):
    if host == "localhost":
        return True
    try:
        return ipaddress.ip_address(host).is_loopback
    except ValueError:
        return False


def _url(env, name, default, schemes, loopback):
    raw = _text(env, name, default)
    parts = urllib.parse.urlsplit(raw)
    if parts.username is not None or parts.password is not None:
        raise ConfigError(name, "must not contain credentials")
    if parts.scheme not in schemes or not parts.hostname:
        raise ConfigError(name, f"expected a {' or '.join(s + '://' for s in schemes)} URL, got {raw!r}")
    if parts.query or parts.fragment:
        raise ConfigError(name, f"must not have a query or fragment, got {raw!r}")
    try:
        parts.port
    except ValueError:
        raise ConfigError(name, f"has an invalid port, got {raw!r}") from None
    if loopback and not _is_loopback(parts.hostname):
        raise ConfigError(name, f"must be a loopback address (certificate checks are skipped only for the local "
                                f"manager), got host {parts.hostname!r}")
    return raw.rstrip("/")


def _indexer_tls(path):
    try:
        return ssl.create_default_context(cafile=path)
    except (OSError, ValueError) as e:  # ssl.SSLError is an OSError
        reason = getattr(e, "strerror", None) or getattr(e, "reason", None) or type(e).__name__
        raise ConfigError("INDEXER_CA", f"cannot load CA certificates from {path!r}: {reason}") from None


def load_config(env):
    """Validate the environment; raises ConfigError naming the first bad input."""
    window = _text(env, "ALERT_WINDOW", "1h").strip()
    m = re.fullmatch(r"([0-9]+)([smhd])", window)
    if not m or int(m[1]) == 0:
        raise ConfigError("ALERT_WINDOW", f"expected a positive integer followed by s, m, h or d, got {window!r}")
    ca = _text(env, "INDEXER_CA", "/certs/root-ca.pem")
    return Config(
        api_url=_url(env, "WAZUH_API_URL", "https://127.0.0.1:55000", ("https", "http"), loopback=True),
        api_username=_text(env, "API_USERNAME", "wazuh-wui"),
        api_password=_text(env, "API_PASSWORD"),
        indexer_url=_url(env, "INDEXER_URL", "https://localhost:9200", ("https",), loopback=False),
        indexer_username=_text(env, "INDEXER_USERNAME", "admin"),
        indexer_password=_text(env, "INDEXER_PASSWORD"),
        indexer_ca=ca,
        indexer_tls=_indexer_tls(ca),
        listen_port=_number(env, "LISTEN_PORT", "9500", integer=True, maximum=65535),
        collect_interval=_number(env, "COLLECT_INTERVAL", "60", integer=False),
        request_timeout=_number(env, "REQUEST_TIMEOUT", "20", integer=False),
        agent_details=_boolean(env, "AGENT_DETAILS", "true"),
        agent_workers=_number(env, "AGENT_WORKERS", "4", integer=True),
        alert_window=f"{int(m[1])}{m[2]}",
        alert_window_seconds=int(m[1]) * UNITS[m[2]],
        top_n=_number(env, "TOP_N", "20", integer=True),
    )


# --- upstream HTTP -----------------------------------------------------------------------------

class UpstreamError(Exception):
    """A failed upstream operation, described without request or response bodies."""


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    # A redirect would replay the Authorization header to wherever it points.
    def redirect_request(self, *args, **kwargs):
        return None


def _opener(tls):
    # Both upstreams are local to the pod: never route their credentials through a proxy.
    return urllib.request.build_opener(urllib.request.ProxyHandler({}), urllib.request.HTTPSHandler(context=tls),
                                       _NoRedirect)


def _transport_error(e):
    reason = e.reason if isinstance(e, urllib.error.URLError) else e
    if isinstance(reason, TimeoutError):
        return "timeout"
    if isinstance(reason, ssl.SSLCertVerificationError):
        return f"TLS certificate verification failed ({reason.verify_message})"
    if isinstance(reason, ssl.SSLError):
        return f"TLS error ({reason.reason or type(reason).__name__})"
    if isinstance(reason, OSError):
        return f"connection failed ({reason.strerror or type(reason).__name__})"
    if isinstance(reason, http.client.HTTPException):
        return f"connection failed ({type(reason).__name__})"
    return f"request failed ({type(reason).__name__})"


_current = threading.local()


def _open(opener, req, timeout, operation):
    """-> (HTTP status, body bytes); transport failures raise UpstreamError."""
    _current.operation = operation
    try:
        with opener.open(req, timeout=timeout) as r:
            return r.status, r.read()
    except urllib.error.HTTPError as e:
        try:
            return e.code, e.read()
        except Exception as read_error:
            raise UpstreamError(f"{operation}: {_transport_error(read_error)}") from None
        finally:
            e.close()
    except Exception as e:
        raise UpstreamError(f"{operation}: {_transport_error(e)}") from None


def _json_object(body, operation):
    try:
        data = json.loads(body)
    except ValueError:
        raise UpstreamError(f"{operation}: malformed response (invalid JSON)") from None
    if not isinstance(data, dict):
        raise UpstreamError(f"{operation}: malformed response (expected a JSON object)")
    return data


def describe(e):
    """One sanitized log line for a failed source or section."""
    if isinstance(e, UpstreamError):
        return str(e)
    operation = getattr(_current, "operation", None) or "processing"
    if isinstance(e, (KeyError, IndexError, TypeError, AttributeError, ValueError)):
        return f"{operation}: malformed response ({type(e).__name__})"
    return f"{operation}: internal error ({type(e).__name__}: {e})"


def _basic(username, password):
    return "Basic " + base64.b64encode(f"{username}:{password}".encode()).decode()


class Api:
    def __init__(self, cfg):
        self.url = cfg.api_url
        self.timeout = cfg.request_timeout
        self.basic = _basic(cfg.api_username, cfg.api_password)
        # The API serves the manager image's self-signed certificate; the URL is validated to be loopback.
        tls = ssl.create_default_context()
        tls.check_hostname = False
        tls.verify_mode = ssl.CERT_NONE
        self.opener = _opener(tls)
        self.token = None
        self.token_time = 0.0
        self.lock = threading.Lock()

    def _auth(self):
        op = "POST /security/user/authenticate"
        req = urllib.request.Request(f"{self.url}/security/user/authenticate?raw=true", method="POST",
                                     headers={"Authorization": self.basic})
        status, body = _open(self.opener, req, self.timeout, op)
        if status != 200:
            raise UpstreamError(f"{op}: rejected (HTTP {status})")
        token = body.decode("utf-8", "replace").strip()
        if not token or any(c.isspace() for c in token):
            raise UpstreamError(f"{op}: malformed response (no token)")
        _SECRETS["api token"] = token
        self.token, self.token_time = token, time.monotonic()

    def get(self, path, params=None):
        url = f"{self.url}{path}"
        if params:
            url += "?" + urllib.parse.urlencode(params)
        op = f"GET {path}"
        for attempt in (1, 2):
            with self.lock:
                if not self.token or time.monotonic() - self.token_time > TOKEN_MAX_AGE:
                    self._auth()
                token = self.token
            req = urllib.request.Request(url, headers={"Authorization": f"Bearer {token}"})
            status, body = _open(self.opener, req, self.timeout, op)
            if status == 401 and attempt == 1:
                with self.lock:
                    if self.token == token:
                        self.token = None
                continue
            # Partial failures (e.g. a disabled agent component) come back as 400 with a body.
            if 200 <= status < 300 or status == 400:
                return _json_object(body, op)
            raise UpstreamError(f"{op}: rejected (HTTP {status})")
        raise AssertionError("unreachable")

    def items(self, path, params=None):
        return ((self.get(path, params) or {}).get("data") or {}).get("affected_items") or []


class Indexer:
    def __init__(self, cfg):
        self.url = cfg.indexer_url
        self.timeout = cfg.request_timeout
        self.opener = _opener(cfg.indexer_tls)
        self.auth = _basic(cfg.indexer_username, cfg.indexer_password)

    def search(self, index, body):
        op = f"POST /{index}/_search"
        req = urllib.request.Request(
            f"{self.url}/{index}/_search?ignore_unavailable=true&allow_no_indices=true",
            data=json.dumps(body).encode(),
            headers={"Authorization": self.auth, "Content-Type": "application/json"},
            method="POST",
        )
        status, raw = _open(self.opener, req, self.timeout, op)
        if not 200 <= status < 300:
            raise UpstreamError(f"{op}: rejected (HTTP {status})")
        return _json_object(raw, op)


# --- exposition --------------------------------------------------------------------------------

def ts(value):
    """ISO timestamp -> epoch seconds; None for missing or the manager's 9999-12-31 placeholder."""
    if not value or not isinstance(value, str):
        return None
    try:
        t = datetime.fromisoformat(value.replace("Z", "+00:00")).timestamp()
    except ValueError:
        return None
    return None if t > 32503680000 else t


class Metrics:
    def __init__(self):
        self.families = {}

    def add(self, name, kind, help_text, value, labels=None):
        if isinstance(value, bool):
            value = int(value)
        if not isinstance(value, (int, float)):
            return
        labels = labels or {}
        fam = self.families.setdefault(name, (kind, help_text, [], set()))
        key = tuple(labels.items())
        if key in fam[3]:  # Prometheus rejects a scrape with duplicate series
            return
        fam[3].add(key)
        fam[2].append((labels, value))

    def render(self):
        out = []
        for name, (kind, help_text, samples, _) in self.families.items():
            out.append(f"# HELP {name} {help_text}")
            out.append(f"# TYPE {name} {kind}")
            for labels, value in samples:
                if labels:
                    lbl = ",".join(f'{k}="{esc(v)}"' for k, v in labels.items())
                    out.append(f"{name}{{{lbl}}} {fmt(value)}")
                else:
                    out.append(f"{name} {fmt(value)}")
        return "\n".join(out) + "\n"


def esc(v):
    return str(v).replace("\\", "\\\\").replace('"', '\\"').replace("\n", "\\n")


def fmt(v):
    return repr(float(v)) if isinstance(v, float) else str(v)


def leaves(obj, path=()):
    """Yield (path tuple, number) for every numeric leaf of a nested dict."""
    for k, v in obj.items():
        if isinstance(v, dict):
            yield from leaves(v, path + (k,))
        elif isinstance(v, (int, float)) and not isinstance(v, bool):
            yield path + (k,), v


def buckets(resp, agg):
    return ((resp.get("aggregations") or {}).get(agg) or {}).get("buckets") or []


# --- manager API -------------------------------------------------------------------------------

def decoded_breakdown(m, metric, help_text, breakdown, base_labels):
    """events/received_breakdown/{decoded,dropped}_breakdown -> {kind, name} labels."""
    for path, value in leaves(breakdown):
        if len(path) == 1:
            kind, name = "source", path[0]
        elif path[0] == "integrations_breakdown":
            kind, name = "integration", path[-1]
        elif len(path) == 3 and path[1] == "logcollector_breakdown":
            kind, name = "logcollector", path[-1]
        else:
            kind, name = "module", path[-1]
        m.add(metric, "counter", help_text, value, {**base_labels, "kind": kind, "name": name})


def collect_manager(api, m):
    info = (api.items("/manager/info") or [{}])[0]
    m.add("wazuh_manager_info", "gauge", "Wazuh manager build information.", 1,
          {"version": info.get("version", ""), "type": info.get("type", "")})

    status = (api.items("/manager/status") or [{}])[0]
    for daemon, state in sorted(status.items()):
        m.add("wazuh_manager_daemon_up", "gauge", "Whether a manager daemon is running.",
              int(state == "running"), {"daemon": daemon})

    valid = (api.items("/manager/configuration/validation") or [{}])[0]
    m.add("wazuh_manager_configuration_valid", "gauge", "Whether ossec.conf passes manager validation.",
          int(valid.get("status") == "OK"))

    # Wazuh 4.x returns one {tag: levels} object per tag.
    tags = {}
    for item in api.items("/manager/logs/summary"):
        for tag, levels in item.items():
            for level, count in levels.items():
                if isinstance(count, (int, float)) and not isinstance(count, bool):
                    tags.setdefault(tag, {})
                    tags[tag][level] = tags[tag].get(level, 0) + count
    for tag, levels in sorted(tags.items()):
        for level, count in sorted(levels.items()):
            if level != "all":
                m.add("wazuh_manager_log_messages", "gauge",
                      "Messages in the current ossec.log by tag and level (resets on daily rotation).",
                      count, {"tag": tag, "level": level})


def collect_daemons(api, m):
    stats = api.items("/manager/daemons/stats",
                      {"daemons_list": "wazuh-analysisd,wazuh-remoted,wazuh-db"})
    for d in stats:
        name, metrics = d.get("name"), d.get("metrics") or {}
        m.add("wazuh_daemon_start_time_seconds", "gauge", "Daemon start time.", ts(d.get("uptime")),
              {"daemon": name})
        if name == "wazuh-analysisd":
            analysisd(m, metrics)
        elif name == "wazuh-remoted":
            remoted(m, metrics)
        elif name == "wazuh-db":
            wazuh_db(m, metrics)


def analysisd(m, s):
    ev = s.get("events") or {}
    m.add("wazuh_analysisd_received_bytes_total", "counter", "Bytes received by analysisd.",
          (s.get("bytes") or {}).get("received"))
    m.add("wazuh_analysisd_events_received_total", "counter", "Events received by analysisd.", ev.get("received"))
    m.add("wazuh_analysisd_events_processed_total", "counter", "Events run through the ruleset.", ev.get("processed"))
    rb = ev.get("received_breakdown") or {}
    decoded_breakdown(m, "wazuh_analysisd_events_decoded_total", "Events decoded by origin.",
                      rb.get("decoded_breakdown") or {}, {})
    decoded_breakdown(m, "wazuh_analysisd_events_dropped_total", "Events dropped (queue full) by origin.",
                      rb.get("dropped_breakdown") or {}, {})
    for out, v in sorted((ev.get("written_breakdown") or {}).items()):
        m.add("wazuh_analysisd_events_written_total", "counter", "Events written by output.", v, {"output": out})
    for q, qs in sorted((s.get("queues") or {}).items()):
        m.add("wazuh_analysisd_queue_usage_ratio", "gauge", "Analysisd queue fill (0-1).", qs.get("usage"), {"queue": q})
        m.add("wazuh_analysisd_queue_size", "gauge", "Analysisd queue capacity.", qs.get("size"), {"queue": q})


def remoted(m, s):
    b = s.get("bytes") or {}
    m.add("wazuh_remoted_received_bytes_total", "counter", "Bytes received from agents.", b.get("received"))
    m.add("wazuh_remoted_sent_bytes_total", "counter", "Bytes sent to agents.", b.get("sent"))
    m.add("wazuh_remoted_keys_reloads_total", "counter", "client.keys reloads.", s.get("keys_reload_count"))
    m.add("wazuh_remoted_tcp_sessions", "gauge", "Open agent TCP sessions.", s.get("tcp_sessions"))
    m.add("wazuh_remoted_tcp_sessions_unassociated", "gauge", "TCP sessions not yet tied to an agent.",
          s.get("tcp_sessions_unassociated"))
    rq = (s.get("queues") or {}).get("received") or {}
    m.add("wazuh_remoted_queue_messages", "gauge", "Messages waiting in the remoted receive queue.", rq.get("usage"))
    m.add("wazuh_remoted_queue_size", "gauge", "Remoted receive queue capacity.", rq.get("size"))
    m.add("wazuh_remoted_control_queue_messages", "gauge", "Messages waiting in the control message queue.",
          s.get("control_messages_queue_usage"))
    for op, v in sorted((s.get("control_messages_queue_breakdown") or {}).items()):
        m.add("wazuh_remoted_control_queue_operations_total", "counter", "Control message queue operations.",
              v, {"operation": op})
    remoted_messages(m, "wazuh_remoted", s.get("messages") or {}, {})


def remoted_messages(m, prefix, msgs, labels):
    rb = msgs.get("received_breakdown") or {}
    for t, v in sorted(rb.items()):
        if not isinstance(v, dict):
            m.add(f"{prefix}_messages_received_total", "counter", "Messages received from agents by type.",
                  v, {**labels, "type": t})
    for t, v in sorted((rb.get("control_breakdown") or {}).items()):
        m.add(f"{prefix}_control_messages_received_total", "counter", "Control messages received by type.",
              v, {**labels, "type": t})
    for t, v in sorted((msgs.get("sent_breakdown") or {}).items()):
        m.add(f"{prefix}_messages_sent_total", "counter", "Messages sent to agents by type.", v, {**labels, "type": t})


def wazuh_db(m, s):
    q, t = s.get("queries") or {}, s.get("time") or {}
    m.add("wazuh_db_queries_total", "counter", "Queries received by wazuh-db.", q.get("received"))
    execution = t.get("execution")
    if isinstance(execution, (int, float)) and not isinstance(execution, bool):
        m.add("wazuh_db_query_time_seconds_total", "counter", "Time spent executing wazuh-db queries.",
              execution / 1000)
    for metric, kind_help, tree, scale in (
        ("wazuh_db_operation_queries_total", "Queries by database, table and operation.",
         q.get("received_breakdown") or {}, 1),
        ("wazuh_db_operation_time_seconds_total", "Query time by database, table and operation.",
         t.get("execution_breakdown") or {}, 1000),
    ):
        for path, v in leaves(tree):
            # ('agent',) is the per-database total; ('agent_breakdown','db','open') or
            # ('agent_breakdown','tables','syscollector','deprecated','hotfix') are operations.
            if len(path) < 3:
                continue
            db = path[0].removesuffix("_breakdown")
            table = "_".join(path[2:-1]) if path[1] == "tables" else ""
            m.add(metric, "counter", kind_help, v / scale if scale != 1 else v,
                  {"db": db, "table": table, "operation": path[-1]})


def collect_agents(api, m, cfg):
    summary = (api.get("/agents/summary/status") or {}).get("data") or {}
    for status, n in sorted((summary.get("connection") or {}).items()):
        if status != "total":
            m.add("wazuh_agents", "gauge", "Agents by connection status.", n, {"status": status})
    for status, n in sorted((summary.get("configuration") or {}).items()):
        if status != "total":
            m.add("wazuh_agents_configuration", "gauge", "Agents by group configuration sync status.", n,
                  {"status": status})
    outdated = (api.get("/agents/outdated", {"limit": 1}) or {}).get("data") or {}
    m.add("wazuh_agents_outdated", "gauge", "Agents running an older version than the manager.",
          outdated.get("total_affected_items"))
    for g in api.items("/groups", {"limit": 500}):
        m.add("wazuh_group_agents", "gauge", "Agents per group.", g.get("count"), {"group": g.get("name", "")})

    agents, offset, seen = [], 0, set()
    select = "name,status,version,lastKeepAlive,dateAdd,os.platform,os.name,os.version,group,group_config_status,node_name"
    while True:
        data = (api.get("/agents", {"select": select, "limit": AGENT_PAGE, "offset": offset}) or {}).get("data") or {}
        page = data.get("affected_items") or []
        offset += len(page)
        for a in page:
            # Agents enrolled while paging shift later pages; never emit one twice.
            if a.get("id") not in seen:
                seen.add(a.get("id"))
                agents.append(a)
        if not page or offset >= data.get("total_affected_items", 0):
            break

    active = []
    for a in agents:
        if a.get("id") == "000":
            continue
        lbl = {"agent_id": a.get("id", ""), "agent_name": a.get("name", "")}
        os_ = a.get("os") or {}
        m.add("wazuh_agent_info", "gauge", "Agent metadata.", 1, {
            **lbl,
            "status": a.get("status", ""),
            "version": (a.get("version") or "").removeprefix("Wazuh "),
            "os_platform": os_.get("platform", ""),
            "os_name": os_.get("name", ""),
            "os_version": os_.get("version", ""),
            "groups": ",".join(a.get("group") or []),
            "node_name": a.get("node_name", ""),
        })
        m.add("wazuh_agent_up", "gauge", "Whether the agent is connected (status active).",
              int(a.get("status") == "active"), lbl)
        m.add("wazuh_agent_config_synced", "gauge", "Whether the agent runs its group's current configuration.",
              int(a.get("group_config_status") == "synced"), lbl)
        m.add("wazuh_agent_last_keepalive_timestamp_seconds", "gauge", "Last keepalive received from the agent.",
              ts(a.get("lastKeepAlive")), lbl)
        m.add("wazuh_agent_registered_timestamp_seconds", "gauge", "When the agent was enrolled.",
              ts(a.get("dateAdd")), lbl)
        if a.get("status") == "active":
            active.append(lbl)

    if cfg.agent_details and active:
        with ThreadPoolExecutor(max_workers=cfg.agent_workers) as pool:
            parts = list(pool.map(lambda lbl: agent_details(api, lbl), active))
        for part in parts:
            for name, (kind, help_text, samples, _) in part.families.items():
                for labels, value in samples:
                    m.add(name, kind, help_text, value, labels)


def agent_details(api, lbl):
    """Per-agent counters kept by the manager plus the agent's own buffer, logcollector and SCA state."""
    m = Metrics()
    aid = lbl["agent_id"]
    for section in (agent_daemon_stats, agent_buffer, agent_logcollector, agent_sca):
        try:
            section(api, m, aid, lbl)
        except Exception as e:  # one bad agent or component must not drop the rest
            log(f"api: agent {aid} {section.__name__}: {describe(e)}")
            m.add("wazuh_exporter_agent_errors", "gauge", "Per-agent sections that failed this cycle.", 1,
                  {**lbl, "section": section.__name__})
    return m


def agent_daemon_stats(api, m, aid, lbl):
    for d in api.items(f"/agents/{aid}/daemons/stats"):
        for a in d.get("agents") or []:
            s = a.get("metrics") or {}
            if d.get("name") == "wazuh-remoted":
                remoted_messages(m, "wazuh_agent_remoted", s.get("messages") or {}, lbl)
            elif d.get("name") == "wazuh-analysisd":
                ev = s.get("events") or {}
                m.add("wazuh_agent_events_processed_total", "counter",
                      "Events from the agent run through the ruleset.", ev.get("processed"), lbl)
                decoded_breakdown(m, "wazuh_agent_events_decoded_total", "Events from the agent decoded by origin.",
                                  (ev.get("received_breakdown") or {}).get("decoded_breakdown") or {}, lbl)
                for out, v in sorted((ev.get("written_breakdown") or {}).items()):
                    m.add("wazuh_agent_events_written_total", "counter", "Agent events written by output.",
                          v, {**lbl, "output": out})


def agent_buffer(api, m, aid, lbl):
    st = (api.items(f"/agents/{aid}/stats/agent") or [{}])[0]
    m.add("wazuh_agent_buffer_messages", "gauge", "Messages waiting in the agent's client buffer.",
          st.get("msg_buffer"), lbl)
    m.add("wazuh_agent_buffer_enabled", "gauge", "Whether the agent's anti-flooding buffer is enabled.",
          st.get("buffer_enabled"), lbl)
    m.add("wazuh_agent_messages_generated_total", "counter", "Messages generated by the agent since it started.",
          st.get("msg_count"), lbl)
    m.add("wazuh_agent_messages_sent_total", "counter", "Messages the agent sent since it started.",
          st.get("msg_sent"), lbl)
    m.add("wazuh_agent_last_ack_timestamp_seconds", "gauge", "Last ACK the agent received from the manager.",
          ts(st.get("last_ack")), lbl)


def agent_logcollector(api, m, aid, lbl):
    lc = (api.items(f"/agents/{aid}/stats/logcollector") or [{}])[0]
    for f in (lc.get("global") or {}).get("files") or []:
        fl = {**lbl, "location": f.get("location", "")}
        m.add("wazuh_agent_logcollector_events_total", "counter", "Events read per log location.", f.get("events"), fl)
        m.add("wazuh_agent_logcollector_bytes_total", "counter", "Bytes read per log location.", f.get("bytes"), fl)
        for t in f.get("targets") or []:
            m.add("wazuh_agent_logcollector_drops_total", "counter", "Events dropped per log location and target.",
                  t.get("drops"), {**fl, "target": t.get("name", "")})


def agent_sca(api, m, aid, lbl):
    for p in api.items(f"/sca/{aid}"):
        pl = {**lbl, "policy_id": p.get("policy_id", "")}
        m.add("wazuh_agent_sca_score", "gauge", "SCA policy score (percent of checks passed).", p.get("score"), pl)
        for result in ("pass", "fail", "invalid"):
            m.add("wazuh_agent_sca_checks", "gauge", "SCA checks by result.", p.get(result), {**pl, "result": result})
        m.add("wazuh_agent_sca_last_scan_timestamp_seconds", "gauge", "End of the last SCA scan.",
              ts(p.get("end_scan")), pl)


# --- indexer -----------------------------------------------------------------------------------

def collect_indexer(idx, m, cfg):
    top_n = cfg.top_n
    m.add("wazuh_alerts_recent_window_seconds", "gauge", "Look-back window of the wazuh_alerts_recent* metrics.",
          cfg.alert_window_seconds)
    r = idx.search("wazuh-alerts-*", {
        "size": 0,
        "query": {"range": {"timestamp": {"gte": f"now-{cfg.alert_window}"}}},
        "aggs": {
            "level": {"terms": {"field": "rule.level", "size": 16}},
            "agent": {"terms": {"field": "agent.name", "size": top_n}},
            "rule": {"terms": {"field": "rule.id", "size": top_n},
                     "aggs": {"d": {"top_hits": {"size": 1, "_source": ["rule.description", "rule.level"]}}}},
            "tactic": {"terms": {"field": "rule.mitre.tactic", "size": top_n}},
            "group": {"terms": {"field": "rule.groups", "size": top_n}},
        },
    })
    for b in buckets(r, "level"):
        m.add("wazuh_alerts_recent", "gauge", "Alerts in the look-back window by rule level.", b["doc_count"],
              {"level": str(b["key"])})
    for b in buckets(r, "agent"):
        m.add("wazuh_alerts_recent_by_agent", "gauge", f"Alerts in the look-back window, top {top_n} agents.",
              b["doc_count"], {"agent_name": b["key"]})
    for b in buckets(r, "rule"):
        hit = (((b.get("d") or {}).get("hits") or {}).get("hits") or [{}])[0].get("_source", {}).get("rule", {})
        m.add("wazuh_alerts_recent_by_rule", "gauge", f"Alerts in the look-back window, top {top_n} rules.",
              b["doc_count"], {"rule_id": b["key"], "level": str(hit.get("level", "")),
                               "description": hit.get("description", "")})
    for b in buckets(r, "tactic"):
        m.add("wazuh_alerts_recent_by_mitre_tactic", "gauge", "Alerts in the look-back window by MITRE tactic.",
              b["doc_count"], {"tactic": b["key"]})
    for b in buckets(r, "group"):
        m.add("wazuh_alerts_recent_by_group", "gauge", f"Alerts in the look-back window, top {top_n} rule groups.",
              b["doc_count"], {"group": b["key"]})

    v = idx.search("wazuh-states-vulnerabilities-*", {
        "size": 0,
        "aggs": {
            "severity": {"terms": {"field": "vulnerability.severity", "size": 10}},
            "agent": {"terms": {"field": "agent.name", "size": 500},
                      "aggs": {"severity": {"terms": {"field": "vulnerability.severity", "size": 10}}}},
        },
    })
    for b in buckets(v, "severity"):
        m.add("wazuh_vulnerabilities", "gauge", "Open vulnerabilities detected by severity.", b["doc_count"],
              {"severity": b["key"]})
    for a in buckets(v, "agent"):
        for b in (a.get("severity") or {}).get("buckets") or []:
            m.add("wazuh_agent_vulnerabilities", "gauge", "Open vulnerabilities per agent by severity.",
                  b["doc_count"], {"agent_name": a["key"], "severity": b["key"]})


# --- collector ---------------------------------------------------------------------------------

class Exporter:
    def __init__(self, cfg, clock=time.time):
        self.cfg = cfg
        self.api = Api(cfg)
        self.indexer = Indexer(cfg)
        self.clock = clock
        # Replaced whole by the collector, so a reader sees a complete old or new snapshot.
        self.snapshot = NO_COLLECTION
        self.errors = {"api": 0, "indexer": 0}

    def collect(self):
        m = Metrics()
        for source, fn in (("api", self._api), ("indexer", self._indexer)):
            start = time.monotonic()
            part = Metrics()
            _current.operation = None
            try:
                fn(part)
                ok = 1
            except Exception as e:
                log(f"{source}: {describe(e)}")
                self.errors[source] += 1
                ok = 0
            # Keep what this source produced before it failed.
            for name, fam in part.families.items():
                m.families[name] = fam
            m.add("wazuh_exporter_collect_success", "gauge", "Whether the last collection from a source succeeded.",
                  ok, {"source": source})
            m.add("wazuh_exporter_collect_duration_seconds", "gauge", "Duration of the last collection from a source.",
                  round(time.monotonic() - start, 3), {"source": source})
            m.add("wazuh_exporter_collect_errors_total", "counter", "Failed collections per source.",
                  self.errors[source], {"source": source})
        m.add("wazuh_exporter_last_collect_timestamp_seconds", "gauge", "When the cached snapshot was taken.",
              round(self.clock(), 3))
        self.snapshot = m.render().encode("utf-8", "replace")

    def _api(self, m):
        collect_manager(self.api, m)
        collect_daemons(self.api, m)
        collect_agents(self.api, m, self.cfg)

    def _indexer(self, m):
        collect_indexer(self.indexer, m, self.cfg)

    def loop(self, stop):
        """Collect until stop is set: cycles never overlap, and start at most every collect_interval."""
        while not stop.is_set():
            start = time.monotonic()
            self.collect()
            stop.wait(max(1.0, self.cfg.collect_interval - (time.monotonic() - start)))


# --- HTTP --------------------------------------------------------------------------------------

class Handler(BaseHTTPRequestHandler):
    server_version = "wazuh-exporter"
    sys_version = ""
    timeout = 10

    def do_GET(self):
        path = self.path.split("?", 1)[0]
        status = 200
        if path == "/metrics":
            body, ctype = self.server.exporter.snapshot, METRICS_CONTENT_TYPE
        elif path == "/healthz":
            body, ctype = b"ok\n", "text/plain; charset=utf-8"
        else:
            status, body, ctype = 404, b"not found\n", "text/plain; charset=utf-8"
        self.send_response(status)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


class Server(ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self, address, exporter, family):
        self.address_family = family
        self.exporter = exporter
        super().__init__(address, Handler)

    def server_bind(self):
        if self.address_family == socket.AF_INET6:
            self.socket.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 0)
        # HTTPServer.server_bind would resolve the host's FQDN, possibly over DNS.
        socketserver.TCPServer.server_bind(self)
        self.server_name, self.server_port = "wazuh-exporter", self.server_address[1]

    def handle_error(self, request, client_address):
        pass  # a scraper that hung up early is not worth a traceback


def make_server(port, exporter):
    """Listen on every pod address: dual-stack where IPv6 is available, IPv4 otherwise."""
    if socket.has_ipv6:
        try:
            return Server(("::", port), exporter, socket.AF_INET6)
        except OSError:
            pass
    return Server(("0.0.0.0", port), exporter, socket.AF_INET)


def run(cfg):
    exporter = Exporter(cfg)
    server = make_server(cfg.listen_port, exporter)
    signals = []
    for signum in (signal.SIGTERM, signal.SIGINT):
        # Python as PID 1 would otherwise ignore SIGTERM.
        signal.signal(signum, lambda n, _frame: signals.append(n))
    stop = threading.Event()
    failed = []

    def collector():
        try:
            exporter.loop(stop)
        except BaseException as e:
            failed.append(e)
            log(f"fatal: collector stopped: {type(e).__name__}: {e}")

    threads = [threading.Thread(target=collector, name="collector", daemon=True),
               threading.Thread(target=server.serve_forever, name="http", daemon=True)]
    for t in threads:
        t.start()
    log(f"listening on :{cfg.listen_port}, collecting every {cfg.collect_interval:g}s")
    code = 0
    while not signals:
        if not all(t.is_alive() for t in threads):
            # Serving an ever-older snapshot would hide the failure; let Kubernetes restart the container.
            log(f"fatal: {', '.join(t.name for t in threads if not t.is_alive())} thread terminated, exiting")
            code = 1
            break
        time.sleep(0.2)
    else:
        log(f"received {signal.Signals(signals[0]).name}, shutting down")
    stop.set()
    if threads[1].is_alive():
        server.shutdown()
    server.server_close()
    return code


def main(env=os.environ):
    for name in ("API_PASSWORD", "INDEXER_PASSWORD"):
        _SECRETS[name] = env.get(name, "")
    try:
        cfg = load_config(env)
    except ConfigError as e:
        log(f"configuration error: {e}")
        return 2
    try:
        return run(cfg)
    except OSError as e:
        log(f"fatal: cannot listen on port {cfg.listen_port}: {e.strerror or type(e).__name__}")
        return 1


if __name__ == "__main__":
    status = main()
    sys.stderr.flush()
    # Do not wait for in-flight upstream requests (agent workers) on the way out.
    os._exit(status)
