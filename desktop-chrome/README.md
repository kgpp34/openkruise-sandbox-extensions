# `desktop-chrome` Computer Use 沙箱模板

面向 OpenKruise Agents (`v0.6.0`) + Kata 3.15 (`kata-dragonball`) + E2B 协议的浏览器 / Computer Use 沙箱镜像与部署模板。

## 暴露端口与能力

| 端口 | 组件 | 用途 | E2B 访问路径 |
|---:|---|---|---|
| `6080` | `x11vnc + noVNC` | 人类实时围观 Agent 操作 / 人工接管鼠标键盘 | `https://6080-<id>.sandbox.local/vnc.html?autoconnect=true&resize=scale` |
| `8080` | `desktop_api.py` | 视觉 Computer Use REST API（截屏/点击/拖拽/滚轮/中文输入/打开 URL） | `https://8080-<id>.sandbox.local/screenshot` |
| `9222` | `Chromium CDP` | Playwright / Chrome DevTools MCP 协议级 DOM 精准操控 | `https://9222-<id>.sandbox.local/json/version` |
| `49983` | `envd`（OpenKruise 自动注入） | 标准 E2B 命令执行 / 文件读写 / 终端 | `https://49983-<id>.sandbox.local` |

## 1. 构建镜像并推送至内网 JFrog 仓库

在能连外网或配置了内网 Debian/PyPI 源的 x86_64 构建机执行：

```bash
cd sandbox-templates/desktop-chrome

# 构建（如需跳过 playwright 或指定内网 PyPI 源，可加 --build-arg）
docker build --platform linux/amd64 \
  -t your-registry.example.com/sandbox/desktop-chrome:v1 .

# 若无外网直接打离线 tar 传进内网，或直接 push 到内网 JFrog：
docker push your-registry.example.com/sandbox/desktop-chrome:v1
# 离线导入方式:
# docker save your-registry.example.com/sandbox/desktop-chrome:v1 -o desktop-chrome-v1.tar
# ctr -n k8s.io images import desktop-chrome-v1.tar
```

## 2. 在 K8s 集群部署 `SandboxSet`（Kata Dragonball）

```bash
kubectl apply -f sandboxset-desktop-chrome.yaml
kubectl -n sandbox-system get sandboxset,pods -l app=desktop-chrome
```

关键配置说明：
- `runtimeClassName: kata-dragonball`：KVM 硬件虚拟化兜底，Chrome 可安全使用 `--no-sandbox`。
- `/dev/shm` 已挂 `emptyDir (Memory, 1Gi)`，避免 K8s 默认 64MB 导致 Chrome 标签页崩溃。
- `readinessProbe` 探测 `8080/healthz`（同时校验 `Xvfb` 和 `Chrome CDP` 均就绪后才加入预热池）。

## 3. 端到端验收

```bash
E2B_API_KEY=<你的key> bash verify_desktop_chrome.sh

# 保留沙箱并在浏览器打开 noVNC 实时操作：
KEEP_SANDBOX=1 E2B_API_KEY=<你的key> bash verify_desktop_chrome.sh
```

## 4. Computer Use HTTP API 速查（`8080` 端口）

- `GET /screenshot` — 返回 PNG 二进制（加 `?format=base64` 返回 JSON）
- `POST /click` — `{"x": 640, "y": 360}`
- `POST /double_click` / `POST /right_click` / `POST /move` — `{"x": 640, "y": 360}`
- `POST /drag` — `{"x1": 100, "y1": 100, "x2": 500, "y2": 500}`
- `POST /scroll` — `{"x": 640, "y": 360, "delta": -3}`（负值向下滚，正值向上滚）
- `POST /type` — `{"text": "中文或英文文本", "enter": true}`（中文自动走 `xclip + Ctrl+V`，不会乱码）
- `POST /key` — `{"key": "Return"}` / `{"key": "ctrl+a"}`
- `POST /open_url` — `{"url": "https://..."}`
