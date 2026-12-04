# 监控看板使用指南

> 适用对象：值班运维、支持、研发  
> 覆盖看板：`Workspace Operator - 规模与调谐水位`、`Workspace Gateway - 统一入口网关与实例分布`  
> 目标：3 分钟内回答三个问题——**是不是故障、故障在哪一层、下一步查什么。**

---

## 0. 先记住这 5 句话

1. `reason=ok` 表示**网关转发成功**，状态码是应用自己返回的；其他 reason 才是网关拒绝。
2. 低流量下不要看 5xx **百分比**，先看**每秒错误数**和 `reason`。
3. `NotReady` 路由 = 休眠/停止的智能体，**不是故障**。
4. 同一个集群的 4 个网关副本，路由表应该基本一致；差 1～2 条是瞬态，通常 15 秒内收敛。
5. 先看入口健康，再看错误归因，最后才看后端和控制面。

---

## 1. 三个基础概念

### 1.1 `reason` 是什么

网关每次请求都会记录一个决策原因，通常和状态码一起看：

- `reason=ok`：网关成功转发，状态码来自应用；
- `backend-not-ready`：用户休眠/未就绪，网关主动返回 503；
- `upstream-error`：网关连不上用户 Pod，返回 502；
- `client-closed`：客户端先断开，记为 499；
- `owner-mismatch`：身份与 Workspace 归属不一致，返回 403（仅强制模式）；
- `route-not-found` / `host-not-workspace` / `host-ambiguous`：找不到路由，返回 404。

### 1.2 `Ready` 与 `NotReady` 路由

网关为每个 Workspace 保留一条路由：

- `ready="ready"`：至少有一个可用后端，能转发；
- `ready="not_ready"`：休眠、停止或后端未就绪，访问会得到 503。

因此：

- `Ready` 数量 ≈ 当前在线智能体数；
- `NotReady` 数量 ≈ 休眠/停止智能体数；
- 3.7K 的 `NotReady` 在 3.7K 用户的测试环境里是正常的。

### 1.3 `cluster` 与 `pod`

看板顶部的 `new` / `old` 是集群标签，不是“新老版本”。建议后续改成实际集群名（如 `prod1` / `prod2`），避免误读。

---

## 2. 三分钟排障顺序

### 第 1 步：确认影响面

- 全部用户不可用 → 先看 ingress-nginx、泛域名 Ingress、网关就绪数、DNS/VIP；
- 部分用户不可用 → 看 503 的 `reason` 和 Workspace 状态；
- 单个用户不可用 → 直接查该 Workspace、Pod、EndpointSlice。

### 第 2 步：确认网关自身健康

按顺序看：

1. `就绪网关副本数` 是否等于期望副本数（当前 4/4）；
2. `各实例缓存就绪 (cache_synced) 与抓取探活 (up)` 是否全为 1；
3. `各网关实例状态总览` 里每个 Pod 的 `Cache Synced` 是否为 Ready；
4. RSS、CPU、Goroutines、Open FDs 是否平稳。

任何一项不满足，先处理网关本身，不要继续往下看业务错误。

### 第 3 步：按 reason 归因

看「请求 QPS（按状态码与原因拆分）」或「异常请求 QPS」：

| 现象 | 产生方 | 含义 | 处理 |
|---|---|---|---|
| `499 (client-closed)` | 客户端 | 客户端先断开，网关没写完响应 | 一般忽略 |
| `502 (upstream-error)` | 网关 | 连不上用户 Pod，重试后仍失败 | 持续出现要查 |
| `503 (backend-not-ready)` | 网关 | 用户休眠/未就绪 | 正常，唤醒后恢复 |
| `503 (ws-conn-limit)` | 网关 | 单 Workspace 连接数超过 200 | 查异常长连接 |
| `403 (owner-mismatch)` | 网关 | 身份与归属不一致 | 开强制前必须为 0 |
| `403 (ok)` | 应用 | 应用自己拒绝（登录态/权限） | 查应用和 Cookie |
| `404 (route-not-found)` | 网关 | 路由不存在（用户删除/名字错误） | 查 Workspace 是否存在 |
| `404 (host-not-workspace)` | 网关 | 域名不是智能体域名 | 查 Host |
| `404 (host-ambiguous)` | 网关 | 同名 Workspace 出现在多个命名空间 | 必须处理 |

### 第 4 步：查后端

