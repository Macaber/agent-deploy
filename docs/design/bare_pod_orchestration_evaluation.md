# 任务包 C 架构评估与开发设计：休眠回收 Deployment（C1）与裸 Pod 编排（C2）

> **文档定位**：对应 [`scale_50k_plan.md`](scale_50k_plan.md) 中的 **任务包 C（P0 · 休眠回收计算对象 / 裸 Pod 编排）**。本文在原架构评估基础上，同步了**最新主干代码基线**，补全了 **C1（休眠删除 Deployment）** 与 **C2（裸 Pod 直编）** 的完整实现设计、仓库内联动改造清单、风险控制与可执行的验收用例，后续可直接按本文档开展编码。
>
> **对齐基线**：
> - ✅ **任务包 A（`fc599c23`）**：[`workspaceRevisionHistoryLimit = 0`](../../internal/controller/workspace_controller.go#L92)、[`DeploymentSpecHashAnnotation`](../../internal/controller/workspace_controller.go#L86)（`ai.example.com/spec-hash`）免直连读、[`canShortCircuitIdleWorkspace`](../../internal/controller/workspace_controller.go#L576) 休眠短路、[`stripPodForCache`](../../cmd/main.go#L426) / [`stripDeploymentForCache`](../../cmd/main.go#L444) 缓存裁剪；
> - ✅ **任务包 B Phase 1（`workspace-gateway` 已合入 `main`）**：[`deploy/install.yaml`](../../deploy/install.yaml#L930-L931) 已启用 `--disable-per-workspace-ingress=true` 与 `--unified-gateway-namespaces=bocomwork`；[`cmd/workspace-gateway/source.go`](../../cmd/workspace-gateway/source.go#L21-L61) 默认 `--backend-source=endpointslice`，并已内置 `--backend-source=pod`；Phase 2（`--disable-per-workspace-service`）尚未开启；
> - ✅ **任务包 D（`edaab1a3`）**：`api-server` 5 万级性能优化（异步 202 + SSE、缓存分页、连接复用）；
> - ✅ **任务包 C · 方案 C1（已实现，默认开关关闭）**：`--delete-deployment-on-sleep` / `DELETE_DEPLOYMENT_ON_SLEEP` 已合入 [`cmd/main.go`](../../cmd/main.go) 与 [`internal/controller/workspace_controller.go`](../../internal/controller/workspace_controller.go)，并补齐单元测试与 envtest 验证（默认 `false`，灰度后可按开关开启）；
> - ✅ **Operator HA**：[`deploy/install.yaml`](../../deploy/install.yaml#L897-L927) 与 [`config/manager/manager.yaml`](../../config/manager/manager.yaml#L24-L83) **已配置 `replicas: 2` + `--leader-elect` + 跨节点 `podAntiAffinity`**（注意：旧评估稿中“Operator 当前仅单副本”的历史状态已更新，但发布策略与主动退位开关仍需加固，见 §5.7）。

---

## 1. 结论摘要

| 判定项 | 结论 |
| :--- | :--- |
| **Ingress 替换为 `workspace-gateway` 后，上裸 Pod 还有优化吗？** | ✅ **有真实优化，但需区分“相比现状”还是“相比 C1”**：<br>1. 相比现状（5 万存量常驻 0 副本 Deployment）：C2 砍掉 **100,000 个**控制面对象（5 万 Deploy + 5 万 RS），并将唤醒写放大链路从 6~7 次写压至 2~3 次。<br>2. 相比 C1（休眠删除 Deployment）：任务包 A 已将 `workspaceRevisionHistoryLimit` 设为 `0`，C1 即可吃掉 **90% 的对象减负**（10 万 → ≤1 万）。C2 的增量收益集中在在线 2,000~5,000 实例：**彻底移除 Deployment Informer、在线唤醒少两跳（Deployment → RS → Pod 变为直建 Pod）、消除 `egress.go` 全量 DeploymentList 拷贝**。 |
| **`workspace-gateway` 是否强依赖裸 Pod？** | ❌ **不强依赖**。[`cmd/workspace-gateway/source.go`](../../cmd/workspace-gateway/source.go#L48-L61) 只通过标签 `app=workspace` + `workspace=<wsName>` 定位后端（`endpointslice` 或 `pod`），**不关心 Pod 上面是否存在 Deployment**；网关也不需要 `ws.Status.PodIP`。但当 B Phase 2（去 Service）+ C2 同时落地时，控制面与数据面可收敛为极简的 `Workspace -> 1 Pod` 单层架构。 |
| **“一切控制依赖 `workspace-operator`”有风险吗？** | ⚠️ **有明确风险**。核心不是能不能省对象，而是**用自研 Operator 的自愈稳定性替换 `kube-controller-manager` 原生 Deployment/RS 控制器**。风险包括：选主切换窗口的保活真空、节点故障驱逐风暴与业务唤醒争抢队列、配置漂移误判批量误杀在线容器、双 Pod 抢单写者卷、CA/Drain 语义退化，以及仓库内 **3 处对 Deployment 的硬编码耦合**（`egress_status.go`、`egress.go`、`pods` RBAC）。 |
| **推荐落地策略** | **先上 C1（低风险、极小改动吃掉 90% 瘦身红利），待任务包 B Phase 2 稳跑后再按双轨开关灰度 C2**。本文同时提供 C1 与 C2 的完整开发设计，开发团队可直接按需依次交付。 |

---

## 2. 当前基线盘点与 `workspace-gateway` 协同关系

### 2.1 5 万存量 + 5,000 在线对象账本与性能对比

> 注：下表以 **50,000 存量 Workspace、45,000 休眠/停止、5,000 在线 Running**、且当前主干已启用 `workspaceRevisionHistoryLimit = 0`（每个活跃 Deployment 仅 1 个 RS，无历史 RS 残留）与 `--disable-per-workspace-ingress=true` 为计算口径。

| 维度 | 现状基线<br>（B Phase 1 + 0 副本常驻 Deploy） | 方案 C1<br>（休眠回收 Deployment） | 方案 C2<br>（裸 Pod 编排） | 终态（B Phase 2 去 Service + C2） |
| :--- | :---: | :---: | :---: | :---: |
| **Workspace CR** | 50,000 | 50,000 | 50,000 | 50,000 |
| **Ingress** | 1（泛域名） | 1（泛域名） | 1（泛域名） | 1（泛域名） |
| **Deployment** | 50,000 | **≤ 5,000**（-90%） | **0**（-100%） | **0** |
| **ReplicaSet** | 50,000 | **≤ 5,000**（-90%） | **0**（-100%） | **0** |
| **Pod（计算本体）** | ≤ 5,000 | ≤ 5,000 | ≤ 5,000 | ≤ 5,000 |
| **Service + EndpointSlice** | 100,000 | 100,000 | 100,000 | **0**（-100%） |
| **计算控制面合计（Deploy + RS）** | **100,000** | **≤ 10,000** | **0** | **0** |
| **持久化 PodSpec 副本/在线实例** | 3 份（Deploy / RS / Pod） | 3 份 | **1 份**（仅 Pod） | **1 份** |
| **早高峰单次唤醒链路写操作【推算】** | Patch Deploy → KCM 建/扩 RS → RS 建 Pod → Status 回写×3 | Create Deploy → KCM 建 RS → RS 建 Pod → Status 回写×3 | **Create Pod → kubelet Status → WS Status**（少 2 个控制器排队、少 3~4 次 etcd 写） | 同 C2（且无 Service 读/建开销） |
| **Operator 缓存与 List 开销** | 缓存 50k Deploy + 5k Pod；取 `PodName` 需按索引 List Pod | 缓存 5k Deploy + 5k Pod | **彻底移除 Deploy Informer**，仅缓存 5k Pod；固定名 `<ws>-pod` 省去 Pod List | 同 C2 |
| **Pod 跨节点自愈提供方** | K8s `kube-controller-manager` | K8s `kube-controller-manager` | **完全依赖 `workspace-operator`** | **完全依赖 `workspace-operator`** |

### 2.2 `workspace-gateway` 与任务包 C 的边界澄清

1. **无需通过 `ws.Status.PodIP` 喂给网关**：
   - 旧版 [`scale_50k_plan.md`](scale_50k_plan.md#L120) 曾假设裸 Pod 需要把 `PodIP` 写回 `ws.Status.PodIP` 供网关读取。实际已合入主干的 [`cmd/workspace-gateway/source.go`](../../cmd/workspace-gateway/source.go#L48-L61) 直接使用 `app=workspace` 标签 Watch `EndpointSlice`（Phase 1）或 `Pod`（Phase 2），并按 `pod.Labels["workspace"] == ws.Name` 关联路由表（[`router.go`](../../cmd/workspace-gateway/router.go)）。
   - 因此，**C2 无需在 `WorkspaceStatus` 新增 `PodIP` 供网关使用**，也避免了 Pod IP 每次漂移都触发 Operator 写一次 `Workspace/status` 的写放大；若仅为运维 `kubectl get ws` 展示方便，可另行评估是否需要，但不作为前置依赖。
2. **标签契约必须 100% 保持一致**：
   - 裸 Pod 必须原样携带现有 [`buildPodLabels`](../../internal/controller/workspace_controller.go#L1421) 产生的标签：`app=workspace`、`workspace=<wsName>`、`app.kubernetes.io/managed-by=workspace-operator`（除非禁用 NetPol）以及 `egress.MigrationLabel`。
   - 只要标签不变，`workspace-gateway`（无论是 `endpointslice` 还是 `pod` 模式）、Service Selector、共享 NetworkPolicy、Pod FieldIndexer（`metadata.workspace`）全部无缝兼容。

---

## 3. Deployment + ReplicaSet 实际承重能力对照

对照 [`internal/controller/workspace_controller.go`](../../internal/controller/workspace_controller.go) 逐条盘点：

| # | 原生能力 | 提供方 | 本项目真实依赖情况 | 代码依据 |
| :--- | :--- | :--- | :--- | :--- |
| 1 | **Pod 跨节点保活**（节点故障、驱逐、误删后重建） | RS 控制器 | ✅ **硬依赖**（目前 Operator 从不直接建 Pod） | 全篇无 Pod Create |
| 2 | **Recreate 重建**（不可变字段变更先删旧后建新） | Deployment (`Recreate`) | ✅ **硬依赖**（单写者工作区卷禁止双 Pod 并存） | [`workspace_controller.go:1482-1484`](../../internal/controller/workspace_controller.go#L1482-L1484) |
| 3 | **就绪信号与相位同步** | Deployment `ReadyReplicas` | ✅ **硬依赖** | [`workspace_controller.go:436-483`](../../internal/controller/workspace_controller.go#L436-L483) |
| 4 | **0/1 副本休眠开关** | Deployment `spec.replicas` | ✅ **依赖**（等价于删/建 Pod） | [`computeDesiredReplicas`](../../internal/controller/workspace_controller.go#L1763) |
| 5 | 级联 GC 归属 | RS ownerRef | ⚠️ **可由 `Workspace -> Pod` 直接 `SetControllerReference` 替代** | [`workspace_controller.go:1733`](../../internal/controller/workspace_controller.go#L1733) |
| 6 | 滚动升级 / `maxSurge` / 回滚 / HPA / PDB / `ProgressDeadline` | Deployment | ❌ **完全未使用**（固定 `Recreate` 单实例） | — |
| 7 | `revisionHistoryLimit` 版本历史 | Deployment | ❌ **已降为 `0`**（任务包 A 消除历史 RS 残留） | [`workspace_controller.go:92`](../../internal/controller/workspace_controller.go#L92) |
| 8 | 监控指标 `kube_deployment_*` | kube-state-metrics | ❌ **本仓库未使用**（`deploy/prometheus/` 与 `deploy/grafana/` 0 处查询） | — |

---

## 4. 方案 C1 开发设计：休眠回收 Deployment（已实现，默认开关关闭）

方案 C1 保持在线态依然使用 `Deployment + ReplicaSet`，仅在 `desiredReplicas == 0`（休眠/停止）时直接删除 `<wsName>-deploy`，由 K8s GC 自动级联清理其关联的 `ReplicaSet`。

### 4.1 开关设计

在 [`cmd/main.go`](../../cmd/main.go) 新增参数并注入 `WorkspaceReconciler`：
- CLI Flag：`--delete-deployment-on-sleep`（Env：`DELETE_DEPLOYMENT_ON_SLEEP`，默认 `false`，验证无误后可切 `true`）。
- 开启前先评估回滚：随时设回 `false` 即可停止新删除（休眠实例本身处于短路态，不会无故重建 Deployment，直到唤醒时再建）。

### 4.2 核心改动点与必避陷阱

1. **在 `reconcileDeploymentWithHit` 头部处理删除（Egress 故障不得阻断休眠）**：
   - 位置：[`internal/controller/workspace_controller.go`](../../internal/controller/workspace_controller.go) (`reconcileDeploymentWithHit`)。
   - 现有代码在 `desiredReplicas == 0` 分支**先于** `readOrInitializeEgress` / `prepareEgressConfig` 执行，C1 保持该顺序不变：
     - 当 `DeleteDeploymentOnSleep == true` 且 `desiredReplicas == 0` 时：
       - 若 `cachedErr == nil`（缓存中 Deployment 存在且 `DeletionTimestamp.IsZero()`），先记录 `observedUID` 供保留 `RunAsUser`，随后使用 **`client.PropagationPolicy(metav1.DeletePropagationForeground)`** 调用 `r.Delete`（确保旧 RS 与旧 Pod 彻底销毁前 `<ws>-deploy` 处于 Terminating，防止“休眠瞬间立即唤醒”造成双 Pod 并发挂单写者卷）；忽略 `NotFound`。
       - 若正在 Terminating（`!cachedDeploy.DeletionTimestamp.IsZero()`），不重复 Delete，直接返回。
       - 跳过缩放为 0 的 Patch，直接返回 `replicas: 0`。
   - **Terminating 瞬间唤醒保护**：
     - 当 `desiredReplicas > 0` 进入慢路径、通过 `uncachedReader().Get` 读到旧 Deployment 仍带有 `DeletionTimestamp != nil` 时，**严禁对其调用 `Update` 或强行建新 Deployment**；控制器记录日志后直接返回 `waitingDeletion: true`，由主循环置为 `Phase = WorkspaceStarting` 并返回 **`RequeueAfter: 2s`**，待旧 Deployment 彻底消失后自动重建。
2. **修复 `reconcile` 状态段在 `Deployment NotFound` 时的相位收敛（关键陷阱）**：
   - 位置：[`internal/controller/workspace_controller.go:436-484`](../../internal/controller/workspace_controller.go#L436-L484)。
   - **现状缺陷**：当前只有在 `r.Get(ctx, deployName, deploy) == nil` 时才进入 `if/else` 设置 `ws.Status.Phase` 和 `ws.Status.PodName`！如果 Deployment 已被删除（`NotFound`），现有代码会**跳过整个相位判定块**，导致从 `Running` 刚进入休眠删除 Deployment 的那一轮，`ws.Status.Phase` 卡死在旧的 `Running` 而无法收敛到 `Sleeping/Stopped`，也无法触发后续 `canShortCircuitIdleWorkspace`。
   - **C1 必须修正为**：
     - 先处理 `ws.Spec.Stopped` 和 `reconciledReplicas == 0`：无论 Deployment 是 `Found` 还是 `NotFound`，均明确设置 `ws.Status.Phase = WorkspaceStopped / WorkspaceSleeping`、`ws.Status.PodName = ""`；
     - **保留 `ws.Status.RunAsUser` 不清空**：仅在 `deploy` 存在时通过 `observedDeploymentRunAsUser(deploy)` 更新 `ws.Status.RunAsUser`；Deployment 已删除时保持 `ws.Status.RunAsUser` 原值不变（`status` 更新逻辑在第 533-535 行已有 `if desiredRunAsUser != nil` 保护，避免清零导致非 root 迁移进度统计回退）。
3. **核对 `canShortCircuitIdleWorkspace`**：
   - 位置：[`internal/controller/workspace_controller.go:593-610`](../../internal/controller/workspace_controller.go#L593-L610)。
   - 现有实现已兼容 Deployment `IsNotFound(err)` 时返回 `true, nil`（直接休眠短路），且 `cachedDeploy.DeletionTimestamp != nil` 时返回 `false`（等待删除彻底完成）。因此只要第 2 点正确把 `Phase` 收敛为 `Sleeping/Stopped` 且保留 `RunAsUser`，`canShortCircuitIdleWorkspace` 在后续调谐中即可直接短路。
4. **注意 `cmd/api-server/egress_status.go` 兼容检查**：
   - [`observeEgressMigration`](../../cmd/api-server/egress_status.go#L101-L115) 已经排除了 `ws.Spec.Stopped || ws.Status.Phase == WorkspaceSleeping || ws.Status.Phase == WorkspaceStopped`，**但要注意一个短时竞态**：在休眠删除 Deployment 的瞬间如果 `ws.Status.Phase` 尚未收敛或存在 Terminating Pod，短暂可能出现瞬态；待第 2 点收敛后恢复。
5. **存量 4.5 万个 0 副本 Deployment 回收**：
   - 开启开关后，休眠态 Workspace 处于 `canShortCircuitIdleWorkspace == true`（[`workspace_controller.go:356`](../../internal/controller/workspace_controller.go#L356)）不会被主动唤醒删除。
   - 若要清理存量 0 副本 Deployment，可提供一个类似 [`cmd/workspace-gateway-cleanup`](../../cmd/workspace-gateway-cleanup/main.go) 的限速清理模式（例如仅删除 `status.phase in (Sleeping,Stopped)` 且 `spec.replicas == 0` 的 `<ws>-deploy`，以 20~50 QPS 匀速删除），或结合一次低频存量批处理触发清理，**禁止**并发无上限 `kubectl delete deploy -l app=workspace`。

---

## 5. 方案 C2 开发设计：裸 Pod 直编模式（完整实现蓝图）

方案 C2 彻底去掉 `Deployment` 和 `ReplicaSet`，由 `workspace-operator` 直接 `Owns(&corev1.Pod{})` 编排单个裸 Pod。

### 5.1 模式开关与分级灰度控制

为了保证 5 万存量集群可控灰度与秒级回滚，必须支持**全局默认模式 + 命名空间限定 + 单实例注解覆盖**：

1. **启动参数与环境变量**（[`cmd/main.go`](../../cmd/main.go)）：
   - `--workload-mode=deployment|pod`（Env：`WORKLOAD_MODE`，默认 `deployment`；非法值启动即报错退出）；
   - `--pod-workload-namespaces`（Env：`POD_WORKLOAD_NAMESPACES`，逗号分隔，可选；仅当 `--workload-mode=pod` 且该参数非空时，仅对指定 namespace 生效，对齐 `--unified-gateway-namespaces` 风格）。
2. **单实例灰度注解**：
   - 在 Workspace CR 上支持 annotation：`ai.example.com/workload-mode: "pod"` 或 `"deployment"`（常量 `WorkloadModeAnnotation`）。
   - 解析优先级：**单实例注解（若显式设为 `pod` 或 `deployment`） > 全局开关（`--workload-mode` + `--pod-workload-namespaces`）**。
   - **`workspacePredicate` 必须放行该注解变更**：参照 [`UnifiedGatewayAnnotation` 检查](../../internal/controller/workspace_controller.go#L2254)，仅比对 `oldWs.Annotations[WorkloadModeAnnotation] != newWs.Annotations[WorkloadModeAnnotation]`，保证单用户灰度切换与单用户回滚即时触发调谐，同时避免 `kubectl apply` 改写 `last-applied-configuration` 引发全量抖动。

### 5.2 单一 PodTemplate 构造器与 `spec-hash` 漂移判定（严防误杀陷阱）

1. **PodTemplate 单一来源**：
   - 将当前 [`buildDesiredDeploymentSpec`](../../internal/controller/workspace_controller.go#L1367-L1498) 中的 Pod 模板构造逻辑抽为共享辅助方法 `buildDesiredPodTemplate(...)`，返回 `corev1.PodTemplateSpec`、`labels`、`podLabels`、`podSecurityContext`、`specHash`。
   - `deployment` 模式和 `pod` 模式**共用同一构造器**，从结构上保证容器镜像、环境变量（含 Egress `HTTP_PROXY`）、探针、非 root `RunAsUser`、PVC 挂载、`TerminationGracePeriodSeconds: 2` 等运行时规格 100% 等价。
2. **复用 `spec-hash` 做不可变字段漂移判定（禁止整包 `DeepEqual`）**：
   - API Server 在写入 Pod 时会自动填充大量默认字段（`dnsPolicy`、`restartPolicy`、`schedulerName`、`serviceAccountName`、`nodeName`、`terminationMessagePath/Policy`、`tolerations` 等），**绝对不能拿期望 PodSpec 与服务端 PodSpec 做整包 `DeepEqual` 比较**，否则健康的在线 Pod 会被无限误删重建。
   - **正确做法**：沿用任务包 A 已验证的 `ai.example.com/spec-hash`（[`DeploymentSpecHashAnnotation`](../../internal/controller/workspace_controller.go#L86)）机制：
     - 将期望的 `PodLabels`、`PodSpec`（含 `RuntimeClassName`、`InitContainers`、`SecurityContext`、`Containers`、`Volumes`、`RestartPolicy` 等由 Operator 控制的全部字段）序列化计算确定性 SHA-256，写入裸 Pod 的 `Annotations[DeploymentSpecHashAnnotation]`；
     - **稳态命中快路径**：从裁剪后的 Pod Informer 缓存读取 Pod，若 Pod 存在、`DeletionTimestamp.IsZero()`、未处于终态（`PodSucceeded` / `PodFailed`）、关键路由/安全标签一致且 `pod.Annotations[DeploymentSpecHashAnnotation] == desiredSpecHash`，**直接跳过创建/删除操作，做到稳态 0 次 APIServer 写请求、0 次 uncached Get**；
     - **漂移处理（等价 `Recreate`）**：一旦 `specHash` 不匹配（例如换镜像、改资源、改 env、Egress 模式切换、非 root UID 迁移完成），**直接 `r.Delete(ctx, pod)`**，并立即返回等待 Pod 彻底消失（见 §5.3），**不在同一轮重建新 Pod**。
3. **Pod 自身异常终态与特殊状态处理**：
   - `RestartPolicy` 保持 `corev1.RestartPolicyAlways`（容器进程退出由本机 kubelet 原地重启，不经过 Operator）。
   - 但若发生节点驱逐（`Evicted` → `PodFailed`）、OOM/节点原因导致的 `PodFailed` 或意外 `PodSucceeded`：Operator 在 Watch 到 Pod 进入终态时，**必须删除该终态 Pod 并返回等待删除完成**，由下一轮调谐重建新 Pod（否则终态裸 Pod 会永久留在集群里占着 `<wsName>-pod` 名字不恢复）。
   - 加入 `cluster-autoscaler.kubernetes.io/safe-to-evict: "true"` 注解（见 §6 R2）。

### 5.3 确定性命名、`stripPodForCache` 与 `podPredicate` 设计

1. **确定性命名 `<wsName>-pod`（不用 `generateName`）**：
   - 裸 Pod 统一命名为 `ws.Name + "-pod"`。
   - **核心优势**：
     1. 同一 Workspace 在任意时刻至多存在一个同名 Pod，旧 Pod 未彻底删除前创建新 Pod 必然触发 `AlreadyExists`，从对象唯一性上杜绝双 Pod 并发挂载单写者卷；
     2. 在 `reconcile` 状态段直接把 `ws.Status.PodName = pod.Name`，省去 [`workspace_controller.go:452-478`](../../internal/controller/workspace_controller.go#L452-L478) 中的 Pod 索引 List（仍保留 `metadata.workspace` FieldIndexer 以兼容 deployment 模式）。
   - **所有权校验防碰撞**：创建前或读取到同名 Pod 时，必须校验 `metav1.IsControlledBy(pod, ws)`；若集群中意外存在非本 Workspace 控制的同名外部 Pod，**严禁删除或替换**，记录错误并上报事件。
   - **Deleting 等待与兜底 Requeue**：当目标期望运行（`desiredReplicas == 1`）且 `<wsName>-pod` 处于 `DeletionTimestamp != nil`（正在优雅终止）或刚刚执行 `Delete` 时，控制器**只等待、不新建**，并返回短周期 `ctrl.Result{RequeueAfter: 3 * time.Second}` 兜底（防止 leader failover 或缓存边界漏掉 Delete 事件造成卡死）。
2. **`stripPodForCache` 改造（[`cmd/main.go:426-438`](../../cmd/main.go#L426-L438)）**：
   - 当前实现把 `p.Annotations`、`p.Spec`、`p.Status.Conditions` 全部清零，这会直接破坏 C2 的就绪判定、`spec-hash` 命中、`RunAsUser` 观测与 `OwnerReferences` 检查。
   - **C2 必须保留的最小字段集合**（仍剥离大体积 `ManagedFields`、`Env`/`Command`/`Volumes`/`ContainerStatuses`/`last-applied-configuration`）：
     - `ObjectMeta`：`Name`、`Namespace`、`UID`、`ResourceVersion`、`CreationTimestamp`、`DeletionTimestamp`、`Labels`、`OwnerReferences`；
     - `Annotations`：**白名单保留** `ai.example.com/spec-hash`（如用到也可保留 `cluster-autoscaler.kubernetes.io/safe-to-evict`），丢弃其他大注解；
     - `Spec`：仅保留 `SecurityContext: p.Spec.SecurityContext`（提供 `RunAsUser` 给 `ws.Status.RunAsUser`），其余清空；
     - `Status`：`Phase`、`PodIP`、`StartTime`，以及 `Conditions` 中仅保留 `Type == corev1.PodReady` 的条件（参考 [`cmd/workspace-gateway/source.go:166-186`](../../cmd/workspace-gateway/source.go#L166-L186) 写法）。
3. **`podPredicate` 与 `SetupWithManager`**：
   - 在 [`SetupWithManager`](../../internal/controller/workspace_controller.go#L2349-L2364) 注册 `.Owns(&corev1.Pod{}, builder.WithPredicates(podPredicate()))`。
   - **重要**：即使全局 `--workload-mode=deployment`，只要启用 `Owns(&corev1.Pod{})`（方便运行期通过单实例注解灰度 C2），就必须加严 `podPredicate()`，防止 `deployment` 模式下的 Pod 事件反复触发无谓的 Workspace 调谐：
     - `CreateFunc`：仅当控制 Owner 为 `Workspace`（非 `ReplicaSet`）或 Pod 携带需要处理的终态时放行（或通过 `Owns` 自带的 `OwnerReference` 过滤：注意 `Owns(&corev1.Pod{})` **本身只会把直接 `ControllerReference` 指向 `Workspace` 的 Pod 事件映射到 `Workspace`**！由 `ReplicaSet` 控制的 Pod 其 `ControllerReference` 指向 `ReplicaSet` 而不是 `Workspace`，因此 `Owns` 天然不会把 `deployment` 模式下 RS 管的 Pod 映射给 `WorkspaceReconciler`）；
     - `UpdateFunc`：仅当以下字段之一变化时返回 `true`（其余 kubelet 高频状态/注解心跳全部丢弃）：
       1. `oldPod.Status.Phase != newPod.Status.Phase`；
       2. `isPodReady(oldPod) != isPodReady(newPod)`；
       3. `!oldPod.DeletionTimestamp.Equal(newPod.DeletionTimestamp)`；
       4. `oldPod.Annotations[DeploymentSpecHashAnnotation] != newPod.Annotations[DeploymentSpecHashAnnotation]`；
       5. `!maps.Equal(oldPod.Labels, newPod.Labels)`。
     - `DeleteFunc`：返回 `true`（保障裸 Pod 被意外删除/驱逐时立即入队重建）。

### 5.4 相位映射、`StartedAt`、`RunAsUser` 与休眠短路对齐

1. **相位映射（严格对齐现有语义）**：

| Workspace 相位 | deployment 模式判据 | pod 模式等价判据 |
| :--- | :--- | :--- |
| `Stopped` | `ws.Spec.Stopped == true` | 同左（`PodName = ""`） |
| `Sleeping` | `desiredReplicas == 0` | `desiredReplicas == 0`（`PodName = ""`） |
| `Running` | `deploy.Status.ReadyReplicas > 0` | Pod 存在、`DeletionTimestamp.IsZero()`、`Phase == PodRunning` 且 `PodReady == True`（`PodName = pod.Name`） |
| `Starting` | `desiredReplicas == 1` 且 `ReadyReplicas == 0` | `desiredReplicas == 1` 且（Pod 缺失 / 迁移闸门等待中 / Terminating / 非 Running / 未 Ready）（`PodName = ""`） |
| `Failed` | 预留 | 预留（Pod 进入 `PodFailed` 时由 Operator 删旧重建，相位过渡为 `Starting`） |

2. **`StartedAt` 与 `RunAsUser`**：
   - `StartedAt` 取 `pod.Status.StartTime`，完全复用现有 `computeStartedAt` 和 `mergeStartedAt` 单调性保护。
   - `RunAsUser` 从裸 Pod 的 `pod.Spec.SecurityContext` 读取（`observedPodRunAsUser(pod)`）；休眠删 Pod 后 **保留 `ws.Status.RunAsUser` 原值不清空**。
3. **`canShortCircuitIdleWorkspace` 适配**：
   - 在判定为 `pod` 模式且 `desiredReplicas == 0` 时：不再去查 `<wsName>-deploy`（但若遗留 Deployment 仍存在，则不能短路，需进入主调谐把它清理掉！），改为检查缓存中 `<wsName>-pod` 不存在（`NotFound`）且遗留 `<wsName>-deploy` 也不存在（`NotFound`），再结合 `Phase/PodName/PVCName/Endpoint/RunAsUser` 全部收敛后才允许短路。

### 5.5 双向模式迁移闸门（防双 Pod 抢卷，验收必测）

工作区存储为单写者卷（OSS FUSE / RWO PVC），模式切换窗口内必须由控制面确保**同一 Workspace 任一时刻至多存在一个运行时 Pod**：

| 迁移方向 | 闸门逻辑 | 行为细节 |
| :--- | :--- | :--- |
| **`deployment -> pod`**（正向灰度/全量） | 先清空遗留 `<wsName>-deploy`，再建 `<wsName>-pod` | 1. 在走 `pod` 路径时，先查 `<wsName>-deploy`（先查缓存，如未找到或确保真实不存在可结合 `uncachedReader` 仅在切模式期确认；稳态一旦记录或缓存确认无遗留则不直连——注意：若开启过休眠短路或刚切模式，缓存中 `app=workspace` 的 Deployment 均已同步）。<br>2. 若 `<wsName>-deploy` 存在且 `DeletionTimestamp.IsZero()`，以 **`client.PropagationPolicy(metav1.DeletePropagationForeground)`** 删除它，**本轮不创建裸 Pod**，返回 `RequeueAfter: 3s`。<br>3. 若 `<wsName>-deploy` 处于 `DeletionTimestamp != nil`（Foreground 删除正在等其 RS 和老 Pod 彻底销毁），**本轮不创建裸 Pod**，继续返回 `RequeueAfter: 3s`。<br>4. 仅当 `<wsName>-deploy` 返回 `NotFound` 且经 `Pod` 索引确认已无非本逻辑控制的残留 Workspace Pod 时，才创建 `<wsName>-pod`。 |
| **`pod -> deployment`**（单实例/全局回滚） | 先清空遗留 `<wsName>-pod`，再建 `<wsName>-deploy` | 1. 在走 `deployment` 路径时，先检查缓存中 `<wsName>-pod` 是否存在（用 `r.Get` 查 `<wsName>-pod`）。<br>2. 若存在且控制者是本 `Workspace`：若未在删除中则 `Delete`，然后**本轮不创建/扩容 `<wsName>-deploy`**，返回 `RequeueAfter: 3s`。<br>3. 仅当 `<wsName>-pod` 返回 `NotFound` 后，才走原有 `reconcileDeploymentWithHit` 创建 `<wsName>-deploy`。 |

> **关键细节**：`deployment -> pod` 切换若从“刚切完回滚再切回来”的场景走，必须保证不依靠普通 `Background` 删除，否则旧 Deployment 对象消失但旧 RS/Pod 仍在 Terminating 时新裸 Pod 就已调度起来，造成双 Pod 并发挂卷。**`DeletePropagationForeground` + 等待 `NotFound` 是硬约束。**

### 5.6 仓库内 3 处 Deployment 强耦合联动改造清单

以下 3 处均为当前仓库核实存在的硬编码耦合，实施 C2 时**必须同步修改**，否则会直接导致功能异常或无权限失败：

1. **`cmd/api-server/egress_status.go`（[`observeEgressMigration`](../../cmd/api-server/egress_status.go#L80-L138)）**：
   - **现状问题**：第 101-115 行硬编码要求集群内所有非休眠 Workspace 必须存在 `ws.Name + "-deploy"` Deployment，否则直接判定为 `pending` 并报错 `<ns>/<ws> (Deployment missing)`。开启 C2 后 `/api/egress/status` 会**永久卡在 `pending`**。
   - **改造方案**：
     - 当 Workspace 找不到 `<wsName>-deploy` 时，检查是否存在带有 `app=workspace, workspace=<wsName>` 的裸 Pod（且由 Workspace 控制或无 Deployment）；若存在且处于 `Running`/非 Terminating 且携带目标 `egress.MigrationLabel`（或正在启动中），按 Pod 状态判定是否收敛，不再硬报 `Deployment missing`；
     - 仅有既无 Deployment 又无对应 Pod 的非休眠 Workspace 才记为 missing/pending。
     - （注：若同时推进任务包 E，建议将该逻辑迁入 `api-server` 后台缓存快照中统一实现，避免直连 APIServer。）
2. **`internal/controller/egress.go`（[`cleanupUnusedEgressPolicies`](../../internal/controller/egress.go#L208-L270) 与 [`readOrInitializeEgress`](../../internal/controller/egress.go#L274-L310)）**：
   - **现状问题**：两处函数通过 `r.List(ctx, deployments)` 检查 `Deployment.Spec.Template.Labels[egress.MigrationLabel]` 来判断是否有未迁移完成的实例，并结合 `PodList` 判断。
   - **改造方案**：
     - 在纯 `pod` 模式下（不再注册/缓存 Deployment 或 Deployment 为 0 时），直接通过 `PodList`（按 `egress.MigrationLabel` 筛选）判断即可；
     - 在混合过渡期保留对 `DeploymentList` 的兼容读取（仅当模式可能存在 Deployment 时），并在纯 `pod` 模式下可跳过全量 `DeploymentList` 拷贝，顺带消除任务包 E 指出的高并发深拷贝开销；
     - **如果最终打算移除 Deployment Informer**，务必确认开启 `--workload-mode=pod` 且无 `deployment` 模式实例时才移除 Deployment `Owns`/Informer，在双轨灰度期间（`deployment|pod` 共存）**必须保留 Deployment 缓存**供回滚与迁移闸门读取。
3. **RBAC 权限补齐（[`internal/controller/workspace_controller.go:158`](../../internal/controller/workspace_controller.go#L158) & [`config/rbac/role.yaml:9-16`](../../config/rbac/role.yaml#L9-L16) & [`deploy/install.yaml`](../../deploy/install.yaml)）**：
   - **现状问题**：当前 `+kubebuilder:rbac` 对 `pods` 仅声明了 `verbs=get;list;watch`。
   - **改造方案**：将第 158 行改为 `verbs=get;list;watch;create;update;patch;delete`，并执行 `make manifests` 重新生成 `config/rbac/role.yaml`，同时将变更同步到 [`deploy/install.yaml`](../../deploy/install.yaml) 的 `ClusterRole`。

### 5.7 Operator HA 与发布策略前置加固

当前 [`deploy/install.yaml`](../../deploy/install.yaml#L897-L927) 虽然已经部署了 `replicas: 2` + `--leader-elect` + 跨节点 `podAntiAffinity`，但存在两个影响 C2 故障切换窗口的配置短板，建议在开启 C2 前补齐：

1. **开启主动释放租约（[`cmd/main.go:256-266`](../../cmd/main.go#L256-L266)）**：
   - 当前 `LeaderElectionReleaseOnCancel: true` 被注释。打开后，Operator 收到 `SIGTERM` 优雅退场时会主动释放 Leader Lease，备副本可在 **1~2s** 内接管（因备副本 Warm Standby 的 Informer 缓存已预热同步），而不必干等 15s `LeaseDuration` 到期（开启该选项需确保 Manager 退出时立刻结束进程，不执行退场后逻辑，当前 `cmd/main.go` 符合该要求）。
2. **滚动发布策略优化（[`deploy/install.yaml:902-906`](../../deploy/install.yaml#L902-L906) / [`config/manager/manager.yaml:27-33`](../../config/manager/manager.yaml#L27-L33)）**：
   - 当前配置是 `maxSurge: 0, maxUnavailable: 1`（之所以这样配是因为注释中提到 2 节点集群若用 `requiredDuringSchedulingIgnoredDuringExecution` 跨节点反亲和会卡住第 3 个 Surge Pod）。
   - 在生产 **≥ 3 节点**的控制面/工作集群上，建议评估改为 `maxSurge: 1, maxUnavailable: 0`（或将反亲和改为 `preferredDuringSchedulingIgnoredDuringExecution`），保证滚动升级期间始终有至少 1 个热备副本在场，避免升级期间单副本宕机引发长达数十秒的重建窗口。

---

## 6. “一切控制依赖 `workspace-operator`” 风险矩阵与缓解措施

| # | 风险点 | 触发场景与影响 | 严重度 | 缓解与硬性护栏 |
| :--- | :--- | :--- | :---: | :--- |
| **R1** | **Operator 不可用 / 切换期间丧失跨节点保活** | Operator 进程崩溃、OOM、或 Leader 切换窗口内，节点宕机或 Pod 被驱逐后不会立即重建（注意：单机容器进程重启仍由 kubelet 按 `RestartPolicy: Always` 负责，不受影响） | **中高** | 保持 `replicas >= 2` + 跨节点反亲和；开启 `LeaderElectionReleaseOnCancel: true` 缩短接管至 ~2s；Pod 缺失/Terminating 态设置 3s 兜底 Requeue；配 Operator 存活与 Leader 缺失告警；将“kill Leader”纳入上线前故障演练 |
| **R2** | **Cluster Autoscaler 阻止节点缩容**（若集群启用 CA） | OwnerReference 指向 CRD 的裸 Pod 默认被视为 `custom-controller-pod`，CA 参数 `--skip-nodes-with-custom-controller-pods` 默认 `true`，会导致承载它的节点**永远缩不下去** | **高（开启 CA 时）** | 裸 Pod 默认添加 `cluster-autoscaler.kubernetes.io/safe-to-evict: "true"`；核查生产集群是否启用 CA，若启用须同步评估 CA 参数；上线前实测缩容一次（静态节点池不受影响） |
| **R3** | **驱逐 / 节点 Drain 与 PDB 语义退化** | 裸 Pod 的 PDB 仅支持整数 `minAvailable`，单实例 `minAvailable=1` 会让 `kubectl drain` 永久卡死 | **中高** | 不为单实例 Workspace Pod 建 PDB；确保 `ownerRef` 的 `controller: true`（`SetControllerReference` 已满足，避免 `kubectl drain` 被无控制器 Pod 报错阻断）；制定“先驱逐/排空，靠 Operator 重建”的运维 runbook |
| **R4** | **节点故障驱逐风暴争抢 Operator 队列** | 单节点宕机一次性驱逐 100~200 个 Pod，全量重建请求涌入 Operator workqueue，与早高峰唤醒、Egress 广播争抢 `MaxConcurrentReconciles` 和 APIServer QPS | **中** | `MaxConcurrentReconciles`（30）天然做并发上限削峰；保持任务包 A 稳态 0 写请求释放 APIServer 余量；对批量节点维护采用分批 drain |
| **R5** | **漂移判定误判导致批量误杀在线 Pod** | 若错误使用整包 DeepEqual 或 `spec-hash` 计算不稳定，发布新版本 Operator 后可能循环删除重建数千个健康在线用户的容器 | **高（实现陷阱）** | 严禁整包比对，**必须复用经过生产验证的 `spec-hash` 白名单摘要**；单测锁定 API Server 补全默认字段后不触发重建；灰度期严密观测重建日志与事件频率 |
| **R6** | **模式迁移窗口双 Pod 并发抢卷** | `deployment <-> pod` 切换过程中旧 Pod 未死透即创建新 Pod，导致双进程并发读写同一 OSS/RWO PVC | **高（数据风险）** | §5.5 双向迁移闸门（`DeletePropagationForeground` + 等待 `NotFound`）+ 确定性命名 `<wsName>-pod`；在 envtest 中作为一票否决必测项 |
| **R7** | **`stripPodForCache` / `podPredicate` 失配引发状态丢失或风暴** | 裁剪过多导致 `Ready`/`spec-hash`/`RunAsUser` 丢失；或 Predicate 过宽把 kubelet 高频 Status 心跳放大成 Reconcile 风暴 | **高（实现陷阱）** | 严格按 §5.3 白名单保留字段与 5 项 Predicate 触发条件；单测覆盖“无关 Status/Annotation 变更触发 0 次 Reconcile” |
| **R8** | **仓库内 3 处联动点漏改** | 漏改 `egress_status.go` 导致出站状态页卡 `pending`；漏改 `pods` RBAC 导致完全无法建删 Pod；漏改 `egress.go` 导致策略清理报错 | **高（必现故障）** | 按 §5.6 清单一次性同步交付，并补齐对应的集成测试与 RBAC 校验 |
| **R9** | **运维习惯与外部 KSM 看板断裂** | 失去 `kubectl rollout` / `kubectl scale`；外部若消费 `kube_deployment_*` 或按 `created_by_kind=ReplicaSet` 分摊成本会静默断流 | **中** | 本仓库 Prometheus/Grafana/e2e 已核实 0 处依赖 `kube_deployment_*`；上线前通知外部看板切 `kube_pod_owner` 口径；运维重启动作替换为 `kubectl delete pod <ws>-pod` 或改 CR |
| **R10** | **目标集群 K8s 版本特性差异** | 仓库 `go.mod` 依赖 `k8s.io/api`，实际生产集群 K8s 版本与本地 envtest 存在版本差（如就地缩扩容 GA 行为、Terminating 语义等） | **低** | 资源配额变更统一走删旧建新（等价 `Recreate`），不依赖原地垂直扩缩容；灰度集群实际跑通验证套件后再扩面 |

---

## 7. 开发改造文件 Checklist（直接对照施工）

### 7.1 方案 C1（休眠回收 Deployment）最小改动清单

| 文件 | 核心符号 / 位置 | 改动说明 |
| :--- | :--- | :--- |
| [`cmd/main.go`](../../cmd/main.go) | `main()` | 新增 `--delete-deployment-on-sleep`（env `DELETE_DEPLOYMENT_ON_SLEEP`，默认 `false`），传给 `WorkspaceReconciler.DeleteDeploymentOnSleep` |
| [`internal/controller/workspace_controller.go`](../../internal/controller/workspace_controller.go) | `WorkspaceReconciler`、`reconcileDeploymentWithHit`（L1660-L1670）、`reconcile`（L436-L484） | 1. `desiredReplicas == 0` 且开启开关时删除 `<ws>-deploy`（保持在 `readOrInitializeEgress` 之前）；<br>2. 修复 `reconcile` 状态段：Deployment 为 `NotFound` 时依然收敛 `Phase=Sleeping/Stopped`、`PodName=""`，并保留 `ws.Status.RunAsUser` 不被覆盖清空 |
| `internal/controller/workspace_scale_c1_test.go`（新增） | envtest 单测 | 覆盖：休眠删 Deployment 保留 `RunAsUser`、egress 不可用时照常休眠删 Deployment、唤醒重建 Deployment、稳态休眠短路 0 写请求、开关关闭回归 |
| 清理工具（可选扩展 [`cmd/workspace-gateway-cleanup`](../../cmd/workspace-gateway-cleanup/main.go) 或独立脚本） | — | 针对存量已休眠且 `replicas=0` 的 `<ws>-deploy` 提供令牌桶限速清理（20~50 QPS） |

### 7.2 方案 C2（裸 Pod 编排）完整改造清单

| 文件 | 核心符号 / 位置 | 改动说明 |
| :--- | :--- | :--- |
| [`cmd/main.go`](../../cmd/main.go) | `main()`、`stripPodForCache`（L426-L438） | 1. 新增 `--workload-mode=deployment\|pod`（env `WORKLOAD_MODE`，默认 `deployment`）与 `--pod-workload-namespaces`；<br>2. 打开 `LeaderElectionReleaseOnCancel: true`；<br>3. 改造 `stripPodForCache`：保留 `OwnerReferences`、`Annotations[spec-hash]`、`Spec.SecurityContext`、`Status.Conditions` 中的 `PodReady` |
| [`internal/controller/workspace_controller.go`](../../internal/controller/workspace_controller.go) | RBAC marker（L158）、`buildDesiredDeploymentSpec`（L1367）、`reconcile`（L385-L484）、`canShortCircuitIdleWorkspace`（L576）、`workspacePredicate`（L2216）、`SetupWithManager`（L2312） | 1. `pods` RBAC 增补 `create;update;patch;delete`；<br>2. 抽取 `buildDesiredPodTemplate` 共享构造器；<br>3. 实现 `reconcilePod`（固定名 `<ws>-pod`、`spec-hash` 稳态零写入、终态 Pod 清理重建、Deleting 态 3s Requeue、双向模式迁移闸门）；<br>4. 适配 `reconcile` 状态映射与 `canShortCircuitIdleWorkspace`（含检查遗留 Deployment）；<br>5. `workspacePredicate` 放行 `ai.example.com/workload-mode` 注解；<br>6. 新增 `podPredicate()` 并注册 `Owns(&corev1.Pod{}, builder.WithPredicates(podPredicate()))` |
| [`internal/controller/egress.go`](../../internal/controller/egress.go) | `cleanupUnusedEgressPolicies`（L208）、`readOrInitializeEgress`（L274） | 兼容裸 Pod 场景：不强依赖 Deployment 存在；纯 `pod` 模式下免全量 `DeploymentList` 扫描 |
| [`cmd/api-server/egress_status.go`](../../cmd/api-server/egress_status.go) | `observeEgressMigration`（L80-L138） | 适配无 `<ws>-deploy` 的裸 Pod 工作区，避免误报 `Deployment missing` 导致 `/api/egress/status` 永卡 `pending` |
| `config/rbac/role.yaml` & [`deploy/install.yaml`](../../deploy/install.yaml) | `ClusterRole` / `Deployment` | 执行 `make manifests` 更新 `pods` 权限；同步 `install.yaml` RBAC 与（可选）滚动升级策略评估 |
| `internal/controller/workspace_bare_pod_test.go`（新增） | envtest 单测 | 覆盖 §8.1 全部 12 项功能等价与迁移闸门用例 |

---

## 8. 验证与验收方案

### 8.1 envtest 功能等价与回归用例（单元/集成级，必过门禁）

在 `make test`（真实 `kube-apiserver` + `etcd`）中全部自动化锁定：

1. **C1-1（休眠删除与相位收敛）**：开启 `DeleteDeploymentOnSleep` 后，触发 `Stopped=true` 或 `IdleTimeout` 到期 → `<ws>-deploy` 被删除、`ws.Status.Phase` 收敛为 `Stopped/Sleeping`、`PodName` 清空、`RunAsUser` 保留不丢失；再次唤醒时正确重建 Deployment。
2. **C1-2（Egress 异常不阻断休眠）**：模拟 Egress ConfigMap 缺失或 proxy 未就绪时触发休眠，依然成功删除 `<ws>-deploy`。
3. **C2-1（创建与无冗余对象）**：`pod` 模式下创建 Workspace → 仅生成 `<ws>-pod`（`OwnerReference` `controller=true`）+ PVC + Service（按 B Phase 2 开关）+ 共享 NetPol，无 Deployment/RS。
4. **C2-2（PodSpec 规格等价 parity）**：同一 Workspace（含 `RuntimeClassName`、`InitContainers`、`PostStartScript`、`RunAsUser`、Egress 代理环境变量、探针、卷挂载），两种模式渲染出的 PodSpec 逐字段完全等价。
5. **C2-3（稳态零写与零直连读）**：Pod 就绪稳态下重复触发 `Reconcile` → 对 APIServer 写请求为 `0`、对 Pod 的 uncached Get 为 `0`。
6. **C2-4（保活重建）**：带外删除 `<ws>-pod` → `Owns(&corev1.Pod{})` Delete 事件触发重建同名 `<ws>-pod`。
7. **C2-5（Pod 终态自愈）**：模拟 Pod 变为 `PodFailed` / `PodSucceeded` → Operator 先删终态 Pod 并等待消失，再新建 `<ws>-pod`。
8. **C2-6（不可变漂移等价 `Recreate`）**：修改镜像 / `env` / 资源 / `RunAsUser` → `spec-hash` 不匹配 → 删除旧 Pod（不就地 Patch），在旧 Pod `DeletionTimestamp != nil` 期间绝不创建新 Pod，彻底消失后建新 Pod。
9. **C2-7（`spec-hash` 白名单抗默认值抖动）**：模拟 kube-apiserver 补全 `dnsPolicy`、`restartPolicy`、`schedulerName`、`serviceAccountName`、`nodeName`、`terminationMessagePath` 及修改无关 Status 字段 → **0 次误重建、0 次 Reconcile 放大**。
10. **C2-8（休眠与唤醒）**：`Stopped=true` / `IdleTimeout` 到期 → 删除 `<ws>-pod`、`Phase` 收敛为 `Stopped/Sleeping`、`RunAsUser` 保留；后续稳态走休眠短路 0 外部读取；唤醒后重建 `<ws>-pod`。
11. **C2-9（双向模式迁移闸门）**：
    - `deployment -> pod`：遗留 Deployment 处于 Terminating（含带 finalizer 阻滞的模拟）期间，绝不创建 `<ws>-pod`；Deployment 彻底消失后立即创建 `<ws>-pod`。
    - `pod -> deployment`：遗留 `<ws>-pod` 处于 Terminating 期间，绝不创建 `<ws>-deploy`；Pod 彻底消失后立即创建 `<ws>-deploy`。
12. **C2-10（同名外部 Pod 保护 + Egress 状态联动）**：非本 Workspace 控制的同名 `<ws>-pod` 不被删除或替换；`cmd/api-server` 的 `observeEgressMigration` 在纯裸 Pod 场景下能从 `pending` 正确收敛为 `observed`。

### 8.2 集群定量对比与故障演练（灰度开启前必做）

在同一测试集群（或 KWOK 仿真环境）、同一二进制仅切换开关下采集以下指标：

| 验证维度 | 采集方式 / 演练动作 | 验收标准 |
| :--- | :--- | :--- |
| **对象规模** | `kubectl get deploy,rs,pod -n <ns>` | C1 休眠态 Deploy+RS 归 `0`；C2 全量 Deploy+RS 恒为 `0` |
| **APIServer 写入与延迟** | `apiserver_request_total`（按 verb × resource）与 `workspace_reconcile_duration_seconds` | 稳态 Write QPS = `0`；唤醒场景 API 写请求总量显著低于基线；Reconcile P99 无劣化 |
| **稳态误重建率** | Operator 日志中漂移重建计数 | 稳态跨 30 分钟连续运行 = **`0`** |
| **网关与探活全链路** | 经 `workspace-gateway`（`endpointslice` 与 `pod` 双模式）访问与 `api-server` 唤醒探活 | 唤醒、WebSocket/SSE 长连接、503/404 探活契约 100% 正常 |
| **模式切换双 Pod 采样** | `deployment <-> pod` 双向切换期间高频 `kubectl get pods` 采样 | 任意采样点单 Workspace 非 Terminating 运行中 Pod 数 `<= 1` |
| **HA 故障演练** | 强制 `kill` Operator 当前 Leader Pod，随后立刻删除一个在线 Workspace Pod | 记录选主接管时间（目标 `< 5s`）与被删 Pod 恢复就绪耗时；验证业务连续性 |
| **运维排空与缩容** | 执行节点 `kubectl drain`（不加 `--force`）及 CA 缩容测试（若生产启用 CA） | 裸 Pod 可顺利驱逐并在其他节点由 Operator 重建；CA 节点不被 `custom-controller-pod` 卡住 |

---

## 9. 分阶段落地路线与回滚预案

| 阶段 | 执行内容 | 前置门禁 | 回滚手段 |
| :--- | :--- | :--- | :--- |
| **Phase 1：先落地 C1** | 合入 `--delete-deployment-on-sleep`（先灰测试 ns，再切默认 `true`），限速清理存量休眠 `<ws>-deploy` | envtest 全绿；先完成任务包 B Phase 1 灰度 | 环境变量切回 `DELETE_DEPLOYMENT_ON_SLEEP=false`（秒级止损，休眠实例维持现状直到下次唤醒建回） |
| **Phase 2：等 B Phase 2 稳跑** | `workspace-gateway` 切 `--backend-source=pod` 并下线 per-workspace Service | Phase 1 与 B Phase 1 线上平稳 | 按 `workspace_gateway_design.md` §5.2 回滚 |
| **Phase 3：开发与测试集群验证 C2** | 按 §7.2 完成 C2 与 3 处联动改造，默认 `--workload-mode=deployment` 合入主干；测试集群跑通 §8.1 + §8.2 故障演练 | Operator HA 加固（`LeaderElectionReleaseOnCancel=true`）；§8.1 全绿 | 默认开关为 `deployment`，合入本身零影响 |
| **Phase 4：C2 单用户 → 命名空间灰度 → 全量** | 用 `ai.example.com/workload-mode: "pod"` 先灰 1~10 个测试用户 → 开 `--pod-workload-namespaces` → 扩至全集群，并在低峰观察驱逐/重建/网关指标 | §8.2 全部达标；外部 KSM 监控口径完成核对 | **单用户**：去掉注解即自动退回 Deployment；<br>**全量**：`WORKLOAD_MODE=deployment` 滚动重启，双向闸门自动平滑退回 Deployment |
