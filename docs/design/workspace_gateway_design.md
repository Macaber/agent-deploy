# Ingress 改造方案（实施稿）：Go 轻量统一入口网关（workspace-gateway）

> **用途**：架构评审与实施指导，对应 [`scale_50k_plan.md`](scale_50k_plan.md) 的 **任务包 B（P0 · 可立即独立并行）：废除单 Workspace 独立 Ingress + 按需/去 Service 化（路由层重构）**。[`scale_50k_plan.md`](scale_50k_plan.md) 任务包 B 正文已同步为本稿结论。  
> **代码基线**：`main @ be50a5f`（已含任务包 A `fc599c2` 休眠短路与缓存裁剪、任务包 D `edaab1a` api-server/Portal 5 万级优化、`EGRESS_ENABLED=true`）。**实施分支**：`feat/workspace-gateway-xjw`。  
> **目标规模**：存量 `50,000+` Workspace，同时在线 `2,000~5,000`（预留扩展至 `10,000+`），早高峰瞬时并发创建 / 唤醒 `500~1,000` 次。  
> **核心原则**：**100% 保持现有业务功能、外层 Nginx 配置、`api-server` 探活与用户访问体验完全一致**；先用最小风险彻底消灭单 Workspace Ingress 与 `ingress-nginx` 过载，再平滑完成去 Service 化。

---

## 〇、评审结论与方案对比速览

### 0.1 为什么采用“纯 Go 统一网关 + 分步解耦改造”

在生产已出现 `ingress-nginx` 单副本内存飙至 **8.30 GiB**、CPU 持续消耗 **~1.66 核**、新用户创建 Ingress 触发 `validate.nginx.ingress.kubernetes.io` **10s 超时阻断**（以上三项均为生产实测数据）的背景下，路由层重构需要同时满足三个硬约束：**上线快、链路简单可控、切换零中断且可秒级回滚**。

| 对比维度 | 现状（每 WS 独立 Ingress + ClusterIP） | 备选：Envoy + `ext_proc` + Headless 方案 | **本方案：纯 Go `workspace-gateway`（两阶段）** |
| :--- | :--- | :--- | :--- |
| **数据面链路** | 外层 Nginx → ingress-nginx（5 万条规则）→ Service → Pod | 外层 Nginx → ingress-nginx → Envoy →（UDS IPC）`ext_proc` → `ORIGINAL_DST` → Pod | 外层 Nginx → ingress-nginx（**1 条泛域名规则**）→ **`workspace-gateway`** → PodIP（终态可直连 SLB） |
| **进程与运维复杂度** | 仅 nginx，但 5 万规模必 OOM / webhook 超时 | 双进程（Envoy + `gateway-sync`）+ Envoy 配置黑盒 + UDS IPC | **单 Go 二进制**，与现有 `api-server` / `operator` 同技术栈、同 Informer 无锁缓存模式 |
| **安全边界（SSRF）** | 无 SSRF 风险 | `ORIGINAL_DST` + `x-envoy-original-dst-host` 需防 Header 注入 SSRF | **天然免疫 SSRF**：目标 IP 仅来自内存路由表，叠加 `POD_CIDR` 校验，外部 Header 无法干预 |
| **连接限流与熔断坑** | 按客户端 IP 限 200 | `ORIGINAL_DST` 默认 1024 连接熔断；在 nginx 后按源 IP 限 200 会**误杀全员** | **按 `wsName` 原子计数限并发连接（默认 200）**，单实例超限不影响其他用户 |
| **长连接（WS / SSE）** | 每次 reload 堆积 24h `shutting down` worker 致 OOM | 需严控 `ext_proc` 仅拦请求头不拦 Body，否则拖死流式/大上传 | Go `httputil.ReverseProxy` 原生支持 WebSocket Upgrade，SSE `FlushInterval: -1` 零缓冲，**0 reload** |
| **现网功能兼容性** | 基线 | 需额外核对路径重写与 `bocomwork` Cookie 探活差异 | **外层 Nginx 零改动、`api-server` 探活零改动**，100% 沿用现有 `Host` 路由与 URI 透传 |
| **迁移与回滚风险** | — | 首期同时改造 Ingress 与存量 5 万 Service 删建为 Headless，变更面大 | **严格分阶段**：Phase 1 **只去 Ingress（不动存量 Service）**；Phase 2 按需直接去 Service（跳过 Headless 中间态） |
| **5 万存量 K8s 对象** | 5 万 Ingress + 5 万 Svc + 5 万 EndpointSlice | Phase 1：1 Ingress + 在线 Headless Svc/ES | Phase 1：**1 Ingress**；Phase 2：**1 Ingress + 0 Svc + 0 EndpointSlice** |
| **首期落地工期** | — | 16~21 人天 | **9~13 人天**（Phase 1 即可彻底根治当前生产故障） |

### 0.2 核心推荐决策

1. **采用纯 Go 无状态统一网关 `cmd/workspace-gateway`**，避免引入 Envoy `ext_proc` + `ORIGINAL_DST` 的双进程复杂度与安全/限流隐患。
2. **严格分两阶段实施**：
   - **Phase 1（P0 · 9~13 人天）**：只废除单 Workspace 独立 Ingress，`workspace-gateway` 默认读 `EndpointSlice`（完全复用 K8s 原生 Ready/Terminating 判定，**存量 Service 一动不动**），先彻底根治 `ingress-nginx` webhook 10s 超时与 8.3 GiB 内存膨胀。
   - **Phase 2（P1 · 3~4 人天）**：待 Phase 1 稳跑且确认无旁路直连 `<ws>-svc` 后，网关配置一键切为 `BACKEND_SOURCE=pod`（直连 PodIP），Operator 开启 `--disable-per-workspace-service` 并限速清理存量 Service，**直接跳过“5 万 ClusterIP 删建为 Headless”的高风险迁移**，释放全部 ClusterIP 池与 10 万 etcd 对象。（若确有外部系统强依赖 `<ws>-svc` DNS，则降级为仅活跃态建 Headless Service，网关保持 `endpointslice` 模式。）
3. **利用 Nginx `server_name` 精确匹配 > 泛域名匹配的天然优先级**，实现单用户级无损灰度与秒级回滚（见 §2.4 与 §5.2）。

---

## 一、现网真实流量链路与 100% 功能等价契约

> 本章全部基于仓库真实代码与现网文档核实，确保改造方案与现有系统行为**逐项对齐、零偏差**。

### 1.1 现网真实每一跳（代码与配置事实）