```bash
kubectl -n bocomwork get workspace <ws> -o jsonpath='{.status.phase}{"\n"}'
kubectl -n bocomwork get pod -l workspace=<ws> -o wide
kubectl -n bocomwork get endpointslice -l kubernetes.io/service-name=<ws>-svc \
  -o jsonpath='{range .items[*]}{range .endpoints[*]}{.conditions.ready}{" "}{end}{end}'; echo
```

- `Sleeping/Stopped` 或没有 Pod：503 正常；
- Pod Running 但没有 Ready Endpoint：等同步或查 Service/EndpointSlice；
- 有 Endpoint 但网关 502：查节点网络、NetworkPolicy、租户 Pod 端口。

### 第 5 步：查控制面

看 Operator 看板的：

1. `队列深度与入队速率`：持续爬升才是积压；
2. `调谐错误`、`分阶段错误率`；
3. `调谐耗时 P50/P95/P99`、`按执行路径/子阶段 P95`；
4. `Leader 选举状态`、`Informer 缓存就绪`；
5. `APIServer 请求 QPS` 中的 429/5xx。

### 第 6 步：查资源

- Operator RSS 是否接近 3.4GiB / 3.7GiB；
- 网关 RSS 是否接近 1.6GiB / 1.85GiB；
- Goroutines、Open FDs 是否只涨不降；
- CPU 是否长期贴上限。

---

## 3. Gateway 看板逐项说明

### 3.1 总览与实例健康

| 面板 | 含义 | 正常值 | 异常动作 |
|---|---|---|---|
| 就绪网关副本数 | `cache_synced` 为 1 的副本数 | 等于期望副本数（4） | 少了先查 Pod 和缓存 |
| 总请求 QPS | 每秒请求数 | 随业务波动 | 突然归零查入口/DNS |
| 5xx 错误率 | 5xx 请求占比 | 低流量下可能很高 | 改看每秒错误数和 reason |
| 当前总活跃连接 | 进行中的请求 + 长连接 | 随在线用户变化 | 异常升高查长连接 |
| 路由条目 | Ready / NotReady 工作空间数 | Ready≈在线数，NotReady≈休眠数 | 同集群副本应一致 |
| 歧义主机名 | 同名 Workspace 跨命名空间 | 0 | 大于 0 必须处理 |

### 3.2 各实例负载均衡对比

| 面板 | 含义 | 正常值 | 异常动作 |
|---|---|---|---|
| 各实例请求 QPS | 每个副本分担的请求 | 4 个副本大致均衡 | 长期严重倾斜查 Service/连接复用 |
| 各实例活跃连接数 | 每个副本的进行中请求和长连接 | 随流量变化 | 单副本持续偏高查长连接分配 |
| 各实例路由表条目数 | 每个副本的 Ready/NotReady 数 | 同集群副本重合 | 某副本明显偏低查缓存同步 |
| 各实例 cache_synced 与 up | 路由表是否就绪、监控是否抓得到 | 全部为 1 | 0 时按第 4 节处理 |

### 3.3 流量、延迟与错误归因

| 面板 | 含义 | 正常值 | 异常动作 |
|---|---|---|---|
| 请求 QPS（按状态码与原因） | 每种状态码+原因的速率 | 以 200(ok) 为主 | 看异常 reason 的占比 |
| 异常请求 QPS（4xx/5xx） | 只筛错误请求，按 Pod 和原因 | 少量 4xx 正常 | 502 持续上升要查 |
| 路由表查找延迟 P50/P95/P99 | 内存路由查找耗时 | <1ms，通常几十微秒 | 涨到毫秒级以上查路由表规模/锁竞争 |
| 上游拨号失败/限流拒绝/Owner 不匹配 | 三类真实异常计数 | 长期为 0 | 任一持续上升都要处理 |

### 3.4 路由表重建与控制面同步

| 面板 | 含义 | 正常值 | 异常动作 |
|---|---|---|---|
| 路由表重建速率 | 每秒发布的路由表快照数 | 唤醒/休眠时偶发尖峰 | 长期高位说明控制面频繁抖动 |
| 歧义主机名与路由总量 | 同名冲突数 + 路由总数 | 歧义 0，总数平稳 | 总数骤降查 Workspace 删除/缓存 |

### 3.5 进程资源

网关上限：**2Gi 内存 / 2 Core / GOMEMLIMIT 1600MiB**。

