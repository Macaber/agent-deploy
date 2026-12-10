# Workspace Operator 可观测性看板（Task 5.2）

> 值班与排障请先看：[监控看板使用指南](../../docs/prometheus/monitoring-dashboard-guide.md)（面板含义、告警线、3 分钟排障顺序）。

## 内容

- `dashboards/workspace-operator.json`：Grafana 看板 **「Workspace Operator - 规模与调谐水位」**。
- `dashboards/workspace-gateway.json`：Grafana 专属看板 **「Workspace Gateway - 统一入口网关与实例分布」**（支持 `$cluster` 与 `$pod` 筛选，按 4 个副本拆分展示负载均衡、路由表一致性、状态码/延迟与 Go 进程资源）。
- `dashboards/oss-csi-storage.json`：Grafana 专属看板 **「OSS CSI Storage - 存储控制面、节点插件与挂载链路」**（覆盖 `csi-controller-oss` / `external-oss-attacher` / `csi-plugin-oss` 与 Operator PVC/启动耗时联动）。

> **接入 Prometheus 的完整操作步骤**（ServiceMonitor / 原生 scrape_configs /
> 集群外 Prometheus、验证与排错）见 **`../prometheus/README.md`** 及同目录的
> `servicemonitor.yaml`、`prometheus-scrape.yaml`、`recording-rules.yaml`、`alert-rules-oss-csi.yaml`。
> 下面这节只保留最简抓取要点。

## 抓取配置

Manager 以 `--metrics-bind-address=:8080 --metrics-secure=false` 启动，`/metrics`
是**明文 HTTP 且不校验 Bearer Token**（集群为可信内部网络）。Service 也已随
`deploy/install.yaml` 部署：

```
agent-deploy-controller-manager-metrics-service.agent-deploy-system:8080  (端口名 http)
```

Manager 容器在 `config/manager/manager.yaml` 中显式声明了两个端口：
`8080 (http)`（metrics）与 `8081 (health)`（健康探针）。`role: pod` 会为
**每个声明的容器端口**各生成一个 target，因此必须按端口名 keep `http`，
否则会出现一个打到 8081、请求 `/metrics` 返回 404 的坏 target。

Prometheus 侧只需一条最简抓取规则，不需要 `bearer_token_file`，也不需要
`tls_config`：

```yaml
- job_name: workspace-operator
  scheme: http
  kubernetes_sd_configs:
    - role: pod
      namespaces: {names: [agent-deploy-system]}
  relabel_configs:
    - source_labels: [__meta_kubernetes_pod_label_control_plane]
      regex: controller-manager
      action: keep
    - source_labels: [__meta_kubernetes_pod_container_port_name]
      regex: http
      action: keep
```

> **抓取前提**：`agent-deploy-system` 命名空间**不安装任何 NetworkPolicy**（部署约定），
> manager 的 8080 入站默认放行——NetworkPolicy 是叠加白名单，没有策略选中 Pod
> 即全放行。`config/network-policy` 组件因此保持不交付（`#- ../network-policy`
> 注释，见该文件注释）。若将来该前提被打破，需启用该组件、给监控命名空间打
> `metrics: enabled` 标签并重建 `deploy/install.yaml`，否则 8080 抓取会被策略拦下。

> 若将来恢复安全模式（去掉 `--metrics-secure=false`，二进制默认即为 true），
> 则抓取侧必须补上 `scheme: https`、`tls_config.insecure_skip_verify: true`
> 与 `bearer_token_file`，并给 Prometheus 的 ServiceAccount 绑定
> `agent-deploy-metrics-reader`（ClusterRole 已随安装包提供）。
>
> `config/prometheus/monitor.yaml` 里的 ServiceMonitor **没有**随
> `deploy/install.yaml` 一起发布（`config/default/kustomization.yaml` 中
> `#- ../prometheus` 保持注释），因此安装包不会因为交付环境缺少
> prometheus-operator CRD 而 apply 失败。

