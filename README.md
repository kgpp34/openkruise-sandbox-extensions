# OpenKruise Agents E2B Extensions

面向自建 **Kubernetes + Kata Containers + OpenKruise Agents** 沙箱平台的轻量级 E2B 生态扩展套件，无需 Fork 或魔改 OpenKruise Agents 源码，即可在自建集群（含离线/内网环境）中补齐完整 E2B 协议能力：

- **`e2b-snapshot-proxy`**：零外部依赖的 Go 控制面薄代理，基于 **JuiceFS `clone`（毫秒级元数据 CoW）** 实现标准 E2B `Snapshot / Restore (Fork)`，并补齐 `Metrics`、`Logs`、`Templates` 及 E2B SDK `1.x/2.x` 路由兼容；内置可插拔 `SnapshotBackend` 接口，方便未来平滑扩展到 CSI 块存储快照（Ceph RBD / LVM Thin / 云盘）。
- **`juicefs-csi-sidecar`**：让 OpenKruise Agents 的动态 CSI 挂载（`e2b.agents.kruise.io/csi-volume-config`）在 Kata MicroVM 中原生支持 `csi.juicefs.com`，支持单沙箱挂载多个 `subPath`（私有工作区 + 多 Agent 共享区 + 只读资料区）。
- **`desktop-chrome`**：开箱即用的 GUI 浏览器沙箱模板（Xvfb + Openbox + Chromium CDP `9222` + `9000` 截屏/键鼠 HTTP 控制接口）。
- **`conformance`**：纯 Python 3 标准库编写的 E2B 30 项全量协议兼容性实测脚本（支持 `--gateway-ip` 免 DNS/hosts 联调）。
- **`docs`**：完整的对外 E2B 协议接入文档（含 Python / TypeScript 官方 `e2b` SDK 示例）与 OpenAPI 3.0.3 规范。

---

## 整体架构

```text
                    [业务平台 / 官方 E2B Python & TS SDK]
                                     │
                      HTTPS 443 (*.sandbox.local)
                                     ▼
            ┌─────────────────────────────────────────────────┐
            │              Traefik / Ingress 网关              │
            ├────────────────────────┬────────────────────────┤
            │ Host: api.<domain>     │ Host: <port>-<id>.<dom>│
            │ (控制面)               │ (数据面 envd / 业务端口) │
            └───────────┬────────────┴───────────┬────────────┘
                        ▼                        ▼
            ┌───────────────────────┐   ┌────────────────────┐
            │  e2b-snapshot-proxy   │   │  sandbox-gateway   │
            │  - Snapshot/Fork (CoW)│   │  (7788 东西向转发)  │
            │  - Metrics / Logs     │   └─────────┬──────────┘
            │  - SDK v2 兼容重写     │             │
            └─────┬───────────┬─────┘             │
                  │           │                   │
       未拦截请求透传          │ juicefs clone -p  │
                  ▼           ▼                   ▼
        ┌─────────────────┐ ┌───────────┐ ┌──────────────────────────────┐
        │ sandbox-manager │ │  JuiceFS  │ │ Kata MicroVM Sandbox Pod     │
        │ (OpenKruise原生)│ │  (RWX PV) │ │ - envd (49983)               │
        └─────────────────┘ └───────────┘ │ - juicefs-csi-sidecar (多卷)  │
                                          └──────────────────────────────┘
```

---

## 仓库目录结构

```text
.
├── e2b-snapshot-proxy/       # E2B 控制面薄代理（Snapshot/Fork + Metrics/Logs/Templates）
├── juicefs-csi-sidecar/      # OpenKruise Agents 动态 CSI 挂载 JuiceFS Sidecar
├── desktop-chrome/           # 浏览器图形桌面沙箱模板（CDP 9222 + 9000 控制面）
├── conformance/              # 零依赖 Python3 E2B 30 项全量协议验收脚本
├── docs/                     # 标准 E2B 接入文档与 OpenAPI 3.0.3 规范
├── Makefile                  # 一键测试与交叉编译
└── LICENSE                   # Apache-2.0
```

---

## 快速开始

### 1. 本地运行测试与构建

