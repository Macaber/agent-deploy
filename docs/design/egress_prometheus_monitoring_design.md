# 出站白名单监控接入方案（修订实施稿 · v2）

> **用途**：评审定稿与**AI/开发直接实施指导**。所有指标定义、日志轮转算法、粘性基数控制、跨副本分页合并、告警表达式、文件修改顺序与验证用例均已敲定，**实施时请严格遵守 §10 禁令清单，不要擅自改动数据结构或跳过真实 Envoy 容器验证**。  
> **代码基线**：`feat/egress-prometheus-metrics @ b118765`（已含 allowlist 评审修复 `167478a` + HTTP URL 级白名单 `b118765`；Envoy 内存上限已为 `1Gi`，代理与 `api-server` 共用镜像 tag 见当前 YAML，投产前按发布脚本核对）。  
> **验证基线**：生产同款 `envoyproxy/envoy:v1.40.2` 本地容器实测（结论见附录 A）。  
> **核心原则**：**不改 Envoy 镜像、不改白名单判定逻辑、不新增任何网络放行**；只"加观测"。

> **v2 修订摘要（相比初稿的关键修正）**：
> 1. **Prometheus Counter 单调性修复**：将"动态 Top-200 淘汰"改为**启动重放选 Top-K + 运行期粘性槽位（Sticky Export Set）+ 单调 `__others__`**，彻底杜绝 Counter 回退造成的假尖峰与 TSDB 序列抖动（§3.2）。
> 2. **日志轮转竞态修复**：移除"截断后写回尾巴"的竞态方案，改为优先 **`rename` + `POST /reopen_logs`**（零丢行/零拷贝），降级路径仅把尾巴直接解析入表与归档、绝不写回 `access.log`（§3.1）；启动重放在 `:9903` 开放前完成，避免重放中途被抓产生假尖峰（§3.3）。
> 3. **跨副本合并分页 & Pod IP 映射修复**：`api-server` 改为先拉各副本全量匹配项、合并排序后再分页；复用现有 `egressFleetCache` 做 Pod IP 映射并校验 `Pod.Status.StartTime <= lastSeen` 防止 IP 复用张冠李戴（§5.3）。
> 4. **口径与配置对齐最新代码**：补齐 `http_url` 规则计数；修正 `allowed/denied/local_error` 与 CONNECT 隧道时长口径；为 `Service/workspace-egress` 补 `metadata.labels`（否则 ServiceMonitor 匹配不到）；`sync` 容器内存提至 `384Mi` + `GOMEMLIMIT`；告警对齐 `1Gi` Envoy 物理内存并补齐低流量门槛与 `namespace`/`instance` relabel（§4、§6、§7）。

---

## 〇、一句话总览与观测边界

```text
Workspace Pod ──► workspace-egress (Envoy 3128) ──► 外部
                         │
                         ├─ /stats?format=json & /stats/prometheus（127.0.0.1:9901，已有）
                         │        ──► 聚合指标：请求量/状态码/连接/字节/隧道与请求时长/DNS/上游失败（精确）
                         └─ access.log（新增，共享卷，JSON 行）
                                  ──► 403 100% + 5xx/异常 100% + 正常放行 1% 抽样
                                                                   │
                                                     egress-sync 容器内新增 exporter（Go，复用现有 sidecar）
                                                                   │
                      ┌────────────────────────────────────────────┼──────────────────────────────────────┐
                      ▼                                            ▼                                      ▼
          Prometheus 抓 :9903/metrics                  磁盘：归档日志保留 N 天                  门户「被拒绝访问详情」
          粘性槽位 Top-K + 单调 __others__              （access-YYYYMMDD-NNN.log）             api-server 聚合两副本后分页
          → 独立 Grafana 看板                           内存：有界详情表 + 粘性 Counter          搜索 / 分页 / 看全部
```

> **重要观测边界（必须在看板与门户页顶部明示）**：  
> 本方案**仅观测经由 Envoy 代理的流量**（HTTP / HTTPS / HTTP URL 级规则）。Workspace 内绕过 `HTTP_PROXY` 直接发包而被 Calico NetworkPolicy 丢弃的流量（裸 TCP/UDP/SSH/无视代理的程序）**不经过 Envoy，不在此统计范围内**。"被拒为 0"不等于没有数据包被 NetworkPolicy 丢弃。

---

## 一、现状与目标

### 1.1 现状（代码事实）

| 组件 | 现有观测能力 | 缺口 |
| :--- | :--- | :--- |
| operator（manager） | `workspace_egress_broadcast_enqueued_total`、`workspace_egress_proxy_check_errors_total`（[`internal/controller/metrics.go`](../../internal/controller/metrics.go)） | 只看得到"配置广播"和"就绪校验"，看不到数据面 |
| workspace-egress（Envoy ×2 副本） | 仅 `127.0.0.1:9901` admin（loopback，Service 不暴露） | **零 Prometheus 指标**：不知道经过了多少请求、拒绝了多少、拒绝的是哪些地址、哪个工作空间在撞白名单 |
| egress-sync（sidecar） | `127.0.0.1:9902/ready`（只看 Envoy 存活且加载了任意有效版本）；每 5s 拉 `?resource=dynamic_route_configs` 写 Pod 注解 | 未暴露 Prometheus 指标与拒绝明细 |

### 1.2 目标

| # | 需求 | 本方案落点 |
| :--- | :--- | :--- |
| 1 | 出站白名单接入 Prometheus | 代理指标经 `egress-sync` exporter（`:9903/metrics`）暴露，Prometheus Agent 新增 `workspace-egress` job |
| 2 | 单独放一起 | 新建独立看板 `Workspace Egress - 出站白名单代理监控`（`uid: workspace-egress`），Operator 看板只保留折叠入口 |
| 3 | 指标详细且口径严谨 | §4 共 ~35 个指标：流量/结果/状态码/连接/字节/时长/上游失败/DNS/路由热更新/拒绝明细/策略规则数/exporter 自身 |
| 4 | 监控被拒绝的地址 | `workspace_egress_denied_total{host}` + 按来源 IP / 按方法拆分（含域名、IP 与 `httpURLs` 本地 403） |
| 5 | 被拒绝的多了做排名 | 看板 Top-10 曲线 + Top-50 表格；Prometheus 侧粘性槽位上限（默认 200）严格控基数且单调不减 |
| 6 | 查看详情时看全部 | 看板表格行 → 跳门户详情页（默认 Top 50，点「查看全部」分页/搜索/排序）；全量来自代理本地卷 + 内存表，不占 Prometheus |

---

## 二、数据源选型

### 2.1 为什么拒绝地址必须走访问日志

Envoy 的路由生成（[`internal/egress/envoy.go`](../../internal/egress/envoy.go) `Routes()`）把所有未命中白名单（以及 `httpURLs` 虚拟主机中未命中路径/方法或尝试 `CONNECT`）的请求都通过 `direct_response: 403` 本地拒绝。Envoy 1.40.2 实测不产出 per-vhost / per-route 统计，`/stats` 里只有拒绝总数、没有目标地址维度。采用 **Envoy 文件访问日志（JSON 行）→ `egress-sync` tailer**，仅依赖 Go 标准库 + 已有 `prometheus/client_golang`，且天然落盘可保留。

### 2.2 共享卷与文件权限