## 指标清单

以下指标由 `internal/controller/metrics.go` 定义，随 Manager 的 `/metrics` 端点暴露。

| 指标 | 类型 | 含义 |
| --- | --- | --- |
| `workspace_reconcile_duration_seconds` | Histogram | 单次 Workspace 调谐耗时（含 PVC / Deployment / Service / Ingress / NetworkPolicy 全流程与状态回写）。NotFound 的删除事件不计入 |
| `workspace_reconcile_by_path_duration_seconds` | Histogram（`path`） | 按执行路径拆分的调谐耗时（`idle_short_circuit` / `steady` / `full` / `delete`），避免大量休眠短路稀释慢路径 P95/P99 |
| `workspace_reconcile_stage_duration_seconds` | Histogram（`stage`） | 子阶段耗时分布（`pvc` / `deployment` / `service` / `ingress` / `netpol` / `status`） |
| `workspace_reconcile_errors_total` | Counter（`stage`） | 按阶段归因的调谐错误数（`fetch` / `finalizer` / `init_status` / `oa_label` / `short_circuit` / `pvc` / `deployment` / `service` / `ingress` / `netpol` / `status`） |
| `workspace_reconcile_fastpath_total` | Counter（`kind`） | 规模优化快路径命中与跳过次数（`idle_short_circuit` / `spec_hash_hit` / `spec_hash_miss` / `unified_gateway_skip` / `legacy_ingress`） |
| `workspace_startup_duration_seconds` | Histogram | Workspace 从 `Pending`/`Starting` 转换到 `Running` 的端到端启动耗时 |
| `workspace_stuck_starting_instances` | Gauge（`threshold`） | 停留在 `Pending`/`Starting` 超过阈值（`2m` / `5m`）的卡死实例数 |
| `workspace_active_instances` | Gauge（`phase`） | 按 `status.phase` 统计的在线实例数，phase 取值：Pending / Starting / Running / Sleeping / Stopped / Unknown（`Failed` 永不赋值，故不发布该序列） |
| `workspace_instances_by_namespace` | Gauge（`namespace`, `phase`） | 按命名空间与 Phase 统计的实例数，可直接在看板按 `$namespace`（如 `bocomwork`）对齐门户口径 |
| `workspace_runasuser_instances` | Gauge（`mode`） | 15 分钟同步统计的非 Root 迁移分布（`root` / `nonroot` / `unknown`） |
| `workspace_ingress_mode_instances` | Gauge（`mode`） | 15 分钟同步统计的入口网关模式分布（`unified_gateway` / `legacy`） |
| `workspace_egress_broadcast_enqueued_total` | Counter（`source`） | 共享 Egress ConfigMap / NetworkPolicy Watch 广播触发的入队次数（`configmap` / `netpol`） |
| `workspace_egress_proxy_check_errors_total` | Counter | `requireLoadedProxy` 校验代理版本/就绪失败次数 |
| `workspace_metrics_sync_last_success_timestamp_seconds` | Gauge | 最近一次 15m 周期全量指标同步成功的 Unix 时间戳（秒） |
| `workspace_metrics_sync_duration_seconds` | Histogram | 15m 周期全量指标同步耗时 |
| `workspace_metrics_sync_errors_total` | Counter | 15m 周期全量指标同步失败次数 |
| `workspace_cache_synced` | Gauge | Informer 缓存是否已完成首次同步（`1` = 已就绪，`0` = 同步中；同时关联 `/readyz` 的 `cache-sync` 检查） |
| `workspace_metrics_proxy_requests_total` / `workspace_metrics_proxy_duration_seconds` | Counter / Histogram | Standby → Leader `/metrics` 透明代理的请求结果（`ok` / `error` / `self` / `method_not_allowed`）与耗时 |
| `workspace_total_instances` | Gauge | **工作空间总数**（所有 Phase 之和）。恒等于 `sum(workspace_active_instances)`，免去聚合与 `phase` 选择器拼写错误 |
| `workspace_running_instances` | Gauge | **当前处于 Running 的个数**。恒等于 `workspace_active_instances{phase="Running"}` |
| `workspace_running_peak_instances` | Gauge | **同时 Running 的峰值**（高水位，单调递增）。记录每一次相位变化的真实峰值，而不是抓取采样点，因此不会漏掉两个采样点之间的短峰；**进程重启或主备切换后归零**，跨窗口历史峰值请改用 `max_over_time(workspace_running_instances[$__range])` |
| `workspace_running_peak_timestamp_seconds` | Gauge | 当前峰值**第一次出现**的 Unix 时间戳（**单位：秒**，符合 Prometheus 约定）。`max_over_time()` 只给数值不给时间，需要"什么时候达到峰值"时用这个序列。**在 Grafana 里用 `dateTimeAsIso` 单位时必须 `×1000`**——该单位按毫秒解析，直接写会显示成 1970 年 |

