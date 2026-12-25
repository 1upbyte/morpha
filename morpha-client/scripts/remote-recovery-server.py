"""Host-side HTTP fixture that stays alive when the Android app process is killed."""
import argparse
import hashlib
import json
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

parser = argparse.ArgumentParser()
parser.add_argument("--apk", required=True)
parser.add_argument("--certificate", required=True)
parser.add_argument("--port", type=int, required=True)
parser.add_argument("--state-dir", required=True)
args = parser.parse_args()
apk = Path(args.apk).read_bytes()
state = Path(args.state_dir)
job_id = "fedcba9876543210fedcba9876543210"
request = None


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def reply(self, code, body, content_type="application/json"):
        self.send_response(code)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
        self.wfile.flush()

    def handle_request(self):
        global request
        if self.headers.get("Authorization") != "Bearer recovery-token":
            self.reply(401, b'{"error":"unauthorized"}')
            return
        if self.command == "POST" and self.path == "/v1/builds":
            request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        ready = (state / "ready").exists()
        job = {"id": job_id, "status": "succeeded" if ready else "queued", "request": request}
        if ready:
            job["result"] = {
                "package_name": "app.morpha.fixture", "version": "2.0",
                "sha256": hashlib.sha256(apk).hexdigest(), "size": len(apk),
                "signing_certificate_sha256": args.certificate, "engine": "recovery-integration",
                "applied_patches": ["Integration patch"],
            }
        if self.command == "POST":
            body = {"job": job, "reused": False}
        elif self.path == f"/v1/builds/{job_id}/apk" and ready:
            self.reply(200, apk, "application/vnd.android.package-archive")
            (state / "downloaded").touch()
            return
        elif self.path == f"/v1/builds/{job_id}":
            body = job
        else:
            self.reply(404, b'{"error":"not found"}')
            return
        self.reply(200, json.dumps(body).encode())

    do_GET = handle_request
    do_POST = handle_request


ThreadingHTTPServer(("127.0.0.1", args.port), Handler).serve_forever()
