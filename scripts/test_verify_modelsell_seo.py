import subprocess
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path


class ModelDetailCheck(unittest.TestCase):
    def test_category_and_foreign_detail_before_model(self):
        requested = []
        detail = "/pricing/vendor%2Fmodel"

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                origin = f"http://127.0.0.1:{self.server.server_port}"
                requested.append(self.path)
                pages = {
                    "/": f'AI Model APIs, Pricing &amp; Access rel="canonical" href="{origin}/"',
                    "/robots.txt": f"Sitemap: {origin}/sitemap.xml",
                    "/sitemap.xml": (
                        '<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">'
                        f"<url><loc>{origin}/pricing/categories/text</loc></url>"
                        f"<url><loc>https://example.invalid{detail}</loc></url>"
                        f"<url><loc>{origin}{detail}</loc></url></urlset>"
                    ),
                    detail: (
                        f'API Pricing &amp; Access API pricing</h2> $1 per request '
                        f'API endpoints rel="canonical" href="{origin}{detail}"'
                        if self.server.valid_detail else "missing model metadata"
                    ),
                }
                self.send_response(200 if self.path in pages else 404)
                self.send_header("Content-Type", {
                    "/robots.txt": "text/plain", "/sitemap.xml": "application/xml",
                }.get(self.path, "text/html"))
                self.end_headers()
                if self.command == "GET":
                    self.wfile.write(pages.get(self.path, 'name="robots" content="noindex, nofollow"').encode())

            do_HEAD = do_GET

            def log_message(self, *args):
                pass

        with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
            thread = threading.Thread(target=server.serve_forever)
            thread.start()
            try:
                for valid in (True, False):
                    server.valid_detail = valid
                    proc = subprocess.run([
                        "bash", Path(__file__).with_name("verify-modelsell-seo.sh"),
                        f"http://127.0.0.1:{server.server_port}",
                    ], capture_output=True, text=True)
                    self.assertEqual(proc.returncode, 0 if valid else 1, proc.stderr)
                    self.assertIn(detail, requested)
                    self.assertNotIn("/pricing/categories/text", requested)
                    if not valid:
                        self.assertIn("no API pricing title", proc.stderr)
                    requested.clear()
            finally:
                server.shutdown()
                thread.join()


if __name__ == "__main__":
    unittest.main()