- 新增 `emptyDir` 卷 `access-log`（不设 `sizeLimit`，避免误驱逐双副本，体量由轮转阈值与磁盘上限硬控），Envoy 与 `sync` 及 `initialize-config` 均挂 `/var/log/envoy`。
- **权限模型（已实测）**：`initialize-config`（UID 102，`/egress-sync --init`）在 Envoy（UID 101）启动前**预建 `/var/log/envoy/access.log` 并 `chmod 0666`**（仅位于 Pod 私有 `emptyDir` 内）；Envoy 以 `O_APPEND` 打开既有文件后权限保持 `102:102 0666`，`sync`（UID 102）拥有目录和文件完整读写/重命名/截断权限。
- 若异常路径下 `access.log` 被 Envoy 自建为 `101:101 0644`：`sync` 检测到目录/文件不可轮转时，自动**降级为只读不轮转**并累加 `access_log_errors_total{kind="rotate"}`，绝不影响转发。

### 2.3 记录范围、字段与隐私防线

**过滤规则**（Envoy `or_filter`，实测结构见附录 A.2）：

| 记录范围 | 比例 | 用途 |
| :--- | :--- | :--- |
| `403`（含 Envoy `direct_response` 拒与上游 403，解析时以 `response_code_details == "direct_response"` 区分白名单拒绝） | 100% | 被拒绝目标排名（核心，含域名、IP 与 `httpURLs` 的 403） |
| `>= 500` | 100% | 上游故障目标排名 |
| 响应带上游异常 flag：`UC UF URX UH UO UT LH SI DPE UPE OM` | 100% | 连接失败 / DNS 解析失败 / 超时 / 溢出 / 协议错误 |
| 其余（正常放行） | **1% 抽样**（`runtime_filter.percent_sampled`，`numerator` 通过 flag `--sample-percent` 可配，默认 1） | 放行目标排名（估算值 ×100），体量可控 |

**严禁记录**：完整请求路径与查询串（防 `?token=...` 泄露）、`User-Agent`、`Authorization`、任何请求/响应头、Body。只保留以下 11 个字段：

| JSON 字段 | Envoy 命令操作符 | 说明 |
| :--- | :--- | :--- |
| `start_time` | `%START_TIME(%Y-%m-%dT%H:%M:%S.%f%z)%` | **请求开始时间** |
| `method` | `%REQ(:METHOD)%` | 如 `GET`、`POST`、`CONNECT` |
| `authority` | `%REQ(:AUTHORITY)%` | 目标 `host[:port]`；解析器强制清洗并规范化 |
| `source_ip` | `%DOWNSTREAM_REMOTE_ADDRESS_WITHOUT_PORT%` | 发起请求的工作空间 Pod IP（UAT 验证是否被 SNAT） |
| `protocol` | `%PROTOCOL%` | `HTTP/1.1`、`HTTP/2` 等 |
| `response_code` | `%RESPONSE_CODE%` | 数值 |
| `response_code_details` | `%RESPONSE_CODE_DETAILS%` | 精确等于 `"direct_response"` 判定为白名单拒绝 |
| `response_flags` | `%RESPONSE_FLAGS%` | 字符串（无 flag 时因 `omit_empty_values` 省略或为 `"-"`） |
| `upstream_host` | `%UPSTREAM_HOST%` | 上游解析到的 `IP:port` |
| `duration_ms` | `%DURATION%` | 数值型 |
| `bytes_received` / `bytes_sent` | `%BYTES_RECEIVED%` / `%BYTES_SENT%` | 数值型 |

**`authority` 规范化与防注入规则（必须在 `internal/egress/accesslog.go` 强制执行）**：
1. 去除首尾空白；若含任意控制字符（`< 0x20` 或 `0x7f`）或长度超过 255 字节 → 截断/替换非法字符，或将无法解析的畸形值归入 `"__invalid__"`；
2. 统一转小写；
3. 解析 `host` 与 `port`（兼容 IPv6 `[::1]:443`、`host:port`、裸 `host`）：
   - 去掉 host 末尾的根域名点（`api.example.com.` → `api.example.com`）；
   - 缺失端口时按 `method` 补默认端口：`CONNECT` 补 `:443`，其他补 `:80`；
   - 缺失 `authority` 归为 `"__empty__"`。

---

## 三、存储与内存设计：无竞态轮转 + 粘性 Counter + 有界防致盲表

### 3.1 磁盘轮转与保留（修正后的无竞态算法）

| 项 | 默认值（flag 可配） | 说明 |
| :--- | :--- | :--- |
| 活动文件 | `/var/log/envoy/access.log` | Envoy 追加写；`sync` 读 |
| 轮转触发 | 文件大小 ≥ **32 MiB**，或 **UTC 日期跨天**且文件非空 | 二者先到先轮 |
| 归档命名 | `access-YYYYMMDD-NNN.log`（UTC 日期，`NNN` 从 `001` 递增） | 原始 JSON 行，可直接 `grep` |
| 保留策略 | 最近 **7 天（168h）** 且归档总量 ≤ **1 GiB**（先到为准，按文件名删最旧，**绝不删活动文件**） | 每次轮转后执行 |

**轮转算法（两级策略，严禁把尾巴写回 `access.log`）**：

1. **主路径（推荐，`rename` + Envoy `POST /reopen_logs`）**：
   - 第一步：原子 `os.Rename("/var/log/envoy/access.log", "/var/log/envoy/access-YYYYMMDD-NNN.log")`；
   - 第二步：新建空 `/var/log/envoy/access.log` 并 `os.Chmod(..., 0666)`；
   - 第三步：调用 `POST http://127.0.0.1:9901/reopen_logs`（超时 3s），通知 Envoy 关闭旧句柄并打开新 `access.log`；
   - 第四步：继续从旧偏移 `O` 读取已重命名的归档文件（轮询读完至连续 2 次 250ms 无新字节、最多等 1.5s，接住 Envoy 最后一次缓冲 flush），解析剩余行入表后关闭旧句柄；
   - 第五步：打开新 `access.log`，读偏移置 `0`，执行过期归档清理，`rotations_total++`。
   - **优势**：零文件拷贝开销、零截断覆盖竞态、理论上**零丢行**。（实施时在本地 Envoy v1.40.2 容器实测验证 `/reopen_logs` 返回 200 且新日志落入新文件。）
2. **降级路径（仅当 `/reopen_logs` 返回非 200 时使用）**：
   - 将当前活动文件 `[0, size)` 读尽，把 `[O, size)` 直接解析入表，将 `[0, size)` 追加到归档文件后，执行 `os.Truncate(access.log, 0)` 并将读偏移置 `0`——**绝不把尾巴写回 `access.log`**。

### 3.2 内存模型：详情表与 Prometheus 粘性 Counter 解耦（核心修订）

为了同时满足**（1）Prometheus Counter 100% 单调不减、基数硬顶** 与 **（2）门户全量明细防单个失控 Pod 打满致盲**，每个维度表（`denied` / `allowed` / `upstream_errors`）内部维护**两层轻量结构**（共享一把 `sync.RWMutex`）：

#### A. 详情表（供 `/egress/*` 门户 API 查询）