| 面板 | 含义 | 正常值 | 异常动作 |
|---|---|---|---|
| 内存水位（RSS vs Heap） | 实际物理内存 vs 堆内存 | RSS 几十 MiB，平稳 | 持续爬升接近 1.6GiB 要查 |
| CPU 使用率（核） | 每秒消耗的 CPU 核数 | 低流量下接近 0 | 长期接近 2 核考虑扩容 |
| Goroutines | 活跃协程数 | 几十到几百 | 只涨不降查泄漏 |
| Open FDs | 打开的文件/套接字数 | 随连接数波动、能回落 | 持续爬升查连接未释放 |
| GC 最大停顿 | 单次内存回收最长停顿 | 亚毫秒到几毫秒 | 经常 >100ms 查内存/CPU |

---

## 4. Operator 看板逐项说明

### 4.1 工作空间规模

| 面板 | 含义 | 正常值 | 异常动作 |
|---|---|---|---|
| 工作空间总数 | 所有 Phase 之和 | 与门户口径一致 | 突降查删除/缓存 |
| Running 实例数 | 当前运行中的智能体 | 随业务波动 | 与容量水位对照 |
| Running 峰值 / 峰值时间 | 进程内观测到的真实峰值 | 用于复盘高峰 | 重启后归零属正常 |
| 各 Phase 在线实例水位 | Pending/Starting/Running/Sleeping/Stopped | 休眠占大多数正常 | Starting 长期高查启动问题 |
| 按命名空间实例分布 | 分命名空间的规模 | 与门户一致 | 用于对齐单命名空间口径 |
| 启动耗时 P50/P95/P99 | Pending/Starting → Running 的耗时 | 稳定 | P99 持续上升查调度/镜像/存储 |
| 卡死 Starting 实例数 | 超过 2m/5m 仍在 Starting | 0 | 大于 0 逐个人工介入 |
| 非 Root 迁移进度 | RunAsUser 分布 | 按迁移计划 | 用于验收 |
| 统一网关迁移进度 | unified_gateway vs legacy | 迁移期逐步变化 | 用于判断切流进度 |

### 4.2 调谐引擎

| 面板 | 含义 | 正常值 | 异常动作 |
|---|---|---|---|
| 调谐吞吐量 | 每秒完成的调谐数 | 随事件变化 | 骤降查队列/错误 |
| 调谐错误（5m） | 按阶段归因的错误数 | 接近 0 | 持续 >0 查对应阶段 |
| 调谐耗时 P50/P95/P99 | 单次调谐端到端耗时 | 通常毫秒级 | P99 >1s 关注，>5s 告警 |
| 队列排队延迟 P50/P95/P99 | 进入队列到被取走的等待 | 低 | 持续 >2s 说明 worker 不足 |
| 队列深度与入队速率 | 积压量与新增速度 | 0 附近抖动 | 持续爬升才是积压 |
| 调谐速率与错误率 | 成功/失败趋势 | 失败接近 0 | 与错误面板对照 |
| 最长调谐执行与 Worker 并发 | 最长执行时间、活跃 worker | 低于并发上限 | 接近上限考虑扩容 |
| 按执行路径调谐耗时 P95 | idle_short_circuit / steady / full | 慢路径才高 | 用于定位慢在哪种路径 |
| 子阶段调谐耗时 P95 | pvc/deployment/service/ingress/netpol/status | 单阶段突出即瓶颈 | 针对该阶段排查 |
| 分阶段错误率 & Panic/超时 | 错误发生阶段 | 0 | Panic/超时必须处理 |
| 快路径命中与跳过速率 | 休眠短路、spec hash 命中等 | 符合预期 | 命中率骤降查缓存 |
| Egress 广播入队与代理校验失败 | 出站策略广播与代理校验 | 失败接近 0 | 持续失败查出站组件 |

### 4.3 API 交互与限流

| 面板 | 含义 | 正常值 | 异常动作 |
|---|---|---|---|
| APIServer 请求 QPS（按状态码） | Operator 调 K8s 接口的速率 | 平稳 | 429/5xx 上升查限流/接口压力 |
| APIServer 请求延迟与限流等待 | 调接口耗时、客户端限流等待 | 低 | p95 >0.5s 考虑调 QPS |

### 4.4 资源与高可用

Operator 上限：**4Gi 内存 / GOMEMLIMIT 3200MiB**。

