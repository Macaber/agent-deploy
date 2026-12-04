# 5万+ 存量 & 2,000~5,000 并发在线 Workspace 系统改造执行方案

> **适用读者**：项目负责人及后续负责具体编码实施的 AI 智能体（Agent）。  
> **当前代码基线**：`workspace-operator:v1.0.45`（`2C / 4Gi`, `GOMEMLIMIT=3200MiB`, `EGRESS_ENABLED=true` 已写入 [install.yaml](../../deploy/install.yaml) 作为现网默认路径，已合入 `feature-egress-broadcast-pacing` 与 **任务包 A** `fc599c23`）+ `api-server`（已合入 **任务包 D** `edaab1a3`，部署模板调整为 3 副本 × `4C / 4Gi`, `GOMEMLIMIT=3200MiB`）。  
> **目标规模**：集群存量 `50,000+` Workspace（约 `45,000~48,000` 处于 `Sleeping` / `Stopped` 状态），同时在线 `2,000~5,000` 个 `Running` Workspace，早高峰瞬时并发创建 / 唤醒请求 `500~1,000` 次。
> **当前改造进度**：✅ 任务包 A（`fc599c23`）、✅ 任务包 D（`edaab1a3`）已完成；🟡 任务包 B（Phase 1 代码已落地于 `feat/workspace-gateway-xjw`，见 [workspace_gateway_design.md](workspace_gateway_design.md)，待 Phase 0 止血后部署灰度）、🟡 任务包 E（部分已合入，剩余项待完成）；⬜ 任务包 C / F / G 待实施。

---

## 一、目标规模与核心数学约束（为什么不能靠简单调参硬扛 5 万+）

在 `1,000` 规模下只需调大内存/QPS、裁剪 Informer 缓存即可过关；但上升到 **`50,000+` 存量 + `2,000~5,000` 同时在线** 时，Kubernetes 原生资源模型、网络、存储与控制面存在多条**物理级硬天花板**，必须从架构与代码层同步改造。

### 1. 当前模型在 5 万+ 规模下的硬天花板

