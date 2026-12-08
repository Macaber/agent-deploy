# 出站白名单监控接入方案（评审稿）：代理指标、被拒绝目标排名与全量明细

> **用途**：方案评审与实施指导。评审通过后按 §8 清单实施；投产手册（`v1.0.47`）在 UAT 验收后另起。  
> **代码基线**：`main @ 0fea92f`（出站白名单已双集群投产，见 [`egress-production-runbook.md`](../runbooks/releases/egress-production-runbook.md)）。**实施分支**：`feat/egress-prometheus-metrics`。  
> **验证基线**：生产同款 `envoyproxy/envoy:v1.40.2` 本地容器实测（结论见附录 A，未实测项在 §9 单列）。  
> **核心原则**：**不改 Envoy 镜像、不改白名单判定逻辑、不新增任何网络放行**；只"加观测"。

---

## 〇、一句话总览

```text
Workspace Pod ──► workspace-egress (Envoy 3128) ──► 外部
                         │
                         ├─ /stats（127.0.0.1:9901，已有）        ──► 聚合指标：请求量/状态码/连接/字节/时延/DNS/上游失败（精确）
                         └─ access.log（新增，共享卷，JSON 行）    ──► 被拒绝目标 100% + 异常 100% + 放行 1% 抽样
                                                                   │
                                                     egress-sync 容器内新增 exporter（Go，复用现有 sidecar）
                                                                   │
                      ┌────────────────────────────────────────────┼──────────────────────────────────────┐
                      ▼                                            ▼                                      ▼
          Prometheus 抓 :9903/metrics                  磁盘：归档日志保留 N 天                  门户「被拒绝访问详情」
          只导出 Top-N 排名（基数受控）                   （access-YYYYMMDD-NNN.log）             api-server 聚合两个副本
          → 独立 Grafana 看板                           内存：有界聚合表（启动时从日志重建）     搜索 / 分页 / 看全部
```

**三个关键决策（详见后文）**：

1. **拒绝地址只能来自访问日志**：Envoy 1.40.2 不产出 per-vhost / per-route 统计（实测），而"拒绝"是单个 catch-all 虚拟主机，`/stats` 里只有一个总数、没有地址。
2. **内存有界、磁盘留痕**：内存里只保留一张**有上限的聚合表**（默认 10,000 个目标，超出折叠进 `__others__` 桶）；原始日志按天/按大小**轮转归档并保留 7 天**，exporter 重启时从归档重建，不丢历史。
3. **Prometheus 只拿排名，门户看全部**：Top-N 累计计数进 Prometheus 画排名；全量明细留在代理副本本地，由 api-server 聚合后给门户展示。

---

## 一、现状与目标

### 1.1 现状（代码事实）

| 组件 | 现有观测能力 | 缺口 |
| :--- | :--- | :--- |
| operator（manager） | `workspace_egress_broadcast_enqueued_total`、`workspace_egress_proxy_check_errors_total`（[`internal/controller/metrics.go`](../../internal/controller/metrics.go)） | 只看得到"配置广播"和"就绪校验"，看不到数据面 |
| workspace-egress（Envoy ×2 副本） | 仅 `127.0.0.1:9901` admin（loopback，Service 不暴露） | **零 Prometheus 指标**：不知道经过了多少请求、拒绝了多少、拒绝的是哪些地址、哪个工作空间在撞白名单 |
| egress-sync（sidecar） | `127.0.0.1:9902/ready`（readiness 探针） | 每 5s 已在拉 `config_dump`，但结果只写回 Pod 注解 |

管理员今天要回答"哪些外部地址被拦了、拦了多少"，只能 `kubectl logs` 看 Envoy 标准日志或逐个复现。

### 1.2 目标（对应用户需求）

| # | 需求 | 本方案落点 |
| :--- | :--- | :--- |
| 1 | 出站白名单接入 Prometheus | 代理指标经 egress-sync exporter 暴露，Prometheus Agent 新增 `workspace-egress` job |
| 2 | 单独放一起 | 新建独立看板 `Workspace Egress - 出站白名单代理监控`（`uid: workspace-egress`），Operator 看板只保留一个跳转 |
| 3 | 指标要详细 | §4 共 ~35 个指标：流量/状态码/连接/字节/时延/上游失败/DNS/路由热更新/拒绝明细/exporter 自身 |
| 4 | 监控被拒绝的地址 | `workspace_egress_denied_total{host}` + 按来源 IP / 按方法拆分 |
| 5 | 被拒绝的多了做排名 | 看板 Top-10 曲线 + Top-50 表格；Prometheus 侧只导出 Top-200（基数上限，可配） |
| 6 | 查看详情时看全部 | 看板表格行 → 跳门户详情页（默认 Top 50，点「查看全部」展开分页）；数据来自磁盘归档 + 内存聚合表，不占 Prometheus |

---

## 二、数据源选型

### 2.1 为什么拒绝地址必须走访问日志

Envoy 的路由生成（[`internal/egress/envoy.go`](../../internal/egress/envoy.go) `Routes()`）把所有**未命中白名单**的请求交给唯一的 `deny` 虚拟主机做 `direct_response 403`。要得到"每个地址被拒了多少次"，有四条候选路径，对比如下：