> 后四个无标签 Gauge 与 `workspace_active_instances`、`workspace_instances_by_namespace` 走**完全相同的代码路径**
> （`workspacePhaseTracker`）更新，因此两者永不漂移；同时它们也不受
> `--active-instances-sync-interval` 全量 resync 影响——resync 只校正当前值，
> **不会**把已经观测到的峰值抹掉。

同时，`internal/controller/client_metrics.go` 补充注册了 client-go 延迟与重试适配器（`rest_client_request_duration_seconds`、`rest_client_rate_limiter_duration_seconds`、`rest_client_retries_total`），与 controller-runtime 内置指标一起接入看板。注意这些内置指标的**实际名称与标签并不统一**，
不要给它们加 `controller_runtime_` 前缀：

| 内置指标 | 标签 | 说明 |
| --- | --- | --- |
| **`controller_runtime_reconcile_errors_total`** | `controller` | **调谐错误数**（controller 名固定为 `workspace`）。看板/告警用它代替已删除的 `workspace_reconcile_errors_total` |
| `controller_runtime_reconcile_panics_total` / `controller_runtime_reconcile_timeouts_total` | `controller` | 调谐 Panic 次数与超时次数（受 `--reconcile-timeout` 控制，默认 `2m`） |
| `controller_runtime_active_workers` / `controller_runtime_max_concurrent_reconciles` | `controller` | 当前活跃 worker 数与并发上限 |
| `workqueue_depth` | **`name`** | 队列深度，`name="workspace"`。看板用 `sum(...)` 聚合 |
| `workqueue_adds_total` | **`name`** | 累计入队次数，看板用 `rate(...)` |
| **`workqueue_queue_duration_seconds`** | **`name`** | **排队延迟**（进入 ready → 被 worker 取走，不含 rate-limited 重试）。`name="workspace"`；看板/告警用它代替已删除的 `workspace_queue_latency_seconds` |
| `workqueue_longest_running_processor_seconds` | **`name`** | 当前最长执行时长 |
| `rest_client_requests_total` / `rest_client_request_duration_seconds` / `rest_client_rate_limiter_duration_seconds` | `code`/`verb`/`host` | APIServer 请求 QPS（含 `429`/`5xx`）、延迟及本地限流等待耗时 |
| `process_resident_memory_bytes` / `go_memstats_heap_inuse_bytes` / `go_goroutines` | —— | 进程 RSS 内存（对照 4Gi limit / 3200MiB GOMEMLIMIT）、Go Heap 与协程水位 |
| `leader_election_master_status` | `name` | Leader 选举状态（`1` = Leader，`0` = Standby） |

> ⚠️ **`workqueue_*` 系列只有 `name` 标签，没有 `controller` 标签。**
> 它们由 client-go / component-base 注册（见
> `k8s.io/component-base/metrics/prometheus/workqueue`），队列名通过 `name` 暴露，
> 本项目固定为 `name="workspace"`。
> `controller` 标签只存在于 controller-runtime 自有的 `controller_runtime_*` 指标上。
>
> 写成 `workqueue_queue_duration_seconds{controller="workspace"}` 会**静默返回空结果**
> （面板显示 No data，不报错），这是本项目曾经踩过的坑。

