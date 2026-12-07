# 网络外部访问到 Agent Pod 的完整流量路径

> 本文描述**外部用户（浏览器 / WebIDE / 三方平台）如何一路访问到某个用户专属的 Agent Workspace Pod**，以及
> workspace 的 `stop` / `sleep` 语义、入站网关在其中的作用、以及**集群规模变大、频繁启停时网络层面会产生什么压力**。
>
> 关键结论均以仓库真实实现为依据，附 `file:line` 便于核对：
> - 外层 nginx 配置：`dist/outer-nginx/`（nginx.conf + bocomwork.conf + 切换手册，方案 B · NodePort :32080）
> - 统一入口网关与静态泛域名 Ingress：`deploy/workspace-gateway-deploy.yaml`
> - Ingress 控制器部署：`deploy/ingress-deploy.yaml`
> - Operator 跳过单 Workspace Ingress 的开关与注解：`internal/controller/workspace_ingress.go`
> - Operator 动态创建 Service：`internal/controller/workspace_controller.go`
> - API-Server 创建 / 唤醒 / 停止 / 探活：`cmd/api-server/main.go`
> - 规模瓶颈分析：`docs/design/large_scale_optimization_todo.md`

---

## 0. 一句话总览

外部请求的完整链路是：

```
浏览器
  └─(HTTP, /bocomwork/ws/<user>/...)→ 外层 Nginx（生产网关，按 Cookie oa 提取用户）
        └─(改写 Host=ws-<user>.bocomcode，剥掉 /bocomwork 前缀)→ 任一 K8s 节点 :32080（NodePort）
              └─→ ingress-nginx-controller（Service NodePort :32080/:32443，Pod 网络）
                    └─(命中静态泛域名 Ingress *.bocomcode)→ workspace-gateway :8080
                          └─(按 Host 查内存路由表)→ Ready Pod IP:<containerPort>
```

**核心要点**：自 `workspace-operator:v1.0.46` 起，新 Workspace 默认不再创建 `<ws>-ingress`。`ingress-nginx` 只需要
一条静态泛域名规则 `workspace-unified-wildcard-ingress`（`*.WORKSPACE_DOMAIN`），把所有 Workspace 请求转给
`workspace-gateway`；网关按 Host 解析 Workspace，并在内存路由表中选择 Ready Pod。Phase 1 仍复用
`<ws>-svc` / EndpointSlice 作为后端发现来源，Service 不出现在入站请求的逐跳转发中。存量精确 Ingress 优先于
泛域名规则，删除后即切换到新链路，必要时可用清理工具重建回滚。

---

## 1. 分层架构与流量拓扑总图

```mermaid
graph TD
    User["开发人员浏览器<br/>WebIDE / Terminal / SSE"] -->|"1. HTTP<br/>/bocomwork/ws/user01/..."| OuterNginx["外层 Nginx（生产网关）<br/>upstream: k8s-ingress-nodes"]

    subgraph 老集群["老集群（默认）"]
        OuterNginx -->|"2. Host=ws-user01.bocomcode<br/>path=/..."| IngressNodeOld["任一老集群 K8s 节点 :32080<br/>（Service NodePort）"]
    end
    subgraph 灰度集群["新 / Canary 集群（Cookie 含 X-Canary 时）"]
        OuterNginx -->|"2'. Host=ws-user01.bocomcode<br/>path=/..."| IngressNodeNew["任一新集群 K8s 节点 :32080<br/>（Service NodePort）"]

    IngressNodeOld --> IC["ingress-nginx-controller Pod<br/>Pod 网络，Service NodePort :32080/:32443"]
    IngressNodeNew --> IC2["ingress-nginx-controller Pod<br/>Pod 网络，Service NodePort :32080/:32443"]

    IC -->|"3. 命中静态泛域名 Ingress<br/>*.bocomcode → workspace-gateway"| GW["workspace-gateway<br/>ns: agent-deploy-system, 4副本<br/>内存路由表 + WS/SSE 透传"]
    IC2 --> GW
    GW -->|"4. 按 Host 查 Workspace<br/>选择 Ready PodIP:containerPort<br/>Phase 1 数据源: EndpointSlice"| Pod["Workspace Pod ws-user01-xxxx<br/>containerPort http"]

    APIServer["API-Server 网关<br/>（控制面，不走数据面）"] -.->|创建 / 唤醒 / 停止 CR| K8sAPI[(K8s API Server)]
    Operator["Workspace Operator<br/>（控制面）"] -.->|Reconcile：建 Svc / Deployment<br/>新用户默认跳过 <ws>-ingress| K8sAPI
    GW -.->|Watch Workspace + EndpointSlice| K8sAPI
    Operator -.->|维护 EndpointSlice 数据源| Pod

    style OuterNginx fill:#f9e0a2,stroke:#b8860b
    style IC fill:#a9d5f5,stroke:#1f6fb2
    style GW fill:#ffe5b4,stroke:#a0522d
    style Pod fill:#b7e4c7,stroke:#2d6a4f
    style APIServer fill:#e6d4f5,stroke:#6a4c93
    style Operator fill:#f5d4d4,stroke:#a33
```

