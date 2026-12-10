# 监控看板使用指南

> **适用对象**：值班运维、一线支持、研发  
> **覆盖看板**：`Workspace Gateway - 统一入口网关与实例分布`（数据面） · `Workspace Operator - 规模与调谐水位`（控制面） · `OSS CSI Storage - 存储控制面、节点插件与挂载链路`（存储底座）  
> **使用目标**：先认识两张看板的各个模块，再在 3 分钟内回答三个问题——**是不是故障、故障在哪一层、下一步查什么。**

---

## 1. 看板全景：先知道去哪看

系统监控分为**数据面（Gateway 看板）**与**控制面（Operator 看板）**两张看板，职责边界清晰：

```mermaid
flowchart LR
    User["用户 / 探活流量"] --> GW["数据面：Workspace Gateway 看板<br/>看入口健康、负载均衡、状态码/reason、延迟与路由表"]
    GW -.->|"转发到 Ready PodIP"| Pod["Workspace Pod"]
    OP["控制面：Workspace Operator 看板<br/>看实例规模、启动耗时、调谐队列、APIServer 与主备高可用"] -.->|"编排生命周期"| Pod
```

### 1.1 两张看板模块总览

| 看板 | 模块（Grafana 分区） | 核心职责：这个模块回答什么问题 | 跳转 |
| :--- | :--- | :--- | :---: |
| **Gateway（数据面）** | **1. 总览与实例健康** | 网关 4 个副本是否全活、当前流量/连接/路由总盘子如何 | [§2.1](#21-总览与实例健康) |
| **Gateway（数据面）** | **2. 各实例负载均衡对比（按 Pod 拆分）** | 流量与长连接是否打匀、4 个副本路由表是否一致 | [§2.2](#22-各实例负载均衡对比按-pod-拆分) |
| **Gateway（数据面）** | **3. 流量状态码、路由延迟与错误归因** | 报错是网关拒的还是应用返的？路由查找快不快？ | [§2.3](#23-流量状态码路由延迟与错误归因) |
| **Gateway（数据面）** | **4. 路由表重建与控制面同步** | 路由快照刷新是否异常抖动、有无跨命名空间重名冲突 | [§2.4](#24-路由表重建与控制面同步) |
| **Gateway（数据面）** | **5. 各实例进程资源与 Go 运行时** | 网关自身是否临近 2Gi/2Core 上限、有无协程或 FD 泄漏 | [§2.5](#25-各实例进程资源与-go-运行时2gi--1600mib--2-core-上限) |
| **Operator（控制面）** | **1. 工作空间规模** | 存量多少、在线多少、启动慢不慢、有没有卡死、迁移进度如何 | [§3.1](#31-工作空间规模) |
| **Operator（控制面）** | **2. 调谐引擎** | 队列积不积压、Worker 够不够、慢在哪个子阶段、有没有错误/Panic | [§3.2](#32-调谐引擎) |
| **Operator（控制面）** | **3. APIServer 交互与限流** | 调 K8s 接口是否遇到 429/5xx 或客户端本地 QPS 限流 | [§3.3](#33-apiserver-交互与限流) |
| **Operator（控制面）** | **4. 进程资源与高可用** | Operator 内存是否逼近 4Gi、主备 Leader 与缓存同步是否健康 | [§3.4](#34-进程资源与高可用4gi--3200mib-上限) |
| **Operator（控制面）** | **5. 统一网关 workspace-gateway（默认折叠）** | 在 Operator 看板内就地联动查看网关核心指标 | [§3.5](#35-统一网关-workspace-gateway默认折叠) |

### 1.2 看图前必知的 5 条口径

1. **`reason=ok` 代表网关已成功转发**：此时看到的 `4xx`/`5xx`（如 `403(ok)`）是**用户 Pod 里的应用自己返回的**；只有其他 `reason`（如 `backend-not-ready`、`upstream-error`、`owner-mismatch`）才是网关拦截或转发失败。
2. **低流量下别看 5xx 百分比**：总 QPS 很低时，几个休眠用户的 `503` 就能把错误率拉到 80%~100%。始终优先看**每秒错误数**和 **`reason`**。
3. **`NotReady` 路由 = 休眠/停止的智能体，不是故障**：网关为每个 Workspace 保留一条路由，休眠态没有 Pod 即记为 `NotReady`（例如 3.7K 存量环境里 `NotReady` 约 3.7K 完全正常）。
4. **顶部 `cluster` 标签（`new` / `old`）代表集群，不是软件版本**：建议后续改为实际集群名（如 `prod1` / `prod2`）减少误解。
5. **全集群口径 vs 门户单命名空间口径**：Operator 顶部「工作空间总数 / Running 数」统计的是**全集群**，而门户默认只看 `bocomwork` 命名空间。核对门户数字请看「按命名空间实例分布」并筛选 `$namespace=bocomwork`。

---

## 2. Gateway 看板模块详解（数据面）

> 对应文件：`deploy/grafana/dashboards/workspace-gateway.json`（看板名：`Workspace Gateway - 统一入口网关与实例分布`）  
> **顶部变量**：`$cluster`（集群，支持单选/多选/All）、`$pod`（按网关单个 Pod 实例筛选，便于对比 4 个副本差异）。

### 2.1 总览与实例健康

**本模块回答**：网关整体还活着吗？4 个副本是否全部就绪？当前承载了多少流量、连接和路由？

| 面板名称 | 看什么 | 正常水位 | 异常怎么查 |
| :--- | :--- | :--- | :--- |
| **就绪网关副本数** | `workspace_gateway_cache_synced == 1` 的副本数 | 等于期望副本数（当前 `4`；`<4` 橙、`<2` 红） | 少了先查网关 Pod 状态、`/readyz` 和 Informer 同步日志 |
| **总请求 QPS** | 所选集群/副本的实时入站总 QPS | 随业务自然波动 | 突然归零查外层 Nginx、ingress-nginx 或泛域名 Ingress |
| **5xx 错误率** | 5xx 请求占总请求比例 | 低流量下可能很高 | 不要单凭百分比报障，立刻看 [§2.3](#23-流量状态码路由延迟与错误归因) 的错误速率与 `reason` |
| **当前总活跃连接** | 进行中的 HTTP 请求 + WebSocket/SSE 长连接总数 | 随在线用户数变化 | 异常冲高不回落时查异常长连接或单用户连接打满 |
| **路由条目 (Ready / NotReady)** | 可转发（在线）与不可转发（休眠/停止）的路由数 | `Ready` ≈ 在线数，`NotReady` ≈ 休眠/停止数 | `Ready` 骤降查后端 Pod / EndpointSlice 或缓存同步 |
| **歧义主机名** | 同名 Workspace 同时存在于多个非默认命名空间的数量 | 恒为 `0` | `> 0` 必须立即处理（该 Host 将返回 404） |
| **各网关实例状态总览（按 Pod 对比）** | 单表横向对比每个 Pod 的 `up`、`Cache Synced`、QPS、活跃连接、Ready/NotReady 路由数、RSS | 所有行 `up=1`、`Cache Synced=Ready`，各项指标接近 | 哪一行掉队就用顶部 `$pod` 锁定该副本深查 |

### 2.2 各实例负载均衡对比（按 Pod 拆分）

**本模块回答**：ingress-nginx 是否把请求和长连接均匀分给了 4 个网关副本？有没有某个“瘸腿”副本缓存落后或失联？

| 面板名称 | 看什么 | 正常水位 | 异常怎么查 |
| :--- | :--- | :--- | :--- |
| **各实例请求 QPS（负载均衡检查）** | 每个网关 Pod 承担的每秒请求数 | 4 条曲线大致接近 | 长期严重倾斜查 Service Endpoints、keep-alive 连接复用 |
| **各实例活跃连接数（含 WebSocket 长连接）** | 每个网关 Pod 当前持有的活跃连接数 | 随长连接建立分布 | 单副本明显偏高常见于刚滚动升级后长连接未重分布 |
| **各实例路由表条目数（一致性检查）** | 每个网关 Pod 内存中的 Ready / NotReady 条目数 | 同集群 4 副本重合（差 1~2 条属 15 秒内瞬态收敛） | 某副本持续偏低或停滞：查该 Pod 的 APIServer Watch 连接 |
| **各实例缓存就绪 (cache_synced) 与抓取探活 (up)** | 路由表是否完成首次同步、Prometheus 能否抓到 `:9090` | 全部恒为 `1` | 出现 `0` 时按 [§4 第 2 步](#第-2-步确认网关自身健康) 优先排障网关本身，先不查业务 |

### 2.3 流量状态码、路由延迟与错误归因

**本模块回答**：用户遇到的报错到底是谁产生的？网关查找路由快不快？有没有真正的后端建连失败或越权？

| 面板名称 | 看什么 | 正常水位 | 异常怎么查 |
| :--- | :--- | :--- | :--- |
| **请求 QPS（按状态码与原因拆分）** | 按 `(code, reason)` 拆分的完整流量结构 | 以 `200(ok)` 为主 | 结合下方 `reason` 对照表定位错误来源 |
| **异常请求 QPS（4xx / 5xx 按 Pod 与原因）** | 仅筛选非 2xx/3xx 请求，定位到具体 Pod 和原因 | 少量 `503(backend-not-ready)`、`499` 正常 | `502(upstream-error)` 或 `503(ws-conn-limit)` 持续上升立即排查 |
| **路由表查找延迟 P50 / P95 / P99（按 Pod）** | 内存无锁路由表查找耗时 | `< 1ms`（通常几十微秒） | 涨到毫秒级以上查路由表规模异常或 CPU 节流 |
| **上游拨号失败 / 限流拒绝 / Owner 不匹配（按 Pod）** | `upstream_dial_errors`、`conn_limit_rejected`、`owner_mismatch` 三类真实异常速率 | 长期为 `0` | 任一项持续 `> 0` 都需介入（见下表） |

#### `code + reason` 速查与归因表

| 面板现象 | 产生方 | 真实含义 | 处理动作 |
| :--- | :---: | :--- | :--- |
| `200 / 3xx (ok)` | 应用 | 正常转发并返回 | 正常 |
| `403 (ok)` / `500 (ok)` | **应用** | 网关转发成功，应用自身拒绝（登录态/权限）或报错 | 查租户 Pod 应用日志与 Cookie，**不是网关故障** |
| `499 (client-closed)` | 客户端 | 网关写完响应前客户端主动断开（关页/刷新/切网） | 一般忽略；仅大面积激增时排查慢接口 |
| `503 (backend-not-ready)` | 网关 | Workspace 休眠/停止/启动中，无 Ready 后端（带 `Retry-After: 3`） | 正常，唤醒后自动恢复；若持续不恢复查后端（[§7.2](#72-查具体用户后端链路)） |
| `503 (ws-conn-limit)` | 网关 | 单 Workspace 并发连接数超过上限（默认 200/副本） | 查该用户是否存在异常重连风暴或连接泄漏 |
| `502 (upstream-error)` | 网关 | 连不上目标 PodIP（重试后仍失败） | **重点排查**：查 Pod 存活、EndpointSlice、节点网络、NetworkPolicy、容器端口 |
| `403 (owner-mismatch)` | 网关 | 请求 Cookie/Header 身份与 Workspace 归属不匹配（仅 `--enforce-owner-cookie=true` 返回 403，观察模式仅打点） | 切强制模式前必须持续为 `0`；出现时查外层 Nginx Header 注入或串号风险 |
| `404 (route-not-found)` | 网关 | 路由表中无此 Workspace（已删除或名字拼错） | 核对 Workspace CR 是否存在 |
| `404 (host-not-workspace)` | 网关 | Host 格式不符合 `<wsName>.<domain>`（如多级子域落入泛域名） | 查访问域名及精确 Ingress 规则 |
| `404 (host-ambiguous)` | 网关 | 同名 Workspace 同时存在于多个非默认命名空间 | **必须处理**：清理冲突的同名 Workspace |

### 2.4 路由表重建与控制面同步

**本模块回答**：路由表是不是在异常抖动？存量路由总数有没有突然掉水？

| 面板名称 | 看什么 | 正常水位 | 异常怎么查 |
| :--- | :--- | :--- | :--- |
| **路由表重建速率（按 Pod）** | 每秒发布新 `RouteTable` 快照的次数（50ms 防抖合批） | 唤醒/休眠时偶发尖峰，平时接近 0 | 长期持续高位说明 Pod/EndpointSlice 频繁震荡（如 CrashLoop） |
| **各实例歧义主机名与路由总量** | 路由总条目数 + 歧义主机名数量 | 歧义为 `0`，总量平稳 | 总量骤降查是否有批量删除或 Informer 断链 |

### 2.5 各实例进程资源与 Go 运行时（2Gi / 1600MiB / 2 Core 上限）

**本模块回答**：网关进程自身有没有内存泄漏、句柄泄漏、CPU 瓶颈或 GC 抖动？

> 容器资源规格：`requests 500m / 512Mi`，`limits 2 Core / 2Gi`，`GOMEMLIMIT=1600MiB`。

| 面板名称 | 看什么 | 正常水位 | 异常怎么查 |
| :--- | :--- | :--- | :--- |
| **各实例内存水位（RSS vs Go Heap）** | 进程实际物理内存（RSS）与 Go 堆内存 | 低负载数十 MiB、5 万存量预计 300~500 MiB 且平稳 | 持续爬升逼近 `1.6GiB`（预警）/ `1.85GiB`（紧急）时排查连接或缓存泄漏 |
| **各实例 CPU 使用率（核）** | 每秒消耗的 CPU 核数 | 低流量接近 `0` | 长期贴近 `2 Core` 考虑扩容副本数 |
| **各实例 Goroutines 数量** | 活跃协程数（每条长连接约对应 2~3 个协程） | 几十到几百（随长连接数线性波动） | 连接回落后协程只涨不降：查协程泄漏 |
| **各实例打开文件描述符 (Open FDs) 与 GC 最大停顿** | 打开的 Socket/文件数 + 单次 GC 最长 STW 停顿 | FDs 随连接数波动能回落（上限 ≥ 65536）；GC 亚毫秒到几毫秒 | FDs 只涨不降查连接未关闭；GC 常 > 100ms 查内存压力或 CPU 节流 |

---

## 3. Operator 看板模块详解（控制面）

> 对应文件：`deploy/grafana/dashboards/workspace-operator.json`（看板名：`Workspace Operator - 规模与调谐水位`）  
> **顶部变量**：`$cluster`（集群，支持单选/多选/All）、`$namespace`（命名空间，用于「按命名空间实例分布」对齐门户视图）。

### 3.1 工作空间规模

**本模块回答**：集群里一共有多少智能体？现在有多少在线？高峰跑到过多少？启动快不快、有没有卡死？迁移到哪一步了？

| 面板名称 | 看什么 | 正常水位 | 异常怎么查 |
| :--- | :--- | :--- | :--- |
| **工作空间总数** | 全集群所有 Phase 的 Workspace 总数 | 平稳增长 | 突降查批量删除或缓存同步异常 |
| **Running 实例数** | 全集群当前处于 `Running` 的实例数 | 随业务时段波动（预警线 `> 4500`） | 逼近容量红线时评估扩容或缩短 `idleTimeout` |
| **Running 峰值（同时运行数）** | Manager **进程内**观测到的真实同时运行高水位 | 用于复盘业务高峰 | 重启/主备切换后归零属正常；跨重启峰值看折线图图例 `Max` 列 |
| **峰值出现时间** | 上述进程内峰值**首次出现**的时间 | 可能早于 Prometheus 接入抓取时间（正常） | 同上，重启后重新起算 |
| **Running 工作空间数量随时间变化** | 在线实例随时间的趋势折线 | 早高峰爬坡、晚间回落 | 图例 `Max` 列即所选窗口的采样峰值（跨重启有效） |
| **各 Phase 在线实例水位** | `Pending`/`Starting`/`Running`/`Sleeping`/`Stopped` 分布 | `Sleeping`/`Stopped` 占大多数属正常 | `Starting` 长期堆积查调度、镜像拉取或存储挂载 |
| **按命名空间实例分布（对齐门户视图）** | 按 `$namespace` + `phase` 拆分 | 选 `bocomwork` 后应与门户总数一致 | 用于消除“看板全集群 vs 门户单命名空间”口径差异 |
| **工作空间启动耗时 P50 / P95 / P99** | `Pending`/`Starting` → `Running` 端到端耗时 | 保持平稳 | P99 持续抬升查节点调度、镜像拉取、OSS/ossfs 冷启动 |
| **卡死 Starting 实例数 (2m / 5m)** | 停留在 `Pending`/`Starting` 超过 2 分钟 / 5 分钟的实例数 | 恒为 `0` | `> 0` 立即排查对应 Pod Events、PVC 挂载与启动探针 |
| **非 Root 迁移进度 (RunAsUser)** | `root` / `nonroot` / `unknown` 分布（15m 同步） | 按迁移计划推进 | 迁移验收使用 |
| **统一网关迁移进度 (Ingress 模式)** | `unified_gateway` vs `legacy` 分布（15m 同步） | 切流期间 `unified_gateway` 逐步升高 | 核对新用户是否走统一网关、存量清理进度 |

### 3.2 调谐引擎

**本模块回答**：Operator 处理得过来吗？队列有没有积压？慢在哪个阶段？快路径（休眠短路 / spec-hash）有没有生效？

| 面板名称 | 看什么 | 正常水位 | 异常怎么查 |
| :--- | :--- | :--- | :--- |
| **调谐吞吐量** | 每秒完成的 Reconcile 次数 | 随事件量变化 | 事件多但吞吐骤降查队列积压或下游阻塞 |
| **调谐错误 (5m)** | 最近 5 分钟调谐失败总数 | 接近 `0` | 持续 `> 0` 结合下方「分阶段错误率」定位失败步骤 |
| **调谐耗时 P50 / P95 / P99** | 单次调谐端到端耗时（不含排队等待） | 通常毫秒级 | P99 持续 `> 1s` 关注、`> 5s` 告警 |
| **工作队列排队延迟 P50 / P95 / P99** | 事件进入队列到被 Worker 取走的等待时长 | 亚秒级 | P95 持续 `> 2s` 说明 Worker 不足或下游拖慢 |
| **队列深度与入队速率** | 当前待处理队列长度与每秒新增事件数 | 深度在 `0` 附近抖动 | 深度**持续爬升不回落**才是真实积压 |
| **调谐速率与错误率** | 成功消化速率 vs 失败速率趋势 | 错误率贴近 `0` | 错误率涨但吞吐不降 = 重试兜底；两者同时恶化 = 下游故障 |
| **最长调谐执行与 Worker 并发** | 此刻正在执行的最长单次耗时（左轴秒）+ 活跃 Worker 数（右轴个） | 活跃 Worker 低于并发上限（默认 `30`） | 最长执行持续超过 P99 不回落 = 有调谐卡死；Worker ≥ 90% 上限需扩容 |
| **按执行路径调谐耗时 P95** | 按 `idle_short_circuit` / `steady` / `full` / `delete` 拆分 | 短路路径极快，慢路径集中在 `full` | 防止海量休眠短路稀释真实慢路径耗时 |
| **子阶段调谐耗时 P95** | 按 `pvc` / `deployment` / `service` / `ingress` / `netpol` / `status` 拆分 | 各阶段平稳 | 哪条线突然冲高，瓶颈就在哪一类 K8s 资源（例如 `ingress` 冲高多为 webhook 慢） |
| **分阶段错误率 & Panic / 超时** | 按阶段归因的错误速率 + Panic 次数 + 单次超 2m 超时次数 | 全部为 `0` | **出现 Panic 或超时必须立即介入排查日志** |
| **快路径命中与跳过速率** | `idle_short_circuit`、`spec_hash_hit/miss`、`unified_gateway_skip`、`legacy_ingress` | 符合当前开关与稳态预期 | `spec_hash_hit` 或休眠短路命中率骤降时查缓存/注解漂移 |
| **Egress 广播入队与代理校验失败** | 共享 Egress ConfigMap/NetPol 广播入队速率 + 代理就绪校验失败速率 | 校验失败为 `0` | 校验持续失败查 `workspace-egress` 代理与 ConfigMap 状态 |

> **容量评估口诀（Little's Law）**：`所需 Worker ≈ 吞吐(次/秒) × 平均耗时(秒)`。当「队列深度」与「排队延迟 P95」同时上涨、且错误率未恶化时，可调大 `--max-concurrent-reconciles`（默认 30）并核对 APIServer QPS 余量；若错误率也在涨，先修下游故障，加并发无用。  
> **PromQL 避坑**：`workqueue_*` 系列指标**只有 `name="workspace"` 标签，没有 `controller` 标签**；写成 `controller="workspace"` 会静默返回空（No data）。

### 3.3 APIServer 交互与限流

**本模块回答**：Operator 调 K8s APIServer 顺畅吗？有没有被服务端 429 限流，或者撞到客户端本地 `--kube-api-qps` 上限？

| 面板名称 | 看什么 | 正常水位 | 异常怎么查 |
| :--- | :--- | :--- | :--- |
| **APIServer 请求 QPS（按状态码）** | Operator 发出请求的速率与 HTTP 状态码分布 | 以 `2xx` 为主、平稳 | `429`/`5xx` 速率 `> 0.5/s` 查 APIServer 压力或异常广播风暴 |
| **APIServer 请求延迟与客户端限流等待** | 请求往返延迟 + 本地客户端令牌桶等待耗时 | 保持低位 | 限流等待 P95 `> 0.5s` 说明撞到 `--kube-api-qps`（默认 300/burst 600） |

### 3.4 进程资源与高可用（4Gi / 3200MiB 上限）

**本模块回答**：Operator 会不会 OOM？主备 Leader 选举、Informer 缓存和备副本指标代理都健康吗？

> 容器资源规格：`limits 4Gi`，`GOMEMLIMIT=3200MiB`，2 副本主备（Leader 选举 + Standby 透明代理 `/metrics`）。

| 面板名称 | 看什么 | 正常水位 | 异常怎么查 |
| :--- | :--- | :--- | :--- |
| **进程内存水位 (RSS / Go Heap)** | Operator 物理内存与 Go 堆使用量 | 5 万级收敛在 ~3.1GiB 以下 | `> 3.40GiB` 关注、`> 3.70GiB` 紧急防 OOM |
| **CPU / GC 停顿与 Goroutines / FDs** | 运行时 CPU、GC、协程与文件描述符 | 平稳、可回落 | Goroutines `> 2000` 持续 10m 或 FDs 只涨不降查泄漏 |
| **Leader 选举状态与 Informer 缓存就绪** | `leader_election_master_status`（1=主/0=备）与 `workspace_cache_synced` | 恰有 1 个 Leader，缓存全为 `1` | 无 Leader 持续 1m 或频繁主备切换（15m > 2 次）立即查 APIServer/Lease |
| **Standby 指标代理与 15m 全量同步滞后** | 备副本转发 `/metrics` 错误率 + 15 分钟周期指标同步距今时间 | 代理错误 `0`，同步滞后 `< 2100s` | 代理报错查 Pod 间网络；同步滞后超时查 Manager 卡死或 List 失败 |

### 3.5 统一网关 workspace-gateway（默认折叠）

**本模块回答**：在排查 Operator 控制面问题时，无需切页即可就地核对数据面网关核心状态（如需按 4 个 Pod 细查，切回 [§2 Gateway 看板](#2-gateway-看板模块详解数据面)）。

| 面板名称 | 看什么 | 说明 |
| :--- | :--- | :--- |
| **网关请求 QPS（按状态码与原因）** | 按集群聚合的网关请求与错误原因 | 与 Gateway 看板 [§2.3](#23-流量状态码路由延迟与错误归因) 同源 |
| **网关活跃连接与路由条目** | 当前总活跃连接数 + Ready/NotReady 路由数 | 联动对照 Operator 的 `Running 实例数` |
| **网关缓存同步与异常速率** | `cache_synced` 最小值 + 拨号失败 / 限流拒绝 / Owner 不匹配速率 | 任一异常速率抬升立即切至 Gateway 看板定位具体副本 |

---

## 4. 三分钟排障动线

遇到告警或用户报障时，按以下 6 步从外向内收敛，不要一上来乱翻日志：

```mermaid
flowchart TD
    S1["第 1 步：定影响面<br/>全部 / 部分 / 单个用户"] --> S2["第 2 步：查网关自身健康（§2.1 / §2.2）<br/>4/4 副本、cache_synced=1、up=1、资源平稳"]
    S2 -->|"网关异常"| FixGW["先修网关 / 入口，不查业务错误"]
    S2 -->|"网关健康"| S3["第 3 步：按 code + reason 归因（§2.3 表）<br/>区分网关拒绝 vs 应用报错 vs 休眠 503"]
    S3 -->|"502 / 503 异常"| S4["第 4 步：查用户后端链路（§7.2）<br/>Workspace Phase → Pod → EndpointSlice"]
    S3 -->|"启动慢 / 长期未就绪"| S5["第 5 步：查控制面 Operator（§3.2 / §3.3）<br/>队列深度、子阶段耗时、APIServer 429"]
    S4 --> S6["第 6 步：核查资源水位（§2.5 / §3.4）<br/>RSS / CPU / Goroutines / Open FDs"]
    S5 --> S6
```

### 第 1 步：确认影响面

- **全部用户不可用** → 优先查外层 Nginx、ingress-nginx、泛域名 Ingress、`workspace-gateway` 就绪副本数、DNS/VIP；
- **部分用户不可用** → 看 Gateway 看板 [§2.3](#23-流量状态码路由延迟与错误归因) 的异常 `reason` 和对应 Workspace 状态；
- **单个用户不可用** → 直接执行 [§7.2](#72-查具体用户后端链路) 查该用户的 Workspace、Pod 与 EndpointSlice。

### 第 2 步：确认网关自身健康

在 Gateway 看板 [§2.1](#21-总览与实例健康) 与 [§2.2](#22-各实例负载均衡对比按-pod-拆分) 依次核对：
1. **就绪网关副本数** == 期望副本数（当前 `4/4`）；
2. **各实例缓存就绪 (cache_synced) 与抓取探活 (up)** 全部为 `1`；
3. **各网关实例状态总览** 中每个 Pod 的 `Cache Synced` 为 `Ready` 且路由条目基本一致；
4. [§2.5](#25-各实例进程资源与-go-运行时2gi--1600mib--2-core-上限) 的 RSS、CPU、Goroutines、Open FDs 平稳。

> 任何一项不满足，先处理网关本身，不要继续往下排查业务错误。

### 第 3 步：按 `code + reason` 归因

查看 Gateway 看板 [§2.3](#23-流量状态码路由延迟与错误归因) 的「请求 QPS（按状态码与原因拆分）」与「异常请求 QPS」，按该节对照表立即分清是**用户休眠 (`503 backend-not-ready`)**、**应用自身报错 (`* ok`)**、**客户端断开 (`499`)** 还是**真实链路故障 (`502 upstream-error`)**。

### 第 4 步：查后端

按 [§7.2](#72-查具体用户后端链路) 的命令核查 Workspace、Pod 和 EndpointSlice：
- `Sleeping` / `Stopped` 或无 Pod → `503` 属预期行为；
- Pod `Running` 但无 Ready Endpoint → 检查 Pod ReadinessProbe 或 Service/EndpointSlice 标签；
- 有 Ready Endpoint 但网关持续返回 `502` → 查跨节点网络连通性、NetworkPolicy（含网关 Pod 是否误带 Workspace 标签）、容器监听端口。

### 第 5 步：查控制面

当用户反馈“创建/唤醒慢、一直卡 Starting”时，切到 Operator 看板检查：
1. [§3.1](#31-工作空间规模)：`卡死 Starting 实例数`、`启动耗时 P99`；
2. [§3.2](#32-调谐引擎)：`队列深度`是否持续爬升、`分阶段错误率 & Panic/超时`、`子阶段调谐耗时 P95`；
3. [§3.3](#33-apiserver-交互与限流)：`APIServer 请求 QPS` 中的 429/5xx 与限流等待；
4. [§3.4](#34-进程资源与高可用4gi--3200mib-上限)：`Leader 选举状态与 Informer 缓存就绪`。

### 第 6 步：查资源水位

核对是否触及资源天花板：
- Operator RSS 是否接近 `3.4GiB`（预警）/ `3.7GiB`（紧急）；
- 网关 RSS 是否接近 `1.6GiB`（预警）/ `1.85GiB`（紧急）；
- Goroutines、Open FDs 是否只涨不降；CPU 是否长期贴上限。

---

## 5. 常见误判速查

| 看到的现象 | 真实原因（真相） | 正确做法 |
| :--- | :--- | :--- |
| 5xx 错误率高达 80%~100% | 总 QPS 极低时，几次休眠访问的 `503` 就会拉满比例 | 看每秒绝对错误数和 `reason`（排除 `backend-not-ready`） |
| 出现 `403 (ok)` | 后端应用自己返回的 403（登录态/权限），不是网关拦截 | 查应用日志与 Cookie；网关拦截会显示 `403 (owner-mismatch)` |
| 出现 `499 (client-closed)` | 浏览器关页面、刷新或切网导致客户端先断开 | 零星出现忽略即可，非服务端故障 |
| `NotReady` 路由高达 3.7K | 3.7K 个存量 Workspace 处于休眠/停止态，没有运行中的 Pod | 正常，只需关注 `Ready` 是否与在线数一致 |
| 4 个网关副本 `Ready` 差 1~2 条 | 各副本 Watch 收到 EndpointSlice 事件的时间差 | 瞬态正常，通常 15 秒内收敛一致 |
| 看板总数 > 门户页面总数 | 看板统计全集群，门户默认只看 `bocomwork` 命名空间 | 看 Operator「按命名空间实例分布」并选 `$namespace=bocomwork` |
| `峰值出现时间` 早于监控接入时间 | 来自 Manager 进程内存高水位，记录进程启动以来的首次峰值 | 正常；进程重启后归零，跨重启历史峰值看折线图 `Max` 列 |
| `cluster` 显示 `new` / `old` | 多集群标签（新/老集群），不是镜像版本号 | 按集群排查即可，不代表版本差异 |
| 路由表重建速率出现尖峰 | 有用户批量唤醒或休眠触发了快照刷新 | 正常；仅长期居高不下时查 Pod 震荡 |

---

## 6. 告警线参考

### 6.1 已内置的 Operator 告警

对应规则文件：[alert-rules.yaml](../../deploy/prometheus/alert-rules.yaml)（均已按 `by (cluster)` 分组）。

| 告警名 | 触发条件 | 级别 | 关注点 |
| :--- | :--- | :---: | :--- |
| `TargetDown` | `up == 0` 持续 2m | critical | Prometheus 抓不到 Operator |
| `NoLeader` | Leader 状态为 0 持续 1m | critical | 集群无主副本 |
| `FrequentLeaderFailover` | 15m 内主备切换 > 2 次 | warning | APIServer/Lease 抖动或进程异常 |
| `CacheNotSynced` | `workspace_cache_synced == 0` 持续 5m | warning | Informer 缓存未就绪 |
| `MetricsProxyErrors` | 备副本指标代理错误率 > 0 持续 3m | warning | Standby → Leader 代理异常 |
| `HighMemoryUsage` | RSS > `3.40GiB` 持续 5m | warning | 接近 4Gi 上限 |
| `CriticalMemoryUsage` | RSS > `3.70GiB` 持续 3m | critical | 逼近 OOM |
| `HighGoroutines` | 协程 > `2000` 持续 10m | warning | 疑似协程泄漏 |
| `ReconcilePanic` | 5m 内出现 Panic | critical | 立即查日志修复 |
| `ReconcileTimeouts` | 5m 内出现超时 | warning | 单次调谐超过 `--reconcile-timeout`（2m） |
| `ReconcileErrorRate` | 错误率 > `0.1/s` 持续 5m | warning | 调谐持续失败 |
| `QueueLatencyHigh` | 排队 P95 > `2s` 持续 5m | warning | Worker 不足或下游变慢 |
| `WorkerPoolSaturated` | 活跃 Worker ≥ 90% 上限持续 5m | warning | 并发接近打满 |
| `APIServerErrors` | 429/5xx > `0.5/s` 持续 3m | warning | K8s 接口限流或异常 |
| `RateLimiterThrottled` | 客户端限流等待 P95 > `0.5s` 持续 5m | warning | 触发本地 `--kube-api-qps` 限流 |
| `EgressProxyCheckFailing` | 代理校验失败 > `0.1/s` 持续 3m | warning | 出站代理异常 |
| `StuckStarting` | 超过 5m 仍 Starting 的实例 > 0 | warning | 实例启动卡死 |
| `RunningCapacityHigh` | Running > `4500` 持续 5m | warning | 接近集群在线容量水位 |
| `RunningRatioHigh` | Running 占比 > `90%` 持续 15m | warning | 在线比例过高、缺乏余量 |
| `MetricsSyncStale` | 距上次 15m 全量同步 > `2100s` 持续 5m | warning | 周期指标同步滞后 |

### 6.2 Gateway 建议告警线

> 说明：当前 `alert-rules.yaml` 仅内置了 Operator 规则，Gateway 指标已完整暴露，建议按以下阈值补充告警规则。

| 场景 | 建议表达式 / 阈值 | 级别 |
| :--- | :--- | :---: |
| 网关实例抓取失败 | `up{job="workspace-gateway"} == 0` 持续 2m | critical |
| 路由表未就绪 | `workspace_gateway_cache_synced == 0` 持续 5m | warning |
| 真实 5xx（排除休眠） | `rate(workspace_gateway_requests_total{code=~"5..",reason!="backend-not-ready"}[5m]) > 0.1` 持续 5m | warning |
| 后端连不上 | `rate(workspace_gateway_upstream_dial_errors_total[5m]) > 0` 持续 5m | warning |
| 单用户连接超限 | `rate(workspace_gateway_conn_limit_rejected_total[5m]) > 0` 持续 5m | warning |
| 身份不一致 | `increase(workspace_gateway_owner_mismatch_total[10m]) > 0` | warning |
| 歧义主机名 | `workspace_gateway_ambiguous_host_names > 0` 持续 5m | warning |
| 内存接近上限 | RSS > `1.6GiB` 持续 5m | warning |
| 内存紧急 | RSS > `1.85GiB` 持续 3m | critical |
| 协程异常 | `go_goroutines > 2000` 持续 10m | warning |

### 6.3 OSS CSI 存储底座告警（已内置独立规则文件）

对应规则文件：[alert-rules-oss-csi.yaml](../../deploy/prometheus/alert-rules-oss-csi.yaml)（按 `by (cluster)` 分组，覆盖 `oss-csi-attacher`、`oss-csi-controller`、`oss-csi-plugin` 与 Operator `pvc` 阶段）。

| 告警名 | 触发条件 | 级别 | 关注点 |
| :--- | :--- | :---: | :--- |
| `OSSCSIAttacherTargetDown` / `OSSCSIControllerTargetDown` | `up == 0` 持续 2m | critical | CSI 控制面实例失联 |
| `OSSCSIControllerReplicasDegraded` | 在线 attacher 副本 `< 2` 持续 5m | warning | `csi-controller-oss` 高可用降级 |
| `OSSCSIComponentFrequentRestart` | 任意 OSS CSI 组件 15m 内进程重启 `> 2` 次 | warning | 控制面或节点插件反复重启 / OOM / 探针失败 |
| `OSSCSIPluginTargetDown` | 某节点 `csi-plugin-oss` `up == 0` 持续 2m | critical | 节点插件失联，建议及时 `cordon` 故障节点止损 |
| `OSSCSIAttachErrorRateHigh` | `grpc_status_code != OK` 速率 `> 0` 持续 3m | warning | Attach/Detach gRPC 报错（查控制面与 `ack-csi-fuse`） |
| `OSSCSIAttachLatencyHigh` | `ControllerPublish/Unpublish` P95 `> 10s` 持续 5m | warning | FUSE Pod 拉起或 OSS 连接变慢 |
| `OSSCSIGRPCErrorRateHigh` | `csi-controller`/`csi-plugin` gRPC `code != OK` 速率 `> 0` 持续 3m | warning | 驱动控制面/节点面 CSI gRPC 执行失败 |
| `OSSCSIMountPointUnhealthy` | `node_volume_mount_point_status == 1` 持续 2m | critical | 节点 FUSE 挂载点健康检查失败 |
| `OSSCSIOperatorPVCStageErrors` | `workspace_reconcile_errors_total{stage="pvc"}` 速率 `> 0` 持续 3m | warning | Operator 创建 OSS PV/PVC 失败 |
| `OSSCSI*HighMemory` / `OSSCSIHighGoroutines` | RSS `> 85%` limit 或 Goroutines `> 1000` | warning | 控制面或节点插件资源逼近上限 |

---

## 7. 排障常用命令与 PromQL

### 7.1 直接读取网关实时指标

```bash
kubectl -n agent-deploy-system port-forward deploy/workspace-gateway 9090:9090 &

curl -s localhost:9090/metrics \
  | grep -E 'workspace_gateway_(cache_synced|route_entries|requests_total|upstream_dial_errors_total|conn_limit_rejected_total|owner_mismatch_total)'
```

### 7.2 查具体用户后端链路

```bash
WS=ws-xxxx

kubectl -n bocomwork get workspace "$WS" \
  -o jsonpath='{.status.phase}{"  pod="}{.status.podName}{"\n"}'

kubectl -n bocomwork get pod -l workspace="$WS" -o wide

kubectl -n bocomwork get endpointslice -l kubernetes.io/service-name="$WS-svc" \
  -o jsonpath='{range .items[*]}{range .endpoints[*]}{.conditions.ready}{" "}{end}{end}'; echo
```

### 7.3 用唯一标记确认请求走了旧 Ingress 还是统一网关

```bash
WS=ws-xxxx
ING=<集群入口>
MARK=probe$RANDOM

curl -s -o /dev/null -w "code=%{http_code}\n" \
  -H "Host: ${WS}.bocomcode" "http://${ING}/health?mark=${MARK}"

kubectl -n ingress-nginx logs -l app.kubernetes.io/name=ingress-nginx \
  --since=3m --prefix | grep -F "$MARK"
```

- 日志出现 `...:3001` 且带 `<ws>-svc-80` → 走**旧精确 Ingress**；
- 日志出现 `...:8080` 且带 `workspace-gateway-8080` → 走**统一网关**。

### 7.4 常用 PromQL

```promql
# 请求量按状态码与原因
sum by (cluster, code, reason) (
  rate(workspace_gateway_requests_total[5m])
)

# 每个集群的 Ready / NotReady 路由数
max by (cluster) (workspace_gateway_route_entries{ready="ready"})
max by (cluster) (workspace_gateway_route_entries{ready="not_ready"})

# 网关缓存同步与抓取探活
workspace_gateway_cache_synced
up{job="workspace-gateway"}

# 后端拨号失败速率
rate(workspace_gateway_upstream_dial_errors_total[5m])

# Operator 队列排队延迟 P95（注意标签是 name="workspace"，不是 controller）
histogram_quantile(0.95,
  sum by (le, cluster) (
    rate(workqueue_queue_duration_seconds_bucket{name="workspace"}[5m])
  )
)
```

---

## 8. 关键指标字典

### 8.1 Gateway 指标

| 指标 | 类型 / 关键标签 | 含义 |
| :--- | :--- | :--- |
| `workspace_gateway_requests_total` | Counter (`code`, `reason`) | 网关处理的请求数，按状态码和决策原因拆分 |
| `workspace_gateway_active_connections` | Gauge | 当前进行中的请求与长连接总数 |
| `workspace_gateway_route_entries` | Gauge (`ready`) | 路由条目数（`ready` / `not_ready`） |
| `workspace_gateway_cache_synced` | Gauge | 首次路由表同步是否完成（`1` / `0`） |
| `workspace_gateway_route_lookup_seconds` | Histogram | 内存路由表查找耗时 |
| `workspace_gateway_route_table_rebuilds_total` | Counter | 路由表快照发布次数 |
| `workspace_gateway_upstream_dial_errors_total` | Counter | 重试后仍连不上后端 PodIP 的次数 |
| `workspace_gateway_conn_limit_rejected_total` | Counter | 单 Workspace 并发连接数超限拒绝次数 |
| `workspace_gateway_owner_mismatch_total` | Counter | 身份与 Workspace 归属不一致次数（观察模式也累计） |
| `workspace_gateway_ambiguous_host_names` | Gauge | 同名 Workspace 跨命名空间冲突数 |
| `process_resident_memory_bytes` / `go_memstats_heap_inuse_bytes` | Gauge | 进程实际物理内存（RSS）与 Go 堆内存 |
| `go_goroutines` / `process_open_fds` | Gauge | 当前协程数与打开的文件/套接字数 |
| `go_gc_duration_seconds{quantile="1"}` | Gauge | 单次 GC 最大停顿时长 |
| `up{job="workspace-gateway"}` | Gauge（Prometheus 生成） | 监控是否成功抓取该 Pod（`1` / `0`） |

### 8.2 Operator 指标

| 指标 | 类型 / 关键标签 | 含义 |
| :--- | :--- | :--- |
| `workspace_total_instances` | Gauge | 全集群工作空间总数 |
| `workspace_running_instances` | Gauge | 全集群当前 Running 数 |
| `workspace_running_peak_instances` | Gauge | 进程内观测到的 Running 峰值（重启归零） |
| `workspace_running_peak_timestamp_seconds` | Gauge | 峰值首次出现时间戳（秒；Grafana 用 `dateTimeAsIso` 需 `×1000`） |
| `workspace_active_instances` | Gauge (`phase`) | 按 Phase 统计的实例数 |
| `workspace_instances_by_namespace` | Gauge (`namespace`, `phase`) | 按命名空间与 Phase 统计（用于对齐门户口径） |
| `workspace_startup_duration_seconds` | Histogram | `Pending`/`Starting` → `Running` 端到端启动耗时 |
| `workspace_stuck_starting_instances` | Gauge (`threshold`) | 卡在 Starting 超过 `2m` / `5m` 的实例数 |
| `workspace_reconcile_duration_seconds` | Histogram | 单次调谐端到端耗时 |
| `workspace_reconcile_by_path_duration_seconds` | Histogram (`path`) | 按执行路径（`idle_short_circuit`/`steady`/`full`/`delete`）拆分的耗时 |
| `workspace_reconcile_stage_duration_seconds` | Histogram (`stage`) | 按子阶段（`pvc`/`deployment`/`service`/`ingress`/`netpol`/`status`）拆分的耗时 |
| `workspace_reconcile_fastpath_total` | Counter (`kind`) | 快路径命中与跳过次数 |
| `workspace_cache_synced` | Gauge | Informer 首次同步是否完成（`1` / `0`） |
| `workspace_ingress_mode_instances` | Gauge (`mode`) | 统一网关（`unified_gateway`）与旧 Ingress（`legacy`）分布 |
| `workspace_runasuser_instances` | Gauge (`mode`) | 非 Root 迁移分布（`root` / `nonroot` / `unknown`） |
| `controller_runtime_reconcile_errors_total` | Counter (`controller="workspace"`) | 调谐错误数 |
| `workqueue_depth` / `workqueue_queue_duration_seconds` | Gauge / Histogram (`name="workspace"`) | 队列深度与排队延迟（**无 `controller` 标签**） |
| `rest_client_requests_total` | Counter (`code`) | Operator 调 K8s APIServer 的状态码分布 |
| `leader_election_master_status` | Gauge (`name`) | `1` = Leader，`0` = Standby |
| `workspace_metrics_sync_last_success_timestamp_seconds` | Gauge | 15 分钟周期全量指标同步最近成功时间戳 |

---

## 9. 值班 Checklist

### 日常 / 自动巡检

- [ ] 网关就绪副本数 = 期望值（4/4）
- [ ] 所有副本 `cache_synced` 与 `up` 全为 `1`
- [ ] `upstream_dial_errors_total` 无增长
- [ ] `owner_mismatch_total` 无增长（开启强制模式前必须持续为 `0`）
- [ ] Operator 有且仅有 1 个 Leader、缓存已同步
- [ ] 无 Panic、无调谐超时、无队列持续积压

### 用户报障时

- [ ] 先定影响面：全部 / 部分 / 单个用户
- [ ] 看 5xx 的绝对速率与 `reason`，不单看 5xx 百分比
- [ ] `503` 先查 Workspace 是否休眠（`backend-not-ready`）
- [ ] `502` 查 Pod 存活、EndpointSlice、节点网络、NetworkPolicy
- [ ] `404` 查 Workspace 是否存在、Host 是否规范、有无歧义主机名
- [ ] `403` 先区分 `ok`（应用拒绝）还是 `owner-mismatch`（网关拦截）
- [ ] 创建/唤醒慢查 Operator 队列深度、子阶段耗时、APIServer 429

### 升级 / 变更后

- [ ] 网关 4/4 Ready，4 个副本路由表条目一致
- [ ] 新建用户不再产生 `<ws>-ingress`（`unified_gateway` 计数增长）
- [ ] 存量老用户经旧 Ingress 访问行为不变
- [ ] 连续观察 30 分钟无 `502` / `owner-mismatch` / 内存异常上涨

---

## 10. 相关文件与看板导入

- **导入看板**：Grafana → Dashboards → New → Import，依次上传以下 JSON 并选择 Prometheus 数据源（`uid` 固定，重复导入直接覆盖）：
  - [workspace-gateway.json](../../deploy/grafana/dashboards/workspace-gateway.json)（`uid: workspace-gateway`）
  - [workspace-operator.json](../../deploy/grafana/dashboards/workspace-operator.json)（`uid: workspace-operator`）
  - [oss-csi-storage.json](../../deploy/grafana/dashboards/oss-csi-storage.json)（`uid: oss-csi-storage`）
- **配置与文档**：
  - [alert-rules.yaml](../../deploy/prometheus/alert-rules.yaml)（Operator 告警规则）
  - [alert-rules-oss-csi.yaml](../../deploy/prometheus/alert-rules-oss-csi.yaml)（OSS CSI 存储底座告警规则）
  - [oss-csi-observability-runbook.md](../runbooks/oss-csi-observability-runbook.md)（OSS CSI 高并发运维与应急排障手册）
  - [prometheus-agent-deploy.yaml](../../deploy/prometheus/prometheus-agent-deploy.yaml)（Prometheus Agent 部署清单）
  - [deploy/grafana/README.md](../../deploy/grafana/README.md)（抓取配置、详细指标说明与容量三角）
  - [workspace_gateway_design.md](../design/workspace_gateway_design.md)（统一入口网关设计实施稿）
