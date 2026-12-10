# OSS CSI 全链路可观测性与高并发运维手册

> **适用范围**：`agent-deploy` 生产环境（OSS + ossfs 1.0 四组件架构）  
> **配套组件**：`oss-watchdog`（`deploy/oss/oss-watchdog-deploy.yaml`）、`OSS CSI Storage` Grafana 看板（`deploy/grafana/dashboards/oss-csi-storage.json`）、门户「OSS 存储」运维页。

---

## 1. 部署与接入清单

1. **构建并部署 `oss-watchdog`**：
   ```bash
   make oss-watchdog VERSION=v1.0.0
   # 修改 deploy/oss/oss-watchdog-deploy.yaml 中的 bucket、url 与 PROMETHEUS_URL
   kubectl apply -f deploy/oss/oss-watchdog-deploy.yaml
   ```
2. **更新 `api-server`（若修改了 `OSS_WATCHDOG_URL`）**：
   - 默认地址为 `http://oss-watchdog.agent-deploy-system.svc.cluster.local:8080`（已写入 `deploy/api-server-deploy.yaml`）。
3. **更新监控抓取与告警**：
   - 更新 `deploy/prometheus/prometheus-agent-deploy.yaml`（包含 `oss-csi-*` 与 `oss-watchdog`）；
   - 应用告警规则 `deploy/prometheus/alert-rules-oss-csi.yaml`；
   - 导入 Grafana 看板 `deploy/grafana/dashboards/oss-csi-storage.json`。
4. **高并发前置防爆（新建/重启 FUSE Pod 生效，不中断存量 I/O）**：
   ```bash
   kubectl apply -f deploy/oss/csi-plugin-fuse-configmap.yaml
   kubectl -n default rollout restart ds/csi-plugin-oss deploy/csi-controller-oss
   ```

---

## 2. 门户「OSS 存储」页面能力与安全边界

- **四组件全景**：实时展示 `csi-controller-oss`、`csi-plugin-oss`、`ack-csi-fuse` FUSE Pods 与 `Running Workspace` 的对账汇总。
- **主动同步测试**：点击「立即执行同步测试」通过 `oss-watchdog` 挂在 `/.oss-canary` 的独立卷写入 `4KB + 4MiB` 双文件 → 直连 OSS HTTP API 校验 SHA-256 → 双保险删除清理（含 10 分钟 TTL 兜底）。
- **单 Workspace 存储体检**：输入 Workspace 名，实时串联 `Workspace -> PVC -> PV -> VolumeAttachment -> FUSE Pod` 并分析最近 `ossfs` 错误日志，**不增加 Prometheus 时序基数**。
- **孤儿 FUSE Pod 安全清理（4 道 fail-closed 门禁）**：
  1. 仅限 `ack-csi-fuse` 命名空间，且排除 `oss-watchdog` 自身的 Canary FUSE Pod；
  2. 无活跃 `VolumeAttachment` 且无非 Terminating 业务 Pod 挂载；
  3. 孤立观察时长 `>= 5 分钟`；
  4. 查询 `PROMETHEUS_URL` 确认近 2 分钟网络 `rx` 与 `tx` 速率均为 `0`（若 `PROMETHEUS_URL` 未配置、不可达或无指标，**默认拒绝清理**）。
- **红线**：`oss-watchdog` ClusterRole 严格只读，门户**不删除、不重建任何业务 Workspace Pod**。

---

## 3. 高并发 6 类常见故障排查与止损

| 场景 | 监控信号 | 排查与止损动作 |
| :--- | :--- | :--- |
| **1. 单 Bucket 元数据 QPS 风暴（503 SlowDown）** | `OSSFuseLogErrorsSpike{category="slowdown_503"}`、金丝雀校验耗时飙升 | 看 Grafana「Top-10 噪邻」面板定位高频扫描/写吞吐 Workspace；与用户确认后暂停异常批处理或拆 Bucket |
| **2. FUSE Pod OOM / Workspace 假 Running** | `OSSFuseFakeRunningWorkspaces`、`OSSFusePodOOMDetected` | 在门户「OSS 存储」定位受影响 Workspace；确认业务容器内 `/workspace` 报 `ENOTCONN` 后，由用户或业务侧重启恢复挂载；应用 `csi-plugin-fuse-configmap.yaml` 防无限膨胀 |
| **3. 节点级插件失联** | `OSSCSIPluginTargetDown`、`csi-plugin-oss` NotReady | **第一时间 `kubectl cordon <node>`** 阻止新 Workspace 调度到故障节点（已挂载 I/O 通常继续），再排查该节点 `csi-plugin` 与 `/run/fuse.ossfs` |
| **4. 单节点噪邻吃满带宽/内存/缓存盘** | `OSSFuseNodeMemoryHigh`、Top-10 噪邻面板 | 看 Top-10 噪邻中的 `node` 与 `workspace`；检查节点 `df -h` 与 conntrack，必要时 `cordon` 该节点避免继续调度 |
| **5. 孤儿 FUSE Pod 堆积** | `OSSFuseOrphanPodsHigh`、`OSSVolumeAttachmentStuck{direction="detach"}` | 检查滞留 `VolumeAttachment` 所在节点的 `csi-plugin-oss` 卸载日志；确认满足 4 道安全门禁后在门户清理孤儿 FUSE Pod |
| **6. 同步金丝雀连续失败** | `OSSSyncCanaryFailed`、`OSSSyncCanaryStale` | 先在门户看失败发生在 `write` 还是 `verify`：对照诊断日志排查 `oss-secret` AK 权限（`AccessDenied`）、签名版本（`SignatureDoesNotMatch`）或内网 OSS 连通性 |