> 注意：**控制面（API-Server / Operator）与数据面（浏览器→Pod）是两条完全独立的路径**。API-Server 只负责
> 增删改 Workspace CR 与阻塞轮询状态；真正带着用户 WebSocket/HTTP 流量到 Pod 的，是外层 nginx → Ingress → 网关 这条数据面。

---

## 2. 逐跳拆解：每一层到底做了什么

### 2.1 第一跳：外层 Nginx（生产网关）

外层 nginx 有两组 upstream，对应**两套 k8s 集群（老集群 / 金丝雀新集群）**。配置已入仓
（`dist/outer-nginx/bocomwork.conf`，方案 B：全部走 ingress-nginx Service NodePort `:32080`，覆盖全集群节点）：

```nginx
upstream k8s-ingress-nodes         { 182.232.103.17/30/32/36/38/40:32080; }  # 老集群全部节点（NodePort 32080）
upstream k8s-ingress-nodes-canary  { 182.232.101.15/27/31/35/43/51 等:32080; } # 新集群全部节点
upstream workspace-server          { 182.232.103.17/30/32/36/38/40:30000; }  # 老集群 api-server（NodePort 30000）
upstream workspace-server-canary   { 182.232.101.15/27/31/35/43/51 等:30000; } # 新集群 api-server
```

它承担了四件事：

1. **身份解析（谁是当前用户）**：
   ```nginx
   map $http_referer $referer_user_id {
       "~^http://[^/]+/bocomwork/ws/([^/?]+)"  $1;   # 从 Referer 的路径里捞 userId（兜底）
       default                                  "";
   }
   map $cookie_oa $ws_user_id {
       ""      $referer_user_id;   # Cookie oa 为空 → 用 Referer 兜底
       default $cookie_oa;         # 正常情况直接用 Cookie oa
   }
   ```
   最终用户 ID 落到变量 `$ws_user_id`。**这是一个关键安全前提**：后续所有路由都以它为身份标识，缺了就 400。

2. **把「路径」翻译成「Host」（最关键的一步）**：在 `location /bocomwork/` 里
   ```nginx
    proxy_set_header Host "ws-$ws_user_id.bocomcode";   # 改写 Host，变成该用户的专属域名
    proxy_set_header OA $ws_user_id;
    proxy_set_header WorkspaceUser $ws_user_id;
    rewrite ^/bocomwork/(.*)$ /$1 break;                 # 剥掉 /bocomwork 前缀
    proxy_pass $ws_ingress_upstream;                     # 按灰度标记选老/新集群 upstream
   ```
   也就是说，`http://外层入口/bocomwork/ws/user01/foo` 会被改写成对 ingress 节点的一次请求：
   `Host: ws-user01.bocomcode`、`URI: /ws/user01/foo`。**Host 里同时带上了用户身份（`ws-user01`）**，
   于是 ingress 无需再关心公网路径结构，只按 Host 找到对应 workspace 的 Ingress 即可。

3. **WebSocket / SSE 长连接支持**：
    ```nginx
    map $http_upgrade $connection_upgrade { default upgrade; '' ''; }
    proxy_http_version 1.1;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection $connection_upgrade;
    proxy_set_header X-Accel-Buffering "no";
    proxy_buffering off;
    proxy_read_timeout 86400s;   # 24h，足以支撑长时间无流量的 WebSocket
    ```
    这保证 WebIDE 的终端（Terminal/Agent Socket）、流式输出（SSE）不会被缓冲或超时截断。

4. **灰度分流（金丝雀）**：用 `map $http_cookie $ws_ingress_upstream` 在 Cookie 含
    `X-Canary=(new|canary|true|1)` 时把流量改发到 `k8s-ingress-nodes-canary`；否则默认老集群。
    `workspace-api`（launcher 控制面）同样按 `$ws_api_upstream` 规则在
    `workspace-server` / `workspace-server-canary` 之间切换。

> ✅ 历史配置瑕疵已在 `dist/outer-nginx/` 修复：旧生产配置中 `/bocomwork/workspace-api-canary/`
> `location` 曾重复定义两次（nginx 报 `duplicate location` 导致 reload 失败），新配置仅保留一份；
> 旧配置 upstream 的单节点问题也已改为全节点多 server + `max_fails`/`fail_timeout`。