| 表 | 条目上限（默认） | 单源 IP 新建 host 上限 | 每条目附带 | 估算最坏内存 |
| :--- | :--- | :--- | :--- | :--- |
| `denied`（被拒目标） | **10,000** | 2,000（总上限 1/5） | `count`、`firstSeen`、`lastSeen`、`methods`（≤8）、`sources`（Top 16 IP + 次数）、`upstreams`（Top 8） | ≤ 20 MB |
| `allowed`（放行抽样） | **2,000** | 400 | 同上 | ≤ 4 MB |
| `upstream_errors`（上游异常） | **2,000** | 400 | 同上 | ≤ 4 MB |

- **单源防致盲保护**：跟踪每个 `source_ip` 在该表已创建的不同 `host` 数量；若单 `source_ip` 超过配额（或总表已达上限），不再为其新建条目，次数累加到 `__others__` 桶并递增 `overflow_total`。防止单个失控脚本请求 1 万个随机子域名就把全表永久打满。
- 单行最大 64 KiB，超长或非法 JSON 记入 `access_log_lines_total{result="invalid"}` 后跳过。

#### B. Prometheus 粘性导出集合（供 `/metrics` 导出，100% 单调不减）

**严禁每次 `/metrics` 抓取时动态取 Top-200 并把其余实时求合进 `__others__`**（否则第 201 名超越第 200 名时 `__others__` 会倒退触发 Prometheus Counter Reset 假尖峰，且新晋 host 丢失晋升前计数）。

改为**粘性槽位算法（Sticky Export Set）**：
- 为每个高基数 Prometheus Counter 维护独立槽位 map 与单调溢出计数器：
  - `denied_total{host}`：槽位上限 `--top-hosts`（默认 **200**）
  - `denied_by_source_total{source_ip}`：槽位上限 **50**
  - `allowed_sampled_total{host}`：槽位上限 **100**
  - `upstream_errors_by_host_total{host}`：槽位上限 **100**
- **启动重放完成后播种（Seed）**：重放完所有历史归档后、启动 `:9903` HTTP 服务前，把详情表中计数最高的 `K` 个 key 一次性写入 `promSlots`（复制当前累计值），其余所有 key 的累计值之和写入 `promOthers`。
- **运行期实时增量规则**（每条日志事件触发）：
  ```go
  if _, ok := t.promSlots[key]; ok {
      t.promSlots[key]++
  } else if len(t.promSlots) < t.promCap {
      t.promSlots[key] = 1 // 一旦进入槽位，进程生命周期内永不淘汰
  } else {
      t.promOthers++       // 单调递增，永不回退
  }
  ```
- **导出时**：遍历 `promSlots` 输出对应 Counter，若 `promOthers > 0` 输出 `{label="__others__"} = promOthers`。
- **效果**：基数严格 `<= promCap + 1`、**任何序列（含 `__others__`）永不倒退、零 TSDB 抖动**；需要精准长尾/任意关键字查询走门户 `/api/egress/denied`。

### 3.3 启动重放与服务启动顺序（防重放假尖峰）

- `egress-sync` 启动顺序：
  1. 先启动 `:9902/ready` 探针服务与 ConfigMap informer 同步循环（**保证代理转发与 readiness 零延迟**）；
  2. 在后台 goroutine 中按文件名顺序扫描 `/var/log/envoy/access-*.log` + `access.log` 重放进详情表；
  3. 重放完成后调用 `SeedPromSlots()` 完成粘性槽位播种；
  4. **此时再启动 `:9903` HTTP 服务**（暴露 `/metrics`、`/egress/*`、`/healthz`）并进入实时 tail 循环。
- 这样 Prometheus 绝不会在重放 30% 时抓到半截数据、15 秒后又跳到 100% 而误报突发告警。

---

## 四、指标清单（精简严谨版）

统一前缀 `workspace_egress_`；抓取侧统一追加 `cluster`、`namespace`、`pod`、`instance`（= `pod`）标签；job 名 `workspace-egress`。exporter 使用独立 `prometheus.NewRegistry()`（参照 [`cmd/workspace-gateway/metrics.go`](../../cmd/workspace-gateway/metrics.go)）。

### A. 流量与结果（来自 Envoy `127.0.0.1:9901/stats?format=json` + `/stats/prometheus` 直方图）

| 指标 | 类型 / 标签 | Envoy 来源 | 含义与口径说明 |
| :--- | :--- | :--- | :--- |
| `workspace_egress_requests_total` | Counter `outcome="allowed\|denied\|local_error"` | `denied` = `http.egress.rq_direct_response`；`allowed` = `cluster.forward.upstream_rq_completed`；`local_error` = `max(0, http.egress.downstream_rq_completed - denied - allowed)` | **明确区分**：白名单直拒 / 已转上游 / 本地错误（400/404/408/溢出等，避免把报错混入 allowed）；须在 v1.40.2 本地容器验证 CONNECT 隧道结束时 `upstream_rq_completed` 行为 |
| `workspace_egress_responses_total` | Counter `status_class="2xx\|3xx\|4xx\|5xx"` | `http.egress.downstream_rq_2xx/3xx/4xx/5xx` | 下游看到的状态码类别（拒绝计入 `4xx`） |
| `workspace_egress_active_connections` | Gauge | `http.egress.downstream_cx_active` | 当前下游活跃连接 |
| `workspace_egress_active_upgraded_connections` | Gauge | `http.egress.downstream_cx_upgrades_active` | 当前 CONNECT 隧道数（HTTPS 长连接） |
| `workspace_egress_connections_total` | Counter | `http.egress.downstream_cx_total` | 累计下游连接 |
| `workspace_egress_bytes_received_total` / `_sent_total` | Counter | `http.egress.downstream_cx_rx_bytes_total` / `tx_bytes_total` | 下游字节流量 |
| `workspace_egress_request_duration_seconds` | Histogram | `/stats/prometheus` 中 `http.egress.downstream_rq_time`（ms → s，自定义桶 1ms~5min） | **连接/请求持续时长（含 CONNECT 长连接隧道全程，非单纯代理转发耗时！）** |
| `workspace_egress_downstream_resets_total` | Counter | `http.egress.downstream_rq_rx_reset` | 客户端中途 reset |

### B. 放行流量的上游健康与路由热更新（来自 Envoy `/stats`）

| 指标 | 类型 / 标签 | Envoy 来源 | 含义 |
| :--- | :--- | :--- | :--- |
| `workspace_egress_upstream_requests_total` | Counter `status_class="2xx\|3xx\|4xx\|5xx"` | `cluster.forward.upstream_rq_2xx/3xx/4xx/5xx` | 上游真实返回（不含代理直拒） |
| `workspace_egress_upstream_duration_seconds` | Histogram | `/stats/prometheus` 中 `cluster.forward.upstream_rq_time`（ms → s） | 上游交互/隧道持续时长 |
| `workspace_egress_upstream_connections_total` | Counter | `cluster.forward.upstream_cx_total` | 上游累计建连 |
| `workspace_egress_upstream_connection_failures_total` | Counter | `cluster.forward.upstream_cx_connect_fail` | 上游建连失败（含目标不可达 / `guard` 拦截内网） |
| `workspace_egress_upstream_connection_timeouts_total` | Counter | `cluster.forward.upstream_cx_connect_timeout` | 上游建连超时 |
| `workspace_egress_upstream_request_timeouts_total` | Counter | `cluster.forward.upstream_rq_timeout` | 上游请求超时 |
| `workspace_egress_upstream_overflow_total` | Counter | `cluster.forward.upstream_rq_pending_overflow` + `upstream_cx_overflow`（分别导出或合并） | 触发 `circuit_breakers`（16384 上限）溢出 |
| `workspace_egress_dns_queries_total` | Counter `result="success\|failure\|timeout"` | `dns_cache.egress_dns.dns_query_success/failure/timeout` | 白名单域名解析结果 |
| `workspace_egress_dns_cache_hosts` | Gauge | `dns_cache.egress_dns.num_hosts` | DNS 缓存条目（上限 1024） |
| `workspace_egress_dns_host_overflows_total` | Counter | `dns_cache.egress_dns.host_overflow` | DNS 缓存打满 |
| `workspace_egress_route_updates_total` | Counter `result="success\|failure\|rejected"` | `http.egress.rds.egress.update_success/update_failure/update_rejected` | 路由热更新结果；`rejected` 表示 Envoy 拒收 |
| `workspace_egress_route_last_update_timestamp_seconds` | Gauge | `http.egress.rds.egress.update_time`（ms → s） | 最近一次路由加载 Unix 时间戳 |