| 候选 | 能否得到"按地址"的拒绝计数 | 结论 |
| :--- | :--- | :--- |
| A. Envoy `/stats` per-vhost / per-route 统计 | ❌ **1.40.2 实测不产出**（414 条统计里没有任何 `vhost.*`；`RouteAction.stat_prefix` 字段不存在），且 deny 只有一个 vhost，天然没有地址维度 | 不可行 |
| B. Envoy Lua/Wasm 动态打点（按 host 建 counter） | 可以，但 counter 数量随 host 无界增长，Envoy 自身内存风险；且引入脚本执行面 | 不采用 |
| C. Envoy gRPC AccessLogService（sync 容器起 gRPC 服务） | 可以，流式、无落盘 | 需引入 gRPC 服务端 + Envoy proto 依赖，镜像与复杂度上升；**不落盘**，不满足"像日志一样保留" | 不采用 |
| D. **Envoy 文件访问日志（JSON 行）→ sync 容器 tail** | 可以；天然落盘可保留；仅依赖标准库 + 已有的 prometheus client | **采用** |

### 2.2 日志写到哪、谁读

| 候选 | 结论 |
| :--- | :--- |
| 写 `/dev/stdout` | ❌ 容器间不能读对方 stdout（Pod 未开 `shareProcessNamespace`） |
| 写 Unix domain socket（`unix://`） | ❌ **实测 1.40.2 把 `unix://` 当成字面文件名**，启动即失败 |
| **写共享 `emptyDir` 卷中的文件** | ✅ 采用。新增 `access-log` 卷，Envoy 与 sync 都挂 `/var/log/envoy` |

**权限模型（已实测）**：Envoy 以 `101:101` 运行，自己新建的日志文件是 `101:101 0644`，sync（`102:102`）**只能读不能轮转**。因此由现有 init 容器（`initialize-config`，`/egress-sync --init`，UID 102）在 Envoy 启动前**预建 `access.log` 并 `chmod 0666`**；Envoy 以追加方式打开既有文件，权限保持 `102:102 0666`（实测），sync 可以读取并截断。

**轮转 = 截断（已实测）**：Envoy 以 `O_APPEND` 持有文件句柄，sync 把文件截断为 0 后，Envoy 下一次写入自动落到新 EOF（偏移 0），不会出现空洞文件。若 sync 降级为只读（文件权限不符），则**只读不轮转**并暴露 `lag_bytes` 告警，绝不影响转发。

### 2.3 记什么、不记什么（隐私与体量）

**过滤规则**（Envoy `or_filter`，实测配置见附录 A.2）：

| 记录范围 | 比例 | 用途 |
| :--- | :--- | :--- |
| `403`（含 Envoy 直拒与上游 403，解析时按 `response_code_details` 区分） | 100% | 被拒绝目标排名（核心） |
| `≥ 500` | 100% | 上游故障目标排名 |
| 响应带上游异常 flag：`UC UF URX UH UO UT LH SI DPE UPE OM` | 100% | 连接失败 / DNS 解析失败 / 超时 / 协议错误 |
| 其余（正常放行） | **1% 抽样**（`runtime_filter.percent_sampled`） | 放行目标排名（估算值，×100），体量极小 |

**不记录**：请求路径与查询串（实测 `path` 字段会把 `?token=...` 原样写出）、`User-Agent`、请求/响应头、Body。只保留以下字段：

| 字段 | 来源命令操作符 | 说明 |
| :--- | :--- | :--- |
| `start_time` | `%START_TIME(%Y-%m-%dT%H:%M:%S.%f%z)%` | 请求结束时间 |
| `method` | `%REQ(:METHOD)%` | CONNECT 隧道也记为 `CONNECT` |
| `authority` | `%REQ(:AUTHORITY)%` | 目标 `host[:port]`；exporter 规范化补默认端口（HTTP 80 / CONNECT 443）并转小写 |
| `source_ip` | `%DOWNSTREAM_REMOTE_ADDRESS_WITHOUT_PORT%` | 发起请求的工作空间 Pod IP（见 §9 待确认 1） |
| `protocol` | `%PROTOCOL%` | HTTP/1.1、HTTP/2 |
| `response_code` / `response_code_details` / `response_flags` | 对应操作符 | `direct_response` = Envoy 直拒（白名单拒绝） |
| `upstream_host` | `%UPSTREAM_HOST%` | 放行请求实际解析到的 IP:port（抽样的放行与异常记录） |
| `duration_ms` / `bytes_received` / `bytes_sent` | 对应操作符 | 数值型 |

`omit_empty_values: true`，单行约 250~350 字节。

**体量估算**：以 2 副本、合计 50 req/s 放行为例，1% 抽样 ≈ 0.5 行/s ≈ **13 MB/天**；即使拒绝/异常率达到 10%，约 **150 MB/天**。默认 7 天保留 + 1 GiB 总量上限，占节点临时盘可控。

---

## 三、存储设计：磁盘保留 + 内存有界（回应"会不会撑爆内存"）

### 3.1 磁盘：轮转与保留