### 2.2 第二跳：ingress-nginx-controller（数据面的核心）

部署见 `deploy/ingress-deploy.yaml`，几个决定性事实：

| 事实 | 依据 | 含义 |
| :--- | :--- | :--- |
| **`type: NodePort` + 固定端口 `32080/32443`** | `deploy/ingress-deploy.yaml:369-383` | Service 以 NodePort 暴露在**全集群每个节点**的 `:32080`（HTTP）/ `:32443`（HTTPS）。外层 nginx upstream 写全集群节点 `:32080`（见 §2.1），任一节点可达即可转发，ingress-nginx 副本漂移不影响转发。 |
| `hostNetwork` 已移除，`dnsPolicy: ClusterFirst` | `:533` | Pod 使用普通 Pod 网络（v1.0.46 方案 B：NodePort 双活切换后移除 hostNetwork），节点 `:80/:443` 不再被占用。 |
| 副本数 `replicas: 2`，`podAntiAffinity` | `:420`、`:442-453` | 两个 controller 实例，尽量分散到不同节点，避免单点。 |
| 监 `--ingress-class=nginx` | `:460` | 只处理 `ingressClassName: nginx` 的 Ingress；当前 Workspace 主链路由静态泛域名 Ingress 承载。 |
| ConfigMap 高并发调优 | `deploy/ingress-deploy.yaml:317-354` | `worker-processes: "4"`（固定值，避免大核宿主机内存膨胀）、`worker-connections: 65536`、`use-reuseport: true`、`upstream-keepalive-connections: 320`、`keep-alive-requests: 10000`、`worker-shutdown-timeout: 120s` 等，面向大量并发长连接做过优化。 |

ingress-nginx 的工作方式：它 **watch 集群里所有 `Ingress` 对象**，把它们**统一编译成一份全局 `nginx.conf`**，
然后 `nginx -s reload` 让新配置生效。当前 Workspace 主链路只依赖一条静态泛域名 Ingress
（`deploy/workspace-gateway-deploy.yaml` 中的 `workspace-unified-wildcard-ingress`）：规则不随用户增删变化，
新 Workspace 创建不再触发 ingress-nginx reload。

> 兼容/回滚语义：nginx `server_name` 精确匹配优先于泛域名匹配。存量 `<ws>-ingress` 未删除前仍走旧链路；
删除后 Host 未命中精确规则，自然落到泛域名规则并进入 `workspace-gateway`。回滚可用
`cmd/workspace-gateway-cleanup` 的 `--rebuild` 重建精确 Ingress。

### 2.3 第三跳：workspace-gateway（Host → Workspace 路由）

`deploy/workspace-gateway-deploy.yaml` 部署 `workspace-gateway`（4 副本，`agent-deploy-system`），静态泛域名
Ingress 将 `*.bocomcode` 转发到 `workspace-gateway:8080`。网关核心职责：

- **Host 路由**：从 `Host: <ws>.bocomcode` 提取 Workspace 名，查内存路由表。
- **后端发现**：Phase 1 默认 `BACKEND_SOURCE=endpointslice`，监听 `Workspace` 与带 `app=workspace` 标签的
  EndpointSlice；Ready/Terminating 语义完全复用 Kubernetes 原生判定。
- **路由表**：Informer 事件防抖合批，原子替换快照；请求热路径无锁读取，路由变化不影响已建立的
  WebSocket/SSE 长连接。
- **稳态行为**：Workspace 休眠/停止后没有 Ready Pod，路由表保留 `not_ready` 条目，请求返回
  `503 + Retry-After: 3 + X-Gateway-Reason: backend-not-ready`。
- **保护能力**：按 Workspace 并发连接限流（默认 200）、请求体大小限制（默认 100MiB）、可配置 Pod CIDR
  白名单与 Owner 校验。

Operator 在 `Reconcile` 中仍创建 `<ws>-svc`（Phase 1 作为 EndpointSlice 数据源）；`--disable-per-workspace-ingress=true`
且 Workspace 命中 `--unified-gateway-namespaces` 时，跳过创建 `<ws>-ingress`。单实例可用注解
`ai.example.com/unified-gateway=true` 提前灰度。

### 2.4 第四跳：网关 → Pod（EndpointSlice 与 readiness）

Phase 1 中，网关不依赖 kube-proxy 转发，但通过 EndpointSlice 获得与 Service 一致的后端选择结果：
EndpointSlice 会**排除未通过 readinessProbe 的 Pod**，网关只把 Ready 后端标记为可路由。

Operator 给每个 workspace Pod 配了探针（`workspace_controller.go:2799-2829`）：