### C. 拒绝与异常明细（来自访问日志 → 粘性 Counter & tailer）

| 指标 | 类型 / 标签 | 含义 |
| :--- | :--- | :--- |
| **`workspace_egress_denied_total{host}`** ⭐ | Counter（粘性槽位 Top-200 + `__others__`） | 白名单拒绝累计次数（规范化 `host:port`，含域名、IP 与 `httpURLs` 的 403） |
| `workspace_egress_denied_by_source_total{source_ip}` | Counter（粘性槽位 Top-50 + `__others__`） | 撞白名单来源 IP 计数 |
| `workspace_egress_denied_by_method_total{method}` | Counter | `GET` / `POST` / `CONNECT` / `HEAD` / `PUT` / `DELETE` / `PATCH` / `OPTIONS` / `other` |
| `workspace_egress_denied_destinations` | Gauge | 详情表当前跟踪的不同被拒目标数 |
| `workspace_egress_denied_destinations_overflow_total` | Counter | 因满表或单源配额超限折叠进 `__others__` 的次数 |
| `workspace_egress_allowed_sampled_total{host}` | Counter（粘性槽位 Top-100 + `__others__`） | 放行抽样（默认 1%，估算总量需 `× (100 / sample_percent)`） |
| `workspace_egress_upstream_errors_total{reason}` | Counter | `5xx` / `uc` / `uf` / `urx` / `uh` / `uo` / `ut` / `other` |
| `workspace_egress_upstream_errors_by_host_total{host}` | Counter（粘性槽位 Top-100 + `__others__`） | 放行却失败的目标排名 |
| `workspace_egress_access_log_lines_total` | Counter `result="parsed\|invalid"` | 访问日志解析情况 |
| `workspace_egress_access_log_lag_bytes` | Gauge | 活动文件未读字节数 |
| `workspace_egress_access_log_disk_bytes` | Gauge | 活动文件 + 全部归档总字节数 |
| `workspace_egress_access_log_rotations_total` | Counter | 轮转次数 |
| `workspace_egress_access_log_errors_total` | Counter `kind="open\|read\|rotate\|prune"` | 文件/轮转错误（含降级只读） |

### D. 策略同步与进程自身

| 指标 | 类型 / 标签 | 含义 |
| :--- | :--- | :--- |
| `workspace_egress_sync_ready` | Gauge | **期望策略已加载**（1 = `state == "loaded"`，即 `loadedRevision == desiredRevision` 且无错误；注意与 `:9902/ready` 数据面探针区分） |
| `workspace_egress_sync_state{state="loaded\|syncing\|failed"}` | Gauge | 三选一为 1 |
| `workspace_egress_policy_info{mode,revision}` | Gauge（info，固定值 1） | 当前期望策略模式与版本哈希（切换时先删除旧标签组合再置 1，防止多条 info 序列共存！） |
| `workspace_egress_policy_rules{type="domain\|ip\|service\|http_url"}` | Gauge | 四类规则条数（**已对齐 `b118765` 的 `httpURLs`**） |
| `workspace_egress_policy_changes_total` | Counter | 观察到的期望版本变化次数 |
| `workspace_egress_envoy_admin_errors_total` | Counter | 拉取 Envoy `/stats` 或 `config_dump` 失败 |
| `workspace_egress_envoy_memory_allocated_bytes` / `_heap_bytes` / `_physical_bytes` | Gauge | `server.memory_allocated` / `memory_heap_size` / `memory_physical_size`（Envoy 现 limits 为 **1Gi**） |
| `workspace_egress_envoy_uptime_seconds` / `workspace_egress_envoy_live` | Gauge | `server.uptime` / `server.live`（数据面存活） |
| `go_*` / `process_*` | exporter 自身 | `collectors.NewGoCollector()` + `collectors.NewProcessCollector(...)` |

> **关键实现注意（防常见 Bug）**：
> - Envoy `/stats` 里的 Counter 是累计值，exporter 每次抓取时通过 `prometheus.Collector` 接口的 `Collect(ch chan<- prometheus.Metric)` 用 `prometheus.MustNewConstMetric(..., prometheus.CounterValue, val)` 与 `prometheus.MustNewConstHistogram(...)` **按需构造输出**，不要手动算差值调 `Counter.Add()`！这样代码最简且零漂移。
> - `workspace_egress_policy_info{mode,revision}` 同样适合在 `Collect()` 里直接按当前状态 `MustNewConstMetric` 输出，天然不会残留旧 `revision` 标签！

---

## 五、看板与门户"看全部"交互设计

### 5.1 Grafana 看板 `Workspace Egress - 出站白名单代理监控`

文件：`deploy/grafana/dashboards/workspace-egress.json`，`uid: workspace-egress`，风格与 [`deploy/grafana/dashboards/workspace-gateway.json`](../../deploy/grafana/dashboards/workspace-gateway.json) 保持一致（使用 `${DS_PROMETHEUS}`，变量 `$cluster`、`$pod`、`$portal_url`）。

| 行 | 面板内容 |
| :--- | :--- |
| 顶部说明（Text 面板） | 明确标注观测边界："仅统计经由 Envoy 代理的 HTTP/HTTPS 流量；绕过代理被 NetworkPolicy 丢弃的包不在此列" |
| 1. 总览与副本健康 | Stat：已加载最新策略副本数（`sync_ready==1`）、总 QPS、拒绝 QPS、拒绝率、活跃连接、CONNECT 隧道数、Envoy 物理内存；Table：各副本 `up`/状态/QPS/拒绝/活跃连接/物理内存/运行时长 |
| 2. 流量与结果 | QPS 按 `outcome`（`allowed`/`denied`/`local_error`）；状态码类别；**连接/请求持续时长 P50/P95/P99（标注含 CONNECT 隧道）**；上下行字节速率；活跃连接与隧道 |
| **3. 被拒绝目标排名** | Top-10 被拒目标曲线；Top-50 表格（时间窗 `increase` 次数 / 占比 / QPS，**行链接跳门户** `${portal_url}/?egress_denied_host=${__field.labels.host}`）；撞白名单来源 IP Top-20 表；被拒目标总数 stat；方法分布 |
| 4. 放行目标与上游健康 | 放行目标 Top-20（抽样 ×100，标注"估算"）；上游异常目标 Top-20；上游异常 `reason` 曲线；建连失败/超时/溢出；DNS 成功/失败/超时与缓存水位 |
| 5. 路由热更新与策略 | `route_updates_total` 按 `result`；最近加载时间；`sync_state`；四类规则条数（`domain`/`ip`/`service`/`http_url`）；`policy_changes_total` |
| 6. 日志与 exporter 自身 | `lag_bytes`、磁盘占用、轮转次数、解析失败、溢出计数、sync 进程 RSS/Goroutines |

