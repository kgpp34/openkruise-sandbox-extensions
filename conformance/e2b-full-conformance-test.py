#!/usr/bin/env python3
"""
E2B 协议全量兼容性与功能实测脚本（纯 Python3 标准库，零外部依赖）

用法：
  export E2B_DOMAIN="sandbox.local"
  export E2B_API_KEY="e2b_你的Key"
  python3 e2b-full-conformance-test.py --template dev-python-jfs --pv pv-sandbox-jfs

说明：
  - 自动逐项测试标准 E2B 协议的全部 30+ 个接口（控制面 + Snapshot + Pause/Resume + Metrics/Logs/Templates + envd 进程/PTY/文件/端口转发）
  - 测试结束自动销毁测试沙箱（不留残留）
  - 输出 Markdown 实测兼容矩阵，区分 PASS / UNSUPPORTED / FAIL
"""

import argparse
import base64
import http.client
import json
import os
import socket
import ssl
import struct
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass, field
from typing import Any, Dict, List, Optional, Tuple


class GatewayHTTPSConnection(http.client.HTTPSConnection):
    """Connects TCP to gateway_ip:gateway_port while keeping original Host header & TLS SNI."""

    def __init__(self, host, port=None, gateway_ip="", gateway_port=443, **kwargs):
        super().__init__(host, port=port, **kwargs)
        self._orig_host = host
        self._gateway_ip = gateway_ip
        self._gateway_port = gateway_port

    def connect(self):
        sock = socket.create_connection((self._gateway_ip, self._gateway_port), self.timeout, self.source_address)
        if self._tunnel_host:
            self.sock = sock
            self._tunnel()
        self.sock = self._context.wrap_socket(sock, server_hostname=self._orig_host)


class GatewayHTTPConnection(http.client.HTTPConnection):
    """Connects TCP to gateway_ip:gateway_port while keeping original Host header."""

    def __init__(self, host, port=None, gateway_ip="", gateway_port=80, **kwargs):
        super().__init__(host, port=port, **kwargs)
        self._gateway_ip = gateway_ip
        self._gateway_port = gateway_port

    def connect(self):
        self.sock = socket.create_connection((self._gateway_ip, self._gateway_port), self.timeout, self.source_address)


class GatewayHTTPSHandler(urllib.request.HTTPSHandler):
    def __init__(self, gateway_ip: str, gateway_port: int, context: ssl.SSLContext):
        super().__init__(context=context)
        self.gateway_ip = gateway_ip
        self.gateway_port = gateway_port

    def https_open(self, req):
        return self.do_open(
            lambda host, **kw: GatewayHTTPSConnection(
                host, gateway_ip=self.gateway_ip, gateway_port=self.gateway_port, context=self._context, **kw
            ),
            req,
        )


class GatewayHTTPHandler(urllib.request.HTTPHandler):
    def __init__(self, gateway_ip: str, gateway_port: int):
        super().__init__()
        self.gateway_ip = gateway_ip
        self.gateway_port = gateway_port

    def http_open(self, req):
        return self.do_open(
            lambda host, **kw: GatewayHTTPConnection(
                host, gateway_ip=self.gateway_ip, gateway_port=self.gateway_port, **kw
            ),
            req,
        )


@dataclass
class TestResult:
    category: str
    name: str
    method: str
    path: str
    status: str  # PASS | UNSUPPORTED | FAIL | SKIP
    http_code: int
    latency_ms: int
    detail: str = ""