| 项 | 默认值（可配，见 §6.3） | 说明 |
| :--- | :--- | :--- |
| 活动文件 | `/var/log/envoy/access.log` | Envoy 追加写；sync 读 |
| 触发轮转 | 文件 ≥ **32 MiB** 或 **跨天**且非空 | 二者先到先轮 |
| 归档命名 | `access-YYYYMMDD-NNN.log` | 当天序号递增；内容为原始 JSON 行，可直接 `grep` |
| 保留策略 | 最近 **7 天** 或归档总量 ≤ **1 GiB**（先到为准，删最旧） | 每次轮转后执行 |
| 卷 | `emptyDir`（**不设 `sizeLimit`**） | 超过 `sizeLimit` 会触发 Pod 驱逐，风险大于收益；体量由轮转阈值 + 保留策略双重约束 |

**轮转过程（无丢行为目标）**：sync 把活动文件读到 EOF（偏移 `O`）→ 把 `[0, O)` 追加写入当天归档 → 若 `O < size`（Envoy 刚好又 flush 了一批），把 `[O, size)` 读入内存 → 截断为 0 → 把这段尾巴写回并把读偏移设为尾巴长度。Envoy 是 `O_APPEND`，后续写入自然接在尾巴之后。理论上仅"截断瞬间恰有一次 flush"会丢一批（Envoy flush 间隔 ≈ 1s，窗口微秒级）。

### 3.2 内存：有界聚合表

| 表 | 上限（可配） | 每条目附带 | 估算最坏内存 |
| :--- | :--- | :--- | :--- |
| 被拒绝目标表 | **10,000** 个目标 | 累计次数、首/末时间、方法分布（≤8）、来源 IP Top **16**（各带次数）、最近一次上游 IP | ≈ 2 KB/条 → **≤ 20 MB** |
| 放行抽样表 | 2,000 个目标 | 同上 | ≤ 4 MB |
| 上游异常表 | 2,000 个目标 | 同上 | ≤ 4 MB |

- 超出上限的目标**不再新建条目**，次数累加到 `__others__` 桶，并通过 `workspace_egress_denied_destinations_overflow_total` 暴露——内存永远有硬顶，**最坏 ≈ 28 MB**，典型 < 5 MB。sync 容器当前 `limits 192Mi` 不变。
- 单行长度上限 64 KiB，超长/非法 JSON 行计入 `access_log_lines_total{result="invalid"}` 后丢弃。
- 表内计数**只增不减**（删除过期归档不回扣），保证导出给 Prometheus 的是真正的 counter 语义。

### 3.3 重启不丢历史

sync 启动后**异步**按文件名顺序扫描全部归档 + 活动文件，重放进聚合表（同样受上限约束），然后开始实时 tail。readiness（`/ready`）不等待重放，代理转发不受影响。重放 1 GiB 约 5~10 秒。

### 3.4 与 Prometheus 的分工

| 数据 | 在哪 | 保留 | 用途 |
| :--- | :--- | :--- | :--- |
| 聚合指标（请求量、时延、连接…） | Prometheus | Prometheus retention | 趋势、告警 |
| 被拒绝目标 **Top-200** 累计计数 | Prometheus | Prometheus retention | 排名曲线、任意时间窗 Top-N |
| 被拒绝目标 **全量** + 每条原始记录 | 代理 Pod 本地卷 | 7 天 / 1 GiB | 门户"看全部"、事后取证 |

> 注意：`emptyDir` 随 Pod 重建清空，因此代理 Pod 漂移后"看全部"的起点会重置（Prometheus 里的排名历史不受影响）。

---

## 四、指标清单

统一前缀 `workspace_egress_`；抓取侧统一追加 `pod`、`cluster` 标签；job 名 `workspace-egress`。

### A. 流量与结果（Envoy `/stats`，精确）

| 指标 | 类型 / 标签 | Envoy 来源 | 含义 |
| :--- | :--- | :--- | :--- |
| `workspace_egress_requests_total` | Counter `outcome="allowed|denied"` | `http.egress.downstream_rq_completed` 与 `http.egress.rq_direct_response` 之差 / 本身 | 完成的请求数；`denied` = 白名单拒绝 |
| `workspace_egress_responses_total` | Counter `status_class="2xx|4xx|5xx"` | `http.egress.downstream_rq_2xx/4xx/5xx` | 下游看到的状态码类别（拒绝计入 4xx） |
| `workspace_egress_active_connections` | Gauge | `http.egress.downstream_cx_active` | 当前下游连接 |
| `workspace_egress_active_upgraded_connections` | Gauge | `http.egress.downstream_cx_upgrades_active` | 当前 CONNECT 隧道数（HTTPS 流量长连接） |
| `workspace_egress_connections_total` | Counter | `http.egress.downstream_cx_total` | 累计连接 |
| `workspace_egress_bytes_received_total` / `workspace_egress_bytes_sent_total` | Counter | `downstream_cx_rx_bytes_total` / `tx_bytes_total` | 字节流量 |
| `workspace_egress_request_duration_seconds` | Histogram | `http.egress.downstream_rq_time`（Envoy 输出为 ms，转秒；自定义桶 1ms~5min） | 请求端到端时延，可算 P50/P95/P99 |
| `workspace_egress_downstream_resets_total` | Counter | `http.egress.downstream_rq_rx_reset` | 客户端中途断开 |

### B. 放行流量的上游健康（Envoy `/stats`）