Operator 看板（`deploy/grafana/dashboards/workspace-operator.json`）末尾新增一个折叠行，放 4 个核心 Stat + 跳转 `workspace-egress` 看板链接。

### 5.2 门户「全局出站控制」页 → 新增「被拒绝访问详情」卡

- 放在 `web/portal/src/components/egress-view.tsx` 中（同时在 `App.tsx` / `store.ts` 启动时检查 `URLSearchParams`：若存在 `egress_denied_host` 参数，自动切到 `tab = 'egress'` 并带入过滤关键字）。
- 默认展示 **Top 50**（按次数降序），每行：目标 `host`、累计次数、占比、最近发生时间、来源 Top-3（优先显示有效映射的 `namespace/workspace`，否则显示 IP）。
- 顶部提示条明确说明统计口径："统计范围：经由代理的 HTTP/HTTPS 流量，最近 7 天 / 自代理副本最近一次启动起，两个副本合计；仅当 Pod 启动早于最近触发时间时才标注当前 Workspace 名称，防止 IP 复用误归因。"
- 点击「查看全部」展开分页表格（每页 100），支持按目标子串过滤、按 `count` / `recent` 排序、在 **被拒绝 / 放行（抽样）/ 上游异常** 三个视图间切换。

### 5.3 接口契约与跨副本合并算法（核心修订）

#### ① `egress-sync` 本地接口（监听 `0.0.0.0:9903`，支持 gzip）

| 接口 | 说明 |
| :--- | :--- |
| `GET /metrics` | §4 全部指标 |
| `GET /healthz` | 返回 `200 ok` |
| `GET /egress/denied?limit=0&offset=0&sort=count\|recent&host=<子串>` | 返回单副本明细 JSON。**`limit=0` 表示不分页返回全部匹配条目**（供 `api-server` 跨副本准确聚合）；`limit > 0` 时做单副本切片 |
| `GET /egress/allowed`、`GET /egress/upstream-errors` | 同结构 |

单副本响应 JSON 结构（`internal/egress/destinations.go` 共享类型，前后端严格对齐）：
```json
{
  "pod": "workspace-egress-xxx",
  "since": "2026-12-08T00:00:00Z",
  "overflow": 0,
  "total": 42,
  "items": [
    {
      "host": "api.blocked.example.com:443",
      "count": 128,
      "firstSeen": "2026-12-08T01:02:03Z",
      "lastSeen": "2026-12-08T05:10:00Z",
      "methods": {"CONNECT": 128},
      "sources": [{"ip": "10.244.1.23", "count": 128}],
      "upstreams": []
    }
  ]
}
```

#### ② `api-server` 聚合接口（`cmd/api-server/egress_denied.go`）

注册 3 条路由（均加 `requireAuth`，复用 `buildAPIMux` 里已创建的同一个 `*egressFleetCache`）：
- `GET /api/egress/denied?limit=50&offset=0&sort=count|recent&host=<子串>`
- `GET /api/egress/allowed?...`
- `GET /api/egress/upstream-errors?...`

**跨副本聚合与分页的唯一正确步骤（严禁把 `offset`/`limit` 透传给副本！）**：
1. 列出 `agent-deploy-system` 中 `app.kubernetes.io/name=workspace-egress` 且 `DeletionTimestamp == nil && Status.PodIP != ""` 的 Pod；
2. 并发请求每个副本 `http://<podIP>:9903/egress/<kind>?limit=0&host=<urlEncodedHost>`（HTTP Client **必须显式设置 `Transport: &http.Transport{Proxy: nil}`**，单副本超时 `3s`，失败副本不中断整体响应，而是记录在返回 JSON 的 `replicas` 数组中标 `error`）；
3. **按 `host` 合并全部成功副本的 `items`**：
   - `count` 相加；`firstSeen` 取最早；`lastSeen` 取最晚；`methods` 按 key 相加；`sources` 按 `ip` 相加后取 Top 16；`upstreams` 按 `ip` 相加后取 Top 8；`overflow` 相加；
4. **先全局排序**（`sort=count` 按 `count` 降序、同次数按 `host` 升序；`sort=recent` 按 `lastSeen` 降序、同时间按 `count` 降序），计算 `total = len(merged)`；
5. **再做分页切片**（`offset`、`limit`，默认 `limit=50`，上限 `500`）；
6. **只对当前页的 `items` 做来源 IP → Workspace 映射**：
   - 从共享的 `fleet.load(ctx, k)`（**禁止新写全集群 uncached `List Pods`**！）构建 `ipToPod`；
   - 对当前页每个 `source`：仅当找到对应 Pod **且 `pod.Status.StartTime != nil && !item.LastSeen.Before(pod.Status.StartTime.Time)`** 时，填充 `workspace: pod.Namespace + "/" + wsName`（优先 `pod.Labels["workspace"]`，否则 `pod.Name`）；否则留空，避免 Pod IP 复用导致误归因！
7. 返回聚合 JSON：`{since, overflow, total, offset, limit, replicas: [{pod, ok, error}], items: [...]}`。

RBAC 核对：`api-server-sa` 已有 `Role/api-server-egress`（`agent-deploy-system` `pods get/list`）与 `ClusterRole/api-server-clusterrole`（全集群 `pods get/list`），**无需新增 RBAC**。

---

## 六、部署与资源变更清单

以下变更须同步到全部 2 份代理 YAML：**`deploy/egress-proxy.yaml`、`deploy/production-egress/egress-install.yaml`**（12-08 起两集群通用一份）（改动后运行 `go test ./internal/egress -run TestDeployManifestsDecodeIntoAPITypes` 自动校验全部 YAML 的 K8s Schema！）：

1. **`Deployment/workspace-egress`**：
   - `volumes` 新增 `access-log: { emptyDir: {} }`；
   - `initContainers[initialize-config]`、`containers[envoy]`、`containers[sync]` 均挂载 `access-log` 到 `/var/log/envoy`（均读写，Envoy 仅写日志，不改 `dynamic` 的 `readOnly: true`）；
   - `containers[sync]` 新增端口 `ports: [{ name: metrics, containerPort: 9903 }]`；
   - `containers[sync]` 资源上限由 `limits.memory: 192Mi` 上调为 **`limits.memory: 384Mi`**，并增加环境变量 `GOMEMLIMIT=300MiB`（防止 28Mi 聚合表 + 并发 `/egress/denied` 序列化触发 OOMKill）；
   - 镜像 tag 与当前分支保持一致（`api-server` 镜像按发布版本统一更新）。
2. **`Service/workspace-egress`**（**关键修补**）：
   - 必须补齐 `metadata.labels`：
     ```yaml
     metadata:
       name: workspace-egress
       namespace: agent-deploy-system
       labels:
         app.kubernetes.io/name: workspace-egress
     ```
     （否则 `ServiceMonitor` 的 `selector.matchLabels` 匹配不到任何 Service！）
   - `spec.ports` 新增：
     ```yaml
     - name: metrics
       port: 9903
       targetPort: metrics
     ```
