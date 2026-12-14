"""Local HTTPS fakes of the Wazuh manager API and the indexer, and synthetic certificates.

Nothing here talks to a real Wazuh deployment: the fixtures in fixtures/ are synthetic, shaped after the
Wazuh 4.14 API specification and OpenSearch aggregation responses.
"""
import base64
import copy
import json
import os
import re
import shutil
import socketserver
import ssl
import subprocess
import tempfile
import threading
import time
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

HERE = os.path.dirname(os.path.abspath(__file__))
FIXTURES = os.path.join(HERE, "fixtures")

API_USERNAME = "wazuh-wui"
API_PASSWORD = "api-Secret-Pa55"
INDEXER_USERNAME = "admin"
INDEXER_PASSWORD = "indexer-Secret-Pa55"

# Ask the server to close the connection without answering.
DROP = object()

TIMING = re.compile(
    r"^(wazuh_exporter_collect_duration_seconds\{[^}]*\}|wazuh_exporter_last_collect_timestamp_seconds) \S+$",
    re.MULTILINE,
)


def load_fixture(name):
    with open(os.path.join(FIXTURES, name), encoding="utf-8") as f:
        return json.load(f)


def normalize(exposition):
    """Zero the only values that depend on the clock."""
    return TIMING.sub(r"\1 0", exposition)


_OPENSSL_CONFIG = """\
[req]
distinguished_name = dn
prompt = no
[dn]
CN = placeholder
[ca]
basicConstraints = critical,CA:TRUE
keyUsage = critical,keyCertSign,cRLSign
subjectKeyIdentifier = hash
[server]
basicConstraints = critical,CA:FALSE
keyUsage = critical,digitalSignature
extendedKeyUsage = serverAuth
subjectAltName = DNS:localhost,IP:127.0.0.1,IP:::1
subjectKeyIdentifier = hash
authorityKeyIdentifier = keyid
"""


class Certificates:
    """Two unrelated throwaway CAs, each with a localhost server certificate, made with the openssl CLI."""

    def __init__(self, directory=None):
        if shutil.which("openssl") is None:
            raise RuntimeError("the tests need the openssl command to create synthetic certificates")
        if directory is None:
            directory = tempfile.mkdtemp(prefix="wazuh-exporter-test-")
        os.makedirs(directory, exist_ok=True)
        self.dir = directory
        self.ca, self.server_cert, self.server_key = self._make("trusted")
        self.other_ca, self.other_cert, self.other_key = self._make("untrusted")

    def _make(self, name):
        d = os.path.join(self.dir, name)
        os.mkdir(d)
        config = os.path.join(d, "openssl.cnf")
        with open(config, "w") as f:
            f.write(_OPENSSL_CONFIG)
        key = ["-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1", "-nodes"]
        for args in (
            ["req", "-config", config, "-x509", *key, "-keyout", "ca.key", "-out", "ca.pem", "-days", "3650",
             "-subj", f"/CN=wazuh-exporter test CA {name}", "-extensions", "ca"],
            ["req", "-config", config, "-new", *key, "-keyout", "server.key", "-out", "server.csr",
             "-subj", "/CN=localhost"],
            ["x509", "-req", "-in", "server.csr", "-CA", "ca.pem", "-CAkey", "ca.key", "-set_serial", "2",
             "-days", "3650", "-out", "server.pem", "-extfile", config, "-extensions", "server"],
        ):
            subprocess.run(["openssl", *args], cwd=d, check=True, capture_output=True)
        return tuple(os.path.join(d, f) for f in ("ca.pem", "server.pem", "server.key"))

    def cleanup(self):
        shutil.rmtree(self.dir, ignore_errors=True)


class Request:
    def __init__(self, method, path, query, headers, body):
        self.method, self.path, self.query, self.headers, self.body = method, path, query, headers, body

    def json(self):
        return json.loads(self.body)


