#!/usr/bin/env python3
"""E2E fixture: a fake live HLS origin plus a signed-webhook receiver.

HLS  : GET /live/index.m3u8, /live/segNNN.ts
       32s of media in 2s segments: 6s normal, 10s blackout, 10s silence, 6s
       normal. The playlist "goes live" at the first request and then publishes
       one more segment every 2s; after the last one it adds #EXT-X-ENDLIST.
       GET /reset restarts the live clock.
HOOK : POST /webhook   verifies X-Signature-256 and records the event
       GET  /events    returns all recorded events as a JSON array
"""
import hashlib
import hmac
import json
import os
import subprocess
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

SEG_SEC = 2
# (kind, seconds)
TIMELINE = [("normal", 6), ("black", 10), ("silent", 10), ("normal", 6)]
TOTAL = sum(s for _, s in TIMELINE)
N_SEG = TOTAL // SEG_SEC
WORKDIR = os.environ.get("FIXTURE_DIR", "/tmp/fixture")
SIGNING_KEY = os.environ.get("WEBHOOK_SIGNING_KEY", "").encode()

lock = threading.Lock()
started_at = None
events = []


def generate():
    os.makedirs(WORKDIR, exist_ok=True)
    black = [(a, a + s) for a, b, s in _spans("black")]
    silent = [(a, a + s) for a, b, s in _spans("silent")]
    vf = "testsrc2=s=320x240:r=10,format=yuv420p"
    for a, b in black:
        vf += f",drawbox=x=0:y=0:w=iw:h=ih:color=black:t=fill:enable='between(t,{a},{b})'"
    af = "sine=f=440:r=44100"
    for a, b in silent:
        af += f",volume=0:enable='between(t,{a},{b})':eval=frame"
    cmd = [
        "ffmpeg", "-y", "-loglevel", "error",
        "-f", "lavfi", "-i", f"{vf}",
        "-f", "lavfi", "-i", f"{af}",
        "-t", str(TOTAL),
        "-c:v", "libx264", "-preset", "veryfast", "-tune", "zerolatency", "-bf", "0", "-g", "20", "-keyint_min", "20",
        "-sc_threshold", "0", "-force_key_frames", f"expr:gte(t,n_forced*{SEG_SEC})",
        "-c:a", "aac", "-b:a", "64k", "-muxdelay", "0", "-muxpreload", "0",
        "-f", "hls", "-hls_time", str(SEG_SEC), "-hls_list_size", "0",
        "-hls_flags", "independent_segments",
        "-hls_segment_filename", os.path.join(WORKDIR, "seg%03d.ts"),
        os.path.join(WORKDIR, "source.m3u8"),
    ]
    subprocess.run(cmd, check=True)
    got = len([f for f in os.listdir(WORKDIR) if f.endswith(".ts")])
    if got != N_SEG:
        sys.exit(f"expected {N_SEG} segments, ffmpeg produced {got}")


def _spans(kind):
    t = 0
    for k, s in TIMELINE:
        if k == kind:
            yield t, t + s, s
        t += s


def playlist():
    global started_at
    with lock:
        if started_at is None:
            started_at = time.time()
        published = min(N_SEG, 1 + int((time.time() - started_at) / SEG_SEC))
    lines = [
        "#EXTM3U", "#EXT-X-VERSION:3", f"#EXT-X-TARGETDURATION:{SEG_SEC}",
        "#EXT-X-MEDIA-SEQUENCE:0",
    ]
    for i in range(published):
        lines += [f"#EXTINF:{SEG_SEC}.000,", f"seg{i:03d}.ts"]
    if published >= N_SEG:
        lines.append("#EXT-X-ENDLIST")
    return ("\n".join(lines) + "\n").encode()


class Handler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        sys.stderr.write("%s %s\n" % (self.command, self.path))

    def _send(self, code, body=b"", ctype="text/plain"):
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        global started_at
        if self.path == "/healthz":
            return self._send(200, b"ok")
        if self.path == "/live/index.m3u8":
            return self._send(200, playlist(), "application/vnd.apple.mpegurl")
        if self.path.startswith("/live/seg") and self.path.endswith(".ts"):
            name = os.path.basename(self.path)
            idx = int(name[3:6])
            with lock:
                ok = started_at is not None and idx <= int((time.time() - started_at) / SEG_SEC)
            if not ok:
                return self._send(404)
            with open(os.path.join(WORKDIR, name), "rb") as f:
                return self._send(200, f.read(), "video/mp2t")
        if self.path == "/reset":
            with lock:
                started_at = None
            return self._send(200, b"reset")
        if self.path == "/events":
            with lock:
                return self._send(200, json.dumps(events).encode(), "application/json")
        self._send(404)

    def do_POST(self):
        if self.path != "/webhook":
            return self._send(404)
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        ts = self.headers.get("X-Timestamp", "")
        sig = self.headers.get("X-Signature-256", "").removeprefix("sha256=")
        want = hmac.new(SIGNING_KEY, f"{ts}.".encode() + body, hashlib.sha256).hexdigest()
        if not hmac.compare_digest(sig, want):
            sys.stderr.write("invalid webhook signature\n")
            return self._send(401, b"bad signature")
        ev = json.loads(body)
        ev["_received_at"] = time.time()
        with lock:
            events.append(ev)
        self._send(200, b"ok")


if __name__ == "__main__":
    generate()
    print(f"generated {N_SEG} segments", flush=True)
    ThreadingHTTPServer(("", 8080), Handler).serve_forever()