| 指标 | 类型 / 标签 | Envoy 来源 | 含义 |
| :--- | :--- | :--- | :--- |
| `workspace_egress_upstream_requests_total` | Counter `status_class` | `cluster.forward.upstream_rq_2xx/4xx/5xx` | 上游真实返回（不含拒绝） |
| `workspace_egress_upstream_duration_seconds` | Histogram | `cluster.forward.upstream_rq_time`（ms→s） | 上游耗时 |
| `workspace_egress_upstream_connections_total` | Counter | `cluster.forward.upstream_cx_total` | 上游建连 |
| `workspace_egress_upstream_connection_failures_total` | Counter | `cluster.forward.upstream_cx_connect_fail` | 建连失败（目标不可达 / 被防火墙拦） |
| `workspace_egress_upstream_connection_timeouts_total` | Counter | `cluster.forward.upstream_cx_connect_timeout` | 建连超时 |
| `workspace_egress_upstream_request_timeouts_total` | Counter | `cluster.forward.upstream_rq_timeout` | 上游请求超时 |
| `workspace_egress_dns_queries_total` | Counter `result="success|failure|timeout"` | `dns_cache.egress_dns.dns_query_success/failure/timeout` | 白名单域名解析结果 |
| `workspace_egress_dns_cache_hosts` | Gauge | `dns_cache.egress_dns.num_hosts` | DNS 缓存条目 |
| `workspace_egress_dns_host_overflows_total` | Counter | `dns_cache.egress_dns.host_overflow` | 缓存容量（1024）打满 |
| `workspace_egress_route_updates_total` | Counter `result="success|failure|rejected"` | `http.egress.rds.egress.update_success/update_failure/update_rejected` | 热更新结果；`rejected` 说明 Envoy 拒收了新路由 |
| `workspace_egress_route_last_update_timestamp_seconds` | Gauge | `http.egress.rds.egress.update_time`（ms→s） | 最近一次路由加载时间 |

### C. 拒绝与异常（访问日志 → 聚合表）

| 指标 | 类型 / 标签 | 含义 |
| :--- | :--- | :--- |
| **`workspace_egress_denied_total{host}`** ⭐ | Counter（有界）| 被拒绝目标累计次数；导出 **Top-200 + `__others__`**；`host` 为规范化 `host:port`。排名用 `topk(10, sum by (host) (increase(...[$__range])))` |
| `workspace_egress_denied_by_source_total{source_ip}` | Counter（有界，Top-50） | 哪些 Pod 在撞白名单 |
| `workspace_egress_denied_by_method_total{method}` | Counter | GET / POST / CONNECT / HEAD / PUT / DELETE / PATCH / other |
| `workspace_egress_denied_destinations` | Gauge | 当前跟踪的不同被拒目标数 |
| `workspace_egress_denied_destinations_overflow_total` | Counter | 超上限折叠的目标数（>0 说明调大上限或清理长尾） |
| `workspace_egress_allowed_sampled_total{host}` | Counter（有界，Top-100） | 放行 1% 抽样；估算总量 ×100 |
| `workspace_egress_upstream_errors_total{reason}` | Counter | `5xx` / `uc` / `uf` / `urx` / `uh` / `other` |
| `workspace_egress_upstream_errors_by_host_total{host}` | Counter（有界，Top-100） | 放行却失败的目标排名 |
| `workspace_egress_access_log_lines_total` | Counter `result="parsed|invalid"` | 日志解析情况 |
| `workspace_egress_access_log_lag_bytes` | Gauge | 已写入但未读取的字节数（tailer 健康度） |
| `workspace_egress_access_log_disk_bytes` | Gauge | 活动文件 + 归档总大小 |
| `workspace_egress_access_log_rotations_total` | Counter | 轮转次数 |
| `workspace_egress_access_log_errors_total` | Counter `kind="open|read|rotate|prune"` | 文件操作失败 |

### D. 策略同步与 exporter 自身

| 指标 | 类型 / 标签 | 含义 |
| :--- | :--- | :--- |
| `workspace_egress_sync_ready` | Gauge | 与 readiness 同口径（1 = Envoy 已加载期望版本） |
| `workspace_egress_sync_state{state="loaded|syncing|failed"}` | Gauge | 当前态（三选一为 1） |
| `workspace_egress_policy_info{mode,revision}` | Gauge（info） | 当前期望策略模式与版本哈希 |
| `workspace_egress_policy_rules{type="domain|ip|service"}` | Gauge | 三类规则条数 |
| `workspace_egress_policy_changes_total` | Counter | 观察到的期望版本变化次数 |
| `workspace_egress_envoy_admin_errors_total` | Counter | 拉取 `/stats` / `config_dump` 失败 |
| `workspace_egress_envoy_memory_allocated_bytes` / `_heap_bytes` / `_physical_bytes` | Gauge | `server.memory_*`（Envoy limits 512Mi） |
| `workspace_egress_envoy_uptime_seconds` / `workspace_egress_envoy_live` | Gauge | Envoy 存活 |
| `go_*` / `process_*` | exporter 自身 | 与 workspace-gateway 同口径 |

---

## 五、排名与"看全部"的交互

### 5.1 Grafana 看板 `Workspace Egress - 出站白名单代理监控`

文件 `deploy/grafana/dashboards/workspace-egress.json`，`uid: workspace-egress`，变量 `$cluster`、`$pod`（代理副本）、`$portal_url`（门户地址，文本框，供跳转）。