3. **`egress-sync` 新增 CLI flags**（均有默认值，YAML 无需显式传参）：

| flag | 默认值 | 说明 |
| :--- | :--- | :--- |
| `--access-log` | `/var/log/envoy/access.log` | 活动访问日志路径（`--init` 时同时预建该文件并 `0666`） |
| `--metrics-address` | `0.0.0.0:9903` | 指标与 `/egress/*` 监听地址（传空字符串可禁用） |
| `--sample-percent` | `1` | 正常放行请求日志抽样百分比（1~100，仅 `--init` 写进 `bootstrap.json`） |
| `--rotate-bytes` | `33554432` | 单文件轮转阈值（32 MiB） |
| `--retention` | `168h` | 归档保留时长（7 天） |
| `--max-disk-bytes` | `1073741824` | 归档总量上限（1 GiB） |
| `--max-destinations` | `10000` | 被拒详情表上限（放行/异常表为其 1/5，单源新 host 配额为其 1/5） |
| `--top-hosts` | `200` | Prometheus `denied_total{host}` 粘性槽位上限 |

---

## 七、抓取、告警与 Recording Rules

### 7.1 抓取架构与配置（适配集群内 Prometheus Agent + `remote_write`）

> **生产实际链路（方案 D，主路径）**：
> ```text
> workspace-egress (:9903, ×2 副本)
>   ──► 集群内 workspace-metrics-agent（Prometheus v3.5.3 --agent，ns: agent-deploy-system）
>         • 按 Endpoints 分别抓每个 Pod，自动附带 global.external_labels.cluster（如 old / new）
>         • 无需新增 RBAC、无需开 NodePort/SLB 或防火墙放行
>         • 仅负责抓取与 remote_write，不执行告警与 Recording Rules
>   ──► remote_write ──► 集群外中心 Prometheus（存双集群数据 + 跑 alert/recording rules + 供 Grafana 查询）
> ```
>
> **对本方案的 4 点实际影响**：
> 1. **必须严控基数**：2 副本按粘性槽位最坏合计约 ~1,230 条序列（~82 samples/s），完全在现有 Agent 规格（512Mi RAM / 512Mi WAL）承载范围内；同步建议把 `prometheus-agent-deploy.yaml` 的 `remote_write.queue_config.capacity` 从 `5000` 略调至 `10000`，为外部 Prometheus 短暂抖动留足缓冲。
> 2. **不要在 exporter 内自造 `cluster` 标签，不要导出历史时间戳**：`cluster` 由 Agent 的 `external_labels` 自动注入；`/metrics` 仅导出当前累计值，避免 `remote_write` 报 out-of-order 丢样本。
> 3. **禁止重复抓取**：外部 Prometheus 严禁再对 `workspace-egress` 配静态抓取，统一只走 Agent 推送。
> 4. **文件落点区分**：
>    - **生产生效**：`deploy/prometheus/prometheus-agent-deploy.yaml`（在 `workspace-metrics-agent-config` 中追加下方 job，更新后需 `kubectl -n agent-deploy-system rollout restart deploy/workspace-metrics-agent`）；`alert-rules.yaml` 与 `recording-rules.yaml` 下发到**外部中心 Prometheus**。
>    - **仓库方案对齐维护**：同步补齐 `deploy/prometheus/prometheus-scrape.yaml`（原生抓取）与新建 `deploy/prometheus/servicemonitor-workspace-egress.yaml`（Prometheus Operator 备选，当前 Agent 模式不 apply）。

```yaml
      - job_name: workspace-egress
        scheme: http
        scrape_interval: 15s
        scrape_timeout: 5s
        kubernetes_sd_configs:
          - role: endpoints
            namespaces:
              names:
                - agent-deploy-system
        relabel_configs:
          - source_labels: [__meta_kubernetes_service_name]
            regex: workspace-egress
            action: keep
          - source_labels: [__meta_kubernetes_endpoint_port_name]
            regex: metrics
            action: keep
          - source_labels: [__meta_kubernetes_namespace]
            target_label: namespace
          - source_labels: [__meta_kubernetes_pod_name]
            target_label: pod
          - source_labels: [__meta_kubernetes_pod_name]
            target_label: instance
          - target_label: job
            replacement: workspace-egress
```

### 7.2 告警规则（追加到 `deploy/prometheus/alert-rules.yaml` 新 group `workspace-egress`，在外部中心 Prometheus 执行）

> **Agent 断链提示**：`WorkspaceEgressTargetDown`（`up == 0`）仅在 **Agent 存活但抓不到 `workspace-egress:9903`** 时触发；若 Agent 自身宕机或 `remote_write` 断链，外部 Prometheus 侧该集群全部指标会变为 `absent`（5m 后无数据），需通过集群侧 Agent Pod 探活或在外部 Prometheus 按已知集群配置 `absent(up{job="workspace-egress",cluster="<集群名>"})` 兜底。

| 告警名 | PromQL 表达式 | 持续时间 | 级别 | 含义 |
| :--- | :--- | :--- | :--- | :--- |
| `WorkspaceEgressTargetDown` | `up{job="workspace-egress"} == 0` | `2m` | critical | 抓不到代理指标 |
| `WorkspaceEgressReplicaNotReady` | `sum by (cluster) (workspace_egress_sync_ready) < 2` | `5m` | warning | 有副本未加载期望策略 |
| `WorkspaceEgressDenyRatioHigh` | `(sum by (cluster) (rate(workspace_egress_requests_total{outcome="denied"}[5m])) / clamp_min(sum by (cluster) (rate(workspace_egress_requests_total[5m])), 1e-9)) > 0.2 and sum by (cluster) (rate(workspace_egress_requests_total[5m])) > 0.5` | `10m` | warning | 高流量下拒绝率 > 20%（含 0.5 QPS 最低流量门槛防低流量误报） |
| `WorkspaceEgressDenySourceBurst` | `sum by (cluster, source_ip) (rate(workspace_egress_denied_by_source_total{source_ip!="__others__"}[10m])) > 1` | `10m` | warning | 单来源高频撞白名单（>1 req/s） |
| `WorkspaceEgressUpstreamFailures` | `sum by (cluster) (rate(workspace_egress_upstream_connection_failures_total[5m])) > 0.1` | `5m` | warning | 放行目标持续建连失败（>0.1/s） |
| `WorkspaceEgressDNSFailures` | `sum by (cluster) (rate(workspace_egress_dns_queries_total{result="failure"}[5m])) > 0.1` | `5m` | warning | 白名单域名解析失败 |
| `WorkspaceEgressRouteUpdateRejected` | `sum by (cluster) (increase(workspace_egress_route_updates_total{result="rejected"}[10m])) > 0` | `0m` | warning | Envoy 拒收新路由 |
| `WorkspaceEgressAccessLogLag` | `max by (cluster, pod) (workspace_egress_access_log_lag_bytes) > 33554432` | `5m` | warning | tailer 卡住或降级只读 |
| `WorkspaceEgressDeniedTableOverflow` | `sum by (cluster) (increase(workspace_egress_denied_destinations_overflow_total[1h])) > 0` | `0m` | info | 详情表满或单源触发防致盲上限 |
| `WorkspaceEgressEnvoyMemoryHigh` | `max by (cluster, pod) (workspace_egress_envoy_memory_physical_bytes) > 838860800` | `5m` | warning | Envoy 物理内存 > 800 MiB（limits 1 GiB） |