| 面板 | 含义 | 正常值 | 异常动作 |
|---|---|---|---|
| 进程内存水位（RSS/Heap） | 实际内存与堆 | 3.1GiB 附近收敛 | >3.4GiB 关注，>3.7GiB 紧急 |
| CPU/GC/Goroutines/FDs | 运行时资源 | 平稳 | 只涨不降查泄漏 |
| Leader 选举状态与缓存就绪 | 主备状态、Informer 是否同步 | 1 个 Leader，缓存 1 | 无 Leader/缓存 0 立即处理 |
| Standby 指标代理与 15m 同步滞后 | 备副本指标代理、全量同步 | 正常 | 代理报错/同步过期查备副本 |

> 特别注意：`workqueue_*` 系列只有 `name="workspace"` 标签，**没有 controller 标签**；写成 `controller="workspace"` 会静默返回空。

---

## 5. 关键指标字典

### 5.1 Gateway

| 指标 | 类型/标签 | 含义 |
|---|---|---|
| `workspace_gateway_requests_total` | Counter，`code`、`reason` | 网关处理的请求数，按状态码和决策原因拆分 |
| `workspace_gateway_active_connections` | Gauge | 进行中的请求与长连接数 |
| `workspace_gateway_route_entries` | Gauge，`ready` | 路由条目数（ready/not_ready） |
| `workspace_gateway_cache_synced` | Gauge | 首次路由表同步是否完成（1/0） |
| `workspace_gateway_route_lookup_seconds` | Histogram | 内存路由查找耗时 |
| `workspace_gateway_route_table_rebuilds_total` | Counter | 路由表快照发布次数 |
| `workspace_gateway_upstream_dial_errors_total` | Counter | 重试后仍连不上后端的次数 |
| `workspace_gateway_conn_limit_rejected_total` | Counter | 单 Workspace 连接数超限拒绝次数 |
| `workspace_gateway_owner_mismatch_total` | Counter | 身份与归属不一致次数（观察模式也累计） |
| `workspace_gateway_ambiguous_host_names` | Gauge | 同名 Workspace 跨命名空间冲突数 |
| `process_resident_memory_bytes` | Gauge | 进程实际物理内存 |
| `go_memstats_heap_inuse_bytes` | Gauge | 堆内存使用量 |
| `go_goroutines` | Gauge | 当前协程数 |
| `process_open_fds` | Gauge | 打开的文件/套接字数 |
| `go_gc_duration_seconds{quantile="1"}` | Gauge | 单次 GC 最大停顿 |
| `up{job="workspace-gateway"}` | Gauge，Prometheus 生成 | 监控是否成功抓取该 Pod（1/0） |

### 5.2 Operator

| 指标 | 类型/标签 | 含义 |
|---|---|---|
| `workspace_total_instances` | Gauge | 工作空间总数 |
| `workspace_running_instances` | Gauge | 当前 Running 数 |
| `workspace_running_peak_instances` | Gauge | 进程内观测到的 Running 峰值（重启归零） |
| `workspace_running_peak_timestamp_seconds` | Gauge | 峰值首次出现时间（秒） |
| `workspace_active_instances` | Gauge，`phase` | 按 Phase 统计的实例数 |
| `workspace_instances_by_namespace` | Gauge，`namespace`、`phase` | 按命名空间和 Phase 统计 |
| `workspace_startup_duration_seconds` | Histogram | 启动端到端耗时 |
| `workspace_stuck_starting_instances` | Gauge，`threshold` | 卡在 Starting 超过 2m/5m 的实例数 |
| `workspace_reconcile_duration_seconds` | Histogram | 单次调谐端到端耗时 |
| `workspace_reconcile_by_path_duration_seconds` | Histogram，`path` | 按执行路径拆分的调谐耗时 |
| `workspace_reconcile_stage_duration_seconds` | Histogram，`stage` | 按子阶段拆分的耗时 |
| `workspace_reconcile_fastpath_total` | Counter，`kind` | 快路径命中/跳过次数 |
| `workspace_cache_synced` | Gauge | Informer 首次同步是否完成 |
| `workspace_ingress_mode_instances` | Gauge，`mode` | 统一网关 / 旧 Ingress 的实例分布 |
| `workspace_runasuser_instances` | Gauge，`mode` | 非 Root 迁移分布 |
| `controller_runtime_reconcile_errors_total` | Counter，`controller="workspace"` | 调谐错误数 |
| `workqueue_depth` | Gauge，`name="workspace"` | 队列深度 |
| `workqueue_queue_duration_seconds` | Histogram，`name="workspace"` | 排队延迟 |
| `rest_client_requests_total` | Counter，`code` | Operator 调 K8s 接口的状态码 |
| `leader_election_master_status` | Gauge，`name` | 1=Leader，0=Standby |
| `workspace_metrics_sync_last_success_timestamp_seconds` | Gauge | 15 分钟全量指标同步最近成功时间 |