| 探针 | 参数 | 说明 |
| :--- | :--- | :--- |
| **StartupProbe** | Initial 1s, Timeout 3s, Period 2s, **FailureThreshold 30** | 最多容忍约 60s 启动；给 ossfs/NAS 冷启动留足时间，避免误判重启。 |
| **ReadinessProbe** | Initial 1s, Timeout 3s, Period 2s, FailureThreshold 3 | **每 2s 探一次**；连续失败 3 次（约 6s）就从 Endpoints 摘除。 |
| 探针方式 | `HealthPath` 有值 → HTTP GET `/xxx`；否则 → **TCP socket** 连 `http` 端口 | 见 `getProbeHandler`，`workspace_controller.go:2272-2289`。 |

所以流量只会打到 **Ready 的 Pod**；Pod 起来前或异常时，Service 没有可用 Endpoints，ingress 会返回 5xx
（此时注解 `proxy-next-upstream ... http_502 http_503` 会尝试重试/换后端）。

---

## 3. 时序图：一次「打开 workspace 并开始编码」的全过程

```mermaid
sequenceDiagram
    autonumber
    participant U as 浏览器
    participant ON as 外层 Nginx
    participant IC as ingress-nginx
    participant GW as workspace-gateway
    participant P as Pod ws-user01-xxxx
    participant API as API-Server
    participant OP as Operator
    participant K as K8s API

    Note over U,API: ① 控制面：确保 workspace 存在且 Running
    U->>API: POST /api/workspaces {userId:user01,...}
    API->>K: create/update Workspace CR (ws-user01)
    API->>K: (阻塞)轮询 status.phase
    K-->>OP: watch 到 CR 变更 → Reconcile
    OP->>K: 创建 Deployment(1 replica) / Service（跳过 <ws>-ingress）
    Note over IC,GW: 静态泛域名 Ingress 不变<br/>ingress-nginx 不触发 reload
    OP->>K: 创建/更新共享 NetworkPolicy（命名空间级）
    P-->>SVC: Pod 启动，StartupProbe 通过 → ReadinessProbe 通过
    GW-->>GW: EndpointSlice 事件更新内存路由表
    API-->>API: probeWorkspaceViaIngress 探活成功
    API-->>U: 200 {url:"http://ws-user01.bocomcode"}

    Note over U,P: ② 数据面：真实业务流量
    U->>ON: GET /bocomwork/ws/user01/   携带 登录态 Cookie
    ON->>ON: ws_user_id=user01；Host 改写为 ws-user01.bocomcode；剥 /bocomwork 前缀
    ON->>IC: :32080 (NodePort)  Host: ws-user01.bocomcode  URI: /ws/user01/
    IC->>GW: 泛域名命中 → workspace-gateway:8080
    GW->>P: 查路由表 → Ready PodIP:<port>
    P-->>U: 页面 / 终端 WebSocket / SSE 流
```

---

## 4. 入站网关在其中的作用（以及旧「每 workspace 一 Ingress」的代价）

### 4.1 入站网关到底解决了什么问题

- **第 7 层（Host/Path）路由**：把「同一个 80 端口进来的、不同 Host 的请求」分派到不同后端。
  这是四层 NodePort/LB 做不到的——外层 nginx 已把所有用户压到统一的 ingress-nginx NodePort 入口，只有靠 **Host**
  才能区分「这是 user01 还是 user02」。
- **把「随机 IP + 随机端口」的 Pod 抽象成「稳定域名」**：Pod 重建后 IP 会变，但 `<ws>.bocomcode` 不变；
  `workspace-gateway` 监听 EndpointSlice/Pod 变更并更新路由表，使用者永远只认域名。
- **统一承载长连接**：readiness 把非 Ready Pod 摘除；网关透传 WebSocket Upgrade，SSE 立即 flush，
  且路由表切换不重建已建立连接。

### 4.2 旧模式的关键事实：Ingress 曾经是**每个 workspace 一份**

这是理解历史压力和迁移收益时最重要的一点。旧实现里：

```
workspace ws-user01  →  Ingress ws-user01-ingress (server_name ws-user01.bocomcode)
workspace ws-user02  →  Ingress ws-user02-ingress (server_name ws-user02.bocomcode)
...
workspace ws-userN    →  Ingress ws-userN-ingress
```

而 ingress-nginx **把所有 Ingress 编译进同一份全局 nginx.conf**。所以：

> **旧模式下：N 个 workspace = 同一份 nginx.conf 里的 N 个 server 块。任何一次 workspace 的创建 / 删除 /
> 规格变化，都会导致整份 nginx.conf 重新生成 + 全量 `reload`。**

