# 沙箱平台 E2B 全量接入协议与 SDK 文档

> 本文档面向外部业务平台、Agent 编排引擎与研发团队，提供标准 **E2B 协议** 的全量 HTTP API 规范与官方 **Python / TypeScript (`e2b`) SDK** 接入指南。
>
> - **协议兼容性**：兼容官方 E2B SDK `1.x` / `2.x`（自动兼容 `/sandboxes` 与 `/v2/sandboxes` 路由）
> - **快照与恢复**：支持毫秒级 CoW 文件系统快照（`Snapshot`）、一变多并发 Fork 恢复，以及停机保卷休眠唤醒（`Pause` / `Resume`）

---

## 目录

1. [接入前提与网关拓扑](#1-接入前提与网关拓扑)
2. [官方 Python / TypeScript E2B SDK 快速接入（推荐）](#2-官方-python--typescript-e2b-sdk-快速接入推荐)
3. [接口能力与实测兼容性总表](#3-接口能力与实测兼容性总表)
4. [控制面 API：沙箱生命周期管理](#4-控制面-api沙箱生命周期管理)
5. [控制面 API：Snapshot 快照与恢复（核心）](#5-控制面-apisnapshot-快照与恢复核心)
6. [控制面 API：模板、监控指标与日志](#6-控制面-api模板监控指标与日志)
7. [持久化存储挂载规范（多 subPath）](#7-持久化存储挂载规范多-subpath)
8. [数据面 API：进程与交互式 PTY（envd）](#8-数据面-api进程与交互式-ptyenvd)
9. [数据面 API：文件与目录操作（envd）](#9-数据面-api文件与目录操作envd)
10. [数据面 API：业务端口转发与 WebSocket](#10-数据面-api业务端口转发与-websocket)
11. [桌面沙箱控制 API（desktop-chrome）](#11-桌面沙箱控制-apidesktop-chrome)
12. [错误码与常见问题排查](#12-错误码与常见问题排查)

---

## 1. 接入前提与网关拓扑

### 1.1 访问平面与鉴权

所有南北向流量统一接入平台 HTTPS 网关（端口 `443`），按 `Host` 自动分流：

| 平面 | 访问地址 | 用途 | 鉴权 Header |
|---|---|---|---|
| **控制面** | `https://api.<E2B_DOMAIN>` | 沙箱创建、查询、续租、Pause/Resume、**Snapshot 快照**、指标、日志、模板 | `X-API-Key: <E2B_API_KEY>` |
| **数据面（envd）** | `https://49983-<sandboxID>.<E2B_DOMAIN>` | 命令执行、交互式 PTY、文件上传下载、目录操作、实时指标 | `X-Access-Token: <envdAccessToken>`<br>（`process.*` / `filesystem.*` 另需 `Authorization: Basic base64("user:")`） |
| **业务端口转发** | `https://<port>-<sandboxID>.<E2B_DOMAIN>` | 访问沙箱内监听 `0.0.0.0:<port>` 的 HTTP / WebSocket 服务 | `X-Access-Token: <envdAccessToken>` |
| **桌面控制面** | `https://9000-<sandboxID>.<E2B_DOMAIN>` | `desktop-chrome` 模板截屏与键鼠控制 | `X-Access-Token: <envdAccessToken>` |
| **浏览器 CDP** | `https://9222-<sandboxID>.<E2B_DOMAIN>` | `desktop-chrome` 模板 Playwright / Puppeteer 调试 | `X-Access-Token: <envdAccessToken>` |

### 1.2 客户端必须满足的两个网络前提（使用官方 SDK 必看）

1. **泛域名 DNS 解析（必须）**
   - 需在内网 DNS（或客户端 `dnsmasq`）将 **`*.<E2B_DOMAIN>`**（如 `*.sandbox.local`）指向平台网关 IP。
   - 注意：`/etc/hosts` 不支持通配符，仅配置 `api.sandbox.local` 无法访问数据面 `49983-<sandboxID>.sandbox.local`。
2. **信任平台 HTTPS 证书（若内网使用自签名证书）**
   - **Python (`e2b` SDK)**：向平台运维获取 CA 证书文件 `ca.crt`，配置环境变量：
     ```bash
     export SSL_CERT_FILE="/path/to/ca.crt"
     ```
   - **Node.js / TypeScript (`e2b` SDK)**：配置环境变量：
     ```bash
     export NODE_EXTRA_CA_CERTS="/path/to/ca.crt"
     ```
   - **联调阶段临时跳过证书校验**（仅限内网测试，生产请使用 CA 证书）：
     - Node.js：`export NODE_TLS_REJECT_UNAUTHORIZED=0`
     - `curl`：加 `-k` 参数

### 1.3 通用环境变量约定

```bash
export E2B_DOMAIN="sandbox.local"
export E2B_API_KEY="e2b_你的APIKey"
export SANDBOX_ID="<创建沙箱返回的 sandboxID>"
export ENVD_TOKEN="<创建或查询沙箱返回的 envdAccessToken>"
```

---

## 2. 官方 Python / TypeScript E2B SDK 快速接入（推荐）

平台完整兼容官方 **`e2b`** Python 与 TypeScript SDK，业务方无需手写 Connect 帧协议，**仅需配置 `E2B_DOMAIN` 与 `E2B_API_KEY` 即可直接调用**。

### 2.1 SDK 能力边界说明

- **完全开箱即用**：`Sandbox.create`、`Sandbox.connect`、`Sandbox.list`、`sbx.set_timeout`、`sbx.kill`、`sbx.commands.run`、`sbx.pty`、`sbx.files.read/write/list/make_dir/rename/remove`、`sbx.get_host(port)`、`sbx.pause` / `beta_pause`、`create_snapshot` / `list_snapshots` / `delete_snapshot`、`Sandbox.create(template=snapshot_id)`。
- **Snapshot 与 Pause 行为说明**：
  - 持久化与快照范围覆盖 **`/workspace` 下的全部文件、代码、git 历史及 `/workspace` 内的虚拟环境/包缓存**；
  - 恢复（`Sandbox.create(template=snapshot_id)` 或 `Resume`）时为全新进程环境，**不保留快照/暂停前的内存变量与运行中后台进程**；
  - 建议将 Python 虚拟环境建在 `/workspace/.venv`、依赖缓存指向 `/workspace/.cache`，即可随快照一键继承全部依赖。
- **不支持的极少数 SDK 方法**：`upload_url()` / `download_url()`（请直接用 `sbx.files.write` / `read`）、`e2b template build` 在线构建模板（新增模板需走容器镜像）。

### 2.2 Python SDK 完整示例

```bash
pip install e2b
```

```python
import json
import os
from e2b import Sandbox

os.environ["E2B_DOMAIN"] = "sandbox.local"
os.environ["E2B_API_KEY"] = "e2b_你的APIKey"
# 如内网使用自签名证书，指定平台 CA 证书路径：
# os.environ["SSL_CERT_FILE"] = "/path/to/ca.crt"

# 1. 创建沙箱（选用支持持久化与快照的模板，并可选挂载公共/只读工作区）
mounts = [
    {"pvName": "pv-sandbox-jfs", "subPath": "/runs/task-01/agents/coder", "mountPath": "/workspace",  "readOnly": False},
    {"pvName": "pv-sandbox-jfs", "subPath": "/runs/task-01/shared",       "mountPath": "/mnt/shared", "readOnly": False},
    {"pvName": "pv-sandbox-jfs", "subPath": "/runs/task-01/docs",         "mountPath": "/mnt/docs",   "readOnly": True},
]
sbx = Sandbox.create(
    template="dev-python-jfs",
    timeout=1800,
    envs={"APP_ENV": "prod", "PIP_CACHE_DIR": "/workspace/.cache/pip"},
    metadata={
        "task_id": "task-01",
        "e2b.agents.kruise.io/csi-volume-config": json.dumps(mounts),
    },
)
print("Created sandbox:", sbx.sandbox_id)

# 2. 文件操作与命令执行
sbx.files.make_dir("/workspace/demo")
sbx.files.write("/workspace/demo/app.py", "print('hello v1')\n")
res = sbx.commands.run("python3 /workspace/demo/app.py", cwd="/workspace")
print("Run output:", res.stdout.strip())

# 3. 业务端口访问（假设沙箱内启动了 8000 端口服务）
print("Port 8000 URL:", f"https://{sbx.get_host(8000)}")

# 4. 创建快照（毫秒级 CoW，不影响源沙箱继续运行）
snap = sbx.create_snapshot(name="task-01-v1")
print("Snapshot ID:", snap.snapshot_id)

# 5. 查询快照列表
snaps = Sandbox.list_snapshots(sandbox_id=sbx.sandbox_id)
print("Snapshots:", snaps)

# 6. 从快照恢复 / 一变多并发 Fork 新沙箱（各分支读写完全隔离）
fork_a = Sandbox.create(template=snap.snapshot_id, timeout=1800)
fork_b = Sandbox.create(template="task-01-v1", timeout=1800)  # 也支持直接按快照 name 恢复
print("Fork A output:", fork_a.commands.run("python3 /workspace/demo/app.py").stdout.strip())

# 7. 暂停与唤醒（1 对 1 停机释放算力，唤醒保留 /workspace 文件）
fork_a.beta_pause()
fork_a = Sandbox.connect(fork_a.sandbox_id, timeout=1800)

# 8. 动态续期、删除快照与销毁沙箱
sbx.set_timeout(3600)
Sandbox.delete_snapshot(snap.snapshot_id)  # 删除快照不影响已 Fork 的沙箱
fork_a.kill()
fork_b.kill()
sbx.kill()
```

### 2.3 TypeScript / Node.js SDK 完整示例

```bash
npm install e2b
```

```ts
import { Sandbox } from 'e2b';

process.env.E2B_DOMAIN = 'sandbox.local';
process.env.E2B_API_KEY = 'e2b_你的APIKey';
// 如内网使用自签名证书：
// process.env.NODE_EXTRA_CA_CERTS = '/path/to/ca.crt';

// 1. 创建沙箱（不传 csi-volume-config 时，-jfs 模板也会自动分配独立 /workspace）
const sbx = await Sandbox.create('dev-python-jfs', {
  timeoutMs: 1800_000,
  envs: { APP_ENV: 'prod' },
  metadata: { task_id: 'task-01' },
});

// 2. 写文件 & 执行命令
await sbx.files.write('/workspace/index.js', 'console.log("hello v1");\n');
const res = await sbx.commands.run('node /workspace/index.js', { cwd: '/workspace' });
console.log('Stdout:', res.stdout.trim());

// 3. 创建快照 & 查询列表
const snap = await sbx.createSnapshot({ name: 'task-01-v1' });
const snapList = await Sandbox.listSnapshots({ sandboxId: sbx.sandboxId });
console.log('Snapshots:', snapList);

// 4. 从快照恢复 / Fork 新沙箱
const forked = await Sandbox.create(snap.snapshotId, { timeoutMs: 1800_000 });
const res2 = await forked.commands.run('node /workspace/index.js');
console.log('Forked stdout:', res2.stdout.trim());

// 5. 续期、清理快照与销毁沙箱
await sbx.setTimeout(3600_000);
await Sandbox.deleteSnapshot(snap.snapshotId);
await forked.kill();
await sbx.kill();
```

---

## 3. 接口能力与实测兼容性总表

| 分类 | 接口 | 支持状态 | 典型耗时 | 说明 |
|---|---|---|---:|---|
| **控制面-生命周期** | `POST /sandboxes`（含 `/v2/sandboxes`） | ✅ 支持 | ~2.6–4.0s | 支持基础创建、多 `subPath` CSI 挂卷、从 `snapshotID` Fork |
| | `GET /v2/sandboxes` | ✅ 支持 | < 10ms | 分页查询运行中沙箱列表 |
| | `GET /sandboxes/{sandboxID}` | ✅ 支持 | < 10ms | 获取沙箱详情与 `envdAccessToken` |
| | `POST /sandboxes/{sandboxID}/timeout` | ✅ 支持 | ~12ms | 动态续租 |
| | `POST /sandboxes/{sandboxID}/connect` | ✅ 支持 | ~30ms | 重连并续期（兼容 `/v2/.../connect`） |
| | `POST /sandboxes/{sandboxID}/pause` | ✅ 支持 | ~1.2s | 停机释放算力、保留 `/workspace`（不保内存进程） |
| | `POST /sandboxes/{sandboxID}/resume` | ✅ 支持 | ~10s | 原位唤醒已暂停沙箱（返回 `204`） |
| | `DELETE /sandboxes/{sandboxID}` | ✅ 支持 | ~25ms | 立即销毁沙箱（持久化存储数据保留） |
| **控制面-Snapshot** | `POST /sandboxes/{sandboxID}/snapshots` | ✅ 支持 | **~190ms** | CoW 毫秒级文件系统快照（同时兼容 `/snapshot`） |
| | `GET /snapshots` | ✅ 支持 | < 10ms | 分页列表，支持 `sandboxID`、`name` 过滤 |
| | `POST /sandboxes` (`templateID=snapshotID`) | ✅ 支持 | **~2.6s** | 从快照恢复 / 一变多并发 Fork |
| | `DELETE /snapshots/{snapshotID}` | ✅ 支持 | ~130ms | 安全删除快照，不影响已 Fork 沙箱 |
| **控制面-模板/监控** | `GET /templates` & `GET /templates/{id}` | ✅ 支持 | ~10ms | 查询集群可用模板（`SandboxSet`） |
| | `GET /sandboxes/{sandboxID}/metrics` | ✅ 支持 | ~15ms | 聚合沙箱 `envd` CPU / 内存实时指标 |
| | `GET /sandboxes/metrics?sandbox_ids=...` | ✅ 支持 | ~20ms | 批量查询多沙箱指标 |
| | `GET /sandboxes/{sandboxID}/logs` | ✅ 支持 | ~15ms | 拉取沙箱主容器运行日志 |
| | `GET /events/sandboxes/{sandboxID}` | ❌ 不支持 | - | 暂未实现生命周期事件流 |
| | `POST /templates`（在线构建模板） | ❌ 不支持 | - | 新增模板走标准容器镜像与 K8s `SandboxSet` |
| **数据面-envd** | `GET /health`、`GET /metrics` | ✅ 支持 | < 10ms | 沙箱健康检查与内部指标 |
| | `POST /process.Process/Start`、`List`、`Connect`、`SendInput`、`Update`、`SendSignal` | ✅ 支持 | ~10–300ms | 命令执行（Connect 流式）与交互式 PTY 全套 |
| | `POST /files`、`GET /files` | ✅ 支持 | ~35–65ms | 文件上传与下载（暂不支持预签名 `upload_url`/`download_url`） |
| | `POST /filesystem.Filesystem/Stat`、`ListDir`、`MakeDir`、`Move`、`Remove`、`WatchDir` | ✅ 支持 | ~10–30ms | 文件系统全套操作 |
| **数据面-网络/桌面** | `https://<port>-<id>.<domain>` / `wss://...` | ✅ 支持 | ~25ms | 任意业务端口 HTTP 与 WebSocket 转发 |
| | `desktop-chrome`（`9000` 控制 + `9222` CDP） | ✅ 支持 | ~50ms | 图形桌面截屏、键鼠模拟与 Playwright 调试 |

---

## 4. 控制面 API：沙箱生命周期管理

基础地址：`https://api.${E2B_DOMAIN}`，鉴权 Header：`X-API-Key: ${E2B_API_KEY}`。

### 4.1 创建沙箱

- **接口**：`POST /sandboxes`（兼容 `POST /v2/sandboxes`）

#### 请求参数

| 参数名 | 类型 | 必填 | 默认值 / 范围 | 说明 |
|---|---|---:|---|---|
| `templateID` | `string` | 必填 | - | 模板名（如 `dev-python-jfs`、`desktop-chrome`）或已创建的 **`snapshotID` / 快照 `name`** |
| `timeout` | `integer` | 可选 | `300`（60~86400） | 初始存活秒数 |
| `autoPause` | `boolean` | 可选 | `false` | 到期是否自动暂停 |
| `envVars` | `object<string,string>` | 可选 | `{}` | 注入沙箱进程的环境变量 |
| `metadata` | `object<string,string>` | 可选 | `{}` | 自定义业务标签（value 必须为字符串） |
| `metadata["e2b.agents.kruise.io/csi-volume-config"]` | `string` | 可选 | 自动分配 | 多 `subPath` 持久化挂卷 JSON 数组，详见 [第 7 节](#7-持久化存储挂载规范多-subpath)；若选用 `-jfs` 模板且未传 `/workspace`，平台自动分配独立目录 |

#### Request 示例

```bash
curl -sk -X POST "https://api.${E2B_DOMAIN}/sandboxes" \
  -H "Content-Type: application/json" \
  -H "X-API-Key: ${E2B_API_KEY}" \
  -d '{
    "templateID": "dev-python-jfs",
    "timeout": 1800,
    "envVars": { "APP_ENV": "prod" },
    "metadata": { "task_id": "task-001" }
  }'
```

#### Response 示例（`201 Created`）

```json
{
  "templateID": "dev-python-jfs",
  "sandboxID": "aoqmcqdfaaabe",
  "clientID": "",
  "startedAt": "2026-12-23T09:14:45Z",
  "endAt": "2026-12-23T09:44:45Z",
  "envdVersion": "0.2.10",
  "envdAccessToken": "22586d9f4c8e1a...<token>",
  "domain": "sandbox.local",
  "cpuCount": 2,
  "memoryMB": 2048,
  "diskSizeMB": 8192,
  "metadata": { "task_id": "task-001" },
  "state": "running"
}
```

### 4.2 列表、详情、续租、重连、暂停、唤醒、销毁

| 操作 | 方法与路径 | Request Body | 成功响应 |
|---|---|---|---|
| **查询列表** | `GET /v2/sandboxes?limit=20&nextToken=&state=running` | 无 | `200 OK` (`SandboxInfo[]`) |
| **查询详情** | `GET /sandboxes/{sandboxID}` | 无 | `200 OK` (`SandboxInfo`) |
| **动态续租** | `POST /sandboxes/{sandboxID}/timeout` | `{"timeout": 1800}` | `204 No Content` |
| **重连沙箱** | `POST /sandboxes/{sandboxID}/connect` | `{"timeout": 1800}` | `200 OK` (`SandboxInfo`) |
| **暂停沙箱** | `POST /sandboxes/{sandboxID}/pause` | `{"memory": false}`（可选） | `204 No Content` |
| **唤醒沙箱** | `POST /sandboxes/{sandboxID}/resume` | `{"timeout": 1800}` | `204 No Content` |
| **销毁沙箱** | `DELETE /sandboxes/{sandboxID}` | 无 | `204 No Content` |

---

## 5. 控制面 API：Snapshot 快照与恢复（核心）

### 5.1 创建快照

- **接口**：`POST /sandboxes/{sandboxID}/snapshots`（兼容 `/snapshot` 及 `/v2/sandboxes/{sandboxID}/snapshots`）

| 参数名 | 位置 | 类型 | 必填 | 默认值 | 说明 |
|---|---|---|---:|---|---|
| `sandboxID` | Path | `string` | 必填 | - | 源沙箱 ID（须为支持持久化的运行中沙箱） |
| `name` | Body | `string` | 可选 | - | 自定义快照名称/标签（支持按名称恢复） |
| `memory` | Body | `boolean` | 可选 | `false` | 当前固定为文件系统级 CoW 快照（传 `true` 亦按文件系统快照执行） |
| `skipIfUnchanged` | Body | `boolean` | 可选 | `false` | 为 `true` 且已有上次快照时直接复用上次 `snapshotID` |

```bash
curl -sk -X POST "https://api.${E2B_DOMAIN}/sandboxes/${SANDBOX_ID}/snapshots" \
  -H "Content-Type: application/json" \
  -H "X-API-Key: ${E2B_API_KEY}" \
  -d '{"name": "task-01-step2", "memory": false}'
```

#### Response 示例（`201 Created`）

```json
{
  "snapshotID": "snap_2a9e2989507c",
  "names": ["task-01-step2"]
}
```

### 5.2 查询快照列表

- **接口**：`GET /snapshots?sandboxID=&name=&limit=100&nextToken=`

```bash
curl -sk -H "X-API-Key: ${E2B_API_KEY}" \
  "https://api.${E2B_DOMAIN}/snapshots?sandboxID=${SANDBOX_ID}&limit=20"
```

#### Response 示例（`200 OK`）

```json
[
  {
    "snapshotID": "snap_2a9e2989507c",
    "names": ["task-01-step2"],
    "sourceSandboxID": "aoqmcqdfaaabe",
    "sourceTemplateID": "dev-python-jfs",
    "createdAt": "2026-12-23T09:14:52Z"
  }
]
```

### 5.3 从快照恢复 / Fork 新沙箱

- **接口**：`POST /sandboxes`（传入 `templateID: "<snapshotID 或快照 name>"`）
- **说明**：自动 CoW 克隆出独立可写 `/workspace` 目录，并从原基础模板预热池秒级分配全新沙箱。支持同一个 `snapshotID` 并发 Fork 任意多个互不干扰的沙箱。

```bash
curl -sk -X POST "https://api.${E2B_DOMAIN}/sandboxes" \
  -H "Content-Type: application/json" \
  -H "X-API-Key: ${E2B_API_KEY}" \
  -d '{"templateID": "snap_2a9e2989507c", "timeout": 1800}'
# 返回: 201 Created (全新 SandboxInfo)
```

### 5.4 删除快照

- **接口**：`DELETE /snapshots/{snapshotID}`（同时支持按快照 `name` 删除，及兼容 `DELETE /templates/{snapshotID}`）
- **说明**：删除快照元数据并释放未被引用的对象块，**不影响**已从该快照 Fork 出来的任何沙箱。

```bash
curl -sk -X DELETE "https://api.${E2B_DOMAIN}/snapshots/snap_2a9e2989507c" \
  -H "X-API-Key: ${E2B_API_KEY}"
# 返回: 204 No Content
```

---

## 6. 控制面 API：模板、监控指标与日志

| 能力 | 方法与路径 | 返回示例 |
|---|---|---|
| **查询可用模板** | `GET /templates` | `[{"templateID":"dev-python-jfs","aliases":["dev-python-jfs"],"cpuCount":2,"memoryMB":2048,"diskSizeMB":8192}]` |
| **查询模板详情** | `GET /templates/{templateID}` | 单个 `TemplateInfo` JSON |
| **单沙箱实时指标** | `GET /sandboxes/{sandboxID}/metrics` | `[{"timestamp":"...","cpuCount":2,"cpuUsedPct":1.2,"memUsed":...,"memTotal":...}]` |
| **批量查询指标** | `GET /sandboxes/metrics?sandbox_ids=id1,id2` | `{"sandboxes":{"id1":{...},"id2":{...}}}` |
| **查询沙箱日志** | `GET /sandboxes/{sandboxID}/logs?limit=200` | `{"logs":[{"timestamp":"...","line":"..."}]}` |

---

## 7. 持久化存储挂载规范（多 `subPath`）

将挂载规则数组 JSON 序列化为字符串，写入 `POST /sandboxes` 的 `metadata["e2b.agents.kruise.io/csi-volume-config"]`（需选用内置 CSI Sidecar 的模板，如 `dev-python-jfs`）。

| 字段 | 类型 | 必填 | 默认值 | 说明 |
|---|---|---:|---|---|
| `pvName` | `string` | 必填 | - | 集群 PV 名称（当前为 `pv-sandbox-jfs`） |
| `subPath` | `string` | 可选 | `""` | PV 下隔离目录路径，不存在时自动创建，禁止包含 `..` |
| `mountPath` | `string` | 必填 | `/workspace` | 沙箱内挂载点，须为 `/workspace`、`/mnt/*` 或 `/data*`，同沙箱内不可重复 |
| `readOnly` | `boolean` | 可选 | `false` | `true` 只读，`false` 可读写 |

### 推荐多 Agent 协作目录规划

- **单 Agent 私有工作区**：`mountPath: "/workspace"`，`subPath: "/runs/<task_id>/agents/<agent_id>"`，`readOnly: false`
- **多 Agent 公共协作区**：`mountPath: "/mnt/shared"`，`subPath: "/runs/<task_id>/shared"`，`readOnly: false`
- **只读规范/知识库**：`mountPath: "/mnt/docs"`，`subPath: "/shared/docs/<project>"`，`readOnly: true`

---

## 8. 数据面 API：进程与交互式 PTY（envd）

- **基础地址**：`https://49983-${SANDBOX_ID}.${E2B_DOMAIN}`
- **鉴权 Header**：`X-Access-Token: ${ENVD_TOKEN}` 与 `Authorization: Basic $(printf 'user:' | base64)`

| 能力 | 方法与路径 | Request 格式 / Body | 返回 |
|---|---|---|---|
| **健康检查** | `GET /health` | 无 | `204 No Content` |
| **内部指标** | `GET /metrics` | 无 | `200 OK` (`{"cpu_count", "cpu_used_pct", "mem_used_mib", "mem_total_mib"}`) |
| **执行命令 / PTY** | `POST /process.Process/Start` | Connect 帧（`1B flags + 4B大端长度 + JSON`）：`{"process":{"cmd":"/bin/sh","args":["-lc","..."],"cwd":"/workspace","envs":{}},"pty":{"size":{"cols":120,"rows":36}}}` | Connect 事件流（`start` / `data` / `end`，`stdout`/`stderr` 为 Base64） |
| **查询运行进程** | `POST /process.Process/List` | `{}` | `{"processes":[...]}` |
| **重连进程输出流** | `POST /process.Process/Connect` | Connect 帧：`{"process":{"pid":45}}` | Connect 事件流 |
| **发送输入** | `POST /process.Process/SendInput` | `{"process":{"pid":45},"input":{"pty":"<base64>"}}` | `{}` |
| **调整 PTY 尺寸** | `POST /process.Process/Update` | `{"process":{"pid":45},"pty":{"size":{"cols":140,"rows":40}}}` | `{}` |
| **发送终止信号** | `POST /process.Process/SendSignal` | `{"process":{"pid":45},"signal":"SIGNAL_SIGTERM\|SIGNAL_SIGKILL"}` | `{}` |

---

## 9. 数据面 API：文件与目录操作（envd）

基础地址：`https://49983-${SANDBOX_ID}.${E2B_DOMAIN}`。

| 能力 | 方法与路径 | 参数 / Request Body | 返回 |
|---|---|---|---|
| **上传文件** | `POST /files?path=<encoded>&username=user` | `multipart/form-data` 字段 `file` | `[{"name","path","type"}]` |
| **下载文件** | `GET /files?path=<encoded>&username=user` | Query: `path`, `username` | 文件二进制流 |
| **查看元信息** | `POST /filesystem.Filesystem/Stat` | `{"path":"/workspace/app.py"}` | `{"entry":{...}}` |
| **浏览目录** | `POST /filesystem.Filesystem/ListDir` | `{"path":"/workspace","depth":2}` | `{"entries":[...]}` |
| **创建目录** | `POST /filesystem.Filesystem/MakeDir` | `{"path":"/workspace/src"}` | `{"entry":{...}}` |
| **移动/重命名** | `POST /filesystem.Filesystem/Move` | `{"source":"/workspace/a","destination":"/workspace/b"}` | `{"entry":{...}}` |
| **删除路径** | `POST /filesystem.Filesystem/Remove` | `{"path":"/workspace/tmp"}` | `{}` |
| **监听目录变更** | `POST /filesystem.Filesystem/WatchDir` | Connect 帧：`{"path":"/workspace","recursive":true}` | 实时变更事件流 |

---

## 10. 数据面 API：业务端口转发与 WebSocket

当沙箱内启动任意监听在 `0.0.0.0:<port>` 的服务（如 FastAPI `8000`、Vite `3000`、Jupyter `8888`）时，外部直接访问：
- **HTTP**：`https://<port>-${SANDBOX_ID}.${E2B_DOMAIN}/<path>`（Header：`X-Access-Token: ${ENVD_TOKEN}`）
- **WebSocket**：`wss://<port>-${SANDBOX_ID}.${E2B_DOMAIN}/<ws_path>`

---

## 11. 桌面沙箱控制 API（`desktop-chrome`）

基础地址：`https://9000-${SANDBOX_ID}.${E2B_DOMAIN}`（CDP 端口 `9222`），鉴权：`X-Access-Token: ${ENVD_TOKEN}`。

| 能力 | 方法与路径 | Request Body | 返回 |
|---|---|---|---|
| **健康检查** | `GET /healthz` | 无 | `{"ok":true,"display":":99","resolution":"1280x800","cdp_port":9222}` |
| **桌面截屏** | `GET /screenshot` | 无 | `image/png` |
| **打开网址** | `POST /open_url` | `{"url":"https://..."}` | `{"ok":true,"url":"..."}` |
| **鼠标点击** | `POST /click` | `{"x":640,"y":360,"button":1,"double":false}` | `{"ok":true}` |
| **输入文本** | `POST /type` | `{"text":"hello"}` | `{"ok":true}` |
| **发送按键** | `POST /key` | `{"key":"Return"}` | `{"ok":true}` |

---

## 12. 错误码与常见问题排查

| 状态码 / 现象 | 常见原因 | 处理建议 |
|---|---|---|
| `400 Bad Request` | `templateID` 缺失、`csi-volume-config` 非法 JSON、`mountPath` 非法或对无挂卷模板拍快照 | 检查 JSON 字段格式；拍快照需使用 `-jfs` 类持久化模板 |
| `401 Unauthorized` | `X-API-Key` 或 `X-Access-Token` 错误/缺失 | 控制面核对 `X-API-Key`；数据面核对 `envdAccessToken` 及 `Authorization: Basic` |
| `404 Not Found` | `sandboxID` / `snapshotID` / `templateID` 不存在或已过期 | 调用 `GET /v2/sandboxes` 或 `GET /snapshots` 确认资源是否存活 |
| `500 Internal Server Error` | 预热池耗尽、CSI 挂卷或 `juicefs clone` 异常 | 核对模板支持 CSI Sidecar 且 `pvc-sandbox-jfs` 正常 |
| `502 / 504 Gateway Error` | 沙箱刚启动未就绪，或业务服务监听在 `127.0.0.1` 而非 `0.0.0.0` | 业务服务改为绑定 `0.0.0.0:<port>` |
| **Python / TS SDK 报 SSL 证书错** | 内网使用自签名 HTTPS 证书 | Python 设 `SSL_CERT_FILE=/path/to/ca.crt`；Node.js 设 `NODE_EXTRA_CA_CERTS=/path/to/ca.crt` |
| **SDK 创建成功但 `commands.run` 连不上** | 只配了 `/etc/hosts` 没配泛域名解析 `*.sandbox.local` | 内网 DNS 或 `dnsmasq` 添加 `*.sandbox.local -> <网关 IP>` |
