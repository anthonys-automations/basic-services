"""Unit and integration tests: python3 -m unittest discover -s wazuh-exporter/tests -v

Everything runs against the local fakes in fakes.py; the openssl command must be installed.
"""
import concurrent.futures
import contextlib
import copy
import io
import json
import os
import re
import signal
import socket
import subprocess
import sys
import threading
import time
import unittest
import urllib.request
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
sys.path.insert(0, os.path.dirname(HERE))

import fakes  # noqa: E402
import wazuh_exporter as w  # noqa: E402

SCRIPT = os.path.join(os.path.dirname(HERE), "wazuh_exporter.py")
SAMPLE = re.compile(r'^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{(.*)\})? (\S+)$')
LABEL = re.compile(r'([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\]|\\.)*)"')
SECRETS = (fakes.API_PASSWORD, fakes.INDEXER_PASSWORD)


def parse(exposition):
    """-> {(name, frozenset(labels)): value}; fails on duplicate series."""
    if isinstance(exposition, bytes):
        exposition = exposition.decode()
    series = {}
    for line in exposition.splitlines():
        if line.startswith("#"):
            continue
        m = SAMPLE.match(line)
        assert m, f"unparseable line {line!r}"
        key = (m[1], frozenset(LABEL.findall(m[2] or "")))
        assert key not in series, f"duplicate series {line!r}"
        series[key] = float(m[3])
    return series


def value(series, name, **labels):
    return series.get((name, frozenset(labels.items())))


def names(series, name):
    return [dict(lbl) for n, lbl in series if n == name]


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def http_get(url, timeout=5):
    try:
        with urllib.request.urlopen(url, timeout=timeout) as r:
            return r.status, r.headers.get("Content-Type"), r.read()
    except urllib.error.HTTPError as e:
        with e:
            return e.code, e.headers.get("Content-Type"), e.read()