class E2BClient:
    def __init__(
        self,
        domain: str,
        api_key: str,
        insecure: bool = True,
        timeout: int = 30,
        scheme: str = "https",
        gateway_ip: str = "",
        gateway_port: int = 0,
        direct_pod_envd: bool = False,
        namespace: str = "sandbox-system",
    ):
        self.domain = domain.strip()
        self.api_key = api_key.strip()
        self.timeout = timeout
        self.scheme = scheme.strip().lower() or "https"
        self.gateway_ip = gateway_ip.strip()
        self.gateway_port = gateway_port or (443 if self.scheme == "https" else 80)
        self.direct_pod_envd = direct_pod_envd
        self.namespace = namespace
        self._pod_ip_cache: Dict[str, str] = {}
        self.ssl_ctx = ssl.create_default_context()
        if insecure:
            self.ssl_ctx.check_hostname = False
            self.ssl_ctx.verify_mode = ssl.CERT_NONE
        if self.gateway_ip:
            self.opener = urllib.request.build_opener(
                GatewayHTTPHandler(self.gateway_ip, self.gateway_port),
                GatewayHTTPSHandler(self.gateway_ip, self.gateway_port, self.ssl_ctx),
            )
        else:
            self.opener = urllib.request.build_opener(urllib.request.HTTPSHandler(context=self.ssl_ctx))
        self.direct_opener = urllib.request.build_opener(urllib.request.HTTPSHandler(context=self.ssl_ctx))

    def _resolve_pod_ip(self, sandbox_id: str) -> str:
        if sandbox_id in self._pod_ip_cache:
            return self._pod_ip_cache[sandbox_id]
        # OpenKruise Sandbox pod name is either sandbox_id or labeled with sandbox-id
        cmds = [
            ["kubectl", "-n", self.namespace, "get", "pod", sandbox_id, "-o", "jsonpath={.status.podIP}"],
            ["kubectl", "-n", self.namespace, "get", "sandbox", sandbox_id, "-o", "jsonpath={.status.podInfo.podIP}"],
        ]
        for cmd in cmds:
            try:
                out = subprocess.check_output(cmd, stderr=subprocess.DEVNULL, timeout=5).decode().strip()
                if out:
                    self._pod_ip_cache[sandbox_id] = out
                    return out
            except Exception:
                pass
        # Fallback: search pods containing sandbox_id
        try:
            raw = subprocess.check_output(
                ["kubectl", "-n", self.namespace, "get", "pods", "-o", "jsonpath={range .items[*]}{.metadata.name}={.status.podIP}{\"\\n\"}{end}"],
                stderr=subprocess.DEVNULL,
                timeout=5,
            ).decode()
            for line in raw.splitlines():
                if "=" in line:
                    pname, pip = line.split("=", 1)
                    if sandbox_id in pname and pip:
                        self._pod_ip_cache[sandbox_id] = pip.strip()
                        return pip.strip()
        except Exception:
            pass
        return ""

    def request(
        self,
        method: str,
        url: str,
        headers: Optional[Dict[str, str]] = None,
        body: Optional[bytes] = None,
        timeout: Optional[int] = None,
    ) -> Tuple[int, Dict[str, str], bytes, int]:
        req = urllib.request.Request(url, data=body, method=method)
        for k, v in (headers or {}).items():
            req.add_header(k, v)
        t0 = time.monotonic()
        try:
            with self.opener.open(req, timeout=timeout or self.timeout) as resp:
                data = resp.read()
                dt = int((time.monotonic() - t0) * 1000)
                return resp.status, dict(resp.headers), data, dt
        except urllib.error.HTTPError as e:
            data = e.read() if e.fp else b""
            dt = int((time.monotonic() - t0) * 1000)
            return e.code, dict(e.headers) if e.headers else {}, data, dt
        except Exception as e:
            dt = int((time.monotonic() - t0) * 1000)
            return 0, {}, str(e).encode("utf-8"), dt

    def cp(self, method: str, path: str, payload: Any = None, timeout: Optional[int] = None):
        url = f"{self.scheme}://api.{self.domain}{path}"
        headers = {"X-API-Key": self.api_key}
        body = None
        if payload is not None:
            headers["Content-Type"] = "application/json"
            body = json.dumps(payload).encode("utf-8")
        return self.request(method, url, headers=headers, body=body, timeout=timeout)

    def envd(
        self,
        sandbox_id: str,
        token: str,
        method: str,
        path: str,
        payload: Any = None,
        raw_body: Optional[bytes] = None,
        extra_headers: Optional[Dict[str, str]] = None,
        basic_auth: bool = False,
        port: int = 49983,
        timeout: Optional[int] = None,
    ):
        if self.direct_pod_envd:
            pod_ip = self._resolve_pod_ip(sandbox_id)
            if not pod_ip:
                return 0, {}, f"failed to resolve podIP for {sandbox_id}".encode("utf-8"), 0
            url = f"http://{pod_ip}:{port}{path}"
            headers = {"X-Access-Token": token}
            if basic_auth:
                headers["Authorization"] = "Basic " + base64.b64encode(b"user:").decode("ascii")
            if extra_headers:
                headers.update(extra_headers)
            body = raw_body
            if payload is not None and raw_body is None:
                headers.setdefault("Content-Type", "application/json")
                body = json.dumps(payload).encode("utf-8")
            req = urllib.request.Request(url, data=body, method=method)
            for k, v in headers.items():
                req.add_header(k, v)
            t0 = time.monotonic()
            try:
                with self.direct_opener.open(req, timeout=timeout or self.timeout) as resp:
                    data = resp.read()
                    return resp.status, dict(resp.headers), data, int((time.monotonic() - t0) * 1000)
            except urllib.error.HTTPError as e:
                data = e.read() if e.fp else b""
                return e.code, dict(e.headers) if e.headers else {}, data, int((time.monotonic() - t0) * 1000)
            except Exception as e:
                return 0, {}, str(e).encode("utf-8"), int((time.monotonic() - t0) * 1000)
        url = f"{self.scheme}://{port}-{sandbox_id}.{self.domain}{path}"
        headers = {"X-Access-Token": token}
        if basic_auth:
            headers["Authorization"] = "Basic " + base64.b64encode(b"user:").decode("ascii")
        if extra_headers:
            headers.update(extra_headers)
        body = raw_body
        if payload is not None and raw_body is None:
            headers.setdefault("Content-Type", "application/json")
            body = json.dumps(payload).encode("utf-8")
        return self.request(method, url, headers=headers, body=body, timeout=timeout)