---

## 6. 告警线

### 6.1 已内置的 Operator 告警

| 告警 | 阈值 | 级别 | 说明 |
|---|---|---|---|
| TargetDown | `up == 0` 持续 2m | critical | 监控抓不到 Operator |
| NoLeader | Leader 状态为 0 持续 1m | critical | 没有主副本 |
| FrequentLeaderFailover | 15m 内切换 >2 次 | warning | 主备频繁切换 |
| CacheNotSynced | `workspace_cache_synced == 0` 持续 5m | warning | 缓存未就绪 |
| MetricsProxyErrors | 备副本指标代理错误率 >0 持续 3m | warning | 备副本指标代理异常 |
| HighMemoryUsage | RSS > 3.40GiB 持续 5m | warning | 接近 4Gi 上限 |
| CriticalMemoryUsage | RSS > 3.70GiB 持续 3m | critical | 接近 OOM |
| HighGoroutines | 协程 >2000 持续 10m | warning | 可能泄漏 |
| ReconcilePanic | 5m 内出现 Panic | critical | 立即处理 |
| ReconcileTimeouts | 5m 内出现超时 | warning | 单次调谐超过 2m |
| ReconcileErrorRate | 错误率 >0.1/s 持续 5m | warning | 调谐持续失败 |
| QueueLatencyHigh | 排队 P95 >2s 持续 5m | warning | worker 不足或慢阶段 |
| WorkerPoolSaturated | 活跃 worker ≥90% 上限持续 5m | warning | 并发接近打满 |
| APIServerErrors | 429/5xx >0.5/s 持续 3m | warning | 接口限流或异常 |
| RateLimiterThrottled | 客户端限流等待 P95 >0.5s 持续 5m | warning | 本地 QPS 限流 |
| EgressProxyCheckFailing | 校验失败 >0.1/s 持续 3m | warning | 出站代理异常 |
| StuckStarting | 超过 5m 仍 Starting 的实例 >0 | warning | 启动卡死 |
| RunningCapacityHigh | Running >4500 持续 5m | warning | 接近容量水位 |
| RunningRatioHigh | Running 占比 >90% 持续 15m | warning | 在线比例过高 |
| MetricsSyncStale | 距上次全量同步 >2100s 持续 5m | warning | 指标同步滞后 |

### 6.2 Gateway 建议告警线

> 说明：当前仓库的告警规则只覆盖 Operator，Gateway 指标已经齐全但尚未内置告警。建议按下面阈值补充。

| 场景 | 建议阈值 | 级别 |
|---|---|---|
| 网关实例抓取失败 | `up{job="workspace-gateway"} == 0` 持续 2m | critical |
| 路由表未就绪 | `workspace_gateway_cache_synced == 0` 持续 5m | warning |
| 真实 5xx（排除休眠） | `rate(workspace_gateway_requests_total{code=~"5..",reason!="backend-not-ready"}[5m]) > 0.1` 持续 5m | warning |
| 后端连不上 | `rate(workspace_gateway_upstream_dial_errors_total[5m]) > 0` 持续 5m | warning |
| 单用户连接超限 | `rate(workspace_gateway_conn_limit_rejected_total[5m]) > 0` 持续 5m | warning |
| 身份不一致 | `increase(workspace_gateway_owner_mismatch_total[10m]) > 0` | warning |
| 歧义主机名 | `workspace_gateway_ambiguous_host_names > 0` 持续 5m | warning |
| 内存接近上限 | RSS >1.6GiB 持续 5m | warning |
| 内存紧急 | RSS >1.85GiB 持续 3m | critical |
| 协程异常 | `go_goroutines > 2000` 持续 10m | warning |

---

## 7. 常见误判