这正是本次改造的动因。`workspace-operator:v1.0.46` 起，新 Workspace 默认不再生成精确 Ingress；生产通过
`workspace-gateway-cleanup` 分批删除存量 Ingress 后，全站收敛到唯一泛域名规则，入口配置规模与用户数脱钩。
设计详情见 `docs/design/workspace_gateway_design.md`。

> 「网络与路由：每个 Workspace 独立维护 1 个 Ingress → 5,000 个 Ingress 导致 Nginx 配置文件膨胀数十 MB，
> 频繁变更引发无休止的 `nginx -s reload`，长连接（WebIDE WebSocket）频繁断连。」

---

## 5. stop / sleep 的 workspace 还会「一直被探活」吗？——探活压力精确定位

这是最容易误解的地方，必须把「几种探活」区分开。

### 5.1 先看 stop / sleep 到底做了什么

- **stop**：`stopWorkspaceHandler` 把 `spec.stopped=true`（`cmd/api-server/main.go:933`），Operator 由
  `computeDesiredReplicas`（`workspace_controller.go:1763-1780`）把 Deployment **replicas 置 0**，Phase → `Stopped`。
- **sleep**：`idleTimeout` 到期（或从未唤醒），同样 `computeDesiredReplicas` 返回 0，Phase → `Sleeping`（`:356-358`）。

**两者都会把 Pod 删掉（replicas=0）。** Operator **不会删除** 该 workspace 的 Service
对象（`reconcileService` 在停止期间照常执行，对象保留，只是没有 Ready Pod）。统一网关模式下不会为停止/休眠
Workspace 新增 Ingress；若该用户仍保留存量精确 Ingress，需等迁移清理后才完全退出 ingress-nginx 配置。

### 5.2 三种「探活」的真相

| 探活类型 | 谁发起 | 对 stop/sleep 的 workspace 是否继续 | 压力性质 |
| :--- | :--- | :--- | :--- |
| **Pod 就绪探针**（readiness/startup） | **kubelet**，探测对象是 Pod | **不会**。replicas=0 → 没有 Pod → 没有容器 → 没有探针。 | 无（Pod 不存在） |
| **入口健康检查** | ingress-nginx 与 workspace-gateway 自身 liveness/readiness | 控制器/网关自身的探针**始终在跑**，但**不针对某个 workspace Pod 做周期探活**。 | 与 workspace 数无关，恒定 |
| **API-Server 的 Ingress 探活** | API-Server 在 create/wakeup 时 `probeWorkspaceViaIngress` 发一次 GET 打到 ingress（`:802-880`） | 只在**用户点创建/唤醒**的那次请求里探，**不会对已 sleep 的 workspace 周期探活**。 | 与「同时唤醒人数」成正比，与在线总数无关 |

**结论（针对「stop/sleep 是不是一直在探活」）：**

- 对**已经 stop / sleep（replicas=0）** 的 workspace，**没有 Pod，因此没有周期性探针**——不存在「一直在探活」。
- 真正**一直存在**的探活，是 **ingress-nginx 控制器自身** 的 liveness/readiness（`/healthz`，2 个副本、每 10s 一次，
  `deploy/ingress-deploy.yaml:483-513`），这是**常数级**开销，与 workspace 数量无关。
- **但是**——旧模式的隐性成本不在「探活」，而在 **Ingress 对象本身一直存在**：即使 workspace 睡了，它的
  `server_name` 仍然躺在全局 nginx.conf 里。统一网关模式下新用户不再新增该对象；存量 Ingress 只有删除后才
  从 nginx.conf 消失。

> 一句话：**stop/sleep 不会造成持续探活压力**；旧模式的持续成本是「Ingress 对象数量本身」以及
> 「用户增删触发全量 reload」。统一网关把入口配置规模固定为一条，彻底移除这类 reload。

### 5.3 那会不会「一旦唤醒就有一批并发探活」？

会，但那是**业务高峰的自然流量**，不是后台周期探活：

- 早高峰几百人同时唤醒 → API-Server 对每个唤醒请求都 `probeWorkspaceViaIngress` 反复 GET（打到 ingress 的 `/health`），
  直到 workspace Running 且探活成功才返回（`writeRunningResult`，`:785-800`）。这是**短时并发探活尖峰**，
  也是 `large_scale_optimization_todo` 里点名的「早高峰数百人并发唤醒产生海量轮询探活流量，雪崩故障」。
- 统一网关模式下，**首次创建**不再新增 Ingress、不触发 ingress-nginx reload；唤醒压力主要收敛为
  EndpointSlice 更新与网关路由表防抖重建。

---

## 6. 集群变多、频繁启停带来的网络压力（重点分析）

### 6.1 「每启动 / stop / sleep 一个 workspace 都会引发网络重建吗？」——部分会

要精确区分「重建」发生在哪一层：