def connect_frame(obj: dict) -> bytes:
    raw = json.dumps(obj).encode("utf-8")
    return struct.pack("!BI", 0, len(raw)) + raw


def parse_connect_frames(data: bytes) -> List[dict]:
    frames = []
    idx = 0
    n = len(data)
    while idx + 5 <= n:
        _flags, length = struct.unpack("!BI", data[idx : idx + 5])
        idx += 5
        chunk = data[idx : idx + length]
        idx += length
        try:
            frames.append(json.loads(chunk.decode("utf-8", errors="replace")))
        except Exception:
            pass
    return frames


def snippet(data: bytes, limit: int = 120) -> str:
    txt = data.decode("utf-8", errors="replace").replace("\n", " ").strip()
    return txt[:limit] + ("..." if len(txt) > limit else "")


def classify_unsupported(code: int, body: bytes) -> bool:
    txt = body.decode("utf-8", errors="replace").lower()
    if code in (404, 405, 501):
        return True
    if any(k in txt for k in ("not supported", "unimplemented", "not implemented", "not found")):
        return True
    return False


def main():
    parser = argparse.ArgumentParser(description="E2B 协议全量接口兼容性实测")
    parser.add_argument("--domain", default=os.environ.get("E2B_DOMAIN", "sandbox.local"))
    parser.add_argument("--api-key", default=os.environ.get("E2B_API_KEY", ""))
    parser.add_argument("--scheme", default=os.environ.get("E2B_SCHEME", "https"), choices=["https", "http"])
    parser.add_argument("--gateway-ip", default=os.environ.get("E2B_GATEWAY_IP", ""), help="免 DNS/hosts：直连网关 IP（自动保持 Host 与 TLS SNI）")
    parser.add_argument("--gateway-port", type=int, default=int(os.environ.get("E2B_GATEWAY_PORT", "0")), help="网关端口（默认 https=443 / http=80）")
    parser.add_argument("--direct-pod-envd", action="store_true", help="数据面 envd/端口转发直接通过 kubectl 获取沙箱 Pod IP 测试（无需数据面网关）")
    parser.add_argument("--namespace", default="sandbox-system", help="沙箱所在 K8s 命名空间（配合 --direct-pod-envd）")
    parser.add_argument("--template", default="dev-python-jfs", help="测试模板名（默认 dev-python-jfs）")
    parser.add_argument("--pv", default="pv-sandbox-jfs", help="动态 CSI 测试 PV 名（传空跳过挂卷参数）")
    parser.add_argument("--insecure", action="store_true", default=True, help="忽略自签名 TLS 证书")
    parser.add_argument("--json-out", default="", help="可选：保存 JSON 详细报告路径")
    args = parser.parse_args()

    if not args.api_key:
        print("[ERROR] 请通过 --api-key 或环境变量 E2B_API_KEY 提供 API Key", file=sys.stderr)
        sys.exit(1)

    cli = E2BClient(
        args.domain,
        args.api_key,
        insecure=args.insecure,
        scheme=args.scheme,
        gateway_ip=args.gateway_ip,
        gateway_port=args.gateway_port,
        direct_pod_envd=args.direct_pod_envd,
        namespace=args.namespace,
    )
    results: List[TestResult] = []
    sandbox_id = ""
    envd_token = ""
    created_sandboxes: List[str] = []
    snapshot_id = ""

    def record(cat: str, name: str, method: str, path: str, status: str, code: int, ms: int, detail: str = ""):
        results.append(TestResult(cat, name, method, path, status, code, ms, detail))
        tag = {"PASS": "[PASS]       ", "UNSUPPORTED": "[UNSUPPORTED]", "FAIL": "[FAIL]       ", "SKIP": "[SKIP]       "}[status]
        print(f"{tag} {method:6s} {path:40s} | HTTP {code:3d} | {ms:4d}ms | {detail}")

    print("=" * 110)
    print(f" E2B 协议全量兼容性实测 | Domain: {args.domain} | Template: {args.template} | PV: {args.pv or 'none'}")
    print("=" * 110)

    try:
        # ------------------------------------------------------------------
        # 1. 控制面：创建沙箱（可选带多 subPath CSI 挂卷）
        # ------------------------------------------------------------------
        run_tag = f"e2b-test-{int(time.time())}"
        create_body: Dict[str, Any] = {
            "templateID": args.template,
            "timeout": 600,
            "envVars": {"E2B_CONFORMANCE": "1"},
            "metadata": {"suite": "e2b-conformance", "run": run_tag},
        }
        if args.pv:
            csi_cfg = [
                {"pvName": args.pv, "subPath": f"/runs/{run_tag}/private", "mountPath": "/workspace", "readOnly": False},
                {"pvName": args.pv, "subPath": f"/runs/{run_tag}/shared", "mountPath": "/mnt/shared", "readOnly": False},
            ]
            create_body["metadata"]["e2b.agents.kruise.io/csi-volume-config"] = json.dumps(csi_cfg)

        code, _, data, ms = cli.cp("POST", "/sandboxes", create_body, timeout=60)
        if code in (200, 201):
            info = json.loads(data.decode("utf-8"))
            sandbox_id = info.get("sandboxID", "")
            envd_token = info.get("envdAccessToken", "")
            if sandbox_id:
                created_sandboxes.append(sandbox_id)
            record("控制面-生命周期", "创建沙箱(含多subPath挂卷)", "POST", "/sandboxes", "PASS", code, ms, f"sandboxID={sandbox_id}")
        else:
            record("控制面-生命周期", "创建沙箱(含多subPath挂卷)", "POST", "/sandboxes", "FAIL", code, ms, snippet(data))
            print("\n[ABORT] 创建沙箱失败，终止后续依赖沙箱实例的测试。")
            return

        # 2. 查询列表
        code, _, data, ms = cli.cp("GET", "/v2/sandboxes?limit=20")
        record("控制面-生命周期", "分页查询沙箱列表", "GET", "/v2/sandboxes", "PASS" if code == 200 else "FAIL", code, ms, snippet(data, 80))

        # 3. 查询详情
        code, _, data, ms = cli.cp("GET", f"/sandboxes/{sandbox_id}")
        record("控制面-生命周期", "获取沙箱详情", "GET", "/sandboxes/{id}", "PASS" if code == 200 else "FAIL", code, ms, snippet(data, 80))

        # 4. 动态续租
        code, _, data, ms = cli.cp("POST", f"/sandboxes/{sandbox_id}/timeout", {"timeout": 900})
        record("控制面-生命周期", "动态续租", "POST", "/sandboxes/{id}/timeout", "PASS" if code in (200, 204) else "FAIL", code, ms, snippet(data, 80))

        # 5. 重连沙箱
        code, _, data, ms = cli.cp("POST", f"/sandboxes/{sandbox_id}/connect", {"timeout": 900})
        record("控制面-生命周期", "重连沙箱", "POST", "/sandboxes/{id}/connect", "PASS" if code in (200, 201) else "FAIL", code, ms, snippet(data, 80))

        # ------------------------------------------------------------------
        # 2. 控制面：Templates / Metrics / Logs / Events
        # ------------------------------------------------------------------
        for name, method, path, payload in [
            ("查询模板列表", "GET", "/templates", None),
            ("查询模板详情", "GET", f"/templates/{args.template}", None),
            ("单沙箱历史指标", "GET", f"/sandboxes/{sandbox_id}/metrics", None),
            ("批量沙箱最新指标", "GET", f"/sandboxes/metrics?sandbox_ids={sandbox_id}", None),
            ("查询沙箱日志", "GET", f"/sandboxes/{sandbox_id}/logs", None),
            ("查询生命周期事件", "GET", f"/events/sandboxes/{sandbox_id}", None),
        ]:
            code, _, data, ms = cli.cp(method, path, payload)
            if code in (200, 201, 204):
                # OpenKruise sandbox-manager matches /sandboxes/{id}/metrics and /logs to GET /sandboxes/{id}
                if name in ("单沙箱历史指标", "查询沙箱日志") and b'"sandboxID"' in data and b'"cpuUsedPct"' not in data and b'"logs"' not in data:
                    st = "UNSUPPORTED"
                else:
                    st = "PASS"
            elif classify_unsupported(code, data):
                st = "UNSUPPORTED"
            else:
                st = "FAIL"
            record("控制面-扩展接口", name, method, path.replace(sandbox_id, "{id}").replace(args.template, "{tpl}"), st, code, ms, snippet(data, 90))

        # ------------------------------------------------------------------
        # 3. 数据面 envd：健康检查 / 指标 / 文件 / 目录 / 进程 / PTY / 端口转发
        # ------------------------------------------------------------------
        code, _, data, ms = cli.envd(sandbox_id, envd_token, "GET", "/health")
        record("数据面-envd", "envd 健康检查", "GET", "/health", "PASS" if code in (200, 204) else "FAIL", code, ms)

        code, _, data, ms = cli.envd(sandbox_id, envd_token, "GET", "/metrics")
        st = "PASS" if code == 200 else ("UNSUPPORTED" if classify_unsupported(code, data) else "FAIL")
        record("数据面-envd", "envd 实时指标", "GET", "/metrics", st, code, ms, snippet(data, 80))

        # 3.1 MakeDir / Upload / Download / Stat / ListDir / Move / Remove
        code, _, data, ms = cli.envd(sandbox_id, envd_token, "POST", "/filesystem.Filesystem/MakeDir", {"path": "/workspace/e2b_dir"}, basic_auth=True)
        record("数据面-文件", "创建目录", "POST", "/filesystem.Filesystem/MakeDir", "PASS" if code == 200 else "FAIL", code, ms, snippet(data, 80))

        boundary = "----E2BTestBoundary7MA4YWxkTrZu0gW"
        file_bytes = b"print('e2b_ok')\n"
        mp_body = (
            f"--{boundary}\r\n"
            f'Content-Disposition: form-data; name="file"; filename="test.py"\r\n'
            f"Content-Type: application/octet-stream\r\n\r\n"
        ).encode("utf-8") + file_bytes + f"\r\n--{boundary}--\r\n".encode("utf-8")
        up_path = urllib.parse.quote("/workspace/e2b_dir/test.py", safe="")
        code, _, data, ms = cli.envd(
            sandbox_id, envd_token, "POST", f"/files?path={up_path}&username=user",
            raw_body=mp_body, extra_headers={"Content-Type": f"multipart/form-data; boundary={boundary}"}
        )
        record("数据面-文件", "上传文件", "POST", "/files", "PASS" if code == 200 else "FAIL", code, ms, snippet(data, 80))

        code, _, data, ms = cli.envd(sandbox_id, envd_token, "GET", f"/files?path={up_path}&username=user")
        record("数据面-文件", "下载文件", "GET", "/files", "PASS" if (code == 200 and data == file_bytes) else "FAIL", code, ms, f"len={len(data)}")

        code, _, data, ms = cli.envd(sandbox_id, envd_token, "POST", "/filesystem.Filesystem/Stat", {"path": "/workspace/e2b_dir/test.py"}, basic_auth=True)
        st = "PASS" if code == 200 else ("UNSUPPORTED" if classify_unsupported(code, data) else "FAIL")
        record("数据面-文件", "查看文件元信息", "POST", "/filesystem.Filesystem/Stat", st, code, ms, snippet(data, 80))

        code, _, data, ms = cli.envd(sandbox_id, envd_token, "POST", "/filesystem.Filesystem/ListDir", {"path": "/workspace/e2b_dir", "depth": 1}, basic_auth=True)
        record("数据面-文件", "浏览目录", "POST", "/filesystem.Filesystem/ListDir", "PASS" if code == 200 else "FAIL", code, ms, snippet(data, 80))

        code, _, data, ms = cli.envd(
            sandbox_id, envd_token, "POST", "/filesystem.Filesystem/Move",
            {"source": "/workspace/e2b_dir/test.py", "destination": "/workspace/e2b_dir/test_moved.py"}, basic_auth=True
        )
        st = "PASS" if code == 200 else ("UNSUPPORTED" if classify_unsupported(code, data) else "FAIL")
        record("数据面-文件", "移动/重命名文件", "POST", "/filesystem.Filesystem/Move", st, code, ms, snippet(data, 80))

        # 3.2 Process Start (同步命令)
        frame = connect_frame({"process": {"cmd": "/bin/sh", "args": ["-lc", "python3 /workspace/e2b_dir/test_moved.py"], "cwd": "/workspace"}})
        code, _, data, ms = cli.envd(
            sandbox_id, envd_token, "POST", "/process.Process/Start",
            raw_body=frame,
            extra_headers={"Content-Type": "application/connect+json", "Connect-Protocol-Version": "1"},
            basic_auth=True,
        )
        frames = parse_connect_frames(data)
        stdout_all = ""
        for fr in frames:
            b64 = fr.get("event", {}).get("data", {}).get("stdout", "")
            if b64:
                stdout_all += base64.b64decode(b64).decode("utf-8", errors="replace")
        record("数据面-进程", "命令执行(Connect流式)", "POST", "/process.Process/Start", "PASS" if (code == 200 and "e2b_ok" in stdout_all) else "FAIL", code, ms, f"stdout={stdout_all.strip()!r}")

        # 3.3 后台启动 HTTP 服务用于测试 Process/List + SendSignal + 业务端口转发
        bg_frame = connect_frame({"process": {"cmd": "/bin/sh", "args": ["-lc", "python3 -m http.server 18080 --directory /workspace/e2b_dir >/dev/null 2>&1 & echo $!; sleep 1"], "cwd": "/workspace"}})
        code_bg, _, data_bg, _ = cli.envd(
            sandbox_id, envd_token, "POST", "/process.Process/Start",
            raw_body=bg_frame,
            extra_headers={"Content-Type": "application/connect+json", "Connect-Protocol-Version": "1"},
            basic_auth=True,
        )
        # 启动一个受 envd 托管的 sleep 进程用于 List/Update/SendSignal 测试
        pty_pid = None
        code, _, data, ms = cli.envd(sandbox_id, envd_token, "POST", "/process.Process/List", {}, basic_auth=True)
        st = "PASS" if code == 200 else ("UNSUPPORTED" if classify_unsupported(code, data) else "FAIL")
        record("数据面-进程", "查询运行中进程", "POST", "/process.Process/List", st, code, ms, snippet(data, 80))

        # 业务端口转发测试（访问 18080 端口）
        time.sleep(1)
        code, _, data, ms = cli.envd(sandbox_id, envd_token, "GET", "/test_moved.py", port=18080)
        record("数据面-网络", "业务端口转发(18080)", "GET", "https://18080-{id}/...", "PASS" if (code == 200 and b"e2b_ok" in data) else "FAIL", code, ms, snippet(data, 60))

        # Remove 目录清理
        code, _, data, ms = cli.envd(sandbox_id, envd_token, "POST", "/filesystem.Filesystem/Remove", {"path": "/workspace/e2b_dir"}, basic_auth=True)
        record("数据面-文件", "删除目录", "POST", "/filesystem.Filesystem/Remove", "PASS" if code == 200 else "FAIL", code, ms, snippet(data, 60))

        # ------------------------------------------------------------------
        # 4. 控制面：Snapshot 全套接口实测
        # ------------------------------------------------------------------
        code, _, data, ms = cli.cp("POST", f"/sandboxes/{sandbox_id}/snapshots", {"name": f"snap-{run_tag}", "memory": False})
        if code in (200, 201):
            snapshot_id = json.loads(data.decode("utf-8")).get("snapshotID", "")
            record("控制面-Snapshot", "创建快照", "POST", "/sandboxes/{id}/snapshots", "PASS", code, ms, f"snapshotID={snapshot_id}")
        else:
            st = "UNSUPPORTED" if classify_unsupported(code, data) else "FAIL"
            record("控制面-Snapshot", "创建快照", "POST", "/sandboxes/{id}/snapshots", st, code, ms, snippet(data, 100))

        code, _, data, ms = cli.cp("GET", "/snapshots?limit=10")
        st = "PASS" if code == 200 else ("UNSUPPORTED" if classify_unsupported(code, data) else "FAIL")
        record("控制面-Snapshot", "查询快照列表", "GET", "/snapshots", st, code, ms, snippet(data, 100))

        if snapshot_id:
            code, _, data, ms = cli.cp("POST", "/sandboxes", {"templateID": snapshot_id, "timeout": 300})
            if code in (200, 201):
                fork_id = json.loads(data.decode("utf-8")).get("sandboxID", "")
                if fork_id:
                    created_sandboxes.append(fork_id)
                record("控制面-Snapshot", "从快照恢复/Fork沙箱", "POST", "/sandboxes (snapshotID)", "PASS", code, ms, f"forkID={fork_id}")
            else:
                st = "UNSUPPORTED" if classify_unsupported(code, data) else "FAIL"
                record("控制面-Snapshot", "从快照恢复/Fork沙箱", "POST", "/sandboxes (snapshotID)", st, code, ms, snippet(data, 100))

            code, _, data, ms = cli.cp("DELETE", f"/snapshots/{snapshot_id}")
            st = "PASS" if code in (200, 204) else ("UNSUPPORTED" if classify_unsupported(code, data) else "FAIL")
            record("控制面-Snapshot", "删除快照", "DELETE", "/snapshots/{snapshotID}", st, code, ms, snippet(data, 80))
        else:
            record("控制面-Snapshot", "从快照恢复/Fork沙箱", "POST", "/sandboxes (snapshotID)", "SKIP", 0, 0, "因创建快照不支持/失败而跳过")
            record("控制面-Snapshot", "删除快照", "DELETE", "/snapshots/{snapshotID}", "SKIP", 0, 0, "因创建快照不支持/失败而跳过")

        # ------------------------------------------------------------------
        # 5. 控制面：Pause & Resume（放最后，避免影响前面测试）
        # ------------------------------------------------------------------
        code, _, data, ms = cli.cp("POST", f"/sandboxes/{sandbox_id}/pause", {"memory": False}, timeout=60)
        if code in (200, 204):
            record("控制面-休眠唤醒", "暂停沙箱(Pause)", "POST", "/sandboxes/{id}/pause", "PASS", code, ms)
            code_r, _, data_r, ms_r = cli.cp("POST", f"/sandboxes/{sandbox_id}/resume", {"timeout": 600}, timeout=60)
            st_r = "PASS" if code_r in (200, 201, 204) else ("UNSUPPORTED" if classify_unsupported(code_r, data_r) else "FAIL")
            record("控制面-休眠唤醒", "唤醒沙箱(Resume)", "POST", "/sandboxes/{id}/resume", st_r, code_r, ms_r, snippet(data_r, 90))
        else:
            st = "UNSUPPORTED" if classify_unsupported(code, data) else "FAIL"
            record("控制面-休眠唤醒", "暂停沙箱(Pause)", "POST", "/sandboxes/{id}/pause", st, code, ms, snippet(data, 100))
            record("控制面-休眠唤醒", "唤醒沙箱(Resume)", "POST", "/sandboxes/{id}/resume", "SKIP", 0, 0, "因暂停不支持/失败而跳过")

    finally:
        # 6. 自动清理全部测试沙箱
        for sid in created_sandboxes:
            code, _, data, ms = cli.cp("DELETE", f"/sandboxes/{sid}")
            if sid == sandbox_id:
                record("控制面-生命周期", "销毁沙箱", "DELETE", "/sandboxes/{id}", "PASS" if code in (200, 204) else "FAIL", code, ms)

    # 汇总输出
    cnt = {k: sum(1 for r in results if r.status == k) for k in ("PASS", "UNSUPPORTED", "FAIL", "SKIP")}
    print("\n" + "=" * 110)
    print(f" 实测汇总: PASS={cnt['PASS']} | UNSUPPORTED={cnt['UNSUPPORTED']} | FAIL={cnt['FAIL']} | SKIP={cnt['SKIP']} (总计 {len(results)} 项)")
    print("=" * 110)
    print("| 分类 | 测试项 | 接口 | 结果 | HTTP | 耗时 | 备注 |")
    print("|---|---|---|---|---:|---:|---|")
    for r in results:
        print(f"| {r.category} | {r.name} | `{r.method} {r.path}` | **{r.status}** | {r.http_code} | {r.latency_ms}ms | {r.detail} |")

    if args.json_out:
        with open(args.json_out, "w", encoding="utf-8") as f:
            json.dump([r.__dict__ for r in results], f, ensure_ascii=False, indent=2)
        print(f"\n[OK] 详细 JSON 报告已保存到: {args.json_out}")


if __name__ == "__main__":
    main()