| 行 | 面板 |
| :--- | :--- |
| 1. 总览与副本健康 | stat：就绪副本数（`sync_ready==1`）、总请求 QPS、拒绝 QPS、拒绝率、活跃连接、CONNECT 隧道数、Envoy 内存；table：各副本 `up`/状态/QPS/拒绝/活跃连接/RSS/启动时长 |
| 2. 流量与结果 | QPS 按 `outcome`；状态码类别；时延 P50/P95/P99；上下行字节速率；活跃连接与隧道 |
| **3. 被拒绝目标排名** | **Top-10 被拒目标曲线**（`topk(10, sum by (host)(rate(denied_total[$__rate_interval])))`）；**Top-50 表格**（时间窗内 `increase` 次数 / 占比 / 每秒，**行链接跳门户详情** `?egress_denied_host=<host>`）；被拒来源 IP Top-20 表；被拒目标总数 stat；方法分布 |
| 4. 放行目标与上游健康 | 放行目标 Top-20（抽样 ×100，标注"估算"）；上游异常目标 Top-20；上游异常 `reason` 曲线；建连失败/超时；DNS 成功/失败/超时 |
| 5. 路由热更新与同步 | `route_updates_total` 按 `result`；最近加载时间；`sync_state`；规则条数；`policy_changes_total` |
| 6. 日志与 exporter 自身 | `lag_bytes`、磁盘占用、轮转次数、解析失败、溢出计数、sync 进程 RSS/Goroutines |

Operator 看板末尾"统一网关"折叠行旁新增一个折叠行，仅放 4 个核心 stat + 看板链接，不重复建设。

### 5.2 门户「全局出站控制」页 → 新增「被拒绝访问详情」卡

- 默认展示 **Top 50**（按次数），每行：目标、次数、占比、最近发生、来源 Top-3（IP → 工作空间名）。
- 按钮 **「查看全部」**：展开分页表格（每页 100），支持按目标关键字过滤、按次数/最近发生排序、切换"放行（抽样）"/"上游异常"两个视图。
- 从看板跳转时（`?egress_denied_host=`）自动切到出站控制页并带入过滤条件。
- 页面明示统计口径："最近 N 天 / 自代理副本最近一次启动起；两个副本合计"。

### 5.3 接口

| 接口 | 位置 | 鉴权 | 说明 |
| :--- | :--- | :--- | :--- |
| `GET /egress/denied?limit=100&offset=0&sort=count\|recent&host=<子串>` | egress-sync `0.0.0.0:9903` | 无（集群内，同 operator metrics 口径） | 单副本明细 JSON：`{since, overflow, total, items:[{host,count,firstSeen,lastSeen,methods,.sources:[{ip,count}],upstreams:[{ip,count}]}]}` |
| `GET /egress/allowed`、`GET /egress/upstream-errors` | 同上 | 无 | 同结构（放行抽样 / 上游异常） |
| `GET /healthz` | 同上 | 无 | 200 |
| `GET /metrics` | 同上 | 无 | §4 全部指标 |
| `GET /api/egress/denied?limit&offset&sort&host` | api-server | `requireAuth`（同 `/api/egress/status`） | 列出 `workspace-egress` Pod → 并发请求各副本 `:9903`（3s 超时，失败副本在响应中标注）→ 按 `host` 合并 → 用 Pod 列表把来源 IP 映射为 `namespace/name` → 返回 |

RBAC：api-server 已有 `agent-deploy-system` 命名空间 `pods get/list`（`api-server-egress` Role），**无需新增**。网络：api-server → 代理 Pod IP `:9903` 走集群内；`agent-deploy-system` 约定不装 NetworkPolicy，放通。

---

## 六、部署与网络变更

### 6.1 `workspace-egress` Deployment（四份 YAML 同步：`deploy/egress-proxy.yaml`、`deploy/production-egress/egress-install.{production,old,new}.yaml`）

```yaml
      initContainers:
      - name: initialize-config
        volumeMounts:
        - name: dynamic
          mountPath: /var/lib/envoy
        - name: access-log            # 新增
          mountPath: /var/log/envoy
      containers:
      - name: envoy
        ports:
        - name: proxy
          containerPort: 3128
        volumeMounts:
        - name: dynamic
          mountPath: /var/lib/envoy
          readOnly: true
        - name: access-log            # 新增，读写（只放日志）
          mountPath: /var/log/envoy
      - name: sync
        image: api-server:v1.0.47     # 新镜像（含 exporter）
        ports:
        - name: metrics               # 新增
          containerPort: 9903
        volumeMounts:
        - name: dynamic
          mountPath: /var/lib/envoy
        - name: access-log            # 新增
          mountPath: /var/log/envoy
        - name: api-token
          ...
      volumes:
      - name: dynamic
        emptyDir: {}
      - name: access-log              # 新增
        emptyDir: {}
```

Service `workspace-egress` 新增端口 `metrics: 9903 → metrics`。`proxy: 3128` 不变。

### 6.2 不变的部分

- **Envoy 镜像不变**（`envoyproxy/envoy:v1.40.2`）：访问日志与统计桶配置由 `egress-sync --init` 写入 `bootstrap.json`，随新二进制生效。
- Envoy admin `127.0.0.1:9901` 仍 loopback，Service 不暴露。
- 工作空间侧 `HTTP_PROXY`、NetworkPolicy、`egress-guard` iptables 规则**零改动**；allowlist 模式下工作空间 Pod 仍只能到代理 `3128`，到不了 `9903`。
- `9903` 只提供只读的 `/metrics`、`/egress/*`、`/healthz`，与现有 operator / gateway metrics 同为"集群内明文只读"口径。