| 瓶颈维度 | 当前代码/配置现状 | 5 万存量 + 2,000~5,000 在线下的量化后果 |
| :--- | :--- | :--- |
| **etcd / K8s 对象爆炸** | 1 个 Workspace 常驻 8~10 个持久化对象（Workspace CR + Deployment + 1~3 RS + Service + EndpointSlice + Ingress + PVC + PV） | 50,000 存量 ≈ **400,000 ~ 500,000 个 K8s 对象**，直接击穿单集群 etcd 容量（默认 2GiB~8GiB）、APIServer Watch 缓存内存与 `kube-controller-manager` GC 吞吐 |
| **Service ClusterIP 池枯竭** | [workspace_controller.go](../../internal/controller/workspace_controller.go#L1468-L1534) 为每个 Workspace 永久保留 1 个 `ClusterIP` Service | 标准 `/16` Service CIDR 仅有 **65,534 个 IP**；50,000 个常驻 Service（即使 4.5 万个是 0 副本休眠态）直接耗尽集群 ClusterIP 池，其他服务无法创建 |
| **Ingress-Nginx 配置膨胀与 OOM** | [workspace_controller.go](../../internal/controller/workspace_controller.go#L1536-L1647) 独立创建 `<wsName>-ingress` 且 `proxy-read-timeout: 86400`；[ingress-deploy.yaml](../../deploy/ingress-deploy.yaml#L416-L515) 仅 2 副本 × 2Gi | 50,000 个独立 Ingress 生成上百 MB `nginx.conf`；频繁新建/变更触发连续 `nginx -s reload`，2,000~5,000 条长连接（WebIDE/WebSocket/SSE）无法及时排空，老 Worker 堆积必 OOM 并引发全员断连 |
| **Controller 冷启动直连 APIServer 点读风暴** | ✅ **任务包 A（`fc599c23`）已解决**：恢复 SC 缓存、裁剪 Pod 缓存、休眠短路、`spec-hash` 免直连读、消除重复 PVC Get、探针与抖动调优 | 原 250,000+ 次直连点读风暴与 14 分钟冷启动排队瓶颈已消除 |
| **API-Server 内存、带宽与同步阻塞** | ✅ **任务包 D（`edaab1a3`）已解决**：探活连接复用与超时直连修复、异步 202 + SSE、`workspaceCache` 裁剪/懒序列化/服务端分页与 gzip、Portal 服务端分页 + `<RunningDuration>`、`batch-restart` 解除 5,000 截断与 gzip/分片持久化 + 并发限速 | 5 万级分页实测 P99 `2.28ms`、探活连接复用率 `97.4%`、5 万目标 `batch-restart` ConfigMap 约 `240 KiB` |
| **OSS + ossfs 1.0 存储与 Pod 翻倍** | [workspace_controller.go](../../internal/controller/workspace_controller.go#L585-L689) 单 OSS Bucket + 每卷 1 个伴生 FUSE Pod（ReadinessProbe `TimeoutSeconds` 已在任务包 A 放宽至 5s，`PeriodSeconds` 保持 2s） | 2,000~5,000 在线 = **4,000~10,000 运行中 Pod**；单 OSS Bucket 极易触发 `503 SlowDown`；50,000 静默 PV + 50,000 PVC = 100,000 存储对象永久滞留 etcd |
| **Unified Egress（`EGRESS_ENABLED=true` 已为现网默认路径）** | 🟡 已合入 `broadcastPacer`（[egress_broadcast.go](../../internal/controller/egress_broadcast.go)）、`migrationCleanupDone` + Pod 标签筛选（[egress.go](../../internal/controller/egress.go#L194-L256)）以及 `RememberConfiguration` 先读缓存（`fc599c23`）；**仍待任务包 E 完成**：未收敛期 30 并发深拷贝 `DeploymentList`、同模式/休眠态无效广播、`requireLoadedProxy` 无缓存直连、[egress_status.go](../../cmd/api-server/egress_status.go#L80-L138) 每 5s 直连全量拉 3 张表、生产版 Envoy 仅单节点 2 副本 × `512Mi` | 冷启动或模式切换时仍有并发大列表拷贝与 5 万级广播队列积压；打开出站页每 5s 打爆 APIServer；生产版 2 副本 `512Mi` Envoy 单点且容量不足 |

### 2. 改造前后 K8s 资源对象规模对比（50,000 存量 + 5,000 在线）

| 资源类型 | 改造前对象数 | 改造后对象数（目标） | 核心瘦身手段 |
| :--- | :---: | :---: | :--- |
| `Workspace` (CR) | 50,000 | 50,000 | 核心元数据保留（或按多集群水平分片） |
| `Ingress` | 50,000 | **1**（泛域名/统一网关） | 任务包 B：废除单 Workspace 独立 Ingress |
| `Service` + `EndpointSlice` | 100,000 | **0**（直连 PodIP）或 **10,000**（仅活跃态按需保留） | 任务包 B：动态网关直连 PodIP，或休眠态回收 Service |
| `Deployment` + `ReplicaSet` | 100,000 ~ 150,000 | **0**（裸 Pod）或 **5,000**（休眠删除 Deployment） | 任务包 C：休眠回收计算对象 / 裸 Pod 编排 |
| `Pod`（含 FUSE Pod） | 4,000 ~ 10,000 | **2,000 ~ 5,000**（JuiceFS/CPFS 下无需伴生 FUSE Pod） | 任务包 F：共享存储取代单卷 FUSE Pod |
| `PV` + `PVC` | 100,000 | **16 ~ 32**（共享分片 PVC）或 **仅活跃态按需绑定** | 任务包 F：多 Bucket 分片共享 PVC / 长期休眠回收 PV&PVC |
| **合计 K8s 对象数** | **400,000 ~ 500,000** | **55,000 ~ 65,000（降幅 85%+）** | 控制面与 etcd 压力降至可长期稳定运行区间 |

---

## 二、可并行指派给智能体的任务包（Task Packages）

以下拆分 **7 个边界清晰的工程任务包（A ~ G）**，可直接作为独立 Prompt/工单分派给不同智能体实施。

---

### ✅ 任务包 A（P0 · 已完成 `fc599c23`）：Operator 零直连读、休眠短路与内存/探针调优

- **目标与边界**：在不改变外部资源模型的前提下，消除稳态和冷启动期间对 APIServer 的无谓直连请求、削减 Informer 内存并修复群体唤醒/删除时的放大效应。
- **涉及文件与核心符号**：
  - [cmd/main.go](../../cmd/main.go) (`newCacheOptions`, `newClientOptions`, `stripPodForCache`, `stripDeploymentForCache`)
  - [internal/controller/workspace_controller.go](../../internal/controller/workspace_controller.go) (`reconcile`, `canShortCircuitIdleWorkspace`, `reconcilePVC`, `reconcileDeployment`, `computeDeploymentSpecHash`, `resolveRunAsUser`, `volumeBlocksRunAsUser`, `maybeDeleteSharedNetworkPolicy`, `syncActiveInstances`, `getReadinessProbe`, `idleTimeoutJitter`, `workspaceRevisionHistoryLimit`)
  - [internal/controller/metrics.go](../../internal/controller/metrics.go) (`workspacePhaseTracker`)
  - [internal/controller/workspace_scale_a_test.go](../../internal/controller/workspace_scale_a_test.go)（验收单测）
- **详细实现设计**：
  - [x] 1. **恢复 `StorageClass` 缓存**：从 [cmd/main.go](../../cmd/main.go) 的 `DisableFor` 中移除 `&storagev1.StorageClass{}`（集群级仅数个对象，内存忽略不计），彻底消灭每轮 50,000 次直连 `StorageClass` Get/List。
  - [x] 2. **裁剪 `Pod` Informer 缓存对象**：在 `newCacheOptions()` 中为 `&corev1.Pod{}` 增加 `Transform: stripPodForCache`，仅保留 `ObjectMeta`（清除 `ManagedFields` 与非必要大 Annotations）、`Status.Phase`、`Status.PodIP`、`Status.StartTime`、`DeletionTimestamp` 和标签，剥离 `Spec` 与冗长 `ContainerStatuses`。
  - [x] 3. **休眠 / 停止态（`desiredReplicas == 0`）稳态短路**：在 `reconcile` 中，若目标应为 `0` 副本，且缓存中的 Deployment 已是 `0` 副本（或已删除）、`ws.Status.Phase` 已收敛为 `WorkspaceSleeping` / `WorkspaceStopped`、且 `ws.Status.PVCName != ""`（以及非禁用模式下 `Endpoint` 已存在），**直接短路跳过 `reconcilePVC` / `reconcileService` / `reconcileIngress`**，做到 **0 次 APIServer 直连调用**。
  - [x] 4. **Deployment `spec-hash` 缓存比对免直连读（已与 `EGRESS_ENABLED=true` 解耦）**：
     - 生成期望 PodSpec/DeploymentSpec 时计算确定性 SHA-256 存入 Deployment annotation `ai.example.com/spec-hash`；
     - 在 `stripDeploymentForCache` 中保留 `d.Annotations["ai.example.com/spec-hash"]`；
     - `egress.RememberConfiguration` 改为先读本地缓存，且 `reconcileDeployment` 稳态活跃路径仅读取缓存 Egress 模式并纳入 `spec-hash` 计算；
     - `reconcileDeployment` 优先读**缓存中**的 Deployment，若 `Replicas == desiredReplicas`、`Generation` 正常且 `spec-hash` 匹配，直接返回无需调用 `r.uncachedReader().Get`；仅在 hash 不一致或副本数需变更时才回源拉取完整 Deployment 更新。
  - [x] 5. **消除 `resolveRunAsUser` 重复 PVC Get**：将 `reconcilePVC` 内已读到的 `*corev1.PersistentVolumeClaim` 直接返回或传入 `reconcileDeployment -> resolveRunAsUser -> volumeBlocksRunAsUser`，避免同一轮 Reconcile 重复查询同一 PVC。
  - [x] 6. **修复 `maybeDeleteSharedNetworkPolicy` 批量删除 $O(D \times N)$ 扫描**：删除路径优先检查本地 `workspacePhases` 计数，避免每次删除全量 DeepCopy 50,000 个 Workspace。
  - [x] 7. **降低 `syncActiveInstances` 全量深拷贝频率**：默认同步周期从 `1m` 放宽至 `15m`，避免每分钟 DeepCopy 50,000 个完整 CR。
  - [x] 8. **缩减 RS 历史与探针/休眠防抖**：
     - `workspaceRevisionHistoryLimit` 从 `2` 降为 `0`（Recreate 策略无需保留多代旧 RS，5 万存量立省 5~10 万对象）；
     - `getReadinessProbe` 放宽 `TimeoutSeconds: 5, FailureThreshold: 3` 以容忍 FUSE 抖动，同时保持 `PeriodSeconds: 2`（避免 kubelet 在 `StartupProbe` 通过后白等一个长周期才标 Ready，拖慢创建/唤醒速度）；
     - `IdleTimeout` 的 `nextRequeue` 增加 `0~30s` 基于 `ws.Name` 哈希的确定性抖动（`idleTimeoutJitter`），防止早高峰群体启动后同时到期引发集中缩容惊群。
- **注意事项**：
  - 修改 `stripDeploymentForCache` 后务必验证 `d.Annotations` 只保留白名单 key（如 `ai.example.com/spec-hash`），防止引入大体积 `kubectl.kubernetes.io/last-applied-configuration` 导致内存反弹。
  - `spec-hash` 必须覆盖所有影响 Pod 模板的字段（含 `DefaultRunAsUser`、Egress 模式结果、Env、VolumeMounts、Probes、SecurityContext），并保证 `EGRESS_ENABLED=true` 下稳态活跃调谐同样满足 APIServer **0 写请求 / 0 uncached 读**。
- **验收标准**：
  - [x] `make manifests generate fmt vet && make test` 全部通过；
  - [x] 新增单测覆盖（[workspace_scale_a_test.go](../../internal/controller/workspace_scale_a_test.go)）：`spec-hash` 一致时 zero uncached Get、休眠稳态零外部读取、`resolveRunAsUser` 不重复 Get PVC、`IdleTimeout` jitter 有界。
- **前置依赖**：无。

---

### 🟡 任务包 B（P0 · Phase 1 代码已落地，待部署灰度）：废除单 Workspace 独立 Ingress + 按需/去 Service 化（路由层重构）

- **目标与边界**：彻底消除单 Workspace 独立 Ingress 引发的 `nginx.conf` 膨胀、`nginx -s reload` OOM 与 admission webhook `nginx -t` 10s 超时；解除 50,000 Service 耗尽 `/16` ClusterIP 池的死结。
- **当前进度**：设计已定稿 [workspace_gateway_design.md](workspace_gateway_design.md)，Phase 1 代码已在 `feat/workspace-gateway-xjw` 落地并通过单测（网关覆盖率约 60%，Operator envtest 全过），以下工程项按该文档 §四 分阶段推进：
- **涉及文件与组件**：
  - 新增 [`cmd/workspace-gateway/`](../../cmd/workspace-gateway/)：纯 Go 统一入口网关（`router.go` 路由表快照、`source.go` EndpointSlice / Pod 双数据源 informer、`proxy.go` 反向代理与限流、`metrics.go`）。
  - 新增 [`deploy/workspace-gateway-deploy.yaml`](../../deploy/workspace-gateway-deploy.yaml)：Deployment（4 副本、跨节点）、Service（含 `metrics` 端口供 Prometheus 发现）、PDB、只读 RBAC，以及 1 条静态泛域名 Ingress `workspace-unified-wildcard-ingress`。
  - 新增存量 Ingress 清理 / 重建工具 [`cmd/workspace-gateway-cleanup/`](../../cmd/workspace-gateway-cleanup/)（`--delete` / `--rebuild`，令牌桶限速、分波、dry-run、回滚强制 `--workspace-domain`）。
  - [internal/controller/workspace_controller.go](../../internal/controller/workspace_controller.go) (`reconcileIngress`；`workspacePredicate` 放行统一网关注解变化；Ingress 规格抽到 [workspace_ingress.go](../../internal/controller/workspace_ingress.go) 与清理工具共用) 与 [cmd/main.go](../../cmd/main.go)（新增开关参数）。
  - [deploy/ingress-deploy.yaml](../../deploy/ingress-deploy.yaml)（`worker-shutdown-timeout`、资源配置）。
  - 监控接入：[deploy/prometheus/prometheus-scrape.yaml](../../deploy/prometheus/prometheus-scrape.yaml) 的 `workspace-gateway` job 与 [servicemonitor-workspace-gateway.yaml](../../deploy/prometheus/servicemonitor-workspace-gateway.yaml)；离线镜像用 `make workspace-gateway-image VERSION=<v>`。
- **详细实现设计（以设计文档为准，此处只列工程项）**：
  - [ ] 0. **Phase 0 止血（硬前提）**：处理 `ingress-nginx-admission` webhook 10s 超时（`failurePolicy: Fail` 时连泛域名 Ingress 都会被拒绝），配置 `worker-shutdown-timeout`。验收：手动创建一个测试 Ingress 成功。
  - [x] 1. **Phase 1 · 网关**（代码 `4e9a202` + 复审修复 `56be599`）：`cmd/workspace-gateway`，默认 `--backend-source=endpointslice`（读现有 Service 的 EndpointSlice，直连 PodIP，存量 Service 不动）；按 `Host` 解析 `<wsName>`；不存在返 404、未就绪返 `503 + Retry-After`、不返回 401/403；按 wsName 限并发连接；Owner/Cookie 校验先观测后强制；readiness 等路由表发布；WS/SSE 零缓冲。
  - [x] 2. **Phase 1 · Operator**（代码同上）：`--disable-per-workspace-ingress`、`--unified-gateway-namespaces`、单实例 annotation `ai.example.com/unified-gateway`；命中后 `reconcileIngress` 直接返回 `getWorkspaceHost(ws.Name)`，`ws.Status.Endpoint` 不变；注解增删会触发 reconcile，单用户回滚自动重建。
  - [ ] 3. **Phase 1 · 灰度与存量迁移**：泛域名 Ingress 利用 nginx 精确匹配优先实现零影响部署 → annotation 单用户灰度 → 新用户全量 → 存量 `<ws>-ingress` 分波限速清理（每波约 2,000 个、间隔 5 分钟、先休眠后在线、低峰执行）。
  - [ ] 4. **Phase 2 · 去 Service 化**：确认无旁路直连 `<ws>-svc` 后，网关切 `--backend-source=pod`，再开启 `--disable-per-workspace-service` 并限速清理存量 Service（先清 Ingress 再清 Service）；若有旁路依赖则退回仅活跃态 Headless Service。
- **注意事项**：
  - api-server 的 [probeWorkspaceViaIngress](../../cmd/api-server/main.go) 探活与唤醒链路都经过网关（`doSingleProbe` 把 401/403 视为就绪），网关状态码契约必须按设计文档 §2.3 实现并用单测锁定；网关不可用会表现为唤醒卡住。
  - 网关 Pod **禁止**携带 `app.kubernetes.io/managed-by=workspace-operator` 与 `workspace.bocom.io/egress-version` 标签，否则会被 Workspace 出站 NetworkPolicy 拦截（UAT 已实测）。
  - 全量回滚时休眠态 Workspace 因任务包 A 的休眠短路不会被 Operator 重建 Ingress，需用清理工具 `--rebuild`。
- **验收标准**：见 [workspace_gateway_design.md](workspace_gateway_design.md) §6.1。
- **前置依赖**：Phase 0 完成；实施前核实项见设计文档 §6.2 / §6.3。

---

### ⬜ 任务包 C（P0 · 依赖任务包 B 路由方案确认）：休眠回收计算对象 / 裸 Pod 编排

- **目标与边界**：消除 45,000+ 个休眠中 Workspace 在 etcd 里滞留的 `Deployment` 和 `ReplicaSet`（共计 90,000~140,000 个无效控制面对象），以及 `kube-controller-manager` Deployment/RS 控制循环的无效内存开销。
- **涉及文件与核心符号**：
  - [internal/controller/workspace_controller.go](../../internal/controller/workspace_controller.go) (`reconcileDeployment`, `SetupWithManager`, `deploymentPredicate`)
  - [api/v1alpha1/workspace_types.go](../../api/v1alpha1/workspace_types.go) (`WorkspaceStatus` 可选补充 `PodIP` 字段)
  - 参考现有评估文档：[bare_pod_orchestration_evaluation.md](bare_pod_orchestration_evaluation.md)
- **详细实现设计（二选一，建议先落地 C1 或直接一步到位 C2）**：
  - [ ] **方案 C1（低风险，休眠回收 Deployment）**：
    - 在 `reconcileDeployment` 中，当 `desiredReplicas == 0` 时，不保留 `Replicas=0` 的空 Deployment，而是直接 `Delete` `<wsName>-deploy`（K8s GC 自动清理其关联的所有 `ReplicaSet`）；
    - 注意保留 `ws.Status.RunAsUser`（仅在 Deployment 存在时更新，Deletion/Sleeping 后不清空），确保监控与迁移进度状态不丢失；
    - 唤醒时直接根据 `ws.Spec` 重建 Deployment。
  - [ ] **方案 C2（彻底轻量化，裸 Pod 编排）**：
    - 移除 `Deployment` 和 `ReplicaSet` 两层封装，Controller 直接 `Owns(&corev1.Pod{})`；
    - 在线时创建一个带 OwnerReference 的单 Pod（Pod 命名可基于 PodTemplate hash 或固定 `<wsName>-pod` 在重建前先删旧再建），并把 `pod.Status.PodIP` 同步写入 `ws.Status.PodIP`（供任务包 B 的 B1 网关直接转发）；
    - 休眠/停止时直接删除 Pod；若容器意外退出（`PodSucceeded` / `PodFailed`）由 Controller Watch 事件触发重建。
- **注意事项**：
  - 若采用方案 C2，需要同步检查 `api-server` 中 [egress_status.go](../../cmd/api-server/egress_status.go) 和 RBAC（[config/rbac/role.yaml](../../config/rbac/role.yaml) 需通过 `make manifests` 重新生成，确保包含 Pods `create/delete/patch` 权限）。
  - 方案 C1/C2 切换涉及存量平滑迁移：Controller 需兼容清理旧 `<wsName>-deploy`。
- **验收标准**：
  - [ ] 50,000 存量 + 5,000 在线时，全集群 `Deployment + ReplicaSet` 总数从 `100,000+` 降至 `≤ 5,000`（C1）或 `0`（C2）；
  - [ ] 唤醒、休眠、配置变更重建、意外崩溃自愈全流程通过集成测试（`make test`）。
- **前置依赖**：若选择方案 C2 并取消 Service，需与任务包 B 协同。

---

### ✅ 任务包 D（P0 · 已完成 `edaab1a3`）：`api-server` 与 Portal 5 万级性能优化与 `batch-restart` 重构

- **目标与边界**：解决 `api-server` 在 50,000 存量下 Informer 重建 GC 抖动、前端全量拉取慢、早高峰并发唤醒阻塞及连接泄漏、`batch-restart` 硬截断 5,000 且撞破 ConfigMap `1MiB` 上限的问题。
- **涉及文件与核心符号**：
  - [cmd/api-server/main.go](../../cmd/api-server/main.go) (`newProbeTransport`, `probeHTTPClient`, `doSingleProbe`, `pollWorkspaceRunning`, `getWorkspaceHandlerWithCache`, `workspaceStatusHandler`, `workspaceEventsHandler`, `workspaceStatsHandler`, `exportOAHandler`, `updateExistingWorkspace`, `wakeupWorkspaceHandler`, `listWorkspacesHandler`)
  - [cmd/api-server/gzip.go](../../cmd/api-server/gzip.go) (`gzipMiddleware`)
  - [cmd/api-server/workspace_cache.go](../../cmd/api-server/workspace_cache.go) (`startWorkspaceCache`, `stripWorkspaceForCache`, `upsert`, `subscribe`, `buildSnapshot`, `queryPage`, `legacyAllJSON`, `statsFor`)
  - [cmd/api-server/batch_restart.go](../../cmd/api-server/batch_restart.go) (`saveBatchDoc`, `readBatchMeta`, `batchTick`, `enumerateBatchTargets`, `runConcurrentJobs`, `rateLimiter`)
  - [cmd/api-server/scale_d_test.go](../../cmd/api-server/scale_d_test.go)（验收单测）
  - [web/portal/src/lib/api.ts](../../web/portal/src/lib/api.ts), [web/portal/src/store.ts](../../web/portal/src/store.ts), [web/portal/src/components/header.tsx](../../web/portal/src/components/header.tsx), [web/portal/src/components/directory/directory-view.tsx](../../web/portal/src/components/directory/directory-view.tsx), [web/portal/src/components/directory/running-duration.tsx](../../web/portal/src/components/directory/running-duration.tsx)
  - [deploy/api-server-deploy.yaml](../../deploy/api-server-deploy.yaml)
- **详细实现设计**：
  - [x] 1. **立即修复探活连接泄漏与超时兜底 Bug**：
     - 为 `probeHTTPClient` 配置独立 `http.Transport`（`MaxIdleConns: 500`, `MaxIdleConnsPerHost: 200`, `IdleConnTimeout: 90s`）；
     - `doSingleProbe` 在 `resp.Body.Close()` 前执行 `_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))`，确保 TCP 连接可复用；
     - 修正 `pollWorkspaceRunning` 超时分支：直连兜底传入 `wc = nil`（绕过可能滞后的本地缓存直连 APIServer 确认一次）。
  - [x] 2. **唤醒 / 创建接口异步化（落地 Task 4.1，兼容旧版）**：
     - 对 `POST /api/workspaces` 与 `POST /api/workspaces/wakeup` 支持异步模式（`?async=true`/`1` 或请求体 `"async": true`）：写入 CR（含合并 Spec 与 `Status.LastActiveTime`）后立即返回 `202 Accepted`（携带当前 `phase` 和预期 `url`）；
     - 新增轻量单实例状态查询（`GET /api/workspaces/status` 及 `?summary=true`）与 SSE 流推送（`GET /api/workspaces/events`，复用 `workspaceCache.subscribe` 通知机制，**零 APIServer 轮询开销**）；
     - 合并 `updateExistingWorkspace` 与 `wakeupWorkspaceHandler` 中多余的 Get 往返，`getWorkspaceHandlerWithCache`（非返回全量 spec 场景）优先读取本地 cache。
  - [x] 3. **`workspaceCache` 5 万级内存与 CPU 改造**：
     - `startWorkspaceCache` 增加 `DefaultTransform: stripWorkspaceForCache` 剥离 `managedFields` 等大字段，`SyncPeriod` 从 `1m` 放宽到 `15m`；
     - `upsert` 比较投影后的 `workspaceItem` 与 `pending[key]` 旧值是否完全一致，**无实质变化直接 return 不调度 `rebuild`**（彻底消除 `15m` resync 引发的无效重建）；
     - **废除 `buildSnapshot` 每次全量 `json.Marshal(snap.all)`**，改为 `legacyAllJSON()`（`sync.Once` 懒序列化）；
     - 新增 `filter`/`phase`（`running`/`idle`/`failed`）与 `search` 关键词服务端过滤（零分配 `containsFoldASCII` + 零中间切片 `queryPage`），新增 `GET /api/workspaces/stats?namespace=xxx` $O(1)$ 聚合统计与 `GET /api/workspaces/export-oa` 服务端导出接口；
     - HTTP Router 外层挂载 `gzipMiddleware` 响应压缩中间件（跳过 SSE 与 `204`/`304`）。
  - [x] 4. **Portal 前端改造（[directory-view.tsx](../../web/portal/src/components/directory/directory-view.tsx) 等）**：
     - 目录页改为**纯服务端分页**：请求 `GET /api/workspaces?namespace=...&page=...&pageSize=50&filter=...&search=...` + `GET /api/workspaces/stats?namespace=...`，前端内存只保留当前页 50 条（同时更新 [header.tsx](../../web/portal/src/components/header.tsx) 统计来源与服务端导出 OA）；
     - 将表格中每秒更新一次“已运行时间”的单元格拆分为独立的 `<RunningDuration>` 子组件（[running-duration.tsx](../../web/portal/src/components/directory/running-duration.tsx)），去掉大表格的 `motion.tr layout` 布局计算。
  - [x] 5. **`batch-restart` 解除 5,000 截断与 `1MiB` ConfigMap 上限（已落地**方案 D1**）**：
     - 取消 `batchMaxItems = 5000` 硬截断；
     - 主控 ConfigMap（`formatVersion: 2`）只存任务配置、游标索引 `NextPendingIndex`、聚合计数和最近 50 条失败样例；全量精简 item 列表经 **gzip 压缩存入 `ConfigMap.BinaryData`**（5 万条实测约 `240 KiB`），超过 `800 KiB` 自动按每片 `20,000` 条拆分为 `api-server-batch-restart-shard-*` 并清理多余旧分片；`GET` 接口仅走 `readBatchMeta`；
     - `batchTick` 内批次提交与超时/到期停止改为有限并发 Worker 池（默认 `16` 并发 + `50 QPS` 限速器，支持 `BATCH_RESTART_CONCURRENCY`/`BATCH_RESTART_QPS` 调优）。
  - [x] 6. **`api-server` 部署扩容**：[deploy/api-server-deploy.yaml](../../deploy/api-server-deploy.yaml) 调整为 `3` 副本，单副本 `requests: 500m/1Gi, limits: 4C/4Gi`，注入 `GOMEMLIMIT=3200MiB`，并补齐分片 ConfigMap RBAC；已重新构建打包 [cmd/api-server/portal.html](../../cmd/api-server/portal.html)。
- **验收标准**：
  - [x] 50,000 条模拟数据下：`GET /api/workspaces?page=1&pageSize=50` 实测 `P99 = 2.28ms`（< 20ms），连续压测 5 万次堆内存无上涨（`-32.51MB`）；
  - [x] Portal 构建成功且 `go test -v -race ./cmd/api-server/...` 全量通过；
  - [x] `batch-restart` 单测验证 50,000 目标创建、gzip 持久化总大小 `240,901 bytes`（< 1MiB）、自动分片读写与并发 `batchTick` 推进通过；
  - [x] 并发探测压测下 5,000 次请求仅新建 130 连接，TCP 连接复用率 **`97.40%`**（> 95%）。
- **前置依赖**：无。

---

### 🟡 任务包 E（P0 · 现网默认开启，部分已合入，剩余项可立即独立并行）：Unified Egress 剩余放大点消除与代理扩容

- **目标与边界**：现网 `install.yaml` 已默认开启 `EGRESS_ENABLED=true`。本任务包旨在消除现有实现中残留的并发大列表拷贝、无意义 `Create` 写放大、5 万级广播入队与 `/api/egress/status` 打爆 APIServer 的隐患，并将 Envoy 代理数据面升级至可承载 2,000~5,000 在线的水平扩展架构。
- **涉及文件与核心符号**：
  - [internal/controller/egress.go](../../internal/controller/egress.go) (`cleanupUnusedEgressPolicies`, `prepareEgressConfig`, `requireLoadedProxy`, `readOrInitializeEgress`)
  - [internal/controller/egress_broadcast.go](../../internal/controller/egress_broadcast.go) (`broadcastPacer`, `egressConfigBroadcastHandler`, `netpolBroadcastHandler`)
  - [internal/controller/workspace_controller.go](../../internal/controller/workspace_controller.go) (`sharedNetpolPredicate`, `reconcileNetworkPolicy`, `migrationCleanupDone`)
  - [internal/egress/store.go](../../internal/egress/store.go) (`RememberConfiguration`)
  - [internal/egress/envoy.go](../../internal/egress/envoy.go) (`Bootstrap`)
  - [cmd/api-server/egress_status.go](../../cmd/api-server/egress_status.go) (`egressStatusHandler`, `observeEgressMigration`)
  - [deploy/production-egress/egress-install.production.yaml](../../deploy/production-egress/egress-install.production.yaml)
- **当前主干进度对照**：
  - ✅ **已合入**：`broadcastPacer` 分批限速入队（500/批、间隔 2s）与 `cleanupUnusedEgressPolicies` 稳态 `migrationCleanupDone` 缓存跳过 + Pod 按标签筛选（`feature-egress-broadcast-pacing`）；`RememberConfiguration` 先读缓存再 Create（随任务包 A `fc599c23` 合入）；`deploy/egress-proxy.yaml` 已移除 `nodeSelector`（`4ba4b766`）。
  - ❌ **5 万规模下仍需本任务包完成**：未收敛期 30 并发深拷贝 `DeploymentList`、同模式/休眠态无效广播、`requireLoadedProxy` 无缓存直连、`egress_status.go` 直连全量 List、生产版 `egress-install.production.yaml` 单节点 `nodeSelector` 与 2×512Mi 容量不足、`envoy.go` `max_hosts` 扩容。
- **详细实现设计**：
  - [ ] 1. **命名空间级 Egress 策略管理从单 Workspace Reconcile 剥离（补齐并发互斥）**：
     - 抽出独立的 `EgressPolicyReconciler`（低并发，按 Namespace 维度调谐），统一负责 `ensureSharedNetworkPolicy`、`upsertEgressPolicy`（`workspace-egress-v1` / `workspace-egress-unrestricted` / `workspace-shared-ingress`）和 `cleanupUnusedEgressPolicies`（即使保留在原位置也必须补齐 per-namespace singleflight/互斥，防止冷启动/模式切换未收敛期 30 个 Worker 同时穿过 `migrationCleanupDone` 深拷贝 50,000 个 Deployment）；
     - 单个 `WorkspaceReconciler` 只读取本地缓存的当前 Egress 模式，决定 Pod 模板标签和代理环境变量，**绝不在 30 并发的 Workspace Worker 里全命名空间 List Deployment**。
  - [ ] 2. **消除无条件写操作与直连点读（部分完成）**：
     - [x] `egress.RememberConfiguration`（[store.go](../../internal/egress/store.go#L93-L108)）已改为先通过本地缓存读取 `HistoryConfigMapName` 是否存在，存在直接返回 `nil`（`fc599c23`）；
     - [ ] `requireLoadedProxy`（[egress.go](../../internal/controller/egress.go#L165-L195)）为代理就绪校验增加进程内 `2~5s` TTL 缓存，或用局部 Informer Watch `egress.Namespace()` 下的 `workspace-egress` Pod/Deployment，避免每次活跃调谐走 `uncachedReader()`。
  - [ ] 3. **精准过滤 [egress_broadcast.go](../../internal/controller/egress_broadcast.go) 广播范围，避免 5 万级无效调谐**：
     - `egressConfigBroadcastHandler` 维护上一次已生效的 `Mode`：仅增删 `IPs`/`Domains`/`Services` 白名单（同模式变更）时，只唤醒 `EgressPolicyReconciler` 更新命名空间级 NetworkPolicy，**入队 0 个 Workspace**（Envoy 由 `egress-sync` 热加载 `routes.json`）；
     - 仅当发生跨模式切换（如 `legacy <-> allowlist <-> unrestricted`）时才需要滚动重建活跃 Workspace，且**跳过 `Sleeping/Stopped` 实例**（休眠态被唤醒时自然按最新配置创建），再通过 `broadcastPacer` 分批限流（避免向 workqueue 挂 50,000 个无意义定时器）；
     - `netpolBroadcastHandler` 在 `EGRESS_ENABLED=true` 时也不再把全命名空间 50,000 个 Workspace 全部入队，改为唤醒独立 `EgressPolicyReconciler` 或单个代表 Workspace（同非统一出站路径）。
  - [ ] 4. **彻底重构 `/api/egress/status`（[egress_status.go](../../cmd/api-server/egress_status.go)）**：
     - 禁止 HTTP 请求路径直连 APIServer 全量 List；
     - 在 `api-server` 后台起异步聚合协程（每 `10s` 更新一次内存快照），复用 `workspaceCache` + 轻量裁剪的 `Deployment`/`Pod` Informer，将 `Workspace × Deployment` 嵌套循环改为 `map[string]DeploymentSummary` 的 $O(1)$ 查找，只保留前 N 条（如 100 条）`pendingWorkspaces` 样本供前端展示。
  - [ ] 5. **Envoy 代理数据面高可用扩容**：
     - 移除 [egress-install.production.yaml](../../deploy/production-egress/egress-install.production.yaml#L184-L185) 中的单节点 `nodeSelector`（注：[egress-proxy.yaml](../../deploy/egress-proxy.yaml) 已在 `4ba4b766` 移除）；
     - 改为多节点反亲和 + HPA（基线 `4~6` 副本，上限 `12+` 副本，单副本 `4C / 2~4Gi`，`--concurrency 4`）；
     - [envoy.go](../../internal/egress/envoy.go#L59) 的 `max_hosts` 从 `1024` 提升至 `8192`~`16384`，并确保 `egress-sync` 上报注解和探针频率在多副本下可控。
- **验收标准**：
  - [ ] 同模式下增删 100 条域名/IP 白名单，Workspace Reconcile 触发数 = `0`；
  - [x] `legacy` / `allowlist` 稳态下活跃 Workspace 调谐对 `HistoryConfigMapName` 的 `Create` 调用 = `0`（`fc599c23`）；
  - [ ] `10` 个前端页面并发轮询 `/api/egress/status`，对 K8s APIServer 产生的 List 请求 = `0`；
  - [ ] `go test ./internal/egress/... ./internal/controller/... ./cmd/api-server/...` 全过。
- **前置依赖**：无。

---

### ⬜ 任务包 F（P1 · 基础设施与存储架构）：5 万存量存储瘦身 + 多 Bucket 分片 / 分布式存储升级

- **目标与边界**：解决 50,000 静默 `PV + PVC`（100,000 个 etcd 对象）、2,000~5,000 在线产生 2,000~5,000 伴生 FUSE Pod 翻倍消耗节点资源、以及单 OSS Bucket QPS 限流（`503 SlowDown`）三大问题。
- **涉及文件与位置**：
  - [internal/controller/workspace_controller.go](../../internal/controller/workspace_controller.go) (`reconcilePVC`)
  - [deploy/oss/](../../deploy/oss/)
  - [storage_plan.md](../architecture/storage_plan.md)
- **详细实现设计**：
  - [ ] 1. **多 OSS Bucket 水平分片（必做）**：
     - 在 Operator 配置分片 StorageClass / Bucket 列表（如 `alicloud-oss-shard-0` ~ `shard-15`，对应 8~16 个独立 OSS Bucket）；
     - 创建新 Workspace 时按 `fnv32a(ws.Name) % shardCount` 选择分片，并将选定的 `StorageClass` 持久化写回或通过现有 `PVC.Spec.StorageClassName` 固定（**确保存量老 Workspace 永远留在原 Bucket，不发生路径漂移**）；
     - 将 2,000~5,000 在线容器的文件元数据 / 读写 QPS 均摊到 16 个 Bucket，单 Bucket 并发压力下降 94%。
  - [ ] 2. **解决 100,000 PV/PVC 对象滞留与 FUSE Pod 翻倍（演进二选一）**：
     - **方案 F1（长期架构，推荐）：引入 JuiceFS（或全托管分布式文件存储如阿里云 CPFS / NAS 极速型）**
       - 每个 Bucket 分片仅创建 **1 个集群共享 PVC/PV**（共 `8~16` 个），所有 Workspace Pod 挂载对应分片的共享 PVC 并设置 `SubPath: "workspaces/" + ws.Name`；
       - JuiceFS 使用节点级共享 FUSE 客户端 + 节点本地 NVMe SSD Cache 加速 `node_modules` / `pip` / `git` 随机读写；
       - **效果**：etcd 中 PV+PVC 对象从 **100,000 个骤降至 16~32 个**；彻底消灭 **2,000~5,000 个伴生 ossfs FUSE Pod**。
     - **方案 F2（沿用 ossfs 1.0 CSI 的过渡方案）：长期休眠态 PVC/PV 自动回收 + 节点 2× 容量预留**
       - 因为 OSS PV 配置了 `PersistentVolumeReclaimPolicy: Retain` 且路径固定为 `/workspaces/<wsName>`，删除长期未活跃（如连续休眠 > 7~14 天）的 Workspace 的 PVC 与 PV **不会丢失 OSS 上的任何用户文件**；
       - 后台低频清理任务按阈值回收长眠 PVC/PV，把常驻 PV/PVC 从 100,000 压回到 `5,000~15,000`；用户再次唤醒时 `reconcilePVC` 自动按同名重构 PV/PVC 并挂载原 OSS 目录；
       - 集群节点 Pod 配额与 CNI Pod IP 池必须按 `2 × 最大在线 Workspace 数`（即 **10,000+ Pods**）预先扩容。
- **注意事项**：
  - 采用 F2 回收长眠 PVC/PV 时，必须确保只回收 `Status.Phase == Sleeping/Stopped`、部署副本已归 0 且无 Pod 处于 `Terminating` 的实例，并做好并发锁避免刚删 PVC 用户同时点唤醒的竞态。
- **验收标准**：
  - [ ] 新建 Workspace 按哈希均衡分布到多个 Bucket/StorageClass，老 Workspace 重启/唤醒后原挂载路径和 Bucket 不变；
  - [ ] 存储控制面对象数量满足目标约束（F1 ≤ 32，F2 ≤ 15,000）。
- **前置依赖**：需业务确认采用 F1（引入新存储组件）还是 F2（沿用 ossfs 1.0 过渡）。

---

### ⬜ 任务包 G（P2 · 容量底座与压测验收）：集群基线调优、多集群分片架构与 KWOK 5 万级压测

- **目标与边界**：夯实底层 Kubernetes 集群在 5 万存量 + 5,000 在线下的基础设施基线，设计突破单集群天花板的多集群分片入口，并建立可重复运行的 50,000 规模自动化仿真压测。
- **详细实施内容**：
  - [ ] 1. **单集群容量与内核基线核对清单**：
     - [ ] **etcd**：`--quota-backend-bytes=8589934592`（8GiB）、独立高性能 NVMe SSD、开启定时压缩（`auto-compaction`）与离线碎片整理；
     - [ ] **kube-apiserver**：3 节点 HA，调大 `--max-requests-inflight=1600`、`--max-mutating-requests-inflight=800` 及 APF `PriorityLevelConfiguration`；
     - [ ] **网络平面**：强制 `kube-proxy` 使用 **IPVS** 或 **Cilium eBPF Host-Routing**；校验 Pod CIDR（建议 `/14` 或多个节点 `/23`）和 Service CIDR（不采取直连 PodIP 前需确保扩容或按任务包 B 压缩）；
     - [x] **核心组件资源模板**：`controller-manager` `2C / 4Gi`（`GOMEMLIMIT=3200MiB`）与 `api-server` 3 副本 × `4C / 4Gi`（`GOMEMLIMIT=3200MiB`）均已写入部署清单。
  - [ ] 2. **多集群水平扩展设计（突破 5 万~10 万+ 终极保险）**：
     - 在 `api-server` 或其前置路由层引入**集群注册表与租户/用户哈希路由**（例如按 `hash(userId) % clusterCount` 映射到 2~3 个独立 K8s 集群），`api-server` 聚合多个集群的 Informer `workspaceCache` 视图，统一对外提供管理台与唤醒入口，单集群始终控制在 2~3 万存量以内，彻底消除单集群边界风险。
  - [ ] 3. **KWOK 50,000 规模仿真压测套件（落地 Task 5.1）**：
     - 在独立测试集群用 KWOK 模拟 `200` 个虚拟节点、`50,000` 个 Workspace CR 及 `5,000` 个并行 Running 虚拟 Pod；
     - **必测基线**：
       1. Operator 冷启动与 Leader Failover 收敛时间 `< 30s`，常驻 RSS `< 1.5GiB`，无 OOM/Throttling；
       2. 稳态 50,000 实例运行 30 分钟，Operator 对 APIServer 的 Write QPS = `0`，Read QPS `< 5`；
       3. 模拟 500 并发早高峰唤醒：异步接口 P99 `< 100ms`，探活无端口/连接耗尽，Gateway/Ingress 零掉线；
       4. 模拟 50,000 目标 `batch-restart` 启动、推进 1,000 个目标、中断停止，ConfigMap 大小及任务状态均正常。
- **前置依赖**：任务包 A、B、C、D、E 完成后进行全链路合流压测。

---

## 三、任务包依赖关系与智能体并行指派策略

```mermaid
flowchart LR
    subgraph Wave1["第 1 波：立即并行（互相无代码冲突）"]
        A["任务包 A\nOperator 零直连与短路"]
        D["任务包 D\napi-server/Portal/批量重启"]
        E["任务包 E\nUnified Egress 去风暴"]
        B1["任务包 B (Part 1)\n动态网关选型与原型"]
    end

    subgraph Wave2["第 2 波：核心对象瘦身合流"]
        B2["任务包 B (Part 2)\n废除独立 Ingress / 按需 Service"]
        C["任务包 C\n休眠删 Deployment 或裸 Pod"]
        F["任务包 F\n多 Bucket 分片 / 共享存储"]
    end

    subgraph Wave3["第 3 波：全链路仿真验收"]
        G["任务包 G\nKWOK 5万级压测 & 集群调优"]
    end

    A --> C
    B1 --> B2
    B2 --> C
    A --> G
    B2 --> G
    C --> G
    D --> G
    E --> G
    F --> G
```

### 智能体指派清单表

| 指派批次 | 智能体角色 / 任务包 | 当前状态 | 独占修改目录（避免合并冲突） | 预估风险 |
| :--- | :--- | :---: | :--- | :--- |
| **第 1 波（同时派 4 个）** | Agent-1：任务包 A | ✅ 已完成（`fc599c23`） | `cmd/main.go`、`internal/controller/workspace_controller.go`（非 Ingress/Egress 部分）、`internal/controller/metrics.go` | 低 |
| **第 1 波（同时派 4 个）** | Agent-2：任务包 D | ✅ 已完成（`edaab1a3`） | `cmd/api-server/`（除 `egress_status.go`）、`web/portal/`、`deploy/api-server-deploy.yaml` | 低 |
| **第 1 波（同时派 4 个）** | Agent-3：任务包 E | 🟡 部分完成 | `internal/controller/egress.go`、`internal/controller/egress_broadcast.go`、`internal/egress/`、`cmd/api-server/egress_status.go`、`deploy/production-egress/` | 中（涉及部分 `workspace_controller.go` hook 点，与 Agent-1 约定接口即可） |
| **第 1 波（同时派 4 个）** | Agent-4：任务包 B（原型） | 🟡 设计已定稿（`ed563307`） | 新增统一网关目录或 Ingress 配置、`deploy/ingress-deploy.yaml` | 中 |
| **第 2 波（核心重构）** | Agent-5：任务包 B 收口 + C | ⬜ 待开始 | `internal/controller/workspace_controller.go`、`api/v1alpha1/`、`config/rbac/` | 高（核心生命周期变动，需做灰度开关兼容存量） |
| **第 2 波（并行）** | Agent-6：任务包 F | ⬜ 待开始 | `internal/controller/workspace_controller.go`（`reconcilePVC`）、`deploy/oss/`、`docs/architecture/storage_plan.md` | 中（需与运维确认存储选型） |
| **第 3 波（整体验收）** | Agent-7：任务包 G | ⬜ 待开始 | `test/`、`deploy/` 压测脚本与基线配置 | 低 |