```bash
# 运行 e2b-snapshot-proxy 全链路 E2E 单元测试（含 -race 竞态检测）
make test

# 交叉编译 linux/amd64 静态二进制
make build
```

### 2. 启用 JuiceFS 动态 CSI 挂卷（`juicefs-csi-sidecar`）

```bash
# 1. 构建并推送 Sidecar 镜像
docker build -t your-registry.example.com/sandbox/juicefs-csi-sidecar:v1 ./juicefs-csi-sidecar
docker push your-registry.example.com/sandbox/juicefs-csi-sidecar:v1

# 2. 在 OpenKruise 中放行 csi.juicefs.com 驱动
bash ./juicefs-csi-sidecar/enable-openkruise-juicefs-csi.sh

# 3. 部署带 JuiceFS Sidecar 的 SandboxSet 模板（先将 YAML 中镜像替换为你的仓库地址）
kubectl apply -f ./juicefs-csi-sidecar/sandboxset-dev-python-jfs.yaml
```

### 3. 部署 `e2b-snapshot-proxy` 并切流

```bash
# 1. 构建并推送代理镜像
docker build -t your-registry.example.com/sandbox/e2b-snapshot-proxy:v1.1 ./e2b-snapshot-proxy
docker push your-registry.example.com/sandbox/e2b-snapshot-proxy:v1.1

# 2. 部署 RBAC、Deployment 与 Service（挂载共享 JuiceFS PVC: pvc-sandbox-jfs）
kubectl apply -f ./e2b-snapshot-proxy/k8s/01-deploy.yaml

# 3. 通过 Traefik 接管 api.sandbox.local 控制面（如需 1 秒无损回滚，kubectl delete 此文件即可）
kubectl apply -f ./e2b-snapshot-proxy/k8s/02-traefik-route.yaml
```

### 4. 运行 E2B 30 项全量协议兼容性实测

```bash
python3 ./conformance/e2b-full-conformance-test.py \
  --domain sandbox.local \
  --api-key "e2b_your_api_key_here" \
  --scheme https \
  --gateway-ip "<your-traefik-ip>" \
  --gateway-port 443 \
  --template dev-python-jfs \
  --pv pv-sandbox-jfs
```

---

## 实测能力与边界

| 能力 | 机制 | 实测耗时 | 说明 |
|---|---|---:|---|
| `POST /sandboxes/{id}/snapshots` | `juicefs clone -p` 元数据 CoW | **~190ms** | 零数据拷贝，不中断源沙箱 |
| `POST /sandboxes` (`templateID=snapshotID`) | CoW 克隆 + `SandboxSet` 预热池认领 | **~2.6s** | 支持同一快照并发 Fork 多个独立隔离沙箱 |
| `DELETE /snapshots/{id}` | 引用计数安全删除 | **~130ms** | 删除快照不影响已 Fork 沙箱 |
| `Pause` / `Resume` | 透传 OpenKruise 原生停机保卷 | ~1.2s / ~10s | 释放 100% CPU/内存，保留 `/workspace` |
| 官方 Python / TS `e2b` SDK | 标准 E2B 协议兼容 | - | 需配置 `*.sandbox.local` 泛解析及 CA 证书信任 |

> **边界说明**：基于 JuiceFS 的快照保留 `/workspace` 下的全部代码、文件、git 历史及虚拟环境/依赖缓存，**不保留快照前的内存变量与后台运行进程**。完整 API 与 SDK 指南请见 [docs/sandbox-e2b-protocol.md](docs/sandbox-e2b-protocol.md) 与 [docs/sandbox-e2b-openapi.yaml](docs/sandbox-e2b-openapi.yaml)。

---

## Roadmap

- [x] `JuiceFSBackend`（基于 `juicefs clone` 的毫秒级 CoW 文件系统快照）
- [x] OpenKruise Agents 动态 CSI 挂载 `csi.juicefs.com` Sidecar（支持多 `subPath`）
- [x] 官方 Python / TypeScript `e2b` SDK 1.x / 2.x 协议兼容与 30 项全量验收套件
- [ ] `CSIBlockBackend`（对接 Ceph RBD / LVM Thin 等支持 `VolumeSnapshot` 的块存储，实现全盘 OverlayFS CoW 快照）

## License

Apache License 2.0. See [LICENSE](LICENSE).
