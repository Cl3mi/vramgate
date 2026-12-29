"""Webhook receiver of the compose test (test/compose/run.sh): prints the
body of every POST as one JSON line on stdout, where run.sh reads it with
docker logs, and answers 200. Alertmanager posts its notifications here
once the test has written this URL into alertmanager_webhook_url."""

import http.server
import json


class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        print(json.dumps(json.loads(body), separators=(",", ":")), flush=True)
        self.send_response(200)
        self.end_headers()

    def log_message(self, *args):
        pass


http.server.ThreadingHTTPServer(("0.0.0.0", 8080), Handler).serve_forever()