### 7.3 Recording Rules（追加到 `deploy/prometheus/recording-rules.yaml`）

```yaml
    - name: workspace-egress.summary
      interval: 1m
      rules:
        - record: workspace:egress:requests:rate5m
          expr: sum by (cluster, outcome) (rate(workspace_egress_requests_total[5m]))
        - record: workspace:egress:denied_by_host:rate5m
          expr: sum by (cluster, host) (rate(workspace_egress_denied_total[5m]))
        - record: workspace:egress:denied_ratio5m
          expr: |
            sum by (cluster) (rate(workspace_egress_requests_total{outcome="denied"}[5m]))
              / clamp_min(sum by (cluster) (rate(workspace_egress_requests_total[5m])), 1e-9)
        - record: workspace:egress:request_duration:p95_5m
          expr: histogram_quantile(0.95, sum by (le, cluster) (rate(workspace_egress_request_duration_seconds_bucket[5m])))
```

---

## 八、按文件实施顺序（严格按此顺序逐步完成）

| 步骤 | 文件 | 具体改动 | 验收标准 |
| :--- | :--- | :--- | :--- |
| 1 | `internal/egress/envoy.go` + `envoy_test.go` | 新增 `BootstrapWithOptions`（保留原 `Bootstrap(nodeID, dynamicPath)` 签名兼容调用方，默认启用 `/var/log/envoy/access.log` 与 `samplePercent=1`）：在 `hcm` 加 `access_log`（附录 A.2 结构，11 个安全字段，不含 `path`/`user_agent`）与顶层 `stats_config.histogram_bucket_settings`（`http.egress.downstream_rq_time` 与 `cluster.forward.upstream_rq_time` 桶 `[1,5,10,25,50,100,250,500,1000,2500,5000,10000,30000,60000,300000]`） | `go test ./internal/egress/...` 全绿；断言不含 `path`/`user_agent` |
| 2 | `internal/egress/accesslog.go` + `accesslog_test.go`（新） | 定义日志行结构体 `AccessLogEntry`、JSON 解析、分类（`denied` / `upstream_error` / `allowed_sampled`）、`NormalizeAuthority(raw, method)` 清洗规范化与非法字符拦截 | 单测覆盖 `direct_response` 判定、上游 403 不算白名单拒绝、默认端口补全、大写/末尾点/IPv6/超长与控制字符、非法行 |
| 3 | `internal/egress/destinations.go` + `destinations_test.go`（新） | 实现有界详情表 `DestinationStore`（10k/2k 上限 + 单源 IP 配额 + Top-16 来源/Top-8 上游）、**粘性 Prometheus Counter（`SeedPromSlots` + 运行期只增不减 + 单调 `__others__`）**、快照排序与 JSON 序列化、合并辅助函数 `MergeSnapshots` | 单测覆盖：溢出、单源防致盲、**100% 单调性（新 host 出现后 `__others__` 绝不下降）**、跨副本合并排序 |
| 4 | `internal/egress/stats.go` + `stats_test.go`（新） | 实现 Envoy `/stats?format=json` 解析 + `/stats/prometheus` 直方图解析（ms → s 桶与 `_sum` 转换） | 单测用附录 A.4 实测格式作 fixture，验证桶转换、sum 转换、缺失字段容错 |
| 5 | `cmd/egress-sync/tailer.go`、`exporter.go`、`main.go` + `tailer_test.go`、`exporter_test.go` | 实现：启动 `--init` 预建 `access.log`（`0666`）；按 §3.3 顺序异步重放 → `SeedPromSlots` → 启动 `:9903`（`/metrics`、`/egress/{denied,allowed,upstream-errors}`、`/healthz`）；实现 §3.1 轮转（主路径 `rename` + `POST /reopen_logs`，降级路径无写回截断）与过期清理；自定义 `prometheus.Collector` 暴露 §4 全部指标（含 `http_url` 规则数） | 单测覆盖：轮转（mock `/reopen_logs` 与降级截断）、重放与播种、只读降级、`/metrics` 与 `/egress/denied` 响应格式 |
| 6 | `cmd/api-server/egress_denied.go` + `egress_denied_test.go` + `main.go` | 注册 `/api/egress/{denied,allowed,upstream-errors}`（`requireAuth`，复用共享 `*egressFleetCache`）；并发拉取各代理副本 `limit=0`（`Proxy: nil`、3s 超时）→ 合并 → 排序 → 分页 → 仅对当前页按 `StartTime <= lastSeen` 做 Pod IP 映射 | 单测用 `httptest` 假双副本验证：跨副本排名合并（证明第 101+101 名进入 Top 100）、单副本超时降级标注、IP 复用（新 Pod `StartTime > lastSeen` 不误标） |
| 7 | `web/portal/src/App.tsx`、`store.ts`、`components/egress-view.tsx` | 新增「被拒绝访问详情」卡（Top 50 + 查看全部/分页/过滤/排序/三视图切换 + 口径提示条）；支持 `?egress_denied_host=` 深链接自动切 tab 并筛选；`npm run build` 更新 `cmd/api-server/portal.html` | `npm run build` 与 `go test ./cmd/api-server/...` 全绿 |
| 8 | `deploy/egress-proxy.yaml`、`deploy/production-egress/egress-install.yaml`（共 2 份） | 按 §6 补 `access-log` 卷与挂载、`sync` 端口 `9903`、`limits.memory: 384Mi` + `GOMEMLIMIT=300MiB`、`Service` 补 `metadata.labels` 与 `metrics: 9903` | `go test ./internal/egress -run TestDeployManifestsDecodeIntoAPITypes` 全绿 |
| 9 | `deploy/prometheus/*` + `deploy/grafana/dashboards/*` | 更新 `prometheus-agent-deploy.yaml`（追加 `workspace-egress` job，并将 `queue_config.capacity` 从 `5000` 调至 `10000`）、`prometheus-scrape.yaml`、`alert-rules.yaml`、`recording-rules.yaml`；新建 `servicemonitor-workspace-egress.yaml` 与 `workspace-egress.json`；更新 `workspace-operator.json` 折叠行 | YAML 与 JSON 语法校验通过；PromQL 指标名与 §4 逐一对齐 |
| 10 | 真实 Envoy v1.40.2 容器 E2E 验证 | 见 §9，用真实 `envoyproxy/envoy:v1.40.2`（UID 101）+ 交叉编译 `egress-sync`（UID 102）实测全链路 | 全部 6 项 E2E 实测通过 |

---

## 九、必做验证：真实 `envoyproxy/envoy:v1.40.2` 容器端到端清单

在本地用 Go 生成真实 `bootstrap.json` / `routes.json`，以同网络命名空间 + 共享卷运行 `envoyproxy/envoy:v1.40.2`（`--user 101:101`）与 linux/amd64 编译的 `egress-sync`（`--user 102:102`），逐项验证并记录实测输出：