根据 [`docs/architecture/network_flow_external_to_pod.md`](../architecture/network_flow_external_to_pod.md#L17-L162)、[`cmd/api-server/main.go`](../../cmd/api-server/main.go#L496-L1249)、[`internal/controller/workspace_controller.go`](../../internal/controller/workspace_controller.go#L1711-L1890)：

```text
浏览器 / api-server 探活
  │  ① 业务请求：GET /bocomwork/ws/<user>/...  Cookie: oa=<user>[; X-Canary=...]
  │  ② 探活请求：GET /bocomwork/<healthPath>   Cookie: oa=<user>; WorkspaceUser=<user>[; X-Canary=...]
  ▼
外层 Nginx（生产网关，仓库外维护）
  │  1. 从 Cookie oa（兜底 Referer）提取 $ws_user_id
  │  2. 改写 Host = ws-$ws_user_id.bocomcode
  │  3. 注入 Header：OA: $ws_user_id、WorkspaceUser: $ws_user_id、Upgrade / Connection
  │  4. rewrite ^/bocomwork/(.*)$ /$1 break;   ← 仅剥掉 /bocomwork，保留 /ws/<user>/... 或 /<healthPath>
  │  5. 按 Cookie X-Canary 决定发往老集群或灰度集群 ingress 节点 :80
  ▼
ingress-nginx-controller（hostNetwork: true，监听节点 :80）
  │  按 Host = <wsName>.<WORKSPACE_DOMAIN> 命中该 Workspace 专属 <wsName>-ingress
  │  URI Path 原样透传（不做任何 rewrite），转发至 <wsName>-svc:80
  ▼
Service <wsName>-svc（ClusterIP:80 → targetPort "http"）→ Workspace Pod :<containerPort>
```

**关键发现（消除最容易踩的兼容坑）**：
- 到达集群入口（`ingress-nginx`）的请求，无论是 `bocomwork` 生产业务请求、还是 `api-server` 的 `probeWorkspaceViaIngress` 探活请求、还是直连泛域名的测试请求，**外层 Nginx 都已经把 `Host` 统一改写为 `<wsName>.<WORKSPACE_DOMAIN>`（如 `ws-4511276-guwpb.bocomcode`），且 URI 已经是后端 Pod 期望收到的最终 Path**。
- 因此，新网关只要**默认按 `Host` 头解析 `<wsName>` 并原样透传 URI**，就能实现：**外层 Nginx 一行配置不改、`api-server` 一行探活/URL 代码不改、Workspace 容器应用零感知**！

### 1.2 现有功能 100% 等价对照矩阵

| 类别 | 现网已有行为（代码依据） | `workspace-gateway` 等价实现 | 等价保证 |
| :--- | :--- | :--- | :--- |
| **域名 / Host 路由** | `getWorkspaceHost(ws.Name)` = `<wsName>.<WORKSPACE_DOMAIN>`（[`workspace_controller.go:2694`](../../internal/controller/workspace_controller.go#L2694-L2700)） | 静态泛域名 Ingress `*.<WORKSPACE_DOMAIN>` → 网关按 `Host` 前缀 `<wsName>` 查内存路由表 | 完全一致 |
| **URI Path 语义** | Ingress `path: /, pathType: Prefix`，不改写 URI | 网关默认**原样透传 URI Path 与 QueryString**（含 `/ws/<user>/...` 与 `/<healthPath>`） | 完全一致 |
| **Header / Cookie 透传** | 透传 `Host`、`Cookie`、`OA`、`WorkspaceUser`、`X-Canary`、`Upgrade`、`Connection`，追加 `X-Forwarded-*` | 原样保留原始 `Host` 与全部请求头/Cookie，追加 `X-Forwarded-For` / `X-Forwarded-Proto` / `X-Forwarded-Host` | 完全一致 |
| **协议与端口** | `ssl-redirect: "false"`，Pod 端口取 `getWorkspaceContainerPort(ws)`（`Spec.Runtime.Port`，空时 nginx 镜像 `80`、其余 `8080`，[`workspace_controller.go:1902`](../../internal/controller/workspace_controller.go#L1902-L1910)） | 网关直接提供 HTTP 入口不强制重定向；`endpointslice` 模式读端口 `http`，`pod` 模式复用完全相同的 `getWorkspaceContainerPort` 逻辑 | 完全一致 |
| **连接超时** | `proxy-connect-timeout: "10"`（[`workspace_controller.go:1827`](../../internal/controller/workspace_controller.go#L1827)） | 上游 `net.Dialer{Timeout: 10 * time.Second}`（可配） | 完全一致 |
| **请求体大小** | `proxy-body-size: "100m"`（[`workspace_controller.go:1828`](../../internal/controller/workspace_controller.go#L1828)） | `http.MaxBytesReader(w, r.Body, 100<<20)`（可配，超限返回 `413 Payload Too Large`） | 完全一致 |
| **长连接超时（24h）** | `proxy-read-timeout: "86400"`、`proxy-send-timeout: "86400"`（[`workspace_controller.go:1829-1830`](../../internal/controller/workspace_controller.go#L1829-L1830)） | 网关 HTTP Server `ReadHeaderTimeout: 15s`、`WriteTimeout: 0`（不掐断长连接）、`IdleTimeout: 86400s`；上游 `ResponseHeaderTimeout: 0`；前置静态 Ingress 同步配 `86400` | 完全一致 |
| **流式零缓冲（SSE）** | `proxy-buffering: "off"`（[`workspace_controller.go:1831`](../../internal/controller/workspace_controller.go#L1831)） | `httputil.ReverseProxy{FlushInterval: -1}` 立即刷出；响应保留 `X-Accel-Buffering: no`；前置静态 Ingress 同步配 `proxy-buffering: "off"` | 完全一致 |
| **HTTP/1.1 & WebSocket** | `proxy-http-version: "1.1"`（[`workspace_controller.go:1832`](../../internal/controller/workspace_controller.go#L1832)） | 上游 `http.Transport` 显式关闭 HTTP/2（`ForceAttemptHTTP2: false`、`TLSNextProto: map[string]func(...){}`），强制 HTTP/1.1，Go 原生透传 `101 Switching Protocols` 双向全双工流 | 完全一致 |
| **并发连接数限制** | `limit-connections: "200"`（[`workspace_controller.go:1833`](../../internal/controller/workspace_controller.go#L1833)） | 按 **`wsName` 维度**限制活跃并发连接数（默认 `200`，超限返回 `503`），修复原配置在反向代理后按源 IP 限流容易误杀全员的问题 | **优于现状** |
| **失败重试** | `proxy-next-upstream: "error timeout invalid_header http_502 http_503"`、`proxy-next-upstream-tries: "3"`（[`workspace_controller.go:1834-1835`](../../internal/controller/workspace_controller.go#L1834-L1835)） | 仅在**未向客户端写入任何响应字节**且请求为**幂等方法（GET/HEAD/OPTIONS/TRACE）**、无请求体、非 WebSocket 升级时，遇上游**建连失败 / 超时 / EOF** 最多重试 3 次（指数退避，每次重查最新路由表，后端已变更则不再重试）。上游应用自身返回的 `502/503` 属于应用响应，**原样透传不重试**（单 Pod 场景下对同一后端重试无意义，且避免把有意的 503 放大 3 倍） | 连接级故障行为一致；应用层响应更忠实 |
| **探活状态码契约** | `doSingleProbe`（[`cmd/api-server/main.go:1238-1248`](../../cmd/api-server/main.go#L1238-L1248)）：`200~399`、`401`、`403` 判定为“已连通目标应用”；`502`/`503`/`504`/`404` 判定为“路由未就绪继续轮询” | Workspace 不存在 / 休眠 / 启动中无 Ready 后端时，**统一返回 `503 Service Unavailable` + `Retry-After: 3`，绝不返回 `401/403`**；仅在命中 Ready 后端后且发生身份越权时才返回 `403` | **严格对齐，防止探活误判** |
| **Workspace Status 字段** | `ws.Status.Endpoint` = `<wsName>.<WORKSPACE_DOMAIN>`，用于 Portal 展示及 `canShortCircuitIdleWorkspace`（[`workspace_controller.go:531`](../../internal/controller/workspace_controller.go#L531)） | 开启 `--disable-per-workspace-ingress` 后仍计算并写回完全相同的 `ws.Status.Endpoint` | 完全一致 |
| **NetworkPolicy 入站** | 共享策略 `workspace-shared-network-policy` 与 `workspace-egress-v1` 均允许全量入站（`Ingress: [{}]` / 仅 `Egress`） | `workspace-gateway` Pod 直连 Workspace `PodIP:port` 不受拦截；若未来收紧入站策略，为带 `app=workspace-gateway` 标签的 Pod 放行即可 | 完全一致 |
| **金丝雀灰度** | 外层 Nginx 按 Cookie `X-Canary` 将流量导向灰度集群 | 集群内网关独立工作，完全兼容多集群金丝雀架构 | 完全一致 |

### 1.3 现状瓶颈与生产实测佐证

1. **`ingress-nginx` 已在生产触及物理天花板**：
   - 每个 Workspace 建 1 个独立 Ingress，`ingress-nginx` 将全集群所有 Ingress 编译为同一份全局 `nginx.conf`；
   - 每次新建/更新 Ingress，kube-apiserver 同步调用 `validate.nginx.ingress.kubernetes.io` 执行全量 `nginx -t` 校验；规模上升后耗时突破 `10s`，直接触发 `context deadline exceeded`，导致**所有新用户创建 Workspace 100% 失败**；
   - 每次 `nginx -s reload` 拉起新 worker，而 24h 长连接（`proxy-read-timeout: 86400`）使旧 worker 长期滞留 `shutting down`，生产单 Pod 实测内存已膨胀至 **`8.30 GiB`**、CPU 持续消耗 **`~1.66 核`**。
2. **ClusterIP 池与 etcd 对象规模（5 万存量目标）**：
   - 5 万常驻 ClusterIP Service 占满 `/16` Service CIDR（65,534）的 76%，叠加 5 万 Ingress + 5 万 EndpointSlice，仅路由层就滞留 **15 万**控制面对象；
   - Operator 每次活跃调谐还需对 Service、Ingress 各发一次 `uncachedReader().Get` 直连 APIServer。

---

## 二、总体架构与核心设计（`cmd/workspace-gateway`）

### 2.1 流量拓扑与演进路线

```mermaid
flowchart TD
    User["浏览器 / api-server 探活"] -->|"1. HTTP / WS / SSE<br/>/bocomwork/ws/&lt;user&gt;/... 或 /bocomwork/health"| OuterNginx["外层 Nginx（零改动）<br/>Host 改写为 ws-&lt;user&gt;.bocomcode<br/>剥掉 /bocomwork 前缀"]

    OuterNginx -->|"2. Host: ws-&lt;user&gt;.bocomcode<br/>URI 原样透传"| IC["ingress-nginx（仅 1 条静态泛域名 Ingress）<br/>*.bocomcode → workspace-gateway<br/>配置永不变 · 0 reload · 0 webhook 压力"]

    IC -->|"3. ClusterIP / Endpoints"| GW["workspace-gateway（4~6 副本跨节点）<br/>纯 Go 单二进制 · 无锁内存路由表<br/>Host 解析 + Owner 校验 + ws 级连接限流"]

    GW -->|"4. PodIP:port 直连（HTTP/1.1 · 0 缓冲 · 24h）"| Pod["Workspace Pod<br/>&lt;PodIP&gt;:&lt;containerPort&gt;"]

    K8sAPI[("K8s APIServer")] -.->|"Watch Workspace +<br/>EndpointSlice(P1) / Pod(P2)<br/>稳态 QPS ≈ 0"| GW

    OuterNginx -.->|"Phase 3（可选终态）<br/>直连 workspace-gateway，撤掉 ingress-nginx"| GW
```

### 2.2 `cmd/workspace-gateway` 模块结构

完全融入本仓库目录规范，直接复用 `go.mod` 中已有 `client-go` / `controller-runtime` / `prometheus` 依赖，不引入新外部组件或三方运行时：

```text
cmd/workspace-gateway/
├── main.go              # 启动入口、Flag/Env 解析、优雅停机、HTTP/Metrics/Probe Server
├── router.go            # 路由表快照（atomic.Pointer）、Host/Path 解析、多命名空间消歧
├── source.go            # controller-runtime cache 构建、双数据源事件注册（endpointslice / pod）
├── proxy.go             # ReverseProxy 封装、WS/SSE 零缓冲、安全重试、ws 级并发连接限流、安全校验
├── metrics.go           # Prometheus 指标暴露（:9090/metrics）
└── *_test.go            # 全量单测（路由、探活状态码、WS/SSE、限流、串号拦截、重试、故障切换）
```

### 2.3 路由解析与状态码契约

#### 路由表内存结构（无锁读，沿用 `cmd/api-server/workspace_cache.go` 模式）

```go
type RouteEntry struct {
    Namespace     string // 例如 "bocomwork"
    WorkspaceName string // 例如 "ws-4511276-guwpb"
    Owner         string // ws.Spec.Owner（用于防串号校验）
    OA            string // ws.Labels["oa"]（若存在，bocomwork 场景与 Cookie oa 对齐）
    TargetIP      string // Ready PodIP（已校验落在 POD_CIDR 内）
    TargetPort    int32  // 后端容器端口
    PodUID        string // Pod UID（Phase 2 防 IP 复用串号与主动摘除用）
    Ready         bool   // 是否存在可用后端
}

type RouteTable struct {
    // 主索引：按 Host 前缀（即 wsName，小写）查 RouteEntry
    // 当不同 namespace 出现同名 wsName 时，按 --default-namespace 优先并打点告警
    ByHost map[string]*RouteEntry
    // 精确索引：namespace/wsName -> RouteEntry（供可选直连路径或 X-Workspace-Namespace 使用）
    ByKey map[string]*RouteEntry
    // 辅助索引：同名 wsName 出现在多个非默认 namespace 时记录，Host 访问返回 404
    AmbiguousNames map[string]struct{}
}
```

- 每次 Informer 事件变更后采用 **50ms 防抖合批**（高并发突发唤醒时避免逐条全量克隆 map）或写锁构建新 `RouteTable` 后 `tablePtr.Store(newTable)` 原子替换。
- 请求热路径只做一次 `tablePtr.Load()` + O(1) map 查找，**完全无锁，且路由表切换对已建立的 WebSocket / SSE 长连接零影响**。

#### 请求路由与校验顺序（严格保证不破坏 `doSingleProbe`）

```text
收到 HTTP 请求
  ├─ 1. 提取路由键：
  │     默认（Host 模式）：剥离端口后匹配 "<wsName>.<WORKSPACE_DOMAIN>"（大小写不敏感）
  │     - 若 Host 不匹配域名后缀 → 返回 404 Not Found
  │     （可选扩展 --enable-direct-path-routing，默认 false：仅在不经外层 Nginx 时按前缀提取 user/namespace 并剥离前缀）
  ├─ 2. 查内存路由表：
  │     - 未找到该 Workspace（Workspace CR 不存在，含非 Workspace 命名的 Host）→ 返回 404 Not Found（X-Gateway-Reason: route-not-found）
  │       ※ 与现状一致：不存在的 Host 今天落到 ingress-nginx 默认后端也是 404；不带 Retry-After，避免调用方对已删除的 Workspace 无限重试
  │     - 找到但 !entry.Ready（休眠/启动中/无 Ready Pod）→ 返回 503 Service Unavailable（Retry-After: 3，原因 header X-Gateway-Reason: backend-not-ready）
  ├─ 3. 防串号身份校验（可通过 --enforce-owner-cookie=true/false 控制，默认先开启观测/日志模式，验证无误后切强制 403）：
  │     - 若请求携带 Cookie `WorkspaceUser` 或 `oa`（或外层 Nginx 注入的 `WorkspaceUser`/`OA` 头）：
  │       校验其值是否匹配 `entry.Owner` 或 `entry.OA`（以及 `ws-<val> == entry.WorkspaceName`）
  │       - 不匹配 → 记录告警指标并返回 403 Forbidden
  ├─ 4. 安全目标校验（SSRF 防线）：
  │     - 校验 `entry.TargetIP` 落在启动参数 `--allowed-pod-cidrs` 内（若配置），端口合法
  ├─ 5. Workspace 级并发连接限流：
  │     - 原子递增 `activeConns[wsKey]`；若超过 `--max-conns-per-workspace`（默认 200）→ 递减并返回 503 + `X-Gateway-Reason: ws-conn-limit`
  │     - 请求/长连接结束后 `defer` 原子递减
  └─ 6. 转发至 `http://<TargetIP>:<TargetPort>`：
        - 原样透传 URI、Query、原始 Host、Cookie、Headers、Upgrade/Connection
        - 失败按 §1.2 规则最多重试 3 次（仅幂等且未写回响应字节时）
```

> **为什么步骤 3 必须在步骤 2 之后？**  
> 因为 [`cmd/api-server/main.go:1242-1245`](../../cmd/api-server/main.go#L1242-L1245) 中 `doSingleProbe` 将 `401/403` 视为“已到达目标应用（就绪）”。只有确保**无后端/未就绪一律先返回 `503`**，探活轮询才会正确等待 Pod Ready，绝不会提前放行未就绪实例。

### 2.4 双后端数据源设计（Phase 1 与 Phase 2 同一套网关）

通过环境变量 / 参数 `--backend-source=endpointslice|pod` 切换，**无需重写网关**：

#### Mode 1：`endpointslice`（Phase 1 默认，风险最低）

- **Watch 对象**：
  1. `Workspace`（CRD）：提取 `Name`、`Namespace`、`Spec.Owner`、`Labels["oa"]`、`Spec.Runtime.Port`、`Spec.Runtime.Image`、`DeletionTimestamp`；Transform 剥离 `ManagedFields`、`Spec.Runtime.PostStartScript`、`Spec.Runtime.Env`（先提取 `OA` 即可）等大字段。
  2. `EndpointSlice`（`discovery.k8s.io/v1`）：LabelSelector 严格限定 **`app=workspace`**（过滤掉集群内所有其他系统 Service），Transform 仅保留 `ObjectMeta`（`Name`/`Namespace`/`Labels["kubernetes.io/service-name"]`/`Labels["workspace"]`）、`Endpoints`（`Addresses`、`Conditions`、`TargetRef.UID`）和 `Ports`。
- **收录条件**：完全复用 K8s `EndpointSlice` 控制器结果：
  - `Conditions.Ready != nil && *Conditions.Ready == true`
  - 且 `Conditions.Terminating == nil || !*Conditions.Terminating`
  - 端口取名为 `"http"` 的端口（兜底 `getWorkspaceContainerPort(ws)`）。
- **优势**：
  - 零逻辑自造轮子（Ready 探针、Terminating 摘除、滚动更新均由 K8s Endpoints 控制器保证）；
  - 流量直接连 `EndpointSlice` 里的 `PodIP:port`，**不经过 kube-proxy / Service VIP**；
  - **Phase 1 完全不需要修改或重建存量 5 万个 Service**。

#### Mode 2：`pod`（Phase 2 去 Service 化时一键切换）

- **Watch 对象**：
  1. `Workspace`（同 Mode 1）。
  2. `Pod`（`core/v1`）：LabelSelector 严格限定 **`app=workspace`**，Informer Transform 复用 [`cmd/main.go:352-364`](../../cmd/main.go#L352-L364) 思路，仅保留 `ObjectMeta`（`Name`/`Namespace`/`UID`/`Labels`/`CreationTimestamp`/`DeletionTimestamp`）和 `Status`（`Phase`、`PodIP`、`Conditions` 中的 `Ready`），剥离庞大的 `PodSpec` 与 `ContainerStatuses`。
- **收录与更新条件**：
  - 归属：`pod.Labels["workspace"] == ws.Name` 且 `pod.Namespace == ws.Namespace`；
  - 存活与就绪：`pod.DeletionTimestamp.IsZero()` && `pod.Status.Phase == corev1.PodRunning` && `pod.Status.PodIP != ""` && `PodReady == True`；
  - 滚动重建多 Pod 并存时：取 `CreationTimestamp` 最新（或匹配最新 `pod-template-hash`）的 Ready Pod；
  - **快速摘除与防 IP 复用串号**：
    1. Pod 刚进入 Terminating（`DeletionTimestamp != nil`）立即在 Update 事件摘除；
    2. 路由表记录 `PodUID`；若同一 `PodIP` 被另一个不同 `PodUID` 的新 Pod 占用，立即失效旧路由条目；
    3. 代理层遇 `ECONNREFUSED` / dial failure 时，带 `PodUID` 回调路由表做 CAS 失效标记（避免并发覆盖刚更新的新 Pod），客户端重试直接落入新 Pod 或返回 `503`；
    4. Cookie/Header 身份校验作为独立于 IP 的第二道防线。
     - 已知局限：第 2 条依赖新 Pod 带 `app=workspace` 标签才会进入 informer；若 IP 被分给非 Workspace Pod，只能依赖旧 Pod 的 Delete 事件（第 1 条已在 Terminating 时先行摘除），第 4 条是独立的第二道防线。

#### 内存与 APIServer 压力估算（50,000 存量 + 5,000 在线）

| 缓存对象 | 数量 | 裁剪后单条内存 | 估算常驻内存 |
| :--- | :---: | :---: | :---: |
| `Workspace`（裁剪后） | 50,000 | ~1 KB | ~50 MiB |
| `EndpointSlice`（Phase 1） | 50,000（4.5 万空 endpoints） | ~0.8 KB | ~40 MiB |
| `Pod`（Phase 2，仅在线） | 5,000 | ~1 KB | ~5 MiB |
| `RouteTable` 内存索引 | 50,000 | ~0.5 KB | ~25 MiB |
| 活跃长连接（单副本 1,000~2,500 条） | ~2,500 | ~32~64 KB/连接 | ~80~160 MiB |
| **单副本总 RSS（含 Go 堆余量）** | — | — | **约 300~500 MiB（估算值，待 KWOK 压测确认）**（远低于 `2Gi` Limit） |

- 稳态 APIServer 读 QPS：**`< 5`**（仅 Watch 长连接，无任何轮询或 uncached Get）；写 QPS：**`0`**（只读 RBAC：`get;list;watch`）。

### 2.5 单一静态泛域名 Ingress 与无损灰度原理

Phase 1 保留现网 `ingress-nginx` 作为集群入口，但全集群只需要新增 **1 条永不变更的静态泛域名 Ingress**：

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: workspace-unified-wildcard-ingress
  namespace: agent-deploy-system   # 或 bocomwork，与 workspace-gateway Service 同命名空间
  annotations:
    nginx.ingress.kubernetes.io/ssl-redirect: "false"
    nginx.ingress.kubernetes.io/proxy-connect-timeout: "10"
    nginx.ingress.kubernetes.io/proxy-body-size: "100m"
    nginx.ingress.kubernetes.io/proxy-read-timeout: "86400"
    nginx.ingress.kubernetes.io/proxy-send-timeout: "86400"
    nginx.ingress.kubernetes.io/proxy-buffering: "off"
    nginx.ingress.kubernetes.io/proxy-http-version: "1.1"
    # 只对"连不上网关"（error/timeout）重试；网关返回的 503 是有意的（休眠/未就绪），在这里重试会把 503 重复打 3 次
    nginx.ingress.kubernetes.io/proxy-next-upstream: "error timeout"
    nginx.ingress.kubernetes.io/proxy-next-upstream-tries: "3"
    # 注意：此处绝不设置 per-IP limit-connections: 200，连接限流已下沉到 workspace-gateway 按 wsName 维度执行
spec:
  ingressClassName: nginx
  rules:
  - host: "*.bocomcode"            # 与生产 WORKSPACE_DOMAIN 一致。注意 nginx 的 *.bocomcode 也匹配 launcher.workspace.bocomcode 这类多级子域，靠精确匹配优先保证 api-server 不受影响
    http:
      paths:
      - path: /
        pathType: Prefix
        backend:
          service:
            name: workspace-gateway
            port:
              number: 8080
```

**利用 Nginx `server_name` 优先级的天然零中断切流能力**：
- Nginx 规定**精确域名（`ws-user01.bocomcode`）的匹配优先级永远高于泛域名（`*.bocomcode`）**。
- 这意味着：
  1. 部署 `workspace-gateway` + 创建上述 `*.bocomcode` 泛域名 Ingress 的那一刻，**现有全部 50,000 个老 Workspace 因为还保留着各自的 `<ws>-ingress`，流量 100% 仍走老路径，影响面为 0**；
  2. 任意一个测试/灰度用户，只要去掉它的 `<ws>-ingress`（同时 Operator 跳过为它建 Ingress），它的流量**自动落入 `*.bocomcode` → `workspace-gateway`**；
  3. 灰度发现任何问题，恢复该用户的 `<ws>-ingress`，Nginx 立刻重新精确匹配老路径，**秒级无损回滚**；
  4. 全量切换时，限速清理存量 `<ws>-ingress` 的过程中，每删一个老 Ingress 就平滑切换一个 Workspace 到新网关，**无黑洞窗口、无需改动外层 Nginx**。

### 2.6 部署规格、优雅停机与可观测性

| 配置项 | 推荐值 | 说明 |
| :--- | :--- | :--- |
| 副本数与调度 | 首期固定 `replicas: 4` + `topologySpreadConstraints`（跨节点分散）+ `PodDisruptionBudget minAvailable: 2`；HPA 需按活跃连接数做自定义指标（CPU 对空闲长连接不敏感），Phase 1 稳定后再启用 `4~10` | 5,000 在线约 1~1.5 万长连接，每副本承载 2,500~4,000 条，留足 2~3 倍余量 |
| 资源与 GC | `requests: 500m / 512Mi`，`limits: 2C / 2Gi`，`GOMEMLIMIT=1600MiB` | 防止冷启动 List 抖动 OOM，与 `workspace-operator` 实践一致 |
| RBAC | 仅只读：`workspaces`（`get;list;watch`）+ `endpointslices` / `pods`（`get;list;watch`） | 最小权限原则，零写权限 |
| **网关 Pod 标签（硬约束）** | **禁止**携带 `app.kubernetes.io/managed-by=workspace-operator` 与 `workspace.bocom.io/egress-version` | 这两个标签会被 Workspace 的出站 NetworkPolicy 选中，出站到 `10.0.0.0/8` 被拒绝，网关将连不上任何 PodIP（UAT 已实测：带该标签的源 Pod 访问跨节点 PodIP 超时，不带的返回 404 即可达）；单测需断言部署清单不含这两个标签 |
| 探针 | `readinessProbe: /readyz`（等待所有 Informer `HasSynced()` 才返回 200）；`livenessProbe: /healthz` | 严防空路由副本提前接入流量 |
| 优雅停机 | `terminationGracePeriodSeconds: 65` + 进程内 `--drain-delay=5s`（SIGTERM 后先置 `/readyz`=503 并继续服务 5s，再关监听）+ `--shutdown-grace=50s`（`http.Server.Shutdown` + 显式等待 Hijack 的 WebSocket 连接，共用同一截止时间） | 先让 kube-proxy / ingress-nginx 摘除 Endpoint，再排空进行中请求，滚动升级新请求 0 报错。**不使用 preStop `sleep`**：镜像是 distroless，没有 shell 和 `sleep`，preStop 必然失败（单测已锁定禁止）。**已知行为**：已建立的 WebSocket/SSE 在优雅期到期时会被断开，依赖前端重连（见 R6），升级分批进行 |
| 文件描述符 | 确认节点/容器 `nofile >= 65536` | 支撑单副本 5,000+ 双向连接（下游+上游约 1 万 FD） |
| 监控指标（`:9090/metrics`） | `workspace_gateway_requests_total{code,reason}`、`workspace_gateway_active_connections`、`workspace_gateway_route_entries{ready}`、`workspace_gateway_route_lookup_seconds`、`workspace_gateway_upstream_dial_errors_total`、`workspace_gateway_conn_limit_rejected_total`、`workspace_gateway_owner_mismatch_total`、`workspace_gateway_cache_synced` | 直接接入现有 Prometheus + Grafana |

---

## 三、Operator 与迁移工具改动（极小侵入）

### 3.1 Phase 1：废除单 Workspace 独立 Ingress

涉及文件：[`cmd/main.go`](../../cmd/main.go)、[`internal/controller/workspace_controller.go`](../../internal/controller/workspace_controller.go)。

1. **新增启动参数 / 环境变量**：
   - `--disable-per-workspace-ingress`（env `DISABLE_PER_WORKSPACE_INGRESS`，默认 `false`，灰度验证后切 `true`）；
   - `--unified-gateway-namespaces`（env `UNIFIED_GATEWAY_NAMESPACES`，逗号分隔，可选；为空且开关为 `true` 时表示全集群生效；非空时仅对指定 namespace 跳过建 Ingress，方便先灰测试 namespace）；
   - 灰度时无需改清单，直接给 Operator Deployment 注入环境变量（滚动生效）：`kubectl -n agent-deploy-system set env deployment/agent-deploy-controller-manager DISABLE_PER_WORKSPACE_INGRESS=true UNIFIED_GATEWAY_NAMESPACES=bocomwork`；
   - 支持单实例灰度标注：Workspace 带有 annotation `ai.example.com/unified-gateway: "true"` 时同样跳过建 `<ws>-ingress`（支持在 `bocomwork` 内挑选 1~10 个白名单用户先灰度）。
   - **注解与全局开关相互独立**：注解为 `"true"` 时即使开关仍为 `false` 也跳过创建；全局开关开启后，注解不受 `--unified-gateway-namespaces` 范围限制。
2. **`reconcileIngress` 逻辑改动（约 10 行）**：
   - 若当前 Workspace 命中上述条件，直接返回 `getWorkspaceHost(ws.Name), nil`；
   - **不再执行 `uncachedReader().Get` / `Create` / `Update` Ingress**；
   - `ws.Status.Endpoint` 照常写入 `<wsName>.<WORKSPACE_DOMAIN>`，[`canShortCircuitIdleWorkspace`](../../internal/controller/workspace_controller.go#L518-L553) 与 `api-server` 逻辑零破坏。
   - **`workspacePredicate` 增加对该注解的比对**：注解增删必须触发 reconcile（否则去掉注解后 Operator 不会重建 Ingress，单用户回滚不成立）；只比较 `ai.example.com/unified-gateway` 这一个键，避免 `kubectl apply` 改写 `last-applied-configuration` 时全量 reconcile。
3. **存量 `<ws>-ingress` 限速清理工具**（已实现：[`cmd/workspace-gateway-cleanup`](../../cmd/workspace-gateway-cleanup/main.go)）：
   - 一次性 CLI / Job，按 **20~50 QPS 令牌桶**匀速删除带 `app=workspace` 标签的 `<ws>-ingress`；
   - **安全护栏**：
     - 显式排除静态泛域名 Ingress `workspace-unified-wildcard-ingress`（按名称 + 无 `workspace` 标签双重过滤）；
     - 优先清理 `Sleeping/Stopped` 态 Workspace 的 Ingress，再分批清理 `Running` 态；
     - 支持 `--dry-run`（只打印计划，**不等待波次间隔**）、`--namespace`、`--phases`、`--qps`、`--batch-limit`、`--batch-interval`。
   - **分波执行，控制 reload 冲击**：每删一批 Ingress，ingress-nginx 就 reload 一次，在线 Workspace 的长连接会被甩到老 worker。必须先在 ConfigMap 设置 `worker-shutdown-timeout: "120s"`（否则老 worker 要挂到 24h），然后：
     - 每波约 `2,000` 个，波间间隔 `5` 分钟，观测 `shutting down` worker 数归零、内存回落后再进行下一波；
     - 先休眠态、后在线态；在线态清理安排在低峰；
     - **禁止**用单条 `kubectl delete ingress -l app=workspace` 一次性全删。
   - **`--rebuild` 模式（回滚用）**：按同样的限速为指定范围的 Workspace 重建 `<ws>-ingress`（规格与 `reconcileIngress` 共用同一个 `BuildWorkspaceIngress`；对已存在的 Ingress 只合并期望注解，不覆盖 cert-manager 等无关注解）。**必须显式传 `--workspace-domain`（或设置 `WORKSPACE_DOMAIN`）**，否则拒绝执行，防止在未配置环境的机器上重建出 `*.localhost` 的 Ingress。原因见 §5.2：任务包 A 的休眠短路使 Operator 不会为休眠态 Workspace 重建 Ingress，全局回滚不能只靠翻开关。

### 3.2 Phase 2：直接去 Service 化（跳过 Headless 中间迁移）

> **前提**：Phase 1 全量稳定运行至少 1~2 周，且通过核查确认集群内外无任何旁路系统直连 `<ws>-svc`（或仅依赖 `<ws>-svc` 的内部排障脚本已改用网关诊断接口 / `PodIP`）。

1. **网关切换数据源**：将 `workspace-gateway` 参数改为 `--backend-source=pod`，滚动发布并观察 24~48 小时（此时存量 Service 仍在，随时可切回 `--backend-source=endpointslice`）。
2. **Operator 新增开关**：
   - `--disable-per-workspace-service`（env `DISABLE_PER_WORKSPACE_SERVICE`，默认 `false`）；
   - 命中后 `reconcileService` 直接返回 `"", nil`，不再对 Service 做 `uncachedReader().Get` / `Create` / `Update`；
   - 可选在 `WorkspaceStatus` 中新增 `PodIP string` 字段（由 `reconcile` 在更新 `PodName` 时同步写入，方便运维排障与配合任务包 C）。
3. **存量 `<ws>-svc` 限速清理**：
   - 强校验前提：**必须确认对应 `<ws>-ingress` 已全部清空**（先清 Ingress 再清 Service，顺序绝不能反）；
   - 按 20~50 QPS 先清理休眠态再清理在线态，全集群最终 **Service 减少 50,000、EndpointSlice 减少 50,000+、ClusterIP 占用归零**。
4. **若存在旁路强依赖 `<ws>-svc` DNS 的兜底路径**：
   - 不开启 `--disable-per-workspace-service`，改为仅对 `desiredReplicas > 0` 的活跃 Workspace 创建 `ClusterIP: None`（Headless）Service、休眠即删；网关继续保持 `--backend-source=endpointslice`。**网关代码无需任何修改。**

---

## 四、分阶段实施计划与工作量评估

| 阶段 | 核心内容 | 产出物 | 预估工期 | 上线效果与回滚 |
| :--- | :--- | :--- | :---: | :--- |
| **Phase 0（今天 · 应急止血）** | 生产先止血：① 处理 `ingress-nginx-admission` webhook 超时（验收：手动创建一个测试 Ingress 成功。`failurePolicy: Fail` 时连泛域名 Ingress 本身都会被拒绝，不通过不得进入 Phase 1）；② 排查 `ingress-nginx` `shutting down` 进程数并配置 `worker-shutdown-timeout` 释放 8.3 GiB 内存 | 线上恢复记录 | **0.5 天** | 今天新用户创建立刻恢复正常，为正式改造争取窗口 |
| **Phase 1A（原型与核心开发）** | 开发 `cmd/workspace-gateway`（支持 `endpointslice`/`pod` 双数据源、WS/SSE、安全校验、限流、指标、全量单测）+ Operator `--disable-per-workspace-ingress` 开关 | 代码 + 镜像 + 部署 YAML | **5~6 人天** | 本地与测试集群跑通全部功能等价用例 |
| **Phase 1B（压测与灰度上线）** | 5,000 在线长连接压测 + KWOK 5 万存量内存/QPS 压测；生产部署网关与 `*.bocomcode` 泛域名 Ingress；单用户 → 小批 → 休眠存量 → 全量限速清理 `<ws>-ingress` | 压测报告 + 清理工具 + 上线记录 | **4~7 人天** | **5 万 Ingress 归 1、0 reload、0 webhook 超时、彻底根治生产故障**；回滚仅需关开关重建 Ingress |
| **Phase 2（去 Service 化）** | 确认无 `<ws>-svc` 旁路依赖 → 网关切 `BACKEND_SOURCE=pod` → Operator 开启 `--disable-per-workspace-service` → 限速清理存量 Service | 迁移脚本 + 验收记录 | **3~4 人天** | 释放 5 万 ClusterIP 与 10 万 etcd 对象，免除 kube-proxy 规则压力 |
| **Phase 3（可选终态）** | 外层 Nginx `k8s-ingress-nodes` upstream 直接指向 `workspace-gateway`（NodePort / hostNetwork / SLB），撤掉中间 `ingress-nginx` 一跳 | 外层 Nginx 变更单 | **1~2 天** | 减少一跳代理延迟与运维组件 |

**合计**：Phase 1（彻底解决当前线上核心问题）**9~13 人天**；Phase 1 + Phase 2 全部完成 **12~17 人天**。

---

## 五、风险清单、灰度与秒级回滚预案

### 5.1 风险与应对清单

| # | 风险点 | 严重度 | 应对措施 |
| :--- | :--- | :---: | :--- |
| R1 | 网关对未就绪/不存在实例误返 `401`/`403`，导致 `api-server` `doSingleProbe` 误判 Workspace 已 Ready | 高 | 严格执行 §2.3 校验顺序：不存在返 `404`、未就绪返 `503 + Retry-After: 3`，均不得返回 `401`/`403`，写专门单测锁定该契约 |
| R2 | 多命名空间出现同名 `wsName` 导致 `Host` 冲突 | 中 | 路由表按 `--default-namespace=bocomwork` 优先，发现跨命名空间重名立即打点告警与 Error 日志 |
| R3 | Phase 2 切 `pod` 模式后，Pod 快速重建 IP 被另一 Workspace 复用导致串号 | 高 | ① `DeletionTimestamp != nil` 立刻摘除；② 路由表绑定 `PodUID`，同 IP 新 UID 自动失效旧条目；③ Cookie/Header 身份与 `Owner`/`OA` 强制校验（不匹配返 `403`） |
| R4 | 存量 5 万 `<ws>-ingress` 删除过快打爆 `ingress-nginx` / APIServer；每批删除触发 reload，老 worker 堆积 | 高 | 先设 `worker-shutdown-timeout`；清理工具令牌桶限速 `20~50 QPS`、分波（约 2,000/波、间隔 5 分钟）、先清休眠态、低峰执行，观测 `shutting down` worker 数与内存后再推进 |
| R5 | 单副本承载数千长连接触及容器内存或 `nofile` 上限 | 中 | 4~6 副本分散调度 + `GOMEMLIMIT=1600MiB` + 启动校验 `nofile >= 65536` + 压测验证 5,000 在线 RSS |
| R6 | `workspace-gateway` 滚动升级导致存量 24h 长连接断开 | 低 | 进程内 `--drain-delay=5s`（SIGTERM 后先摘就绪再继续服务 5s；distroless 镜像没有 `sleep`，不能用 preStop）+ `terminationGracePeriodSeconds: 65` 保证新请求 0 报错；24h 长连接在窗口结束断开后由前端 WebSocket/SSE 自动无感重连（尽量安排低峰期发版） |
| R7 | 存量外部系统直连 `<ws>-svc` 导致 Phase 2 断连 | 中 | Phase 1 保留全部 Service 不受影响；Phase 2 前由运维核查 CoreDNS/调用方，确有依赖则退回活跃态 Headless Service |
| R8 | 生产 `ingress-nginx` 已存在其他 `*.bocomcode` 泛域名 Ingress 引发 Host 冲突 | 中 | 上线前执行 `kubectl get ingress -A -o wide \| grep bocomcode` 预检确认 |
| R9 | 泛域名 Ingress 创建被 admission webhook 拒绝（`failurePolicy: Fail` + `nginx -t` 超时） | 高 | Phase 0 验收（手动创建测试 Ingress 成功）通过后再创建；必要时临时将 webhook `failurePolicy` 调为 `Ignore` 作为降级过渡 |
| R10 | 全局回滚时休眠态 Workspace 的 Ingress 不会被 Operator 重建（任务包 A 休眠短路跳过 `reconcileIngress`） | 中 | 回滚时用清理工具 `--rebuild` 限速重建在线态；休眠态留到唤醒时由 Operator 创建，或低峰 `--rebuild` |

### 5.2 生产灰度与秒级回滚步骤（Phase 1）

1. **零影响部署**：部署 `workspace-gateway`（4 副本，`BACKEND_SOURCE=endpointslice`）→ 确认 `/readyz` 全就绪、路由表条目数与集群 Running Workspace 数一致 → 创建静态泛域名 Ingress `workspace-unified-wildcard-ingress`。此时所有老用户仍命中各自的精确 `<ws>-ingress`，**零影响**。
   - 镜像：联网环境 `make docker-build-workspace-gateway GATEWAY_IMG=...`；离线交付沿用现网方式 `make workspace-gateway-image VERSION=<v>` 生成 `deploy/workspace-gateway.tar`，节点 `docker load` 后把清单里的 `image:` 改成同版本号；
   - 监控：把 [deploy/prometheus/prometheus-scrape.yaml](../../deploy/prometheus/prometheus-scrape.yaml) 的 `workspace-gateway` job（或 [servicemonitor-workspace-gateway.yaml](../../deploy/prometheus/servicemonitor-workspace-gateway.yaml)）接入 Prometheus，否则网关指标不会被采集（Service 已暴露 `metrics` 端口）；
   - **外层 Nginx 按 Cookie `X-Canary` 把流量分到老集群 / 灰度集群**（见 §1.1 第 5 步），网关、泛域名 Ingress 与 Operator 开关都是**按集群**生效的：先在灰度集群完整走完 §5.2，再在老集群重复；两套集群之间没有共享状态。
   - **Operator 新镜像（开关默认关，行为不变）用同一份 [`deploy/install.yaml`](../../deploy/install.yaml) 直接 apply 到两个集群，不再按集群预填**：`EGRESS_PROTECTED_CIDRS` 已改为 `valueFrom` 读 `agent-deploy-system/workspace-egress-boundary`（与 egress-guard 同源），老集群自动拿到老集群网段、新集群拿到新集群网段。
     - apply 前门禁（两集群各做一次，值必须非空且一致，**以线上现值为准**）：
       ```bash
       kubectl -n agent-deploy-system get cm workspace-egress-boundary -o jsonpath='{.data.EGRESS_PROTECTED_CIDRS}'; echo
       kubectl -n agent-deploy-system get deploy agent-deploy-controller-manager -o yaml | grep -A1 'name: EGRESS_PROTECTED_CIDRS'
       ```
     - **万一 ConfigMap 不存在**（egress-guard 同样依赖它，缺失本身就是故障）：用该集群 `deploy/production-egress/egress-boundary.<old|new>.yaml` 里的值补建（或直接 `kubectl apply -f` 该文件），**不要**改回 sed install.yaml。`create` 在已存在时会报错，天然防止覆盖线上值：
       ```bash
       # 老集群（wdceuvd11）
       kubectl -n agent-deploy-system create configmap workspace-egress-boundary \
         --from-literal=EGRESS_DNS_SERVERS=10.243.0.10 \
         --from-literal=EGRESS_PROTECTED_CIDRS=10.244.0.0/16,10.243.0.0/16,182.232.103.17/32,182.232.103.30/32,182.232.103.32/32,182.232.103.36/32,182.232.103.38/32,182.232.103.40/32,182.251.239.233/32
       # 新集群（tjyqcellm05）
       kubectl -n agent-deploy-system create configmap workspace-egress-boundary \
         --from-literal=EGRESS_DNS_SERVERS=10.243.0.10 \
         --from-literal=EGRESS_PROTECTED_CIDRS=10.244.0.0/16,10.243.0.0/16,182.232.101.15/32,182.232.101.27/32,182.232.101.31/32,182.232.101.35/32,182.232.101.43/32,182.232.101.51/32,182.232.100.231/32,182.232.100.241/32
       ```
       若线上 Operator 的 env 里已有值（说明只是 ConfigMap 缺失），优先用**线上那个值**建 ConfigMap，而不是上面的历史清单。
     - 临时兜底（不推荐，仅应急）：apply 后 `kubectl -n agent-deploy-system set env deployment/agent-deploy-controller-manager EGRESS_PROTECTED_CIDRS=<线上值>`；注意下一次 `kubectl apply -f install.yaml` 会把它冲回 `valueFrom`。
     - apply 后验证：`kubectl -n agent-deploy-system get deploy agent-deploy-controller-manager -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="EGRESS_PROTECTED_CIDRS")]}'` 应显示 `valueFrom`，且 Operator 日志无 `protected network inventory is required`。
     - 投产 `kubectl diff` 预期：镜像 tag 一行 + `EGRESS_PROTECTED_CIDRS` 块 `- value:` → `+ valueFrom:` 五行，其余零差异（生产 install-old.yaml 与仓库模板已核验仅差这两处）。回滚直接 apply 回原 install-old/new.yaml。
2. **单用户 / 白名单验证（`bocomwork` 内）**：
   - 挑 2~3 个测试账号 Workspace，加 annotation `ai.example.com/unified-gateway: "true"`，手动删掉它们的 `<ws>-ingress`；
   - 验证：新建/唤醒、WebIDE 页面加载、Terminal WebSocket 双向交互、SSE 流式输出、大文件上传（>10MB）、`api-server` 探活、休眠后访问返回 `503`、再次唤醒秒级恢复。
3. **新用户全量切入**：Operator 开启 `--disable-per-workspace-ingress=true`（从这一刻起，**所有新用户彻底绕开 `ingress-nginx` webhook 与 reload**）。
4. **存量分波迁移**：先为 ingress-nginx 配置 `worker-shutdown-timeout`，再用限速清理工具按 `30 QPS` 分波清理（每波约 `2,000` 个、间隔 `5` 分钟）：先清休眠态 `<ws>-ingress`，每波后观测老 worker 归零、内存回落，再在低峰清理活跃态。
5. **秒级回滚预案**：
   - 若单用户灰度异常：去掉 annotation，`workspacePredicate` 只对该注解的变化放行 reconcile，Operator 在下一次入队时自动重建 `<ws>-ingress`（无需改 Spec、无需重启），Nginx 立刻切回精确匹配；
   - 若全量阶段异常：将 Operator `--disable-per-workspace-ingress` 改回 `false`，**同时**用清理工具 `--rebuild` 限速重建**在线** Workspace 的 `<ws>-ingress`。注意：任务包 A 的休眠短路（`canShortCircuitIdleWorkspace`）使 Operator 不再处理休眠态 Workspace，仅翻开关不会为它们重建 Ingress；休眠态留到下次唤醒时由 Operator 创建（首次唤醒会多一次 Ingress 创建、webhook 校验和 reload，比现在慢），或在低峰对休眠态也执行 `--rebuild`。

---

## 六、验收标准与评审前待确认事项

### 6.1 验收标准（对齐 `scale_50k_plan.md` 任务包 B）

1. **零 reload 验证**：创建 / 唤醒 / 休眠 / 删除 `1,000` 个 Workspace 期间，`ingress-nginx` reload 次数 = **`0`**，admission webhook 调用次数 = **`0`**。
2. **长连接稳定性**：早高峰模拟 500 并发新建 / 唤醒期间，已有 WebSocket / SSE 长连接断连数 = **`0`**。
3. **100% 功能等价回归**：路径访问（经外层 Nginx）、`api-server` `probeWorkspaceViaIngress` 探活、WebSocket Terminal、SSE 流式输出、100MB 上传、休眠 `503` 与唤醒恢复、`ws` 级 200 并发限流、越权 Cookie 拦截全部通过集成测试。
4. **路由收敛延迟**：Pod Ready 到 `workspace-gateway` 可成功转发的延迟 **P99 < 1.5s**（Phase 1 `endpointslice`）/ **P99 < 1s**（Phase 2 `pod`）。
5. **性能与资源基线**：KWOK 50,000 存量 + 5,000 在线长连接压测 30 分钟：
   - `workspace-gateway` 单副本常驻 RSS `< 1.0 GiB`，无重启、无 CPU Throttling；
   - `workspace-gateway` 对 APIServer 稳态读 QPS `< 5`、写 QPS = **`0`**；
   - 路由解析延迟 P99 `< 1ms`。
6. **对象瘦身目标**：
   - Phase 1 完成：集群 Workspace 相关 `Ingress` 总数从 `50,000` 降至 **`1`**；
   - Phase 2 完成：集群 Workspace 相关 `Service` / `EndpointSlice` 与 ClusterIP 占用降至 **`0`**（或按需 Headless 下 ClusterIP = `0`）。
7. **回滚演练**：对 10 个在线 Workspace 执行清理工具 `--rebuild`，Ingress 重建成功且流量回到 nginx 精确匹配路径。

### 6.2 评审前需现场核实的 4 项生产信息

| # | 确认项 | 核查命令 / 方式 | 对方案的影响 |
| :--- | :--- | :--- | :--- |
| 1 | 生产外层 Nginx 的真实 `location /bocomwork/` 配置是否与 [`network_flow_external_to_pod.md`](../architecture/network_flow_external_to_pod.md#L99-L120) 完全一致 | 核对生产外层 Nginx 配置 | 确认到达集群入口的请求 100% 带 `Host: ws-<user>.bocomcode`，保证外层 Nginx 零改动 |
| 2 | 集群内是否已存在其他 `*.bocomcode` 泛域名 Ingress 或未写 host 的 catch-all Ingress | 见 §6.3 第 2 条命令 | 避免与 `workspace-unified-wildcard-ingress` 冲突。✅ **UAT 已核实（2026-11-30）**：无泛域名、无 catch-all；**生产待核实** |
| 3 | 生产集群 `POD_CIDR` 网段与 `ingress-nginx` 实际 resources / webhook 配置 | 见 §6.3 第 3 条命令 | 配置网关 `--allowed-pod-cidrs` SSRF 白名单；Phase 0 扩容需按线上真实值。🟡 UAT：1 副本、limits `2C/2Gi`（与 8.30 GiB 对不上，生产清单大概率不同）；**生产待核实** |
| 4 | 是否有集群外/旁路系统直连 `<ws>-svc`（Phase 2 前置） | 运维与业务方确认 + 观测 CoreDNS 日志 | 决定 Phase 2 直接彻底去 Service，还是退回活跃态 Headless Service |
| 5 | 网关节点跨节点直连 Workspace PodIP 是否可达（Calico 封装 / NetworkPolicy） | 见 §6.3 第 1 条命令 | 整个方案的前提。✅ **UAT 已核实（2026-11-30）**：跨节点 PodIP:3001 返回 HTTP 404，TCP/HTTP 均通；注意源 Pod 不能带 Workspace 标签（否则被出站策略拦截 `10.0.0.0/8`） |
| 6 | 网关所在 namespace 是否有 NetworkPolicy | 见 §6.3 第 4 条命令 | ✅ **UAT 已核实（2026-11-30）**：`agent-deploy-system` 无 NetworkPolicy |

---

### 6.3 实施前核实命令与记录

```bash
# 1) 跨节点 PodIP 可达。必须用不带 Workspace 标签的 Pod 作源：
#    Workspace Pod 作源会被其出站策略拦截（排除 10.0.0.0/8），超时属预期，不是路由问题
kubectl create namespace nettest --dry-run=client -o yaml | kubectl apply -f -
IMG=$(kubectl -n bocomwork get pod <目标Pod> -o jsonpath='{.spec.containers[0].image}')
kubectl -n nettest run podip-test --image="$IMG" --restart=Never \
  --overrides='{"spec":{"nodeName":"<另一个节点>"}}' --command -- sleep 3600
kubectl -n nettest wait --for=condition=Ready pod/podip-test --timeout=120s
kubectl -n nettest exec podip-test -- curl -s -o /dev/null -w "http=%{http_code}\n" --max-time 5 http://<PodIP>:<port>/
kubectl delete namespace nettest

# 2) 泛域名 / catch-all Ingress 冲突（hosts=[] 即 catch-all）
kubectl get ingress -A -o jsonpath='{range .items[*]}{.metadata.namespace}{"/"}{.metadata.name}{"  class="}{.spec.ingressClassName}{"  hosts=["}{.spec.rules[*].host}{"]"}{"\n"}{end}'

# 3) ingress-nginx 实际配置（在生产执行）
kubectl -n ingress-nginx get deploy ingress-nginx-controller -o jsonpath='{.spec.replicas}{" replicas\n"}{.spec.template.spec.containers[0].resources}{"\n"}'
kubectl -n ingress-nginx get cm ingress-nginx-controller -o jsonpath='{.data}'; echo
kubectl get validatingwebhookconfiguration ingress-nginx-admission -o jsonpath='{.webhooks[0].failurePolicy}{"  timeout="}{.webhooks[0].timeoutSeconds}{"\n"}'

# 4) 网关所在 namespace 没有 NetworkPolicy
kubectl -n agent-deploy-system get networkpolicy
```

| # | 核实项 | 结果 |
| :--- | :--- | :--- |
| 1 | 跨节点 PodIP 可达 | ✅ UAT（2026-11-30）：源 bocomworkuat4 → 目标 bocomworkuat3 `10.244.240.141:3001`，返回 HTTP 404，TCP/HTTP 均通 |
| 2 | 泛域名 / catch-all Ingress | ✅ UAT（2026-11-30）：无 `*.bocomcode`、无 catch-all；仅 `ws-*.bocomcode` 精确域名与 `launcher.workspace.bocomcode`。生产待核实 |
| 3 | ingress-nginx 实际配置 | 🟡 UAT：v1.9.4、1 副本、requests `500m/521Mi`、limits `2C/2Gi`、`--ingress-class=nginx`、无 `--watch-namespace`、webhook 开启。与仓库清单（2 副本、512Mi）有出入；生产待核实 |
| 4 | 网关 namespace 无 NetworkPolicy | ✅ UAT（2026-11-30）：`agent-deploy-system` 无 NetworkPolicy |

---

## 七、修订记录（`feat/workspace-gateway-xjw`）

| 日期 | 修订 | 原因 |
| :--- | :--- | :--- |
| 2026-11-30 | 基线更新为 `main @ be50a5f`（含任务包 A、D） | 原基线 `5978222` 之后 main 又合入 api-server 大改（`edaab1a`），行号引用已随之对齐 |
| 2026-11-30 | 路由表未命中改为 `404`（原 `503 + Retry-After`） | 与现状一致（不存在的 Host 今天也是 404），避免对已删除 Workspace 无限重试；`doSingleProbe` 对 404 同样视为未就绪，R1 契约不受影响 |
| 2026-11-30 | 泛域名 Ingress 的 `proxy-next-upstream` 去掉 `http_502 http_503` | 网关对休眠实例返回的 503 是有意为之，不应被 nginx 重复重试 3 次 |
| 2026-11-30 | 新增网关 Pod 标签硬约束 | 带 `managed-by=workspace-operator` 的 Pod 会被出站策略拦截，连不上任何 PodIP（UAT 实测） |
| 2026-11-30 | Phase 0 增加验收条件；新增 R9 | `failurePolicy: Fail` 时泛域名 Ingress 本身会被 webhook 拒绝 |
| 2026-11-30 | 存量清理改为分波 + `worker-shutdown-timeout`；新增 R10、§3.1 `--rebuild`、修订 §5.2 回滚 | 每批删除都会触发 reload；任务包 A 休眠短路使全局回滚不会自动重建休眠态 Ingress |
| 2026-11-30 | 工期调整为 Phase 1 `9~13` 人天；内存估算标注为待压测确认 | 原估计偏乐观 |
| 2026-11-30 | 新增 §6.3 核实命令与记录；PDB、HPA 指标说明 | 实施前核实已在 UAT 完成 |
| 2026-11-30 | Phase 1 代码落地：`cmd/workspace-gateway`、Operator 开关、`cmd/workspace-gateway-cleanup`、`worker-shutdown-timeout`；模块结构同步实现 | 文档与代码保持一致，清理/回滚工具共用 `BuildWorkspaceIngress` |
| 2026-11-30 | 代码复审修订：① 就绪前先发布首张路由表；② 排空改为进程内 `--drain-delay`，删除 distroless 上必然失败的 `preStop sleep`；③ `workspacePredicate` 放行统一网关注解变化；④ 清理工具 dry-run 不等待、`--rebuild` 合并注解且强制 `--workspace-domain`；⑤ 停机共用一个截止时间；⑥ 修正失败重试的描述 | ① `/readyz` 就绪但路由表为空时会短时返回 404；② 镜像无 `sleep`；③ 单用户回滚无法自动重建；④ dry-run 50k 对象会空等 2 小时、重建会抹掉无关注解、CLI 环境无域名会重建出 `*.localhost`；⑤ 5s+50s+50s 超过 65s 的 Pod 宽限期 |
| 2026-12-01 | 对照项目事实复核：① Service 增加 `metrics` 端口并补 Prometheus 接入配置；② Makefile 增加 `workspace-gateway-image` 离线镜像目标；③ §5.2 补充离线镜像、监控接入与"老集群 / 灰度集群各部署一套"的说明；④ `X-Forwarded-For` 链与 `X-Forwarded-Proto` 按 Go 文档在 `Rewrite` 中显式拷回；⑤ `scale_50k_plan.md` 任务包 B 状态同步 | ① 项目用 `role: endpoints` 按端口名发现，9090 未暴露则指标永不采集；② 现网靠 `deploy/*.tar` 离线交付；③ 外层 Nginx 按 `X-Canary` 分流两套集群；④ 原 `SetXForwarded()` 只拼接 `Out` 中已有的链，入站链被 ReverseProxy 剥掉导致应用看不到真实客户端 IP |

---

## 附：相关代码与文档索引

- 总体 5 万规模规划（任务包 B）：[`docs/design/scale_50k_plan.md`](scale_50k_plan.md#L78-L108)
- 现网外部到 Pod 完整流量路径：[`docs/architecture/network_flow_external_to_pod.md`](../architecture/network_flow_external_to_pod.md)
- Operator Ingress / Service 逻辑：[`internal/controller/workspace_controller.go`](../../internal/controller/workspace_controller.go#L1711-L1890)
- Operator 休眠稳态短路逻辑：[`internal/controller/workspace_controller.go`](../../internal/controller/workspace_controller.go#L518-L553)
- API-Server 探活与 URL 生成：[`cmd/api-server/main.go`](../../cmd/api-server/main.go#L1136-L1249)、[`cmd/api-server/main.go`](../../cmd/api-server/main.go#L1389-L1407)
- API-Server 无锁缓存范式参考：[`cmd/api-server/workspace_cache.go`](../../cmd/api-server/workspace_cache.go)
- 现网 `ingress-nginx` 部署参考：[`deploy/ingress-deploy.yaml`](../../deploy/ingress-deploy.yaml)