| 事件 | 会发生什么 | 影响范围 |
| :--- | :--- | :--- |
| workspace **新建** | Operator 创建 Service；统一网关模式跳过 Ingress | 入口配置不变，**不触发 ingress-nginx reload**；新增对象显著减少 |
| workspace **唤醒**（sleep→Running） | replicas 0→1，Pod 重建 | Pod 重建 + EndpointSlice 更新；网关路由表 50ms 级防抖重建，入口不 reload |
| workspace **手动 stop**（Running→Stopped，replicas 0） | Pod 删除、EndpointSlice 清空 | Service 保留；网关把路由标记为 not_ready，该 Host 返回 503 |
| workspace **空闲 sleep**（idleTimeout） | 同 stop（replicas→0） | 同上 |
| workspace **删除** | Service/Deployment 级联删除 | 新链路下入口配置不变，不 reload；若仍保留存量 Ingress，删除该对象会触发一次 reload |

所以准确的表述是：

- **「新用户/新 workspace 首次创建」和「删除 workspace」会触发 ingress 的配置重建 + reload**；
- **单纯的 stop / sleep（replicas=0）本身不改变 Ingress 对象**，所以**不直接触发 reload**，但它会**让该 Host 的后端消失**；
- 但如果 Operator 的调和因任何原因改写了 Ingress（例如注解/标签变更、或调和过程中出现 spec diff），仍可能触发 reload。

**真正的「网络重建」概念可以拆成三层**（下文 §6.2 每层都在放大）：

1. **入口配置层**：统一网关模式下固定为一条泛域名 Ingress，不再随 Workspace 增删重建；仅存量 Ingress
   迁移清理时会产生有限次数 reload。
2. **EndpointSlice / kube-proxy 层**：Pod 上下线仍触发 EndpointSlice 更新。Phase 1 保留 Service 时
   kube-proxy 继续维护规则；Phase 2 切换 `BACKEND_SOURCE=pod` 并去 Service 后，该压力同步消失。
3. **连接层**：路由表原子替换不影响已建立连接；网关滚动发布先摘 readiness、再排空连接，减少断连。

### 6.2 层层放大的压力模型

```mermaid
graph LR
    A["存量 workspace 数 N ↑"] --> B["Phase 1: Service/EndpointSlice 对象数 ↑"]
    E["频繁启停 / 早高峰唤醒"] --> F["EndpointSlice 事件 ↑"]
    F --> I["kube-proxy / etcd watch churn ↑"]
    I --> J["kube-proxy / CoreDNS / etcd 压力 ↑"]
    F --> K["workspace-gateway 路由表防抖重建 ↑"]
    K --> L["内存快照重建 / 指标更新"]
    style C fill:#ffd7d7,stroke:#c92a2a
    style G fill:#ffd7d7,stroke:#c92a2a
```

具体量化（结合 `docs/design/large_scale_optimization_todo.md` 的目标 3,000~5,000 workspace）：

- **对象数**：每个 workspace 7~9 个关联对象（Deployment/RS/Pod/Service/Ingress/NetPol/PVC…），5,000 实例 →
  **3.5 万 ~ 4.5 万个对象**，apiserver/etcd 内存与 watch 回放压力显著上升。
- **nginx.conf 体积**：数千个 `server` 块 → 配置文件可达**数十 MB**；`nginx -s reload` 要做语法解析 + 建新 worker +
  优雅关旧 worker，**单次耗时随规模线性增长**，CPU 出现尖峰。
- **reload 与长连接的冲突**：WebIDE 的终端是**长 WebSocket**（`proxy-read-timeout: 86400s`）。每次 reload，
  旧 worker 进入 `shutting down`，正在承载的长连接可能被关闭 → 前端 `onclose` → 重连 → **又打一轮 backend**。
  频繁启停时，这种「断连-重连」会放大成雪崩。
- **API-Server 探活尖峰**：一次 create/wakeup 阻塞轮询 + Ingress 探活，早高峰数百并发 → 海量短时探活。
- **kube-proxy/iptables**：Pod Endpoints 频繁增删，iptables 规则重写本身是 O(规则数) 的，大集群下变成全局抖动。

### 6.3 配置层面的两个历史隐患（均已随方案 B 解决）

1. **`/bocomwork/workspace-api-canary/` location 重复定义两次（旧配置）**：nginx 会报 `duplicate location`，
   reload 直接失败。已在 `dist/outer-nginx/bocomwork.conf` 中修复（仅保留一份）。
2. **外层 nginx 的 upstream 单节点（旧配置）**：`k8s-ingress-nodes` 只写 `12.244.109.70:80` 一个 server，
   该节点故障即整条数据面入口不可用。方案 B 已改为**全集群节点多 server + `max_fails=3`/`fail_timeout=10s`**，
   配合 NodePort `:32080` 实现任一节点可达即可转发、ingress-nginx 副本漂移不断流。

