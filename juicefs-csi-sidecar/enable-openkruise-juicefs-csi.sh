#!/usr/bin/env bash
# ==============================================================================
# 在控制面一键开启 OpenKruise Agents 对 csi.juicefs.com 的动态挂卷支持
# 原理: OpenKruise 内置通用 MountProvider，通过 DYNAMIC_STORAGE_DRIVER_LIST 放开驱动白名单
# ==============================================================================
set -euo pipefail

NS="${SANDBOX_NS:-sandbox-system}"
DRIVERS="${DYNAMIC_STORAGE_DRIVER_LIST:-csi.juicefs.com}"

echo "==> [1/2] 为 sandbox-manager 注入 DYNAMIC_STORAGE_DRIVER_LIST=${DRIVERS}..."
kubectl -n "${NS}" set env deploy/sandbox-manager "DYNAMIC_STORAGE_DRIVER_LIST=${DRIVERS}"
kubectl -n "${NS}" rollout status deploy/sandbox-manager --timeout=120s

if kubectl -n "${NS}" get deploy sandbox-controller >/dev/null 2>&1; then
  echo "==> [2/2] 同步为 sandbox-controller 注入 DYNAMIC_STORAGE_DRIVER_LIST=${DRIVERS}..."
  kubectl -n "${NS}" set env deploy/sandbox-controller "DYNAMIC_STORAGE_DRIVER_LIST=${DRIVERS}"
  kubectl -n "${NS}" rollout status deploy/sandbox-controller --timeout=120s
else
  echo "==> [2/2] 未检测到 deploy/sandbox-controller，跳过。"
fi

echo ""
echo "[OK] OpenKruise 控制面已放开 csi.juicefs.com 驱动白名单！"
echo "下一步: 在目标 SandboxSet 中加入 juicefs-csi-sidecar（参考 sandboxset-dev-python-jfs.yaml）后即可通过 E2B metadata 动态挂卷。"
