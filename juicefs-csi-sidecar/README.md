# `juicefs-csi-sidecar` — OpenKruise Agents 动态 CSI 挂卷 JuiceFS 适配器

按 `openkruise/agents` 官方动态 CSI 挂卷规范（`docs/proposals/20260608-dynamic-csi-mount.md`）实现的轻量 JuiceFS CSI Sidecar，**无需修改一行 OpenKruise 源码**，直接打通 `e2b.agents.kruise.io/csi-volume-config`（含 `subPath`、`readOnly`、`mountOptions`），原生兼容 `runc` 与 **`Kata Dragonball` 微虚机**。

## 3 步上线

### 1. 在 `<worker-node>` 导入镜像
```bash
tar -xzf juicefs-csi-sidecar-v1-amd64.tar.gz && cd juicefs-csi-sidecar-v1-amd64
ctr -n k8s.io images import juicefs-csi-sidecar-v1-amd64.tar
```

### 2. 在控制面放开 OpenKruise 驱动白名单并部署测试模板
```bash
bash enable-openkruise-juicefs-csi.sh
kubectl apply -f sandboxset-dev-python-jfs.yaml
kubectl -n sandbox-system get pod -l app=dev-python-jfs
```

### 3. 通过 E2B 协议动态挂卷验证
```bash
MGR_ADDR=$(kubectl -n sandbox-system get svc sandbox-manager -o jsonpath='{.spec.clusterIP}:{.spec.ports[0].port}')
E2B_API_URL="http://${MGR_ADDR}" E2B_GATEWAY_IP="" E2B_API_KEY=<你的key> TEMPLATE=dev-python-jfs \
  bash ../juicefs-single-node/03-verify-juicefs-openkruise.sh
```