## 看板结构

看板分五个区（含默认折叠的统一网关区），顶部提供**「集群 (`cluster`)」**与**「命名空间 (`namespace`)」**变量（均支持单选 / 多选 / All）：

- 选 **All**：每套集群各一条线、各一个数值，互不干扰；
- 选 **某一套集群 / 某命名空间**：按对应范围过滤，`workspace_instances_by_namespace` 可直接与门户 `bocomwork` 页面对齐；
- 未打 `cluster` 标签的单集群部署仍然兼容（`cluster=~".*"` 匹配空标签）。

| 行 | 面板 | 说明 |
| --- | --- | --- |
| **工作空间规模** | 工作空间总数 / Running / 峰值 / 峰值时间 | 顶部 4 个 stat 与 Running/Phase 趋势折线图 |
| | 按命名空间分布 / 启动耗时 / 卡死 Starting / 迁移进度 | `workspace_instances_by_namespace`、`workspace_startup_duration_seconds` P50/P95/P99、`workspace_stuck_starting_instances`（2m/5m）、RunAsUser 与网关模式迁移统计 |
| **调谐引擎** | 调谐吞吐量 / 调谐错误 (5m) | 顶部两个 stat |
| | 调谐耗时、排队延迟、队列深度、速率与错误率、最长执行与活跃 Worker | 引擎容量与健康度（已补齐 `controller_runtime_active_workers`） |
| | 按执行路径/子阶段耗时、分阶段错误与 Panic/超时、快路径命中、Egress 广播 | 精准区分 `idle_short_circuit`/`steady`/`full`，快速定位瓶颈阶段 |
| **APIServer 交互与限流** | APIServer 请求 QPS（按状态码）、请求延迟与客户端限流等待 | 监控 429/5xx、APIServer 延迟与 `--kube-api-qps` 本地限流排队 |
| **进程资源与高可用** | RSS/Heap 内存、CPU/GC/Goroutines/FDs、Leader 与缓存就绪、代理与 15m 同步滞后 | 盯紧 `4Gi` 容器上限、`GOMEMLIMIT=3200MiB` 与 HA 主备健康度 |
| **统一网关（默认折叠）** | 请求 QPS、活跃连接与路由条目、`cache_synced` 与异常速率 | `workspace-gateway` 数据面联动观测 |

> **口径提示**：顶部的 `workspace_total_instances` / `workspace_running_instances` 仍为全集群口径；如需与门户单命名空间（如 `bocomwork`）核对，请看「按命名空间实例分布」面板并筛选 `$namespace=bocomwork`。

> 生产日志与排障参数：`install.yaml` 默认启用 `--zap-devel=false` 输出结构化 JSON 日志；`/readyz` 包含 `cache-sync` 检查等待 Informer 首次同步完成；Controller 单次调谐超时受 `--reconcile-timeout`（默认 `2m`）保护；如需临时采集 CPU/Heap Profile，可通过 `--pprof-bind-address=127.0.0.1:6060` 按需开启。

> **口径提醒：看板是「全集群」，门户是「单命名空间」**
>
> 所有规模指标都由 manager 的**全集群** `List` 得出（`syncActiveInstances` 没有加
> `InNamespace`），而门户/API 页面默认只查 `bocomwork` 一个命名空间
> （`web/portal/src/store.ts` 里 `namespace: 'bocomwork'`，请求
> `GET /api/workspaces?namespace=bocomwork`）。
>
> 所以「看板总数 41 / 页面总数 35」这种差异**通常不是算错**，而是另外 6 个
> 分布在同一集群的其它命名空间（测试、default 等）。核对方法：
>
> ```bash
> kubectl get workspaces.ai.example.com -A --no-headers | wc -l        # 对比看板
> kubectl get workspaces.ai.example.com -n bocomwork --no-headers | wc -l  # 对比页面
> ```
>
> 指标目前**没有 `namespace` 标签**，因此看板无法按命名空间拆分或过滤，
> 也就无法与门户数字直接对齐。需要按命名空间看，就得给指标加维度（见下）。