### 6.3 exporter 参数（egress-sync 新增 flag，均有默认值，YAML 无需显式配置）

| flag | 默认 | 说明 |
| :--- | :--- | :--- |
| `--access-log` | `/var/log/envoy/access.log` | 活动文件路径 |
| `--metrics-address` | `0.0.0.0:9903` | 指标/明细监听地址 |
| `--rotate-bytes` | `33554432` | 单文件轮转阈值（32 MiB） |
| `--retention-days` | `168h` | 归档保留时长 |
| `--max-disk-bytes` | `1073741824` | 归档总量上限（1 GiB） |
| `--max-destinations` | `10000` | 被拒目标表上限（放行/异常表固定为其 1/5） |
| `--top-hosts` | `200` | 导出到 Prometheus 的目标数 |

### 6.4 滚动升级影响

- Deployment 2 副本滚动更新，Service 多副本始终有可用代理，**转发不中断**。
- 切换期间某副本未加载策略时，operator 的 `requireLoadedProxy` 会短暂返回 `syncing`，唤醒请求按既有机制重试，不会误放行。
- 新旧 Pod 的 `access-log` 卷互相独立；旧 Pod（无 exporter）期间该副本无指标，看板表现为单副本数据。

---

## 七、抓取、告警与 Recording Rules

### 7.1 抓取（三处同步，与 workspace-gateway 完全同构）

```yaml
      - job_name: workspace-egress
        scheme: http
        scrape_interval: 15s
        scrape_timeout: 5s
        kubernetes_sd_configs:
          - role: endpoints
            namespaces: {names: [agent-deploy-system]}
        relabel_configs:
          - source_labels: [__meta_kubernetes_service_name]
            regex: workspace-egress
            action: keep
          - source_labels: [__meta_kubernetes_endpoint_port_name]
            regex: metrics
            action: keep
          - source_labels: [__meta_kubernetes_pod_name]
            target_label: pod
```

文件：`deploy/prometheus/prometheus-agent-deploy.yaml`（新增 job）、`prometheus-scrape.yaml`（新增 job）、新建 `servicemonitor-workspace-egress.yaml`。

### 7.2 告警（追加到 `alert-rules.yaml` 新 group `workspace-egress.*`，均 `by (cluster)`）

| 告警名 | 表达式 / 阈值 | 级别 | 含义 |
| :--- | :--- | :--- | :--- |
| `WorkspaceEgressTargetDown` | `up{job="workspace-egress"} == 0` 持续 2m | critical | 抓不到代理指标 |
| `WorkspaceEgressReplicaNotReady` | `sum by (cluster)(workspace_egress_sync_ready) < 2` 持续 5m | warning | 有副本未加载期望策略 |
| `WorkspaceEgressDenyRatioHigh` | `denied / (allowed + denied)` 5m 均值 > 20% 持续 10m | warning | 大量请求撞白名单（可能是配置缺失或异常行为） |
| `WorkspaceEgressDenySourceBurst` | 单 `source_ip` 10m 拒绝速率 > 1/s 持续 10m | warning | 单个工作空间高频撞白名单 |
| `WorkspaceEgressUpstreamFailures` | `rate(upstream_connection_failures_total[5m]) > 0` 持续 5m | warning | 放行目标不可达 |
| `WorkspaceEgressDNSFailures` | `rate(dns_queries_total{result="failure"}[5m]) > 0.1` 持续 5m | warning | 白名单域名解析失败 |
| `WorkspaceEgressRouteUpdateRejected` | `increase(route_updates_total{result="rejected"}[10m]) > 0` | warning | Envoy 拒收新路由（如正则超限） |
| `WorkspaceEgressAccessLogLag` | `workspace_egress_access_log_lag_bytes > 33554432` 持续 5m | warning | tailer 卡住或只读降级 |
| `WorkspaceEgressDeniedTableOverflow` | `increase(denied_destinations_overflow_total[1h]) > 0` | info | 目标表满，排名长尾不完整 |
| `WorkspaceEgressEnvoyMemoryHigh` | `envoy_memory_allocated_bytes > 419430400`（400 MiB / 512Mi）持续 5m | warning | Envoy 内存逼近上限 |

### 7.3 Recording Rules（追加到 `recording-rules.yaml`）

| 记录名 | 表达式 |
| :--- | :--- |
| `workspace:egress:requests:rate5m` | `sum by (cluster, outcome)(rate(workspace_egress_requests_total[5m]))` |
| `workspace:egress:denied_by_host:rate5m` | `sum by (cluster, host)(rate(workspace_egress_denied_total[5m]))` |
| `workspace:egress:denied_ratio5m` | `sum by (cluster)(rate(...{outcome="denied"}[5m])) / clamp_min(sum by (cluster)(rate(workspace_egress_requests_total[5m])), 1e-9)` |
| `workspace:egress:request_duration:p95_5m` | `histogram_quantile(0.95, sum by (le, cluster)(rate(workspace_egress_request_duration_seconds_bucket[5m])))` |

---

## 八、实施清单与顺序