class FakeServer:
    """A TLS HTTP server on 127.0.0.1 that records each request and hands it to app(request)."""

    def __init__(self, app, certfile, keyfile, port=0):
        self.app = app
        self.calls = []
        self.lock = threading.Lock()
        self.in_flight = 0
        self.max_in_flight = 0
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain(certfile, keyfile)
        fake = self

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                fake._handle(self)

            do_POST = do_GET

            def log_message(self, *args):
                pass

        class Server(ThreadingHTTPServer):
            daemon_threads = True

            def server_bind(self):
                socketserver.TCPServer.server_bind(self)
                self.server_name, self.server_port = "localhost", self.server_address[1]

            def finish_request(self, request, client_address):
                request.settimeout(10)
                try:
                    request = tls.wrap_socket(request, server_side=True)
                except OSError:  # e.g. a client that rejected the certificate
                    return
                try:
                    super().finish_request(request, client_address)
                finally:
                    request.close()

            def handle_error(self, request, client_address):
                pass

        self.httpd = Server(("127.0.0.1", port), Handler)
        self.port = self.httpd.server_address[1]
        self.url = f"https://127.0.0.1:{self.port}"
        threading.Thread(target=self.httpd.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True).start()

    def _handle(self, h):
        parts = urllib.parse.urlsplit(h.path)
        length = int(h.headers.get("Content-Length") or 0)
        req = Request(h.command, urllib.parse.unquote(parts.path),
                      dict(urllib.parse.parse_qsl(parts.query, keep_blank_values=True)),
                      h.headers, h.rfile.read(length) if length else b"")
        with self.lock:
            self.calls.append(req)
            self.in_flight += 1
            self.max_in_flight = max(self.max_in_flight, self.in_flight)
        try:
            status, payload = self.app(req)
        finally:
            with self.lock:
                self.in_flight -= 1
        if payload is DROP:
            h.close_connection = True
            return
        if isinstance(payload, bytes):
            body, ctype = payload, "application/octet-stream"
        elif isinstance(payload, str):
            body, ctype = payload.encode(), "text/plain"
        else:
            body, ctype = json.dumps(payload).encode(), "application/json"
        h.send_response(status)
        h.send_header("Content-Type", ctype)
        h.send_header("Content-Length", str(len(body)))
        h.end_headers()
        h.wfile.write(body)

    def paths(self, pattern=None):
        with self.lock:
            return [c.path for c in self.calls if pattern is None or re.fullmatch(pattern, c.path)]

    def reset(self):
        with self.lock:
            self.calls.clear()
            self.max_in_flight = 0

    def close(self):
        self.httpd.shutdown()
        self.httpd.server_close()


def _basic(username, password):
    return "Basic " + base64.b64encode(f"{username}:{password}".encode()).decode()


def _items(items):
    return {"data": {"affected_items": items, "total_affected_items": len(items), "total_failed_items": 0,
                     "failed_items": []}, "message": "ok", "error": 0}


class FakeManager:
    """The subset of the Wazuh manager API the exporter reads, served from a fixture dict.

    `overrides` maps a path regex to (status, payload) or to a callable(request) returning one;
    `gates` maps a path regex to a threading.Event the request waits for.
    """

    DETAIL = re.compile(r"/(?:agents/(?P<a>\d+)/(?P<section>daemons/stats|stats/agent|stats/logcollector)|sca/(?P<s>\d+))")
    SECTION_KEYS = {"daemons/stats": "daemons_stats", "stats/agent": "stats_agent",
                    "stats/logcollector": "stats_logcollector", None: "sca"}

    def __init__(self, data):
        self.data = data
        self.tokens = set()
        self.issued = 0
        self.overrides = {}
        self.gates = {}
        self.lock = threading.Lock()

    def expire_tokens(self):
        with self.lock:
            self.tokens.clear()

    def __call__(self, req):
        if req.path == "/security/user/authenticate":
            if req.method != "POST" or req.query.get("raw") != "true":
                return 405, {"title": "Method Not Allowed"}
            if req.headers.get("Authorization") != _basic(API_USERNAME, API_PASSWORD):
                return 401, {"title": "Unauthorized", "detail": "Invalid credentials"}
            with self.lock:
                self.issued += 1
                token = f"token-{self.issued}"
                self.tokens.add(token)
            return 200, token
        auth = req.headers.get("Authorization", "")
        with self.lock:
            valid = auth.startswith("Bearer ") and auth[7:] in self.tokens
        if not valid:
            return 401, {"title": "Unauthorized", "detail": "Invalid token"}
        for pattern, gate in list(self.gates.items()):
            if re.fullmatch(pattern, req.path):
                gate.wait(30)
        for pattern, override in list(self.overrides.items()):
            if re.fullmatch(pattern, req.path):
                return override(req) if callable(override) else override
        return self.route(req)

    def route(self, req):
        d, path = self.data, req.path
        simple = {"/manager/info": [d["info"]], "/manager/status": [d["status"]],
                  "/manager/configuration/validation": [d["validation"]],
                  "/manager/logs/summary": d["logs_summary"], "/manager/daemons/stats": d["daemons_stats"],
                  "/groups": d["groups"]}
        if path in simple:
            return 200, _items(simple[path])
        if path == "/agents/summary/status":
            return 200, {"data": d["agents_summary"], "error": 0}
        if path == "/agents/outdated":
            out = _items(d["outdated"][:int(req.query.get("limit", 500))])
            out["data"]["total_affected_items"] = len(d["outdated"])
            return 200, out
        if path == "/agents":
            offset, limit = int(req.query.get("offset", 0)), int(req.query.get("limit", 500))
            agents = d["agents"]
            out = _items(agents[offset:offset + limit])
            out["data"]["total_affected_items"] = d.get("agents_total", len(agents))
            return 200, out
        m = self.DETAIL.fullmatch(path)
        if m:
            details = d.get("agent_details", {})
            section = details.get(m["a"] or m["s"], details.get("default", {})).get(self.SECTION_KEYS[m["section"]], [])
            if isinstance(section, dict):
                return section["_status"], section["_body"]
            return 200, _items(section)
        return 404, {"title": "Not Found"}


