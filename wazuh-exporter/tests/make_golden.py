#!/usr/bin/env python3
"""Regenerate fixtures/baseline.prom from the original k8s-infra exporter script.

    python3 wazuh-exporter/tests/make_golden.py <k8s-infra>/apps/wazuh/config/wazuh-exporter.py

Run once, when the fixtures change: the output is the compatibility baseline the tests compare
against, so it must come from the original program, not from wazuh_exporter.py. CI never runs this.
Timing values are zeroed (see fakes.normalize).
"""
import importlib.util
import os
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import fakes  # noqa: E402


def main(script):
    certs = fakes.Certificates()
    upstreams = fakes.Upstreams(certs)
    try:
        # The script reads its configuration and creates its collector at import time.
        os.environ.update(upstreams.env())
        spec = importlib.util.spec_from_file_location("wazuh_exporter_baseline", script)
        baseline = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(baseline)
        baseline.COLLECTOR.collect()
        out = fakes.normalize(baseline.COLLECTOR.snapshot)
    finally:
        upstreams.close()
        certs.cleanup()
    with open(os.path.join(fakes.FIXTURES, "baseline.prom"), "w", encoding="utf-8", newline="\n") as f:
        f.write(out)
    print(f"wrote {len(out.splitlines())} lines", file=sys.stderr)


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit(f"usage: {sys.argv[0]} <path to the original wazuh-exporter.py>")
    main(sys.argv[1])
