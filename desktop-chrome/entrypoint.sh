#!/usr/bin/env bash
set -euo pipefail

export DISPLAY="${DISPLAY:-:99}"
SCREEN_WIDTH="${SCREEN_WIDTH:-1280}"
SCREEN_HEIGHT="${SCREEN_HEIGHT:-720}"
SCREEN_DEPTH="${SCREEN_DEPTH:-24}"
NOVNC_PORT="${NOVNC_PORT:-6080}"
CDP_PORT="${CDP_PORT:-9222}"
DESKTOP_API_PORT="${DESKTOP_API_PORT:-8080}"
START_URL="${START_URL:-about:blank}"

PIDS=()
cleanup() {
  for p in "${PIDS[@]:-}"; do
    kill "${p}" >/dev/null 2>&1 || true
  done
}
trap cleanup EXIT INT TERM

# 1. 启动虚拟显示器 Xvfb
Xvfb "${DISPLAY}" -screen 0 "${SCREEN_WIDTH}x${SCREEN_HEIGHT}x${SCREEN_DEPTH}" -ac +extension GLX +render -noreset >/tmp/xvfb.log 2>&1 &
PIDS+=($!)

for _ in $(seq 1 50); do
  if [ -S "/tmp/.X11-unix/X${DISPLAY#:}" ]; then
    break
  fi
  sleep 0.1
done

# 2. 启动轻量窗口管理器 Openbox
openbox >/tmp/openbox.log 2>&1 &
PIDS+=($!)
sleep 0.3

# 3. 启动 x11vnc + noVNC（供人类在浏览器实时围观/接管）
x11vnc -display "${DISPLAY}" -rfbport 5900 -forever -shared -nopw -quiet -bg -o /tmp/x11vnc.log
websockify --web=/usr/share/novnc "${NOVNC_PORT}" 127.0.0.1:5900 >/tmp/novnc.log 2>&1 &
PIDS+=($!)

# 4. 启动 Chromium（监听内部 127.0.0.1:9223，由 desktop_api.py 透明转发到 0.0.0.0:9222）
# 直接调用 /usr/lib/chromium/chromium 规避包装脚本的 xmessage 检查；
# 在 Kata Dragonball 微虚机中，外层已有 KVM 硬件隔离，--no-sandbox 既安全又省去额外特权
CHROME_BIN="/usr/lib/chromium/chromium"
[ -x "${CHROME_BIN}" ] || CHROME_BIN="chromium"
export CDP_INTERNAL_PORT=9223

launch_chrome() {
  "${CHROME_BIN}" \
    --no-sandbox \
    --disable-dev-shm-usage \
    --disable-gpu \
    --disable-software-rasterizer \
    --ignore-certificate-errors \
    --disable-features=HttpsUpgrades \
    --no-first-run \
    --no-default-browser-check \
    --disable-background-networking \
    --disable-sync \
    --disable-translate \
    --metrics-recording-only \
    --remote-debugging-port="${CDP_INTERNAL_PORT}" \
    --remote-allow-origins='*' \
    --user-data-dir=/tmp/chrome-profile \
    --window-position=0,0 \
    --window-size="${SCREEN_WIDTH},${SCREEN_HEIGHT}" \
    --start-maximized \
    "${START_URL}" >/tmp/chromium.log 2>&1
}

(
  while true; do
    launch_chrome || true
    sleep 1
  done
) &
PIDS+=($!)

# 5. 前台启动 Computer Use HTTP API（8080 端口，供 Agent 截屏/点击/输入 + K8s readinessProbe）
exec python3 /opt/desktop/desktop_api.py