1. **拒绝与放行流量打点**：发起未授权域名/未授权 `httpURLs` 路径（403）、授权 HTTP/HTTPS 放行（200）、上游不可达（503 `UC`）三类请求，确认 `/metrics` 中 `workspace_egress_requests_total{outcome="allowed|denied|local_error"}`、`workspace_egress_denied_total{host}`、`workspace_egress_upstream_errors_total` 计数与实际请求数精确一致（重点核验 HTTPS CONNECT 隧道关闭后 `cluster.forward.upstream_rq_completed` 确实 +1）。
2. **直方图单位转换**：确认 `workspace_egress_request_duration_seconds_bucket` 的 `le` 为秒（`0.001`..`300`）且 `_sum` 为秒而非毫秒。
3. **无敏感信息泄露**：检查 `/var/log/envoy/access.log` 原始行，确认不含 URL path / `?token=...` / `User-Agent` / `Authorization`。
4. **轮转零丢行验证**：用小阈值 `--rotate-bytes=1024` 持续发送请求触发多次轮转，确认 `POST /reopen_logs` 返回 200、生成 `access-YYYYMMDD-NNN.log`、新日志写入新 `access.log`、`rotations_total` 递增且 `denied_total` 总数与发送次数一致。
5. **重启重放与粘性 Counter**：重启 `egress-sync` 容器（保留共享卷），确认启动后 `/egress/denied` 恢复历史计数、`/metrics` 中既有 host 与 `__others__` 单调不减。
6. **跨副本合并分页**：用 `cmd/api-server` 单测或本地双实例验证合并排序后再分页。

---

## 十、不要做的事（给实施模型的明确禁令）

- **不要**在每次 `/metrics` 抓取时动态替换 Top-200 集合并把剩余条目实时求和写进 `__others__`（必须严格按 §3.2 B 粘性槽位实现，保证 Counter 永不倒退）。
- **不要**把轮转时读到的尾巴写回 `access.log`（必须按 §3.1 走 `rename + /reopen_logs`，降级时只解析并归档后直接 `Truncate(0)`）。
- **不要**在 `api-server` 把 `limit`/`offset` 透传给代理副本后再合并（必须先拉取 `limit=0` 合并排序后再分页）。
- **不要**在 `/api/egress/denied` 中新写全集群 uncached `k.List(PodList)`（必须复用现有 `egressFleetCache` 并做 `StartTime <= lastSeen` 校验）。
- **不要**忘记给 `Service/workspace-egress` 添加 `metadata.labels: { app.kubernetes.io/name: workspace-egress }`。
- **不要**把 URL `path` 或 `query` 放进 Prometheus 标签，或记录到 `access.log` 中。
- **不要**让 `workspace_egress_sync_ready` 破坏 `:9902/ready` 的数据面探针语义（ConfigMap 异常时 `:9902/ready` 仍看 Envoy 存活与已加载版本，不摘除健康流量；`workspace_egress_sync_ready` 才反映 `state == "loaded"`）。
- **不要**更改现有 `Bootstrap(nodeID, dynamicPath)` 签名导致旧测试或调用方编译失败（新增 `BootstrapWithOptions` 并让 `Bootstrap` 委托它）。
- **不要**在 `go.mod` 引入新第三方依赖（已有 `prometheus/client_golang` 与标准库完全够用）。
- **不要**在 `egress-sync` exporter 里硬编码 `cluster` 标签或输出带历史时间戳的样本（`cluster` 由 Prometheus Agent 的 `external_labels` 统一注入，历史时间戳会导致 `remote_write` 报 out-of-order 丢样本）。
- **不要**跳过真实 `envoyproxy/envoy:v1.40.2` 容器验证直接宣称完成。

---

## 附录 A：Envoy v1.40.2 实测记录

### A.1 环境

`docker run envoyproxy/envoy:v1.40.2 --user 101:101`，挂载 `bootstrap.json` / `routes.json`；admin 仅容器内 `127.0.0.1:9901`；日志卷由 UID 102 预 `touch` + `chmod 0666`。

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
    "log_format": {
      "json_format": {
        "start_time": "%START_TIME(%Y-%m-%dT%H:%M:%S.%f%z)%",
        "method": "%REQ(:METHOD)%",
        "authority": "%REQ(:AUTHORITY)%",
        "source_ip": "%DOWNSTREAM_REMOTE_ADDRESS_WITHOUT_PORT%",
        "protocol": "%PROTOCOL%",
        "response_code": "%RESPONSE_CODE%",
        "response_code_details": "%RESPONSE_CODE_DETAILS%",
        "response_flags": "%RESPONSE_FLAGS%",
        "upstream_host": "%UPSTREAM_HOST%",
        "duration_ms": "%DURATION%",
        "bytes_received": "%BYTES_RECEIVED%",
        "bytes_sent": "%BYTES_SENT%"
      },
      "omit_empty_values": true
    }
  }
}]
```

### A.3 踩坑（配置被拒的写法，实施时避开）

| 错误写法 | Envoy 报错 | 正确写法 |
| :--- | :--- | :--- |
| `filter` 放在 `typed_config` 里 | `FileAccessLog ... no such field: 'filter'` | 放在 `access_log[]` 条目层级 |
| `{"or": [...]}` | `AccessLogFilter ... no such field: 'or'` | `{"or_filter": {"filters": [...]}}` |
| `status_code_filter: {code, comparison_operator}` | `StatusCodeFilter ... no such field: 'code'` | `{"comparison": {"op": "EQ", "value": {"default_value": 403}}}` |
| `runtime_fraction` / `run_time_percent` | `no such field` | `{"runtime_filter": {"runtime_key": "...", "percent_sampled": {...}}}` |
| `buffer_flush_interval` | `FileAccessLog ... no such field` | 不存在；Envoy 默认 ≈1s flush |
| `%VIRTUAL_HOST_NAME%` | 启动失败 `Not supported field in StreamInfo` | 不用；用 `response_code_details == "direct_response"` 判拒绝 |
| `path: unix://...` | `unable to open file 'unix:///...'` | 只能用普通文件 |
| `RouteAction.stat_prefix` | `RouteAction ... no such field` | 1.40.2 无 per-route 统计 |

### A.4 `/stats` 实测要点

- `/stats?format=json` 返回 `{"stats":[{"name":..., "value":...}, ..., {"histograms": {...}}]}`（非纯数组）。
- `filter=<regex>` 对点分原名匹配（如 `filter=^(http\.egress\.downstream_rq_time|cluster\.forward\.upstream_rq_time)$`），对 `/stats/prometheus` 同样生效。
- `/stats/prometheus` 中 `envoy_http_downstream_rq_time_bucket{le=...}` 与 `_sum` **单位是毫秒**，除以 1000 转秒后才能用 `_seconds` 后缀。
- `stats_config.histogram_bucket_settings[{match:{prefix:"http.egress.downstream_rq_time"}, buckets:[1,5,10,25,50,100,250,500,1000,2500,5000,10000,30000,60000,300000]}]` 生效。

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

# 撞白名单最多的来源 IP Top 20（排除 __others__）
topk(20, sum by (source_ip) (increase(workspace_egress_denied_by_source_total{source_ip!="__others__"}[$__range])))

# 放行目标 Top 20（1% 抽样估算）
topk(20, sum by (host) (increase(workspace_egress_allowed_sampled_total[$__range]))) * 100

# 连接/请求持续时长 P95（含 CONNECT 长连接隧道）
histogram_quantile(0.95, sum by (le, cluster) (rate(workspace_egress_request_duration_seconds_bucket[5m])))

# 已加载期望策略副本数
sum by (cluster) (workspace_egress_sync_ready)
```