| # | 文件 | 内容 | 测试 |
| :--- | :--- | :--- | :--- |
| 1 | `internal/egress/envoy.go`（`Bootstrap()`） | 加 `access_log`（JSON 格式 + 过滤器）与 `stats_config`（自定义时延桶） | `envoy_test.go`：断言过滤器结构、**不含** `path`/`user_agent` 字段 |
| 2 | `internal/egress/accesslog.go`（新） | 日志行结构体、解析、分类（denied / upstream_error / allowed_sampled）、`host` 规范化 | 单测：字段解析、`direct_response` 判定、默认端口补全、非法行 |
| 3 | `internal/egress/destinations.go`（新） | 有界聚合表、Top-K 快照、溢出桶、JSON 输出 | 单测：上限/溢出/来源 Top-16 截断/排序 |
| 4 | `internal/egress/stats.go`（新） | Envoy `/stats` JSON 名称 → 指标映射；Prometheus 格式直方图 ms→s 转换 | 单测：用附录 A.4 实测输出作 fixture |
| 5 | `cmd/egress-sync/`：`main.go`、`exporter.go`、`tailer.go`（新） | metrics 服务、tail/轮转/清理、启动重放、`--init` 预建日志文件、新 flag | 单测：轮转（临时目录）、重放、只读降级 |
| 6 | `cmd/api-server/egress_denied.go`（新）+ `main.go` 路由 | `GET /api/egress/denied`、`/api/egress/allowed`、`/api/egress/upstream-errors` | 单测：httptest 假副本、合并逻辑、来源 IP 映射 |
| 7 | `web/portal/src/components/egress-view.tsx`、`App.tsx`/store | 「被拒绝访问详情」卡、分页/搜索/排序、深链接 | `npm run build`；重建 `cmd/api-server/portal.html` |
| 8 | `deploy/egress-proxy.yaml`、`deploy/production-egress/egress-install.*.yaml`（3 份） | §6.1 卷/挂载/端口；镜像 tag 占位 `v1.0.47` | `kubectl apply --dry-run=client` |
| 9 | `deploy/prometheus/*` | agent job、scrape job、ServiceMonitor、告警、recording | `promtool check config/rules` |
| 10 | `deploy/grafana/dashboards/workspace-egress.json`（新）、`workspace-operator.json`（折叠行） | §5.1 | JSON 结构校验 |
| 11 | 文档 | `deploy/prometheus/README.md`、`docs/prometheus/monitoring-dashboard-guide.md`（新增第 11 节）、`docs/reference/api_manual.md`（新接口）、`docs/README.md` 索引、`docs/architecture/network_flow_pod_to_external.md`（附录加监控入口） | — |
| 12 | （UAT 后）`docs/runbooks/releases/261211-v1.0.47-production-runbook.md` | 开篇列"要动的 / 随镜像走的 / 不要动的" | — |

**端到端本地验证（实施阶段执行，不占集群）**：用真实 Go 代码生成 `bootstrap.json`/`routes.json` → 启动 `envoyproxy/envoy:v1.40.2` 容器（UID 101）+ 交叉编译的 linux `egress-sync` 容器（UID 102）共享卷与网络命名空间 → `curl` 发拒绝/放行/异常请求 → 校验 `/metrics` 与 `/egress/denied`，并复现 §3.1 轮转与 §3.3 重放。

---

## 九、风险、取舍与待确认项

| # | 项 | 说明 / 建议 |
| :--- | :--- | :--- |
| 1 | **来源 IP 是否为 Pod IP**（待 UAT 验证） | 集群内 Pod→Service 通常保留源 IP；若 ACK Terway/ENI 或节点代理做了 SNAT，看到的会是节点 IP，则"按来源"退化为"按节点"。验证方法：UAT 发一条拒绝请求后查 `/egress/denied` 的 `sources`。 |
| 2 | 抽样率 1% 是否合适 | 流量低时排名需更长时间窗；可在实施时把 `percent_sampled` 做成 flag（默认 1%）。 |
| 3 | 默认上限（10k / 16 / 8）、保留 7 天 / 1 GiB | 均可配；建议先按默认上 UAT 观察一周再定。 |
| 4 | `emptyDir` 不设 `sizeLimit` 的取舍 | 设了会在超限时驱逐代理 Pod（可能两副本同时被驱逐）；不设则依赖轮转 + 保留策略，最坏由 `max-disk-bytes` 封顶 1 GiB。 |
| 5 | 只读降级场景 | 若 init 未预建文件（如异常升级路径），Envoy 自建的文件 sync 无法轮转 → 只读 + 告警，不影响转发。 |
| 6 | 门户跳转地址 | 两套集群门户域名不同，用看板变量 `$portal_url` 手工填。 |
| 7 | 镜像版本号 | 按 `v1.0.47` 占位，投产前确认。 |
| 8 | `9903` 的暴露面 | 与现有 operator/gateway metrics 同口径（集群内明文只读）。如需进一步收紧，可对代理 Pod 加仅限 `9903` 入站的 NetworkPolicy（放行 monitoring 与 api-server 所在命名空间）——但这打破"`agent-deploy-system` 不装 NetworkPolicy"约定，**建议本次不做**，列为后续可选项。 |
| 9 | 明细口径 | 两副本各自统计，门户/api-server 聚合；Prometheus 排名用 `sum by (host)`。 |