---

## 7. 生命周期状态与网络可见性对照

```mermaid
stateDiagram-v2
    [*] --> Pending: 创建 CR
    Pending --> Starting: Deployment 创建，Pod 拉起
    Starting --> Running: ReadinessProbe 通过<br/>Endpoints 加入，Ingress 可路由
    Running --> Sleeping: idleTimeout 到期<br/>replicas→0（Pod 删除）
    Running --> Stopped: 手动 stop（spec.stopped=true）
    Sleeping --> Running: 用户唤醒（更新 lastActiveTime / stopped=false）
    Stopped --> Running: 唤醒
    Running --> Failed: 启动失败
    Failed --> Starting: 重新调和

    note right of Sleeping
        Pod 已删除（无探针）
        Service 对象仍在（Phase 1）
        网关路由表标记 not_ready
        该 Host 访问 → 503 + Retry-After: 3
    end note
    note right of Stopped
        同 Sleeping：无 Pod、无探针
        新链路无精确 Ingress
    end note
    note right of Running
        ReadinessProbe 每 2s 一次
        Endpoints 有 Pod，Ingress 正常路由
    end note
```

**状态 → 网络资源映射表：**

| Phase | Pod | EndpointSlice | Service（Phase 1） | 数据面 | 探针 |
| :--- | :--- | :--- | :--- | :--- | :--- |
| Pending/Starting | 正在创建 | 空 | 已创建 | 503 backend-not-ready | StartupProbe 进行中 |
| Running | 有 | 有 Ready 后端 | 已创建 | 正常 | Readiness 每 2s |
| Sleeping | 无（replicas 0） | 空 | 保留 | 503 backend-not-ready | 无 |
| Stopped | 无（replicas 0） | 空 | 保留 | 503 backend-not-ready | 无 |
| Failed | 视情况 | 空/部分 | 已创建 | 不稳定 | 视 Pod 状态 |

---

## 8. 优化方向（针对剩余压力）

结合仓库已有 TODO 与本文分析，按性价比排序：

1. **完成存量 Ingress 清理**：按 `workspace-gateway-cleanup` 分批删除 Sleeping/Stopped 用户的精确 Ingress，
   让 ingress-nginx 配置规模真正下降；回滚可用 `--rebuild` 重建。
2. **推进 Phase 2 去 Service**：确认无旁路依赖 `<ws>-svc` 后，把网关 `BACKEND_SOURCE` 切为 `pod`，并配合
   Operator 去 Service 化，释放 Service/EndpointSlice 对象与 ClusterIP。
3. **外层 nginx 入口冗余（已落地）**：方案 B 后 upstream 覆盖全集群节点 + `max_fails`/`fail_timeout` 健康检查，
   单节点故障不再影响数据面入口；保持安全组对 `:32080` 的放行范围与节点扩缩容同步即可。
4. **API-Server 探活与轮询节流**：唤醒探活加退避 / 缓存 / 并发上限，避免早高峰探活风暴。
5. **避免对 sleep workspace 做任何周期探活**：现状已如此（replicas=0 无 Pod）。若未来引入「预热池」，务必
   把预热与「用户真实 workspace」的探活分开，避免放大。

---

## 附录 A：关键代码 / 配置索引

| 关注点 | 位置 |
| :--- | :--- |
| 统一入口网关部署（4 副本 / Service / PDB / 泛域名 Ingress） | `deploy/workspace-gateway-deploy.yaml` |
| 网关入口与路由表实现 | `cmd/workspace-gateway/main.go`、`cmd/workspace-gateway/router.go` |
| Operator 跳过单 Workspace Ingress 的开关与注解 | `internal/controller/workspace_ingress.go` |
| Ingress 控制器部署（NodePort / ConfigMap / 探针） | `deploy/ingress-deploy.yaml:317-533` |
| 每 workspace 创建 Service | `internal/controller/workspace_controller.go:1782` |
| 存量 Ingress 分批清理 / 回滚重建工具 | `cmd/workspace-gateway-cleanup/main.go` |
| Host 生成（`<ws>.<WORKSPACE_DOMAIN>`） | `internal/controller/workspace_controller.go:2776` |
| 探针定义（Startup/Readiness） | `internal/controller/workspace_controller.go:2799-2829` |
| replicas 0/1 决策（stop / idle sleep） | `internal/controller/workspace_controller.go:1763-1780` |
| 共享 NetworkPolicy（出站隔离，不入站限制） | `internal/controller/workspace_controller.go:1610-1727`、`:1729-1800` |
| workspace 命名 `ws-<userId>` / API 路由 | `cmd/api-server/main.go:496,569,735` |
| 创建/唤醒时 Ingress 探活 | `cmd/api-server/main.go:1119-1136` |
| `WORKSPACE_DOMAIN=bocomcode` | `config/manager/manager.yaml:126-127` |
| 外层 Nginx 生产配置（方案 B · NodePort :32080） | `dist/outer-nginx/`（nginx.conf / bocomwork.conf / 切换手册） |
| 规模瓶颈与优化待办 | `docs/design/large_scale_optimization_todo.md` |

