#!/usr/bin/env python3
"""
Lightweight Computer Use HTTP API for desktop-chrome sandbox.
Zero external dependencies (Python stdlib only).

Endpoints:
  GET  /healthz          - Readiness check (Xvfb + Chromium CDP + noVNC)
  GET  /info             - Screen resolution, ports, and active window info
  GET  /screenshot       - Returns PNG bytes (?format=base64 for JSON base64)
  POST /click            - {"x": 640, "y": 360, "button": 1}
  POST /double_click     - {"x": 640, "y": 360}
  POST /right_click      - {"x": 640, "y": 360}
  POST /move             - {"x": 640, "y": 360}
  POST /drag             - {"x1": 100, "y1": 100, "x2": 500, "y2": 500}
  POST /scroll           - {"x": 640, "y": 360, "delta": -3}  (neg=down, pos=up)
  POST /type             - {"text": "你好 Chrome", "enter": false} (UTF-8/Chinese safe)
  POST /key              - {"key": "Return"} or {"key": "ctrl+l"}
  POST /open_url         - {"url": "https://example.com"} (via address bar or CDP)
"""

import base64
import json
import os
import socket
import subprocess
import tempfile
import threading
import urllib.parse
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

DISPLAY = os.environ.get("DISPLAY", ":99")
PORT = int(os.environ.get("DESKTOP_API_PORT", "8080"))
CDP_PORT = int(os.environ.get("CDP_PORT", "9222"))
CDP_INTERNAL_PORT = int(os.environ.get("CDP_INTERNAL_PORT", "9223"))
NOVNC_PORT = int(os.environ.get("NOVNC_PORT", "6080"))
SCREEN_W = int(os.environ.get("SCREEN_WIDTH", "1280"))
SCREEN_H = int(os.environ.get("SCREEN_HEIGHT", "720"))

ENV = os.environ.copy()
ENV["DISPLAY"] = DISPLAY


def _pipe_socket(src, dst):
    try:
        while True:
            data = src.recv(65536)
            if not data:
                break
            dst.sendall(data)
    except Exception:
        pass
    finally:
        for s in (src, dst):
            try:
                s.shutdown(socket.SHUT_RDWR)
            except Exception:
                pass
            try:
                s.close()
            except Exception:
                pass


def start_cdp_proxy(listen_port, target_port):
    """Transparent TCP proxy 0.0.0.0:9222 -> 127.0.0.1:9223 for Chromium CDP (HTTP + WS)."""
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind(("0.0.0.0", listen_port))
    srv.listen(64)

    def _accept_loop():
        while True:
            try:
                client, _ = srv.accept()
                upstream = socket.create_connection(("127.0.0.1", target_port), timeout=5)
                threading.Thread(target=_pipe_socket, args=(client, upstream), daemon=True).start()
                threading.Thread(target=_pipe_socket, args=(upstream, client), daemon=True).start()
            except Exception:
                try:
                    client.close()
                except Exception:
                    pass

    threading.Thread(target=_accept_loop, daemon=True).start()


def run_cmd(args, input_bytes=None, timeout=15):
    return subprocess.run(
        args,
        input=input_bytes,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=ENV,
        timeout=timeout,
        check=True,
    )


def cdp_ready():
    try:
        with urllib.request.urlopen(f"http://127.0.0.1:{CDP_INTERNAL_PORT}/json/version", timeout=1.5) as resp:
            return resp.status == 200
    except Exception:
        return False


def take_screenshot():
    with tempfile.NamedTemporaryFile(suffix=".png", delete=False) as tf:
        path = tf.name
    try:
        run_cmd(["scrot", "-o", path], timeout=10)
        with open(path, "rb") as f:
            return f.read()
    finally:
        try:
            os.remove(path)
        except OSError:
            pass


def type_text_utf8(text, press_enter=False):
    # Pure ASCII can use xdotool directly; non-ASCII (e.g. Chinese) uses xclip + Ctrl+V
    if all(32 <= ord(ch) <= 126 for ch in text):
        run_cmd(["xdotool", "type", "--clearmodifiers", "--delay", "12", "--", text])
    else:
        proc = subprocess.Popen(
            ["xclip", "-selection", "clipboard", "-i"],
            stdin=subprocess.PIPE,
            env=ENV,
        )
        proc.communicate(input=text.encode("utf-8"), timeout=5)
        run_cmd(["xdotool", "key", "--clearmodifiers", "ctrl+v"])
    if press_enter:
        run_cmd(["xdotool", "key", "--clearmodifiers", "Return"])


