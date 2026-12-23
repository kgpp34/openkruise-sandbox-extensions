#!/usr/bin/env bash
# ==============================================================================
# desktop-chrome Computer Use 沙箱全链路验收脚本（纯 Bash + curl）
# 验证项:
#   1. POST /sandboxes (template=desktop-chrome) 从预热池领取沙箱
#   2. Desktop API :8080/healthz 与 /info（验证 Xvfb + Chrome CDP 就绪）
#   3. Chrome CDP :9222/json/version（验证 Playwright/DevTools 远程控制可达）
#   4. noVNC :6080/vnc.html（验证浏览器实时围观页面可达）
#   5. Computer Use 实操：POST /open_url -> GET /screenshot 保存本地 PNG
#
# 用法:
#   E2B_API_KEY=<你的key> bash verify_desktop_chrome.sh
#   KEEP_SANDBOX=1 E2B_API_KEY=<你的key> bash verify_desktop_chrome.sh   # 保留沙箱方便用浏览器打开 noVNC 围观
# ==============================================================================
set -euo pipefail

E2B_API_URL="${E2B_API_URL:-https://api.sandbox.local}"
E2B_DOMAIN="${E2B_DOMAIN:-sandbox.local}"
E2B_GATEWAY_IP="${E2B_GATEWAY_IP:-127.0.0.1}"
E2B_API_KEY="${E2B_API_KEY:-}"
TEMPLATE="${TEMPLATE:-desktop-chrome}"
TEST_URL="${TEST_URL:-about:version}"
KEEP_SANDBOX="${KEEP_SANDBOX:-0}"

if [ -z "${E2B_API_KEY}" ]; then
  echo "请设置 E2B_API_KEY 环境变量后再执行，例如: E2B_API_KEY=xxx bash $0" >&2
  exit 2
fi

CURL_COMMON="-ksS --connect-timeout 5 --max-time 20"
resolve_flag() {
  local host="$1"
  if [ -n "${E2B_GATEWAY_IP}" ]; then
    echo "--resolve ${host}:443:${E2B_GATEWAY_IP}"
  fi
}

API_HOST=$(echo "${E2B_API_URL}" | sed -E 's#^https?://([^/:]+).*#\1#')
API_RESOLVE=$(resolve_flag "${API_HOST}")

echo "==> [1/5] 申请 desktop-chrome 沙箱..."
RESP=$(curl ${CURL_COMMON} ${API_RESOLVE} \
  -X POST "${E2B_API_URL}/sandboxes" \
  -H "Content-Type: application/json" \
  -H "X-API-KEY: ${E2B_API_KEY}" \
  -d "{\"templateID\":\"${TEMPLATE}\",\"timeout\":300}")

SANDBOX_ID=$(echo "${RESP}" | sed -nE 's/.*"sandboxID":"([^"]+)".*/\1/p')
TOKEN=$(echo "${RESP}" | sed -nE 's/.*"envdAccessToken":"([^"]+)".*/\1/p')

if [ -z "${SANDBOX_ID}" ]; then
  echo "[FAIL] 创建沙箱失败: ${RESP}" >&2
  exit 1
fi
echo "[PASS] sandboxID=${SANDBOX_ID}"

cleanup() {
  if [ "${KEEP_SANDBOX}" != "1" ] && [ -n "${SANDBOX_ID:-}" ]; then
    echo "==> 清理沙箱 ${SANDBOX_ID}..."
    curl ${CURL_COMMON} ${API_RESOLVE} \
      -X DELETE "${E2B_API_URL}/sandboxes/${SANDBOX_ID}" \
      -H "X-API-KEY: ${E2B_API_KEY}" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

port_url() {
  echo "https://${1}-${SANDBOX_ID}.${E2B_DOMAIN}"
}
port_resolve() {
  resolve_flag "${1}-${SANDBOX_ID}.${E2B_DOMAIN}"
}

echo "==> [2/5] 检查 Desktop API (8080/healthz)..."
H_BODY=$(curl ${CURL_COMMON} $(port_resolve 8080) \
  -H "X-Access-Token: ${TOKEN}" \
  "$(port_url 8080)/healthz")
echo "      ${H_BODY}"

echo "==> [3/5] 检查 Chrome CDP (9222/json/version)..."
CDP_BODY=$(curl ${CURL_COMMON} $(port_resolve 9222) \
  -H "X-Access-Token: ${TOKEN}" \
  "$(port_url 9222)/json/version")
echo "      $(echo "${CDP_BODY}" | tr -d '\n' | head -c 180)..."

echo "==> [4/5] 检查 noVNC 实时围观页 (6080/vnc.html)..."
VNC_CODE=$(curl ${CURL_COMMON} $(port_resolve 6080) \
  -H "X-Access-Token: ${TOKEN}" \
  -o /dev/null -w "%{http_code}" \
  "$(port_url 6080)/vnc.html")
echo "      HTTP=${VNC_CODE}  URL=$(port_url 6080)/vnc.html?autoconnect=true&resize=scale"

echo "==> [5/5] 模拟 Computer Use：打开 ${TEST_URL} 并截屏..."
curl ${CURL_COMMON} $(port_resolve 8080) \
  -X POST "$(port_url 8080)/open_url" \
  -H "Content-Type: application/json" \
  -H "X-Access-Token: ${TOKEN}" \
  -d "{\"url\":\"${TEST_URL}\"}" >/dev/null
sleep 1.5

SHOT="/tmp/desktop-${SANDBOX_ID}.png"
curl ${CURL_COMMON} $(port_resolve 8080) \
  -H "X-Access-Token: ${TOKEN}" \
  "$(port_url 8080)/screenshot" -o "${SHOT}"

SIZE=$(wc -c < "${SHOT}" | tr -d ' ')
echo "[PASS] 截图已保存: ${SHOT} (${SIZE} bytes)"

if [ "${KEEP_SANDBOX}" = "1" ]; then
  echo ""
  echo "================================================================================"
  echo " 沙箱已保留（KEEP_SANDBOX=1），你可直接在浏览器打开 noVNC 围观/接管："
  echo "   noVNC : $(port_url 6080)/vnc.html?autoconnect=true&resize=scale"
  echo "   API   : $(port_url 8080)/screenshot"
  echo "   CDP   : $(port_url 9222)/json/version"
  echo "   Token : ${TOKEN}"
  echo "================================================================================"
fi