> **峰值看两个口径**：
> - 面板「Running 峰值（同时运行数）」是**进程内真实峰值**，来自控制器每次相位变化的观测，
>   比抓取采样更准（30s 抓取 + 1m 内的短峰容易漏采），但**重启后归零**；
> - 折线图图例的 `Max` 列是**所选时间窗口内采样点的最大值**（`max_over_time` 口径），
>   跨重启仍然成立，适合复盘"昨天晚上高峰跑到多少"。
> 需要长期留存峰值时，用 Recording Rule 固化 `max_over_time`，或直接看进程内峰值并接受重启归零。

> **为什么「峰值出现时间」会早于面板的数据起点？**
>
> 这是预期行为，不是数据错乱。`workspace_running_peak_timestamp_seconds` 是 manager
> 进程的**内存状态**，含义是「本进程启动以来第一次达到峰值的时刻」，
> 与你的 Prometheus 什么时候开始抓取无关：
>
> ```
> 10-22 manager 启动 ──► 观测到峰值 12，把 (12, 10-22 17:06) 记在内存
> 10-23 15:00 接入抓取 ──► Prometheus 首次抓取，直接读到已有的 (12, 10-22 17:06)
> ```
>
> 验证：`kubectl -n agent-deploy-system get pod -l control-plane=controller-manager -o jsonpath='{.items[*].status.startTime}'`
> 输出的时间早于你接入抓取的时间，就说明值来自进程内存。
>
> 两个推论：
> 1. **manager 重启后峰值与时间戳都会重置**（滚动升级也算），重新从「当前 Running 数」起算；
> 2. **删掉/缩容工作空间不会让峰值下降**——它是高水位，只升不降；`workspace_total_instances`
>    和 `workspace_running_instances` 会在一分钟内降下来（全量 resync 兜底），但峰值要等重启。
>
> 想要「从接入那一刻算起」的峰值，用 `max_over_time(workspace_running_instances[$__range])`，
> 也就是折线图图例的 `Max` 列。

## 导入看板

Grafana → Dashboards → New → Import → 分别上传：
- `dashboards/workspace-operator.json`（`uid` 固定为 `workspace-operator`）
- `dashboards/workspace-gateway.json`（`uid` 固定为 `workspace-gateway`，支持按 Pod 实例拆分观测 4 副本网关）

选择接入的 Prometheus 数据源即可（重复导入直接覆盖，不会产生重复看板）。

## 引擎类面板怎么读

| 面板 | 回答什么问题 | 数据来源 | 异常信号 |
| --- | --- | --- | --- |
| **调谐耗时 P50/P95/P99** | 一次调谐端到端要多久 | `workspace_reconcile_duration_seconds`（含创建整个子资源栈，**不含**排队等待） | P99 持续 > 1s 关注、> 5s 告警；P99 与吞吐同时上升＝容量不足 |
| **队列深度与入队速率** | 有多少活压着、活从哪来 | `sum(workqueue_depth{name="workspace"})`、`rate(workqueue_adds_total{name="workspace"})` | 深度在 0 附近抖动正常；**持续爬升**才是积压 |
| **调谐速率与错误率** | 每秒消化多少、失败多少 | `rate(workspace_reconcile_duration_seconds_count)`、`rate(controller_runtime_reconcile_errors_total{controller="workspace"})` | 两条线应基本重合；错误率抬升但吞吐不降＝限流重试在兜底；同时恶化＝下游故障 |
| **最长调谐执行与 Worker 并发** | 有没有卡住的调谐、并发打满没有 | `workqueue_longest_running_processor_seconds`、`controller_runtime_max_concurrent_reconciles`（默认 30） | 该值持续贴近或超过 P99 且不回落＝有调谐卡死 |