class FakeIndexer:
    """OpenSearch _search over canned aggregation responses, honouring each terms aggregation's size."""

    EMPTY = {"took": 0, "timed_out": False, "_shards": {"total": 0, "successful": 0, "skipped": 0, "failed": 0},
             "hits": {"total": {"value": 0, "relation": "eq"}, "max_score": None, "hits": []}}

    def __init__(self, responses):
        self.responses = responses
        self.override = None
        self.bodies = []

    def __call__(self, req):
        if req.headers.get("Authorization") != _basic(INDEXER_USERNAME, INDEXER_PASSWORD):
            return 401, {"error": "Unauthorized"}
        m = re.fullmatch(r"/([^/]+)/_search", req.path)
        if req.method != "POST" or not m:
            return 405, {"error": "unsupported"}
        if req.query != {"ignore_unavailable": "true", "allow_no_indices": "true"}:
            return 400, {"error": "unexpected query string"}
        body = req.json()
        self.bodies.append((m[1], body))
        if self.override is not None:
            return self.override(req) if callable(self.override) else self.override
        resp = copy.deepcopy(self.responses.get(m[1], self.EMPTY))
        aggs = resp.get("aggregations") or {}
        for name, spec in (body.get("aggs") or {}).items():
            size = (spec.get("terms") or {}).get("size")
            if size is not None and name in aggs:
                aggs[name]["buckets"] = aggs[name]["buckets"][:size]
        return 200, resp


class Upstreams:
    """A fake manager and indexer over TLS, plus the exporter environment that points at them."""

    def __init__(self, certs, manager_data=None, indexer_data=None, indexer_cert="trusted", ports=(0, 0)):
        self.certs = certs
        self.manager = FakeManager(manager_data if manager_data is not None else load_fixture("manager.json"))
        self.indexer = FakeIndexer(indexer_data if indexer_data is not None else load_fixture("indexer.json"))
        cert, key = ((certs.server_cert, certs.server_key) if indexer_cert == "trusted"
                     else (certs.other_cert, certs.other_key))
        self.manager_server = FakeServer(self.manager, certs.server_cert, certs.server_key, ports[0])
        self.indexer_server = FakeServer(self.indexer, cert, key, ports[1])

    def env(self, **extra):
        env = {
            "WAZUH_API_URL": self.manager_server.url,
            "API_USERNAME": API_USERNAME,
            "API_PASSWORD": API_PASSWORD,
            "INDEXER_URL": self.indexer_server.url,
            "INDEXER_USERNAME": INDEXER_USERNAME,
            "INDEXER_PASSWORD": INDEXER_PASSWORD,
            "INDEXER_CA": self.certs.ca,
        }
        env.update(extra)
        return env

    def close(self):
        self.manager_server.close()
        self.indexer_server.close()


def main(argv):
    """test-image.sh helpers: `certs DIR` makes the certificates (needs openssl), `serve DIR` runs both fakes
    on the exporter's default ports, 55000 and 9200, until SIGTERM (no openssl needed)."""
    import signal
    import sys
    import types

    if len(argv) != 3 or argv[1] not in ("certs", "serve"):
        sys.exit(f"usage: {argv[0]} certs|serve DIR")
    directory = argv[2]
    if argv[1] == "certs":
        Certificates(directory)
        return
    trusted = os.path.join(directory, "trusted")
    certs = types.SimpleNamespace(ca=os.path.join(trusted, "ca.pem"), server_cert=os.path.join(trusted, "server.pem"),
                                  server_key=os.path.join(trusted, "server.key"))
    stop = []
    signal.signal(signal.SIGTERM, lambda *_: stop.append(True))
    upstreams = Upstreams(certs, ports=(55000, 9200))
    print("fakes ready", flush=True)
    while not stop:
        time.sleep(0.2)
    upstreams.close()


if __name__ == "__main__":
    import sys

    main(sys.argv)
