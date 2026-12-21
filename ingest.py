#!/usr/bin/env python3
"""One-shot ingest: accept POST body, save to /root/.lightvela/gateway_key (600)."""
import http.server
import os

OUT = '/root/.lightvela/gateway_key'


class H(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        n = int(self.headers.get('content-length') or 0)
        body = self.rfile.read(n) if n else b''
        if body:
            fd = os.open(OUT, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
            with os.fdopen(fd, 'wb') as f:
                f.write(body.strip() + b'\n')
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b'ok %d bytes\n' % len(body))
        else:
            self.send_response(400)
            self.end_headers()
            self.wfile.write(b'empty\n')

    def log_message(self, *a):
        pass


http.server.HTTPServer(('127.0.0.1', 20999), H).serve_forever()