class DesktopHandler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        return  # Keep stdout clean

    def _send_json(self, code, payload):
        body = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _read_json(self):
        length = int(self.headers.get("Content-Length", "0"))
        if length <= 0:
            return {}
        raw = self.rfile.read(length)
        return json.loads(raw.decode("utf-8"))

    def do_GET(self):
        parsed = urllib.parse.urlparse(self.path)
        qs = urllib.parse.parse_qs(parsed.query)

        if parsed.path == "/healthz":
            x_ok = os.path.exists(f"/tmp/.X11-unix/X{DISPLAY.lstrip(':')}")
            c_ok = cdp_ready()
            code = 200 if (x_ok and c_ok) else 503
            self._send_json(code, {"ok": code == 200, "xvfb": x_ok, "cdp": c_ok})
            return

        if parsed.path == "/info":
            self._send_json(
                200,
                {
                    "display": DISPLAY,
                    "width": SCREEN_W,
                    "height": SCREEN_H,
                    "novnc_port": NOVNC_PORT,
                    "cdp_port": CDP_PORT,
                    "desktop_api_port": PORT,
                    "cdp_ready": cdp_ready(),
                },
            )
            return

        if parsed.path == "/screenshot":
            try:
                png = take_screenshot()
                if qs.get("format", [""])[0] == "base64":
                    self._send_json(
                        200,
                        {
                            "width": SCREEN_W,
                            "height": SCREEN_H,
                            "mime": "image/png",
                            "data": base64.b64encode(png).decode("ascii"),
                        },
                    )
                else:
                    self.send_response(200)
                    self.send_header("Content-Type", "image/png")
                    self.send_header("Content-Length", str(len(png)))
                    self.end_headers()
                    self.wfile.write(png)
            except Exception as exc:
                self._send_json(500, {"error": str(exc)})
            return

        self._send_json(404, {"error": "not found"})

    def do_POST(self):
        parsed = urllib.parse.urlparse(self.path)
        try:
            body = self._read_json()
        except Exception as exc:
            self._send_json(400, {"error": f"invalid json: {exc}"})
            return

        try:
            if parsed.path == "/click":
                x, y = int(body["x"]), int(body["y"])
                btn = str(int(body.get("button", 1)))
                run_cmd(["xdotool", "mousemove", "--sync", str(x), str(y), "click", btn])
            elif parsed.path == "/double_click":
                x, y = int(body["x"]), int(body["y"])
                run_cmd(["xdotool", "mousemove", "--sync", str(x), str(y), "click", "--repeat", "2", "--delay", "80", "1"])
            elif parsed.path == "/right_click":
                x, y = int(body["x"]), int(body["y"])
                run_cmd(["xdotool", "mousemove", "--sync", str(x), str(y), "click", "3"])
            elif parsed.path == "/move":
                x, y = int(body["x"]), int(body["y"])
                run_cmd(["xdotool", "mousemove", "--sync", str(x), str(y)])
            elif parsed.path == "/drag":
                x1, y1, x2, y2 = int(body["x1"]), int(body["y1"]), int(body["x2"]), int(body["y2"])
                run_cmd(["xdotool", "mousemove", "--sync", str(x1), str(y1), "mousedown", "1", "mousemove", "--sync", str(x2), str(y2), "mouseup", "1"])
            elif parsed.path == "/scroll":
                x, y = int(body.get("x", SCREEN_W // 2)), int(body.get("y", SCREEN_H // 2))
                delta = int(body.get("delta", -3))
                btn = "4" if delta > 0 else "5"
                clicks = str(max(1, abs(delta)))
                run_cmd(["xdotool", "mousemove", "--sync", str(x), str(y), "click", "--repeat", clicks, "--delay", "40", btn])
            elif parsed.path == "/type":
                type_text_utf8(str(body.get("text", "")), bool(body.get("enter", False)))
            elif parsed.path == "/key":
                key = str(body["key"])
                run_cmd(["xdotool", "key", "--clearmodifiers", key])
            elif parsed.path == "/open_url":
                url = str(body["url"])
                run_cmd(["xdotool", "key", "--clearmodifiers", "ctrl+l"])
                type_text_utf8(url, press_enter=True)
            else:
                self._send_json(404, {"error": "not found"})
                return

            self._send_json(200, {"ok": True})
        except KeyError as exc:
            self._send_json(400, {"error": f"missing field: {exc}"})
        except Exception as exc:
            self._send_json(500, {"error": str(exc)})


if __name__ == "__main__":
    start_cdp_proxy(CDP_PORT, CDP_INTERNAL_PORT)
    server = ThreadingHTTPServer(("0.0.0.0", PORT), DesktopHandler)
    print(f"[desktop-api] listening on :{PORT}, cdp-proxy :{CDP_PORT}->127.0.0.1:{CDP_INTERNAL_PORT} (DISPLAY={DISPLAY}, {SCREEN_W}x{SCREEN_H})", flush=True)
    server.serve_forever()
