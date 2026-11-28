#!/usr/bin/env python3
import json
import os
from datetime import datetime, timezone
from pathlib import Path
import subprocess
import tempfile
import unittest


SCRIPT = Path(__file__).with_name("next-version.sh")


class NextVersionTest(unittest.TestCase):
    def allocate(self, pages, *arguments, tag_status=404):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "pages.json").write_text(json.dumps(pages))
            curl = root / "curl"
            curl.write_text("""#!/usr/bin/env python3
import json, os, sys
args = sys.argv[1:]
url = args[-1]
output = args[args.index('-o') + 1]
if url.endswith('/auth/token'):
    sys.stdin.read()
    status, body = 200, {'access_token': 'test-token'}
elif '/tags?' in url:
    page = 1 if 'page=2' not in url else 2
    status, body = 200, json.load(open(os.environ['PAGES']))[str(page)]
else:
    status, body = int(os.environ['TAG_STATUS']), {}
if output != '/dev/null':
    with open(output, 'w') as f:
        json.dump(body, f)
print(status, end='')
""")
            curl.chmod(0o755)
            env = dict(os.environ, PATH=f"{root}:{os.environ['PATH']}",
                       PAGES=str(root / "pages.json"), TAG_STATUS=str(tag_status),
                       DOCKERHUB_USERNAME="test", DOCKERHUB_TOKEN="test")
            return subprocess.run(
                ["bash", str(SCRIPT), "example/nextcloud", *arguments],
                env=env, text=True, capture_output=True, check=False,
            )

    def test_upstream_first_release_and_rebuilds(self):
        for names, expected in [
            ([], "34.0.6"),
            (["34.0.6"], "34.0.6.1"),
            (["34.0.6.1", "34.0.6.12", "34.0.60.99", "34.0.6.13-arm64"], "34.0.6.13"),
        ]:
            with self.subTest(names=names):
                result = self.allocate({"1": {"results": [{"name": n} for n in names], "next": None}},
                                       "--upstream", "34.0.6")
                self.assertEqual((result.returncode, result.stdout.strip()), (0, expected), result.stderr)

    def test_pagination_and_architecture_stream(self):
        pages = {
            "1": {"results": [{"name": "34.0.6-arm64"}],
                  "next": "https://hub.docker.com/v2/repositories/example/nextcloud/tags?page=2"},
            "2": {"results": [{"name": "34.0.6.8-arm64"}, {"name": "34.0.6.20"}], "next": None},
        }
        result = self.allocate(pages, "arm64", "--upstream", "34.0.6")
        self.assertEqual((result.returncode, result.stdout.strip()), (0, "34.0.6.9"), result.stderr)

    def test_upstream_variant_first_release_and_rebuilds(self):
        upstream = "35.0.2-fpm-alpine"
        for names, arch, expected in [
            ([], None, upstream),
            ([upstream], None, f"{upstream}.1"),
            ([upstream, f"{upstream}.2", f"{upstream}.12", "35.0.2-fpm-alpine3.24.99",
              f"{upstream}.13-arm64"], None, f"{upstream}.13"),
            ([f"{upstream}-arm64", f"{upstream}.4-arm64", f"{upstream}.20"],
             "arm64", f"{upstream}.5"),
        ]:
            with self.subTest(names=names, arch=arch):
                pages = {"1": {"results": [{"name": n} for n in names], "next": None}}
                args = ([arch] if arch else []) + ["--upstream", upstream]
                result = self.allocate(pages, *args)
                self.assertEqual((result.returncode, result.stdout.strip()), (0, expected), result.stderr)

    def test_rejects_too_long_resulting_tag(self):
        upstream = "35.0.2-" + "a" * 120
        pages = {"1": {"results": [{"name": upstream}], "next": None}}
        result = self.allocate(pages, "--upstream", upstream)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("exceeds 128 characters", result.stderr)

    def test_calendar_stream_still_increments(self):
        today = datetime.now(timezone.utc).strftime("%Y.%m.%d")
        pages = {"1": {"results": [{"name": f"{today}.2"}, {"name": f"{today}.4-arm64"}], "next": None}}
        result = self.allocate(pages)
        self.assertEqual((result.returncode, result.stdout.strip()), (0, f"{today}.3"), result.stderr)

    def test_rejects_bad_listing_and_existing_tag(self):
        for pages, status in [
            ({"1": {"results": []}}, 404),
            ({"1": {"results": [], "next": None}}, 200),
        ]:
            result = self.allocate(pages, "--upstream", "34.0.6", tag_status=status)
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(result.stdout, "")

    def test_rejects_unsupported_upstream_tag(self):
        result = self.allocate({}, "--upstream", "34-apache")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stdout, "")


if __name__ == "__main__":
    unittest.main()