| 现象 | 真相 |
|---|---|
| 5xx 错误率 80%～100% | 总 QPS 很低时，几个 503 就能拉满比例；看每秒错误数和 reason |
| `403 (ok)` | 应用返回 403，不是网关拦截；网关拦截会是 `403 (owner-mismatch)` |
| `499 (client-closed)` | 用户关页面/刷新/切网，不是服务端错误 |
| `NotReady 3.7K` | 3.7K 个智能体在休眠，正常 |
| 不同副本 Ready 差 1～2 | EndpointSlice 到达时间不同，通常 15 秒内收敛 |
| `new` / `old` | 集群标签，不是版本 |
| 3.7K 个 Pod | 是 Workspace 路由条目；休眠的智能体没有运行中的 Pod |
| 路由表重建尖峰 | 有用户唤醒/休眠，重建是正常动作 |

---

## 8. 常用命令

### 8.1 直接看网关指标

```bash
kubectl -n agent-deploy-system port-forward deploy/workspace-gateway 9090:9090 &

curl -s localhost:9090/metrics \
  | grep -E 'workspace_gateway_(cache_synced|route_entries|requests_total|upstream_dial_errors_total|conn_limit_rejected_total|owner_mismatch_total)'
```

### 8.2 常用 PromQL

```promql
# 请求量按状态码与原因
sum by (cluster, code, reason) (
  rate(workspace_gateway_requests_total[5m])
)

# 每个集群的 Ready / NotReady
max by (cluster) (workspace_gateway_route_entries{ready="ready"})
max by (cluster) (workspace_gateway_route_entries{ready="not_ready"})

# 网关是否就绪
workspace_gateway_cache_synced
up{job="workspace-gateway"}

# 后端连不上
rate(workspace_gateway_upstream_dial_errors_total[5m])

# 调谐排队 P95
histogram_quantile(0.95,
  sum by (le, cluster) (
    rate(workqueue_queue_duration_seconds_bucket{name="workspace"}[5m])
  )
)
```

### 8.3 查具体用户

```bash
WS=ws-xxxx

kubectl -n bocomwork get workspace "$WS" \
  -o jsonpath='{.status.phase}{"  pod="}{.status.podName}{"\n"}'

kubectl -n bocomwork get pod -l workspace="$WS" -o wide

kubectl -n bocomwork get endpointslice -l kubernetes.io/service-name="$WS-svc" \
  -o jsonpath='{range .items[*]}{range .endpoints[*]}{.conditions.ready}{" "}{end}{end}'; echo
```

### 8.4 用唯一标记确认请求走了哪条路

```bash
WS=ws-xxxx
ING=<集群入口>
MARK=probe$RANDOM

curl -s -o /dev/null -w "code=%{http_code}\n" \
  -H "Host: ${WS}.bocomcode" "http://${ING}/health?mark=${MARK}"

kubectl -n ingress-nginx logs -l app.kubernetes.io/name=ingress-nginx \
  --since=3m --prefix | grep -F "$MARK"
```

- `...:3001` 且带 `<ws>-svc-80`：走旧 Ingress；
- `...:8080` 且带 `workspace-gateway-8080`：走统一网关。

---

## 9. 值班 Checklist

### 每分钟/自动巡检

- [ ] 网关就绪副本数 = 期望值
- [ ] `cache_synced` / `up` 全为 1
- [ ] `upstream_dial_errors_total` 无增长
- [ ] `owner_mismatch_total` 无增长（开强制前必须为 0）
- [ ] Operator 有 Leader、缓存已同步
- [ ] 无 Panic / 超时 / 队列持续积压

### 用户报障时

- [ ] 先确认是全部、部分还是单个用户
- [ ] 看 5xx 的 reason，而不是 5xx 百分比
- [ ] 503 先查 Workspace 是否休眠
- [ ] 502 先查 Pod、EndpointSlice、节点网络
- [ ] 404 先查 Workspace 是否存在、Host 是否正确
- [ ] 403 先区分 `ok` 还是 `owner-mismatch`
- [ ] 页面慢再查 Operator 队列、调谐耗时、APIServer 限流

### 升级/变更后

- [ ] 网关 4/4 Ready
- [ ] 路由表 4 个副本一致
- [ ] 新建用户不产生 Ingress
- [ ] 老用户经旧 Ingress 访问行为不变
- [ ] 观察 30 分钟无 502/owner-mismatch 增长

---

## 10. 相关文件

- `deploy/grafana/dashboards/workspace-operator.json`
- `deploy/grafana/dashboards/workspace-gateway.json`
- `deploy/prometheus/alert-rules.yaml`
- `deploy/prometheus/prometheus-agent-deploy.yaml`
- `deploy/grafana/README.md`
- `docs/design/workspace_gateway_design.md`