class Base(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.certs = fakes.Certificates()

    @classmethod
    def tearDownClass(cls):
        cls.certs.cleanup()

    def upstreams(self, **kwargs):
        up = fakes.Upstreams(self.certs, **kwargs)
        self.addCleanup(up.close)
        return up

    def exporter(self, up, clock=time.time, **env):
        return w.Exporter(w.load_config(up.env(**env)), clock=clock)

    def collect(self, exporter):
        """Run one cycle; -> (parsed snapshot, log text). Logs must never carry a secret."""
        err = io.StringIO()
        with contextlib.redirect_stderr(err):
            exporter.collect()
        logs = err.getvalue()
        for secret in SECRETS + tuple(exporter.api.token and [exporter.api.token] or []):
            self.assertNotIn(secret, logs)
        return parse(exporter.snapshot), logs


class ConfigTest(Base):
    def env(self, **extra):
        env = {"API_PASSWORD": fakes.API_PASSWORD, "INDEXER_PASSWORD": fakes.INDEXER_PASSWORD,
               "INDEXER_CA": self.certs.ca}
        env.update(extra)
        return {k: v for k, v in env.items() if v is not None}

    def test_defaults(self):
        cfg = w.load_config(self.env())
        self.assertEqual(cfg.api_url, "https://127.0.0.1:55000")
        self.assertEqual(cfg.indexer_url, "https://localhost:9200")
        self.assertEqual((cfg.api_username, cfg.indexer_username), ("wazuh-wui", "admin"))
        self.assertEqual((cfg.listen_port, cfg.collect_interval, cfg.request_timeout), (9500, 60, 20))
        self.assertEqual((cfg.agent_details, cfg.agent_workers, cfg.top_n), (True, 4, 20))
        self.assertEqual((cfg.alert_window, cfg.alert_window_seconds), ("1h", 3600))
        self.assertNotIn(fakes.API_PASSWORD, repr(cfg))

    def test_accepted_values(self):
        cfg = w.load_config(self.env(WAZUH_API_URL="http://[::1]:55000/", INDEXER_URL="https://wazuh-indexer:9200/",
                                     AGENT_DETAILS="off", ALERT_WINDOW="030m", COLLECT_INTERVAL="0.5"))
        self.assertEqual(cfg.api_url, "http://[::1]:55000")
        self.assertEqual(cfg.indexer_url, "https://wazuh-indexer:9200")
        self.assertFalse(cfg.agent_details)
        self.assertEqual((cfg.alert_window, cfg.alert_window_seconds), ("30m", 1800))
        self.assertEqual(cfg.collect_interval, 0.5)

    def test_rejected_values(self):
        cases = {
            "API_PASSWORD": [None, ""],
            "INDEXER_PASSWORD": [None, ""],
            "API_USERNAME": [""],
            "WAZUH_API_URL": ["https://wazuh-manager:55000", "ftp://127.0.0.1", "https://u:p@127.0.0.1",
                              "https://127.0.0.1:55000?x=1", "https://127.0.0.1:99999", "127.0.0.1:55000"],
            "INDEXER_URL": ["http://localhost:9200", "https://", ""],
            "INDEXER_CA": ["/nonexistent/ca.pem", __file__],
            "LISTEN_PORT": ["0", "65536", "http", "9500.5"],
            "COLLECT_INTERVAL": ["0", "-1", "nan", "inf", "soon"],
            "REQUEST_TIMEOUT": ["0"],
            "AGENT_WORKERS": ["0", "2.5"],
            "TOP_N": ["-3"],
            "AGENT_DETAILS": ["maybe"],
            "ALERT_WINDOW": ["0h", "1w", "h", "-1h", "1.5h"],
        }
        for name, values in cases.items():
            for bad in values:
                with self.subTest(name=name, value=bad):
                    with self.assertRaises(w.ConfigError) as ctx:
                        w.load_config(self.env(**{name: bad}))
                    self.assertTrue(str(ctx.exception).startswith(f"{name}: "), str(ctx.exception))
                    for secret in SECRETS:
                        self.assertNotIn(secret, str(ctx.exception))


class CollectionTest(Base):
    def test_matches_baseline(self):
        """Every baseline line appears, in order; the only additions are the other log summary tags."""
        up = self.upstreams()
        exporter = self.exporter(up)
        _, logs = self.collect(exporter)
        self.assertIn("api: agent 006 agent_sca: GET /sca/006: rejected (HTTP 500)", logs)
        new = fakes.normalize(exporter.snapshot.decode()).splitlines()
        with open(os.path.join(fakes.FIXTURES, "baseline.prom"), encoding="utf-8") as f:
            baseline = f.read().splitlines()
        it, extra = iter(new), []
        for expected in baseline:
            for line in it:
                if line == expected:
                    break
                extra.append(line)
            else:
                self.fail(f"baseline line missing or out of order: {expected!r}")
        extra.extend(it)
        self.assertTrue(extra)
        for line in extra:
            self.assertRegex(line, r'^wazuh_manager_log_messages\{tag="(wazuh-remoted|indexer-connector)",')
        series = parse(exporter.snapshot)
        self.assertEqual({(d["tag"], d["level"]) for d in names(series, "wazuh_manager_log_messages")},
                         {(t, lvl) for t in ("wazuh-modulesd:syscollector", "wazuh-remoted", "indexer-connector")
                          for lvl in ("critical", "debug", "error", "info", "warning")})

    def test_many_agents_paginate(self):
        data = fakes.load_fixture("manager.json")
        data["agents"] = [data["agents"][0]] + [
            {"id": f"{i:04d}", "name": f"host-{i}", "status": "active" if i % 10 == 0 else "disconnected",
             **({"lastKeepAlive": "2026-01-01T00:00:00+00:00"} if i % 2 else {})}
            for i in range(1, 1204)]
        data["agent_details"] = {"default": {}}
        up = self.upstreams(manager_data=data)
        route = up.manager.route
        up.manager.route = lambda req: (time.sleep(0.002) if req.path != "/agents" else None, route(req))[1]
        series, _ = self.collect(self.exporter(up, AGENT_WORKERS="3"))

        pages = [c.query for c in up.manager_server.calls if c.path == "/agents"]
        self.assertEqual([(p["offset"], p["limit"]) for p in pages], [("0", "500"), ("500", "500"), ("1000", "500")])
        ids = [d["agent_id"] for d in names(series, "wazuh_agent_info")]
        self.assertEqual(sorted(ids), [f"{i:04d}" for i in range(1, 1204)])
        self.assertEqual(len(names(series, "wazuh_agent_last_keepalive_timestamp_seconds")), 602)
        self.assertEqual(names(series, "wazuh_agent_registered_timestamp_seconds"), [])
        detail = up.manager_server.paths(r"/agents/\d+/(daemons/stats|stats/agent|stats/logcollector)|/sca/\d+")
        active = {f"{i:04d}" for i in range(10, 1204, 10)}
        self.assertEqual(len(detail), 4 * len(active))
        self.assertEqual({re.search(r"\d+", p)[0] for p in detail}, active)
        self.assertLessEqual(up.manager_server.max_in_flight, 3)
        self.assertEqual(value(series, "wazuh_exporter_collect_success", source="api"), 1)

    def test_pagination_stops_and_dedupes(self):
        data = fakes.load_fixture("manager.json")
        data["agents_total"] = 10 ** 6  # an empty page must still end the walk
        up = self.upstreams(manager_data=data)
        series, _ = self.collect(self.exporter(up))
        self.assertEqual(len(up.manager_server.paths("/agents")), 2)
        self.assertEqual(value(series, "wazuh_exporter_collect_success", source="api"), 1)

        agents = data["agents"]

        def shifting(req):  # an agent enrolled between pages repeats the last agent of page one
            offset = int(req.query["offset"])
            page = agents[:4] if offset == 0 else agents[3:]
            return 200, {"data": {"affected_items": page, "total_affected_items": len(agents)}}

        up.manager.overrides["/agents"] = shifting
        exporter = self.exporter(up)
        with mock.patch.object(w, "AGENT_PAGE", 4):
            series, _ = self.collect(exporter)
        ids = [d["agent_id"] for d in names(series, "wazuh_agent_up")]
        self.assertEqual(sorted(ids), sorted(a["id"] for a in agents if a["id"] != "000"))

    def test_agent_details_disabled(self):
        up = self.upstreams()
        series, _ = self.collect(self.exporter(up, AGENT_DETAILS="false"))
        self.assertEqual(up.manager_server.paths(r"/agents/\d+/.*|/sca/\d+"), [])
        self.assertEqual(names(series, "wazuh_exporter_agent_errors"), [])
        self.assertTrue(names(series, "wazuh_agent_info"))

    def test_source_failures_and_recovery(self):
        up = self.upstreams()
        clock = iter(range(1000, 2000, 60))
        exporter = self.exporter(up, clock=lambda: next(clock))
        series, _ = self.collect(exporter)
        self.assertEqual(value(series, "wazuh_exporter_last_collect_timestamp_seconds"), 1000)

        up.manager.overrides[r"/manager/daemons/stats"] = (503, {"title": "Service Unavailable"})
        up.indexer.override = (503, {"error": "unavailable"})
        series, logs = self.collect(exporter)
        self.assertIn("api: GET /manager/daemons/stats: rejected (HTTP 503)", logs)
        self.assertIn("indexer: POST /wazuh-alerts-*/_search: rejected (HTTP 503)", logs)
        for source in ("api", "indexer"):
            self.assertEqual(value(series, "wazuh_exporter_collect_success", source=source), 0)
            self.assertEqual(value(series, "wazuh_exporter_collect_errors_total", source=source), 1)
        self.assertEqual(value(series, "wazuh_manager_info", version="v4.14.1", type="server"), 1)  # partial kept
        self.assertEqual(names(series, "wazuh_agent_info"), [])
        self.assertEqual(value(series, "wazuh_exporter_last_collect_timestamp_seconds"), 1060)

        up.manager.overrides.clear()
        up.indexer.override = None
        series, _ = self.collect(exporter)
        for source in ("api", "indexer"):
            self.assertEqual(value(series, "wazuh_exporter_collect_success", source=source), 1)
            self.assertEqual(value(series, "wazuh_exporter_collect_errors_total", source=source), 1)
        self.assertEqual(value(series, "wazuh_exporter_last_collect_timestamp_seconds"), 1120)

    def test_unreachable_upstreams(self):
        up = self.upstreams()
        port = free_port()
        exporter = self.exporter(up, WAZUH_API_URL=f"https://127.0.0.1:{port}",
                                 INDEXER_URL=f"https://localhost:{port}")
        series, logs = self.collect(exporter)
        self.assertIn("api: POST /security/user/authenticate: connection failed", logs)
        self.assertIn("indexer: POST /wazuh-alerts-*/_search: connection failed", logs)
        self.assertEqual(value(series, "wazuh_exporter_collect_success", source="api"), 0)
        self.assertEqual(value(series, "wazuh_exporter_collect_success", source="indexer"), 0)

    def test_indexer_certificate_rejected(self):
        up = self.upstreams(indexer_cert="untrusted")
        series, logs = self.collect(self.exporter(up))
        self.assertIn("indexer: POST /wazuh-alerts-*/_search: TLS certificate verification failed", logs)
        self.assertEqual(value(series, "wazuh_exporter_collect_success", source="indexer"), 0)
        self.assertEqual(value(series, "wazuh_exporter_collect_success", source="api"), 1)
        self.assertEqual(up.indexer.bodies, [])

    def test_failure_classification(self):
        up = self.upstreams()
        cases = [
            ((200, b"{not json"), "GET /manager/info: malformed response (invalid JSON)"),
            ((200, [1, 2]), "GET /manager/info: malformed response (expected a JSON object)"),
            ((403, {"title": "Permission Denied"}), "GET /manager/info: rejected (HTTP 403)"),
            ((200, fakes.DROP), "GET /manager/info: connection failed (RemoteDisconnected)"),
            ((200, {"data": {"affected_items": "oops"}}), "GET /manager/info: malformed response (AttributeError)"),
        ]
        for response, expected in cases:
            with self.subTest(expected=expected):
                up.manager.overrides["/manager/info"] = response
                series, logs = self.collect(self.exporter(up))
                self.assertIn(f"api: {expected}", logs)
                self.assertEqual(value(series, "wazuh_exporter_collect_success", source="api"), 0)

    def test_timeout(self):
        up = self.upstreams()
        gate = threading.Event()
        self.addCleanup(gate.set)
        up.manager.gates["/manager/status"] = gate
        start = time.monotonic()
        series, logs = self.collect(self.exporter(up, REQUEST_TIMEOUT="0.5"))
        self.assertLess(time.monotonic() - start, 10)
        self.assertIn("api: GET /manager/status: timeout", logs)
        self.assertEqual(value(series, "wazuh_exporter_collect_success", source="api"), 0)

    def test_token_refresh(self):
        up = self.upstreams()
        exporter = self.exporter(up)
        self.collect(exporter)
        self.assertEqual(up.manager.issued, 1)
        up.manager.expire_tokens()
        series, _ = self.collect(exporter)
        self.assertEqual(up.manager.issued, 2)
        self.assertEqual(value(series, "wazuh_exporter_collect_success", source="api"), 1)

        up.manager.overrides["/manager/info"] = (401, {"title": "Unauthorized"})  # a second 401 is final
        series, logs = self.collect(exporter)
        self.assertIn("api: GET /manager/info: rejected (HTTP 401)", logs)
        self.assertEqual(up.manager.issued, 3)

    def test_wrong_api_credentials(self):
        up = self.upstreams()
        series, logs = self.collect(self.exporter(up, API_PASSWORD="wrong-password"))
        self.assertIn("api: POST /security/user/authenticate: rejected (HTTP 401)", logs)
        self.assertEqual(value(series, "wazuh_exporter_collect_success", source="api"), 0)

    def test_empty_indices(self):
        up = self.upstreams(indexer_data={})
        series, _ = self.collect(self.exporter(up))
        self.assertEqual(value(series, "wazuh_exporter_collect_success", source="indexer"), 1)
        self.assertEqual(value(series, "wazuh_alerts_recent_window_seconds"), 3600)
        for name in ("wazuh_alerts_recent", "wazuh_alerts_recent_by_rule", "wazuh_vulnerabilities"):
            self.assertEqual(names(series, name), [])

    def test_window_and_top_n(self):
        up = self.upstreams()
        exporter = self.exporter(up, ALERT_WINDOW="30m", TOP_N="2")
        series, _ = self.collect(exporter)
        self.assertEqual(value(series, "wazuh_alerts_recent_window_seconds"), 1800)
        alerts = dict(up.indexer.bodies)["wazuh-alerts-*"]
        self.assertEqual(alerts["query"], {"range": {"timestamp": {"gte": "now-30m"}}})
        self.assertEqual({k: v["terms"]["size"] for k, v in alerts["aggs"].items()},
                         {"level": 16, "agent": 2, "rule": 2, "tactic": 2, "group": 2})
        for name in ("wazuh_alerts_recent_by_agent", "wazuh_alerts_recent_by_rule",
                     "wazuh_alerts_recent_by_mitre_tactic", "wazuh_alerts_recent_by_group"):
            self.assertEqual(len(names(series, name)), 2, name)
        self.assertIn("# HELP wazuh_alerts_recent_by_agent Alerts in the look-back window, top 2 agents.",
                      exporter.snapshot.decode())

    def test_log_redaction(self):
        w._SECRETS["test"] = "s3cr3t-value"
        self.addCleanup(w._SECRETS.pop, "test")
        err = io.StringIO()
        with contextlib.redirect_stderr(err):
            w.log("failed with s3cr3t-value\x1b[31m\nnext" + "x" * 2000)
        line = err.getvalue()
        self.assertNotIn("s3cr3t-value", line)
        self.assertIn("[redacted]", line)
        self.assertNotIn("\x1b", line)
        self.assertEqual(line.count("\n"), 1)
        self.assertLess(len(line), 1100)


class ServingTest(Base):
    def serve(self, exporter):
        server = w.make_server(0, exporter)
        threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        return f"http://127.0.0.1:{server.server_address[1]}"

    def test_endpoints(self):
        up = self.upstreams()
        exporter = self.exporter(up)
        base = self.serve(exporter)
        self.assertEqual(http_get(f"{base}/metrics")[2], w.NO_COLLECTION)
        with contextlib.redirect_stderr(io.StringIO()):
            exporter.collect()
        calls = len(up.manager_server.calls)
        status, ctype, body = http_get(f"{base}/metrics?x=1")
        self.assertEqual((status, ctype), (200, "text/plain; version=0.0.4; charset=utf-8"))
        self.assertEqual(body, exporter.snapshot)
        self.assertEqual(http_get(f"{base}/healthz?probe=1")[::2], (200, b"ok\n"))
        self.assertEqual(http_get(f"{base}/")[0], 404)
        self.assertEqual(http_get(f"{base}/metricsx")[0], 404)
        self.assertEqual(len(up.manager_server.calls), calls)

    def test_scrapes_during_blocked_cycle(self):
        """A stuck cycle never delays /healthz or tears /metrics, and scrapes cause no upstream calls."""
        up = self.upstreams()
        gate = threading.Event()
        self.addCleanup(gate.set)
        up.manager.gates["/agents"] = gate
        exporter = self.exporter(up, COLLECT_INTERVAL="1")
        base = self.serve(exporter)
        quiet = mock.patch.object(w, "log")
        quiet.start()
        self.addCleanup(quiet.stop)
        stop = threading.Event()
        collector = threading.Thread(target=exporter.loop, args=(stop,), daemon=True)
        collector.start()
        self.addCleanup(collector.join, 10)
        self.addCleanup(stop.set)

        def scrape_all(expected):
            calls = len(up.manager_server.calls)
            with concurrent.futures.ThreadPoolExecutor(16) as pool:
                started = time.monotonic()
                results = list(pool.map(http_get, [f"{base}/metrics", f"{base}/healthz"] * 16))
                self.assertLess(time.monotonic() - started, 5)
            for i, (status, _, body) in enumerate(results):
                self.assertEqual(status, 200)
                self.assertEqual(body, expected if i % 2 == 0 else b"ok\n")
            self.assertEqual(len(up.manager_server.calls), calls)

        wait_for(lambda: up.manager_server.paths("/agents"))
        scrape_all(w.NO_COLLECTION)

        gate.set()
        wait_for(lambda: exporter.snapshot != w.NO_COLLECTION)
        gate.clear()
        first = exporter.snapshot
        self.assertTrue(first.decode().splitlines()[-1].startswith("wazuh_exporter_last_collect_timestamp_seconds "))
        wait_for(lambda: len(up.manager_server.paths("/agents")) == 2)
        scrape_all(first)
        gate.set()
        wait_for(lambda: exporter.snapshot != first)
        parse(exporter.snapshot)


def wait_for(condition, timeout=15):
    deadline = time.monotonic() + timeout
    while not condition():
        if time.monotonic() > deadline:
            raise AssertionError("condition not met in time")
        time.sleep(0.02)


class ProcessTest(Base):
    def start(self, env):
        env = {"PATH": os.environ.get("PATH", ""), "PYTHONDONTWRITEBYTECODE": "1", **env}
        proc = subprocess.Popen([sys.executable, SCRIPT], env=env, stdout=subprocess.PIPE,
                                stderr=subprocess.STDOUT, text=True)
        self.addCleanup(lambda: proc.poll() is None and (proc.kill(), proc.wait()))
        return proc

    def test_config_error_exits(self):
        up = self.upstreams()
        for env, name in ((up.env(API_PASSWORD=None), "API_PASSWORD"),
                          (up.env(LISTEN_PORT="70000"), "LISTEN_PORT"),
                          (up.env(INDEXER_CA="/nonexistent.pem"), "INDEXER_CA")):
            with self.subTest(name=name):
                proc = self.start({k: v for k, v in env.items() if v is not None})
                output, _ = proc.communicate(timeout=20)
                self.assertEqual(proc.returncode, 2)
                self.assertIn(f"configuration error: {name}: ", output)
                for secret in SECRETS:
                    self.assertNotIn(secret, output)

    def test_serves_and_stops_on_sigterm(self):
        up = self.upstreams()
        port = free_port()
        proc = self.start(up.env(LISTEN_PORT=str(port), COLLECT_INTERVAL="1"))
        base = f"http://127.0.0.1:{port}"

        def collected():
            try:
                return b"wazuh_exporter_last_collect_timestamp_seconds" in http_get(f"{base}/metrics", 2)[2]
            except OSError:
                return False

        wait_for(collected, 20)
        series = parse(http_get(f"{base}/metrics")[2])
        self.assertEqual(value(series, "wazuh_exporter_collect_success", source="api"), 1)
        self.assertEqual(value(series, "wazuh_exporter_collect_success", source="indexer"), 1)
        started = time.monotonic()
        proc.send_signal(signal.SIGTERM)
        output, _ = proc.communicate(timeout=10)
        self.assertEqual(proc.returncode, 0)
        self.assertLess(time.monotonic() - started, 5)
        self.assertIn("received SIGTERM, shutting down", output)
        for secret in SECRETS + ("token-1",):
            self.assertNotIn(secret, output)

    def test_collector_death_exits_nonzero(self):
        up = self.upstreams()
        cfg = w.load_config(up.env(LISTEN_PORT=str(free_port())))
        handlers = {s: signal.getsignal(s) for s in (signal.SIGTERM, signal.SIGINT)}
        self.addCleanup(lambda: [signal.signal(s, h) for s, h in handlers.items()])
        err = io.StringIO()
        with mock.patch.object(w.Exporter, "loop", side_effect=RuntimeError("boom")), \
                contextlib.redirect_stderr(err):
            self.assertEqual(w.run(cfg), 1)
        self.assertIn("fatal: collector stopped: RuntimeError: boom", err.getvalue())
        self.assertIn("collector thread terminated, exiting", err.getvalue())


if __name__ == "__main__":
    unittest.main()
