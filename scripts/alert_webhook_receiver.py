#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§B04-20261220 Alertmanager webhook receiver (127.0.0.1:9095/quant-alerts).

Listens only on loopback, verifies `Authorization: Bearer <token>` against
`/etc/quant/alert_webhook.token` (0600, never logged), appends redacted alert
records to a JSONL log (default /var/log/quant/alerts.jsonl) and returns 200.
No third-party dependencies. Does not print or persist any credential.
"""
import argparse
import json
import os
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

DEFAULT_BIND = "127.0.0.1"
DEFAULT_PORT = 9095
DEFAULT_PATH = "/quant-alerts"
DEFAULT_TOKEN_FILE = "/etc/quant/alert_webhook.token"
DEFAULT_LOG = "/var/log/quant/alerts.jsonl"


def _token_from_file(path):
    try:
        return Path(path).read_text(encoding="utf-8").strip()
    except OSError:
        return ""


def make_handler(token, log_path, path):
    class Handler(BaseHTTPRequestHandler):
        server_version = "quant-alert-relay"

        def log_message(self, fmt, *args):  # keep journal quiet; alerts go to JSONL
            return

        def _json(self, code, payload):
            body = json.dumps(payload, ensure_ascii=False).encode("utf-8")
            self.send_response(code)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def do_GET(self):
            if self.path == "/healthz":
                self._json(200, {"ok": True})
                return
            self._json(404, {"error": "not_found"})

        def do_POST(self):
            if self.path.split("?", 1)[0] != path:
                self._json(404, {"error": "not_found"})
                return
            if not token:
                self._json(503, {"error": "token_not_configured"})
                return
            auth = self.headers.get("Authorization", "")
            if auth != "Bearer " + token:
                self._json(401, {"error": "unauthorized"})
                return
            try:
                n = int(self.headers.get("Content-Length") or 0)
            except ValueError:
                n = 0
            if n <= 0 or n > 2 * 1024 * 1024:
                self._json(400, {"error": "bad_length"})
                return
            raw = self.rfile.read(n)
            try:
                payload = json.loads(raw.decode("utf-8"))
            except Exception:
                self._json(400, {"error": "bad_json"})
                return
            alerts = payload.get("alerts") if isinstance(payload, dict) else None
            if not isinstance(alerts, list):
                alerts = []
            rec = {
                "received_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
                "receiver": payload.get("receiver") if isinstance(payload, dict) else None,
                "status": payload.get("status") if isinstance(payload, dict) else None,
                "alerts": [
                    {
                        "status": a.get("status"),
                        "labels": a.get("labels") or {},
                        "annotations": a.get("annotations") or {},
                        "startsAt": a.get("startsAt"),
                        "endsAt": a.get("endsAt"),
                    }
                    for a in alerts
                    if isinstance(a, dict)
                ],
            }
            try:
                lp = Path(log_path)
                lp.parent.mkdir(parents=True, exist_ok=True)
                with lp.open("a", encoding="utf-8") as fh:
                    fh.write(json.dumps(rec, ensure_ascii=False) + "\n")
            except OSError as e:
                self._json(500, {"error": "log_write_failed", "detail": str(e)})
                return
            self._json(200, {"ok": True, "alerts": len(rec["alerts"])})

    return Handler


def run(bind, port, token, log_path, path):
    srv = ThreadingHTTPServer((bind, port), make_handler(token, log_path, path))
    srv.serve_forever()


def selftest():
    import tempfile
    import urllib.error
    import urllib.request

    with tempfile.TemporaryDirectory() as td:
        token = "selftest-token-value"
        logp = os.path.join(td, "alerts.jsonl")
        srv = ThreadingHTTPServer(("127.0.0.1", 0), make_handler(token, logp, DEFAULT_PATH))
        port = srv.server_address[1]
        th = threading.Thread(target=srv.serve_forever, daemon=True)
        th.start()
        try:
            url = f"http://127.0.0.1:{port}{DEFAULT_PATH}"
            body = json.dumps({"receiver": "default", "status": "firing",
                               "alerts": [{"status": "firing", "labels": {"alertname": "QuantDown"}}]}).encode()
            req = urllib.request.Request(url, data=body, method="POST",
                                         headers={"Content-Type": "application/json"})
            try:
                urllib.request.urlopen(req, timeout=3)
                raise AssertionError("missing bearer token must be rejected")
            except urllib.error.HTTPError as e:
                assert e.code == 401, e.code
            req = urllib.request.Request(url, data=body, method="POST",
                                         headers={"Content-Type": "application/json",
                                                  "Authorization": "Bearer " + token})
            with urllib.request.urlopen(req, timeout=3) as resp:
                assert resp.status == 200
                out = json.loads(resp.read().decode())
                assert out["ok"] is True and out["alerts"] == 1
            recs = Path(logp).read_text(encoding="utf-8").strip().splitlines()
            assert len(recs) == 1
            rec = json.loads(recs[0])
            assert rec["alerts"][0]["labels"]["alertname"] == "QuantDown"
            assert token not in Path(logp).read_text(encoding="utf-8")
        finally:
            srv.shutdown()
    print("ALERT_WEBHOOK_SELFTEST_OK")
    return 0


def main(argv):
    ap = argparse.ArgumentParser(description="Alertmanager webhook receiver")
    ap.add_argument("--bind", default=os.environ.get("QUANT_ALERT_BIND", DEFAULT_BIND))
    ap.add_argument("--port", type=int, default=int(os.environ.get("QUANT_ALERT_PORT", DEFAULT_PORT)))
    ap.add_argument("--path", default=os.environ.get("QUANT_ALERT_PATH", DEFAULT_PATH))
    ap.add_argument("--token-file", default=os.environ.get("QUANT_ALERT_TOKEN_FILE", DEFAULT_TOKEN_FILE))
    ap.add_argument("--log", default=os.environ.get("QUANT_ALERT_LOG", DEFAULT_LOG))
    ap.add_argument("--selftest", action="store_true")
    args = ap.parse_args(argv)
    if args.selftest:
        return selftest()
    token = _token_from_file(args.token_file)
    if not token:
        print("ALERT_WEBHOOK_FATAL: token file missing or empty", file=sys.stderr)
        return 2
    run(args.bind, args.port, token, args.log, args.path)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