**串起来看（容量三角）**：

```
需要的 worker 数 ≈ 吞吐(次/秒) × 平均耗时(秒)        # Little's law
```

例：50 次/秒 × 0.2 秒 = 10 个 worker，上限 30 时余量充足。
若「队列深度」持续上涨 **且**「排队延迟 P95」上涨 → worker 不够或下游变慢，
先调大 `--max-concurrent-reconciles`（默认 30）并确认 API QPS 余量
（`--kube-api-qps` 默认 300 / burst 600）；若「错误率」也在涨，是下游故障，扩容无用。

> 两个易错读法：
> - 「最长调谐执行」是**此刻正在跑的那一个**已耗时多久（会回落），不是历史最大值；
> - 它与「Worker 并发」共用一张图但**单位不同**（秒 vs 个，右轴是并发数），
>   不要拿两个数值直接相减/相除。

## 大促 / 早高峰观察要点

1. **规模与占比**：先看「工作空间总数」与「Running 实例数」，两条线的差值就是待机/停止的存量。
   Running 占比长期偏低说明 `idleTimeout` 或手动停止回收过猛；占比接近 100% 说明没有弹性余量。
2. **实例爬坡**：「Running 工作空间数量随时间变化」与「各 Phase 在线实例水位」应呈现
   `Pending/Starting → Running` 的陡峭爬坡；`Starting` 长时间堆积说明调度或镜像拉取成为瓶颈，
   而非调谐引擎。
3. **峰值水位**：早高峰看「Running 峰值（同时运行数）」抬到多少，据此定容量与告警阈值；
   「峰值出现时间」用于复盘峰值时段是否与业务高峰对齐。
4. **引擎容量**：「调谐耗时 P95/P99」×「调谐吞吐量」≈ worker 占用。当
   「队列深度」持续增长且「排队延迟 P95」超过 1s 时，调大
   `--max-concurrent-reconciles`（默认 30）并观察 API Server QPS 余量
   （`--kube-api-qps` / `--kube-api-burst`）。
5. **错误风暴**：「调谐错误 (5m)」> 0 时结合「调谐速率与错误率」面板判断：
   错误率上升但吞吐不降 → 限流重试在正常消化；两者同时恶化 → 下游依赖（存储/网络策略）故障。
6. **休眠回收**：大促结束后 `Sleeping`（IdleTimeout 回收）应逐步替换 `Running`，
   队列延迟回落至亚秒级。

## 告警规则

完整可落地的 `PrometheusRule` 已提供在 `../prometheus/alert-rules.yaml`（全部表达式已按 `by (cluster)` 分组，支持多集群）。核心示例 PromQL：

```promql
# 调谐错误持续出现（内置指标，controller 名固定为 workspace）
sum by (cluster) (rate(controller_runtime_reconcile_errors_total{controller="workspace"}[5m])) > 0.1

# 队列积压：排队延迟 P95 超过 2 秒（内置 workqueue 直方图，过滤用 name 而不是 controller）
histogram_quantile(0.95, sum by (le, cluster) (rate(workqueue_queue_duration_seconds_bucket{name="workspace"}[5m]))) > 2

# 实例卡在 Pending/Starting 超过 5 分钟（替代固定数量阈值，避免早高峰误报）
max by (cluster) (workspace_stuck_starting_instances{threshold="5m"}) > 0

# 同时 Running 数量超过容量红线
max by (cluster) (workspace_running_instances) > 4500

# 容量逼近：Running 占全部工作空间的比例超过 90%（需要扩容或调小 idleTimeout）
max by (cluster) (workspace_running_instances) / clamp_min(max by (cluster) (workspace_total_instances), 1) > 0.9

# 进程 RSS 内存超过 4Gi 上限的 85%
max by (cluster, pod) (process_resident_memory_bytes{job="workspace-operator"}) > 3650722201
```