---

## 附录 A：Envoy v1.40.2 实测记录

### A.1 环境

`docker run envoyproxy/envoy:v1.40.2 --user 101:101`，挂载 `bootstrap.json` / `routes.json`；admin 仅容器内 `127.0.0.1:9901`（通过 `--network container:` 的 alpine `wget` 访问）；日志卷为 docker named volume，由 UID 102 预 `touch` + `chmod 0666`。

### A.2 已验证可用的访问日志配置

```json
"access_log": [{
  "name": "envoy.access_loggers.file",
  "filter": {"or_filter": {"filters": [
    {"status_code_filter": {"comparison": {"op": "EQ", "value": {"default_value": 403}}}},
    {"status_code_filter": {"comparison": {"op": "GE", "value": {"default_value": 500}}}},
    {"response_flag_filter": {"flags": ["UC","UF","URX","UH","UO","UT","LH","SI","DPE","UPE","OM"]}},
    {"runtime_filter": {"runtime_key": "egress.access_log.sampled", "percent_sampled": {"numerator": 1, "denominator": "HUNDRED"}}}
  ]}},
  "typed_config": {
    "@type": "type.googleapis.com/envoy.extensions.access_loggers.file.v3.FileAccessLog",
    "path": "/var/log/envoy/access.log",
    "log_format": {"json_format": { "...": "..." }, "omit_empty_values": true}
  }
}]
```

### A.3 踩坑（配置被拒的写法，供实施时避开）

| 错误写法 | Envoy 报错 | 正确写法 |
| :--- | :--- | :--- |
| `filter` 放在 `typed_config` 里 | `FileAccessLog ... no such field: 'filter'` | 放在 `access_log[]` 条目层级 |
| `{"or": [...]}` | `AccessLogFilter ... no such field: 'or'` | `{"or_filter": {"filters": [...]}}` |
| `status_code_filter: {code, comparison_operator}` | `StatusCodeFilter ... no such field: 'code'` | `{"comparison": {"op": "EQ", "value": {"default_value": 403}}}` |
| `runtime_fraction` / `run_time_percent` | `no such field` | `{"runtime_filter": {"runtime_key": "...", "percent_sampled": {...}}}` |
| `buffer_flush_interval` | `FileAccessLog ... no such field` | 不存在；Envoy 默认 ≈1s flush |
| `%VIRTUAL_HOST_NAME%` | 启动失败 `Not supported field in StreamInfo` | 不用；用 `response_code_details == direct_response` 判拒绝 |
| `path: unix://...` | `unable to open file 'unix:///...'` | 只能用普通文件 |
| `RouteAction.stat_prefix` | `RouteAction ... no such field` | 1.40.2 无 per-route 统计 |

### A.4 `/stats` 实测要点

- `/stats?format=json` 返回 `{"stats":[{"name":..., "value":...}, ..., {"histograms": {...}}]}`；**非**纯数组。
- `filter=<regex>` 对**点分原名**匹配（如 `filter=http.egress.downstream_rq_time`），对 Prometheus 格式同样生效；`usedonly=true` 只返回非零。
- `/stats/prometheus` 的 `envoy_http_downstream_rq_time_bucket{le=...}` 与 `envoy_http_downstream_rq_time_sum` **单位是毫秒**（实测 2 条 3.0s + 2.3s 请求 `_sum=5298`），转秒后才能用 `_seconds` 后缀。
- `stats_config.histogram_bucket_settings[{match:{prefix:"http.egress.downstream_rq_time"}, buckets:[1,5,10,...,300000]}]` 生效（`le="1"`、`le="5"`）。
- 全量 414 条统计中**没有** `http.egress.vhost.*`。

### A.5 日志文件行为实测

- Envoy 自建文件：`-rw-r--r-- 101 101`（sync 无法写）；UID 102 预建并 `chmod 0666` 后：Envoy 追加写、权限保持 `-rw-rw-rw- 102 102`。
- sync（UID 102）执行 `: > access.log` 截断后，Envoy 后续写入落在偏移 0，无空洞；截断前已缓冲未 flush 的行在随后 flush 时正常落盘。
- 请求结束到日志可见 ≈ 1s。

---

## 附录 B：常用 PromQL

```promql
# 拒绝 QPS（集群合计）
sum by (cluster) (rate(workspace_egress_requests_total{outcome="denied"}[$__rate_interval]))

# 拒绝率
sum by (cluster) (rate(workspace_egress_requests_total{outcome="denied"}[5m]))
  / clamp_min(sum by (cluster) (rate(workspace_egress_requests_total[5m])), 1e-9)

# 被拒目标 Top 10（时间窗内次数）
topk(10, sum by (host) (increase(workspace_egress_denied_total[$__range])))

# 撞白名单最多的来源 IP Top 20
topk(20, sum by (source_ip) (increase(workspace_egress_denied_by_source_total[$__range])))

# 放行目标 Top 20（1% 抽样估算）
topk(20, sum by (host) (increase(workspace_egress_allowed_sampled_total[$__range]))) * 100

# 请求时延 P95
histogram_quantile(0.95, sum by (le, cluster) (rate(workspace_egress_request_duration_seconds_bucket[5m])))

# 就绪副本数
sum by (cluster) (workspace_egress_sync_ready)
```
