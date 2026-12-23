# e2b-snapshot-proxy（基于 JuiceFS CoW 的 E2B 快照与协议补齐代理）

面向 OpenKruise Agents v0.6.0 + Kata 3.15.0 + JuiceFS 集群的轻量级 E2B 控制面薄代理：
- **不 Fork、不魔改 OpenKruise Agents**，所有未拦截接口原样透传 `sandbox-manager`。
- **补齐标准 E2B 缺失协议**：
  - `POST /sandboxes/{id}/snapshots`（毫秒级 `juicefs clone -p` CoW 快照，支持 `name` / `skipIfUnchanged`）
  - `GET /snapshots`（分页 + 按 `sandboxID` / `name` 过滤）
  - `DELETE /snapshots/{id}`（引用计数安全删除，不影响已 Fork 沙箱）
  - `POST /sandboxes`（`templateID = snapshotID` 秒级一变多 Fork 恢复，同时兼容 `v1`/`v2` 路由）
  - `GET /templates` & `GET /templates/{id}`（读取集群 `SandboxSet`）
  - `GET /sandboxes/{id}/metrics` & `GET /sandboxes/metrics`（聚合 `envd /metrics`）
  - `GET /sandboxes/{id}/logs`（拉取沙箱 Pod 日志）
- **可插拔 `SnapshotBackend` 接口**：当前为 `JuiceFSBackend`，后续盘古块存储 CSI 就绪后直接新增 `CSIBlockBackend`，上层 E2B API 零变更。

## 3 步快速上线（在控制面 `<control-plane-node>` 执行）

```bash
# 1. 解压离线包
tar -xzf e2b-snapshot-proxy-v1.0-amd64.tar.gz && cd e2b-snapshot-proxy

# 2. 一键部署（自动分发二进制到 <worker-node>、部署 K8s Pod 并接管 api.sandbox.local）
bash 01-deploy.sh <worker-node>

# 3. 跑全量 E2B 协议兼容性实测（验证 Snapshot + Fork + Metrics + Templates + envd 全套）
export E2B_DOMAIN="sandbox.local"
export E2B_API_KEY="你的APIKey"
python3 03-verify-e2b-full.py --template dev-python-jfs --pv pv-sandbox-jfs
```

## 1 秒无损回滚

```bash
bash 02-rollback.sh
```