## 附录 B：本文与现有文档的边界

- 本文聚焦**入站（南北向）**：外部 → Pod 的数据面路径，以及启停对 ingress 配置的影响。
- **出站（egress）** 白名单不在本文范围，见 [egress_domain_whitelist_design.md](egress_domain_whitelist_design.md)。
- 存储层（OSS/ossfs）不在本文范围，见 [oss_storage_architecture.md](oss_storage_architecture.md) 与
  [deployment_architecture.md](deployment_architecture.md)。
- 裸 Pod 承载对运维语义的影响见 [analysis/bare_pod_platform_behavior.md](analysis/bare_pod_platform_behavior.md)。

## 附录 C： nginx参考配置

> 生产真实配置已入仓：`dist/outer-nginx/`（方案 B · NodePort `:32080`，含零中断切换手册）。
> 以下为核心片段（完整内容以仓库文件为准）：

```
# 老集群 K8s 节点（方案 B：统一走 ingress-nginx Service NodePort :32080）
upstream k8s-ingress-nodes {
    least_conn;
    server 182.232.103.17:32080 max_fails=3 fail_timeout=10s;
    server 182.232.103.30:32080 max_fails=3 fail_timeout=10s;
    server 182.232.103.32:32080 max_fails=3 fail_timeout=10s;
    server 182.232.103.36:32080 max_fails=3 fail_timeout=10s;
    server 182.232.103.38:32080 max_fails=3 fail_timeout=10s;
    server 182.232.103.40:32080 max_fails=3 fail_timeout=10s;
    keepalive 128;
    keepalive_requests 9000;
    keepalive_timeout 60s;
}

# 新集群（Canary）K8s 节点（同上，NodePort :32080）
upstream k8s-ingress-nodes-canary { server 182.232.101.15:32080; ... }

upstream workspace-server          { server 182.232.103.17:30000; ... }  # 老集群 api-server
upstream workspace-server-canary   { server 182.232.101.15:30000; ... }  # 新集群 api-server

# 1. 用户名提取：Cookie 优先，Referer 兜底（正则兼容 https?://）
map $http_referer $referer_user_id {
    "~^https?://[^/]+/bocomwork/ws/([^/?]+)"  $1;
    default                                   "";
}

map $cookie_oa $ws_user_id {
    ""      $referer_user_id;   # Cookie 为空时用 Referer 兜底
    default $cookie_oa;         # 正常情况下直接用 Cookie
}

# 用 map 替代 location 内的 if + proxy_pass（灰度分流）
map $http_cookie $ws_ingress_upstream {
    ~*X-Canary=(new|canary|true|1)  http://k8s-ingress-nodes-canary;
    default                         http://k8s-ingress-nodes;
}

map $http_cookie $ws_api_upstream {
    ~*X-Canary=(new|canary|true|1)  http://workspace-server-canary;
    default                         http://workspace-server;
}

# 动态支持 WebSockets (Terminal/Agent Socket) 与 普通 HTTP/SSE
# 注意：非升级请求传空串（配合 upstream keepalive 长连接复用）
map $http_upgrade $connection_upgrade {
    default upgrade;
    ''      '';
}

# -------------------------------------------------------------------------
# 【规则 2】：通用前缀拦截 (/bocomwork/...)
# -------------------------------------------------------------------------
location /bocomwork/ {
    if ($ws_user_id = "") {
        return 400 '{"error": "Missing Workspace context."}';
    }
    # 统一在 location 层设置所有代理参数与 WebSocket/SSE 长连接支持
    proxy_set_header Host "ws-$ws_user_id.bocomcode";
    proxy_set_header OA $ws_user_id;
    proxy_set_header WorkspaceUser $ws_user_id;
    proxy_set_header X-Real-IP $remote_addr;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_http_version 1.1;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection $connection_upgrade;
    proxy_set_header X-Accel-Buffering "no";
    proxy_buffering off;
    proxy_cache off;
    chunked_transfer_encoding on;
    proxy_read_timeout 86400s;
    proxy_send_timeout 86400s;

    rewrite ^/bocomwork/(.*)$ /$1 break;
    proxy_pass $ws_ingress_upstream;   # 灰度分流在 map 层完成
}
```
