import http.client
import json
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer

from purge_cloudflare_cache import edge_prefixes, run


ZONE_ID = "023e105f4ecef8ad9ca31a8372d0c353"
TOKEN = "local-test-token"


class PurgeScopeTest(unittest.TestCase):
    # Invalidate Cache must map its SQLite LIKE patterns to the route families
    # in the Cloudflare cache rule even if the origin has already lost its rows.
    def test_only_matching_edge_families(self):
        cases = (
            ("pkg:typing-extensions", ["pypx.app/api/packages/"]),
            ("POPULAR:12", ["pypx.app/api/popular"]),
            ("p_g:requests", ["pypx.app/api/packages/"]),
            ("%ular:12", ["pypx.app/api/popular"]),
            ("%:requests", ["pypx.app/api/packages/"]),
            ("pop", ["pypx.app/api/popular"]),
            ("p%:", ["pypx.app/api/packages/", "pypx.app/api/popular"]),
            ("%", ["pypx.app/api/packages/", "pypx.app/api/popular"]),
            ("stats:", []),
            ("raw:requests", []),
            ("changelog:", []),
        )
        for prefix, expected in cases:
            with self.subTest(prefix=prefix):
                self.assertEqual(edge_prefixes(prefix), expected)

    def test_preflight_protects_origin_purges_without_requiring_cloudflare_for_stats(
        self,
    ):
        with self.assertRaisesRegex(ValueError, "Invalid cache key prefix"):
            run("pkg:requests\nstats:", "", "", check_only=True)
        with self.assertRaisesRegex(ValueError, "CLOUDFLARE_ZONE_ID"):
            run("pkg:", "", TOKEN, check_only=True)
        with self.assertRaisesRegex(ValueError, "CLOUDFLARE_CACHE_PURGE_TOKEN"):
            run("popular:", ZONE_ID, "", check_only=True)
        self.assertEqual(
            run("stats:", "", "", check_only=False, connect=None),
            "No Cloudflare-cached API routes match this cache key prefix.",
        )
        self.assertEqual(
            run("%", ZONE_ID, TOKEN, check_only=True, connect=None),
            "Cloudflare cache purge settings are present.",
        )


class PurgeRequestTest(unittest.TestCase):
    def setUp(self):
        self.requests = []
        test = self

        class Handler(BaseHTTPRequestHandler):
            def do_POST(self):
                request = self.rfile.read(int(self.headers["Content-Length"]))
                test.requests.append(
                    (self.path, self.headers["Authorization"], json.loads(request))
                )
                status, response = test.response
                self.send_response(status)
                self.send_header("Content-Length", str(len(response)))
                self.end_headers()
                self.wfile.write(response)

            def log_message(self, *_args):
                pass

        self.server = HTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=self.server.serve_forever)
        thread.start()
        self.addCleanup(self.server.server_close)
        self.addCleanup(thread.join)
        self.addCleanup(self.server.shutdown)

    def connect(self, _host, *, timeout):
        return http.client.HTTPConnection(
            "127.0.0.1", self.server.server_port, timeout=timeout
        )

    def test_purge_posts_both_families_in_one_authenticated_request(self):
        self.response = (
            200,
            b'{"success":true,"result":{"id":"023e105f4ecef8ad9ca31a8372d0c353"}}',
        )
        self.assertIn(
            "Purged Cloudflare cache",
            run("%", ZONE_ID, TOKEN, check_only=False, connect=self.connect),
        )
        self.assertEqual(
            self.requests,
            [
                (
                    f"/client/v4/zones/{ZONE_ID}/purge_cache",
                    f"Bearer {TOKEN}",
                    {"prefixes": ["pypx.app/api/packages/", "pypx.app/api/popular"]},
                )
            ],
        )

    def test_purge_reports_rejections_without_printing_the_response(self):
        for status, response, message in (
            (
                403,
                b'{"success":false,"errors":[{"code":10000,"message":"Authentication error"}]}',
                "HTTP 403",
            ),
            (
                200,
                b'{"success":false,"errors":[{"code":10000,"message":"Authentication error"}]}',
                "did not confirm",
            ),
            (200, b"<html>Bad gateway</html>", "invalid JSON"),
        ):
            with self.subTest(status=status, message=message):
                self.response = status, response
                with self.assertRaisesRegex(ValueError, message) as failure:
                    run(
                        "popular:",
                        ZONE_ID,
                        TOKEN,
                        check_only=False,
                        connect=self.connect,
                    )
                self.assertNotIn(response.decode(), str(failure.exception))


if __name__ == "__main__":
    unittest.main()
