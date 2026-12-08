# 内网 HTTP 接口（URL 级）出站白名单实施方案（实施指导稿）

> **用途**：供开发/AI 编码模型按步骤直接实施的详细设计与验收文档。所有架构决策、字段命名、校验边界、Envoy v1.40.2 配置结构和测试用例均已敲定，**实施时不要擅自变更模型结构或放宽校验规则**。  
> **适用范围**：**仅限明文 HTTP 接口**（公司内网非 K8s 保护网段的 IPv4 或内网域名，如 `http://12.244.130.39:80/v1/chat/completions`、`http://model.internal.bocom.com:8080/api/v1/*`）。  
> **不适用范围**（架构硬边界，不在本文实施范围内）：  
> 1. **HTTPS URL 级拦截**：现有正向代理对 HTTPS 走 `CONNECT` 透传隧道，Envoy 看不到加密流内的 URL（如需控 HTTPS 接口，需另走“内部 HTTP→HTTPS 反向代理网关”或“TLS MITM”方案）；  
> 2. **K8s 集群内 Service（`.svc` / Pod IP / ClusterIP）**：`NO_PROXY` 跳过 `.svc` 且 `egress-guard` 禁止代理访问集群保护网段，集群内服务继续走 `services`（必要基础服务规则）。

---

## 一、核心架构与安全原则（实施前必读）

```text
Workspace Pod（allowlist 模式，已注入 HTTP_PROXY=http://workspace-egress:3128）
  │
  ├─ ① 正常 HTTP 请求（走代理）：POST http://12.244.130.39:80/v1/chat/completions
  │     └─► Envoy (3128)
  │           ├─ 1. 路径规范化（normalize_path + merge_slashes + 拒绝 %2f/%5c）
  │           ├─ 2. 命中虚拟主机 http_url_<k>（匹配 host:port；80 端口同时匹配 host）
  │           ├─ 3. 按精确路径 / 路径前缀 + HTTP Method 匹配放行路由
  │           │      ├─ 命中 ──► cluster: forward ──► egress-guard 复核目标 IP 非保护网段 ──► 放行
  │           │      └─ 未命中（含非法路径 / 非法 Method / CONNECT 隧道）──► 本地 403 direct_response
  │
  └─ ② 绕过代理直连（curl --noproxy '*' http://12.244.130.39:80/admin）
        └─► Calico NetworkPolicy (workspace-egress-v1)
              └─ httpURLs 不生成任何直连 IP 规则 ──► 数据包直接丢弃（超时）
```

### 六条不可违反的铁律（防踩坑）

1. **独立新增第 4 类规则 `httpURLs`，不要在现有 `ips` 或 `domains` 结构体里加 `path` 字段**：
   - `Config.HTTPURLs` 使用 `json:"httpURLs,omitempty"`，确保现有不含 `httpURLs` 的配置序列化结果与 `Revision()` 哈希 **100% 不变**，零破坏性升级。
2. **`httpURLs` 绝对不能生成 NetworkPolicy 直连规则**：
   - 否则 Workspace 内程序加 `--noproxy '*'` 就能绕过 Envoy 直接访问该 IP 的任意 URL。
3. **禁止 `httpURLs` 与 `ips` / `domains` 在同一目标上重叠（`Validate()` 强制报错）**：
   - 如果 `ips` 里已经有 `12.244.130.39/32 TCP 80`（或包含它的 CIDR）或 `domains` 里已经有 `model.internal.bocom.com:8080`，则直连/全主机放行会直接架空 URL 白名单。必须在校验阶段明确拒绝并提示管理员先删除宽泛规则。
4. **`httpURLs` 绝对禁止 `CONNECT` 方法**：
   - 若放行 `CONNECT 12.244.130.39:80`，客户端可在透明隧道内发任意路径绕过 L7 检查。
5. **同一 `(host, port)` 的多条 URL 规则必须合并到同一个 Envoy `virtual_host` 中**：
   - **严重踩坑警告**：Envoy 禁止两个 `virtual_hosts` 声明相同的 `domains` 值，否则整个 `routes.json` 热更新会被 Envoy 拒收（`Only unique values for domains are permitted`）。必须先按 `(host, port)` 分组，再对分组键排序后生成虚拟主机！
6. **每个 `http_url_*` 虚拟主机末尾必须显式带 `403 direct_response` 兜底**：
   - 否则命中了虚拟主机但路径/方法不匹配时，Envoy 不会回退到 `deny` 虚拟主机，而是返回 **404**，既不符合“403 明确拒绝”语义，也会漏掉后续监控的 403 统计。

---

## 二、数据模型与校验规范

### 2.1 Go 结构体定义（`internal/egress/config.go`）

在 `Config` 中新增第 4 个字段（保持 `omitempty`）：

```go
type HTTPURL struct {
	Host      string   `json:"host"`
	Port      int32    `json:"port"`
	Path      string   `json:"path"`
	MatchType string   `json:"matchType"`         // "exact" 或 "prefix"
	Methods   []string `json:"methods,omitempty"` // 空表示允许除 CONNECT 外所有 HTTP 方法
}

type Config struct {
	Mode     Mode      `json:"mode,omitempty"`
	IPs      []IP      `json:"ips"`
	Domains  []Domain  `json:"domains"`
	Services []Service `json:"services"`
	HTTPURLs []HTTPURL `json:"httpURLs,omitempty"`
}
```

### 2.2 精确校验规则（`Config.Validate()`）

按以下顺序逐条实现，不要漏项：

1. **总规则条数上限**：`len(c.IPs) + len(c.Domains) + len(c.Services) + len(c.HTTPURLs) > 1000` → 返回错误 `"at most 1000 rules are allowed"`。
2. **`Host` 校验**（允许单个规范 IPv4 **或** 完整小写域名，二者选一）：
   - 尝试 `addr, err := netip.ParseAddr(r.Host)`：
     - 若解析成功：必须满足 `addr.Is4() && !addr.Is4In6() && addr.String() == r.Host`（拒绝 IPv6、拒绝前导零如 `012.244.1.1`、拒绝 CIDR 如 `12.244.1.1/32`）。
     - 若不是 IP：按现有 `Domain.Host` 同等规则校验（`len <= 253`、全小写、包含 `.`、每个 label 匹配 `dnsLabel`）。
3. **`Port` 校验**：`1 <= r.Port && r.Port <= 65535`。
4. **`MatchType` 校验**：只允许 `"exact"` 或 `"prefix"`，其他值报错。
5. **`Path` 校验**（严格防注入与绕过）：
   - 必须以 `/` 开头，且长度 `1 <= len(r.Path) <= 512`；
   - 禁止包含 `?`、`#`、`%`、`\`、空白字符及非 ASCII 可打印字符（仅允许 `0x21 <= b <= 0x7e` 且非 `?`/`#`/`%`/`\`）；
   - 禁止包含 `//`（`strings.Contains(r.Path, "//")`）；
   - 按 `/` 切分后的任意分段不得等于 `"."` 或 `".."`；
   - 仅当 `r.MatchType == "prefix"` 且 `r.Path != "/"` 时，**建议**允许或禁止尾部 `/` 保持一致；为简化去重和用户心智，明确约定：**`r.Path != "/"` 时禁止以 `/` 结尾**（`strings.HasSuffix(r.Path, "/")` 报错 `"path must not end with / unless it is /"`），这样：
     - `exact` + `/v1/chat` 只匹配 `/v1/chat`；
     - `prefix` + `/v1/chat` 统一使用 Envoy `path_separated_prefix: "/v1/chat"`，精确匹配 `/v1/chat`、`/v1/chat/`、`/v1/chat/completions`，且**不会误放行 `/v1/chat-admin`**！
     - `prefix` + `/` 使用 Envoy `prefix: "/"`。
6. **`Methods` 校验**：
   - 允许集合：`GET`、`POST`、`PUT`、`DELETE`、`PATCH`、`HEAD`、`OPTIONS`（必须全大写，**明确禁止 `CONNECT`**）；
   - 单条规则的 `Methods` 内不得重复（如 `["GET", "GET"]` 报错）。
7. **重复规则校验**：
   - 将 `r.Methods` 复制并排序后拼成 key：`fmt.Sprintf("httpurl:%s:%d:%s:%s:%s", r.Host, r.Port, r.MatchType, r.Path, strings.Join(sortedMethods, ","))`，加入现有 `seen` map 判重。
8. **跨规则冲突校验（防安全架空）**：
   - 提前收集 `domainSet[fmt.Sprintf("%s:%d", d.Host, d.Port)] = true` 与 IPv4 TCP `ipPrefixes`（记录 `prefix` 和 `port`）；
   - 对每条 `httpURLs`：
     - 若 `r.Host` 是域名且 `domainSet[fmt.Sprintf("%s:%d", r.Host, r.Port)]` 为真 → 报错：`"httpURL rule %s:%d conflicts with domain rule; remove the domain rule to enforce URL filtering"`；
     - 若 `r.Host` 是 IPv4 `addr`，遍历所有 `r.Protocol == "TCP" && prefix.Addr().Is4()` 的 `c.IPs` 规则，若 `ip.Port == r.Port && prefix.Contains(addr)` → 报错：`"httpURL rule %s:%d conflicts with direct IP rule %s; remove the direct IP rule to prevent bypassing URL filtering"`。

### 2.3 保护网段校验（`internal/egress/policy.go`）

`httpURLs` **不生成任何 NetworkPolicy 规则**，但其中的 **IPv4 `Host`** 必须受保护网段检查约束（因为 `egress-guard` 在数据面也会拦截保护网段，保存时提前拦截可避免线上莫名 503）：

1. 在 `Config.CheckProtected(protected []string)` 中：
   - 当 `len(c.IPs) == 0` **且 `c.HTTPURLs` 中没有任何 IPv4 Host** 时直接返回 `nil`；
   - 否则解析 `excluded`，除了检查 `c.IPs`，对每条 `c.HTTPURLs` 中 `addr, err := netip.ParseAddr(r.Host); err == nil && addr.Is4()`，调用 `directBlock(netip.PrefixFrom(addr, 32), excluded, r.Host)`，命中保护网段直接报错（如 `"direct rule 10.243.0.10 targets protected addresses"` 或 `"httpURL rule 10.243.0.10 targets protected addresses"`）。
2. 在 `Config.WorkspacePolicy(...)` 中：
   - 在构建完 `c.IPs` 的规则后，**同样调用对 `c.HTTPURLs` IPv4 Host 的保护网段检查**（但不向 `rules` 追加任何 `NetworkPolicyEgressRule`）。

---

## 三、Envoy 配置生成规范（`internal/egress/envoy.go`）

### 3.1 `Bootstrap()` 路径防绕过加固

在 `Bootstrap()` 的 `hcm`（`HttpConnectionManager`）对象中新增以下 3 个字段（均已属于 Envoy v3 标准配置，适用于生产 `envoyproxy/envoy:v1.40.2`）：

```go
hcm := object{
    "@type":                            "type.googleapis.com/envoy.extensions.filters.network.http_connection_manager.v3.HttpConnectionManager",
    "stat_prefix":                      "egress",
    "codec_type":                       "AUTO",
    "stream_idle_timeout":              "300s",
    "normalize_path":                   true,
    "merge_slashes":                    true,
    "path_with_escaped_slashes_action": "REJECT_REQUEST",
    "http_protocol_options":            object{"allow_absolute_url": true},
    ...
}
```

> **为什么这三个缺一不可**：
> - `normalize_path: true`：路由前折叠 `/v1/chat/../admin` → `/v1/admin`，堵死点分段穿越；
> - `merge_slashes: true`：路由前合并 `//v1///chat` → `/v1/chat`，避免代理与后端解析不一致；
> - `path_with_escaped_slashes_action: "REJECT_REQUEST"`：含 `%2f`/`%2F`/`%5c`/`%5C` 的请求直接 400 拒绝，堵死编码斜杠绕过。
>
> **升级提示**：`bootstrap.json` 由 `initialize-config` init 容器生成，随 `api-server`（含 `egress-sync`）新镜像滚动升级 `workspace-egress` Deployment 时自动生效。

### 3.2 `Routes()` 路由生成逻辑（核心）

在 `Routes()` 中，于 `c.Domains` 虚拟主机之后、`deny` 虚拟主机之前，生成 `http_url_*` 虚拟主机：

1. **按 `(Host, Port)` 确定性分组**：
   ```go
   type hostPortKey struct {
       host string
       port int32
   }
   ```
   - 将 `c.HTTPURLs` 按 `hostPortKey{r.Host, r.Port}` 分组；
   - 将所有 key 收集到切片中，**按 `host` 字典序、再按 `port` 升序排序**（严禁直接遍历 Go map，否则生成的 JSON 不确定！）。
2. **每个分组内的路由排序**：
   - 将同组内的 `HTTPURL` 排序：**`exact` 排在 `prefix` 前面**；同为 `prefix` 时按 `len(Path)` 从长到短排，长度相同按 `Path` 字典序排。
3. **单条 `HTTPURL` 转 Envoy `route` 条目**：
   - 构造基础路径匹配 `buildPathMatch(r HTTPURL) object`：
     - `r.MatchType == "exact"` → `object{"path": r.Path}`
     - `r.MatchType == "prefix" && r.Path == "/"` → `object{"prefix": "/"}`
     - `r.MatchType == "prefix" && r.Path != "/"` → `object{"path_separated_prefix": r.Path}`
   - 构造 Method 匹配并生成路由（**不使用正则，避免消耗 RE2 预算**）：
     - 若 `len(r.Methods) == 0`：生成 1 条路由，`match` 加入 `"headers": []any{object{"name": ":method", "string_match": object{"exact": "CONNECT"}, "invert_match": true}}`；
     - 若 `len(r.Methods) > 0`：对排序后的每个 `m` 生成 1 条路由，`match` 加入 `"headers": []any{object{"name": ":method", "string_match": object{"exact": m}}}`；
   - 转发动作与现有 `plain` 路由保持一致：
     ```go
     "route": object{"cluster": "forward", "timeout": "0s", "idle_timeout": "0s"}
     ```
4. **虚拟主机 `domains` 与末尾 `403` 兜底**：
   - `authority := fmt.Sprintf("%s:%d", key.host, key.port)`
   - `domains := []string{authority}`；若 `key.port == 80`，追加 `key.host`；
   - 在该虚拟主机的 `routes` **末尾强制追加**两条本地拒绝：
     ```go
     object{"match": object{"connect_matcher": {}}, "direct_response": object{"status": 403}},
     object{"match": object{"prefix": "/"}, "direct_response": object{"status": 403}},
     ```
   - 虚拟主机名称：`fmt.Sprintf("http_url_%d", idx)`。

#### 生成示例（便于对照核验）

假设配置了 2 条规则：
- `12.244.130.39:80` `exact` `/v1/chat/completions` `["POST"]`
- `12.244.130.39:80` `prefix` `/v1/models` `["GET"]`

生成的虚拟主机 JSON 应精确等价于：

```json
{
  "name": "http_url_0",
  "domains": ["12.244.130.39:80", "12.244.130.39"],
  "routes": [
    {
      "match": {
        "path": "/v1/chat/completions",
        "headers": [
          { "name": ":method", "string_match": { "exact": "POST" } }
        ]
      },
      "route": { "cluster": "forward", "timeout": "0s", "idle_timeout": "0s" }
    },
    {
      "match": {
        "path_separated_prefix": "/v1/models",
        "headers": [
          { "name": ":method", "string_match": { "exact": "GET" } }
        ]
      },
      "route": { "cluster": "forward", "timeout": "0s", "idle_timeout": "0s" }
    },
    {
      "match": { "connect_matcher": {} },
      "direct_response": { "status": 403 }
    },
    {
      "match": { "prefix": "/" },
      "direct_response": { "status": 403 }
    }
  ]
}
```

> **顺手核对**：由于 `c.IPs` 的正则路由放在 `deny`（`domains: ["*"]`）虚拟主机中，而 `http_url_0` 的 `domains` 是精确匹配 `12.244.130.39:80`，且 `Validate()` 已禁止 `httpURLs` 与 `ips`/`domains` 重叠，两者之间不会产生任何优先级歧义。

---

## 四、API-Server 与门户前端改动规范

### 4.1 API-Server（`cmd/api-server/egress.go`）

- 现有 `GET /api/egress/config` 与 `PUT /api/egress/config` 直接编解码 `egress.Config`，因此自动透传 `httpURLs`；
- `PUT` 路径已经调用 `doc.Config.Validate()` 和 `doc.Config.CheckProtected(protected)`，只要第 2 节的校验逻辑到位，API 层自动拦截：
  - 非法路径（`..`、`//`、`?`、`%`、尾部 `/`）→ `400 Bad Request`
  - `CONNECT` 方法 → `400 Bad Request`
  - 与 `ips`/`domains` 重叠 → `400 Bad Request`
  - IPv4 `Host` 落在 `EGRESS_PROTECTED_CIDRS` 内 → `422 Unprocessable Entity`
- **注意**：检查 `cmd/api-server/egress_test.go`，补充一条 `PUT` 测试覆盖“非法 `httpURLs` 返回 400”和“保护网段 IPv4 `httpURLs` 返回 422”。

### 4.2 门户前端（`web/portal/src/lib/egress-bulk.ts` 与 `web/portal/src/components/egress-view.tsx`）

1. **`web/portal/src/lib/egress-bulk.ts`**：
   - `bulkFields` 增加第 4 组：
     ```ts
     httpURLs: ['host', 'port', 'matchType', 'path', 'methods'],
     ```
   - 在 `parseBulk` 中对 `group === 'httpURLs'` 增加规范化与校验：
     - `host` 转小写；
     - `matchType` 转小写，只允许 `'exact'` 或 `'prefix'`；
     - `path` 必须以 `/` 开头；
     - `methods`：批量粘贴时约定 `*` 或 `ALL` 表示不限方法（转为空字符串 `""`），否则按逗号拆分转大写并校验均为 `GET|POST|PUT|DELETE|PATCH|HEAD|OPTIONS`（禁止 `CONNECT`），重新用逗号拼接为字符串存储于表单状态中；
   - `formatBulk`：对 `httpURLs` 若 `methods` 为空，导出为 `*`，避免批量文本出现空列导致重新粘贴报错。
2. **`web/portal/src/components/egress-view.tsx`**：
   - `Config` 类型扩展为 `Record<'ips' | 'domains' | 'services' | 'httpURLs', Row[]> & { mode?: Mode }`；
   - `GROUPS` 数组新增卡片：
     - `key: 'httpURLs'`
     - `title: 'HTTP 接口白名单（按 URL 放行）'`
     - `description: '仅适用于明文 HTTP 接口（强制经代理放行，不支持 HTTPS 及直连绕过）；目标不可与上方 IP / 域名规则重复'`
     - `fields: ['host', 'port', 'matchType', 'path', 'methods']`
     - `initial: { host: '', port: 80, matchType: 'prefix', path: '/', methods: 'GET,POST' }`
   - `LABELS` 补充：`matchType: '匹配方式 (exact / prefix)'`、`path: 'URL 路径 (如 /v1/chat)'`、`methods: 'HTTP 方法 (逗号分隔，留空不限)'`；`host` 标签在 `httpURLs` 卡片内覆盖为 `'IPv4 / 完整域名'`（`domains` 卡片仍为 `'完整域名'`）；
   - `load()` 中将后端返回的 `httpURLs[].methods`（`string[]`）转为逗号字符串（如 `['GET','POST']` → `'GET,POST'`，空数组 → `''`）；
   - `performSave()` 中将 `httpURLs[].methods` 字符串拆回 `string[]`（空字符串 → `[]` / 省略，`*`/`ALL` 与批量导入同等视为不限，自动 `trim().toUpperCase()`，校验非空项；`host`/`matchType` 同步 `trim().toLowerCase()`，与 `parseBulk` 共用 `parseHTTPMethods`）；
   - 批量输入框 `placeholder` 示例：`12.244.130.39 80 exact /v1/chat/completions POST\n12.244.130.39 80 prefix /v1/models GET`；
   - 改完前端后**必须执行构建并同步嵌入文件**：`cd web/portal && npm run build`（生成新的 `cmd/api-server/portal.html`），并运行 `node web/portal/scripts/test-egress-bulk.mjs`（同步补充 `httpURLs` 批量解析测试）。

---

## 五、按文件实施清单（严格按此顺序执行）

| 步骤 | 文件 | 具体改动 | 完成标准 |
| :--- | :--- | :--- | :--- |
| 1 | `internal/egress/config.go` | 新增 `HTTPURL` 结构体与 `Config.HTTPURLs`（`omitempty`）；补齐 §2.2 全部校验（含重复与跨规则冲突） | `go test ./internal/egress/...` 通过；现有配置 `Revision()` 哈希不变 |
| 2 | `internal/egress/config_test.go` | 新增单测覆盖：合法 IPv4/域名 URL、非法路径（`..`/`//`/`?`/`%`/尾部`/`）、禁止 `CONNECT`、重复规则、与 `ips`/`domains` 冲突、空 `HTTPURLs` 不改变历史 `Revision()` | 全绿 |
| 3 | `internal/egress/policy.go` + `policy_test.go` | `CheckProtected` 与 `WorkspacePolicy` 检查 `HTTPURLs` 中 IPv4 `Host` 不得命中保护网段；**断言 `WorkspacePolicy` 不为 `HTTPURLs` 生成任何 `NetworkPolicyEgressRule`** | 全绿 |
| 4 | `internal/egress/envoy.go` + `envoy_test.go` | `Bootstrap()` 加 3 个路径规范化配置；`Routes()` 实现按 `(host,port)` 确定性分组、排序、`path`/`path_separated_prefix`/`prefix` 生成、逐方法路由、末尾双 403 兜底 | 全绿；单测覆盖分组去重、排序确定性、80 端口无端口域名、CONNECT 被拒 |
| 5 | `cmd/api-server/egress_test.go` | 补充 `PUT /api/egress/config` 对合法/非法/冲突/受保护 `httpURLs` 的端到端 HTTP 状态码测试 | `go test ./cmd/api-server/... -run Egress` 全绿 |
| 6 | `web/portal/src/lib/egress-bulk.ts`、`web/portal/scripts/test-egress-bulk.mjs`、`web/portal/src/components/egress-view.tsx` | 新增 `httpURLs` 表单卡片与批量导入/导出；`npm run build` 更新 `cmd/api-server/portal.html` | `node web/portal/scripts/test-egress-bulk.mjs` 与 `npm run build` 全绿 |
| 7 | 本地 Envoy v1.40.2 容器实测 | 见 §6，**必须用真实 `envoyproxy/envoy:v1.40.2` 验证配置加载与全部 8 个用例** | 8/8 通过 |

---

## 六、必做验证：真实 `envoyproxy/envoy:v1.40.2` 端到端校验清单

> **为什么不能只跑 Go 单测**：Envoy 对 JSON 字段名和 `path_separated_prefix` / `path_with_escaped_slashes_action` 约束极严，单测只检查 JSON 结构，必须用生产同款 `envoyproxy/envoy:v1.40.2` 实际加载 `bootstrap.json` + `routes.json` 验证。

启动一个本地 mock 上游 HTTP 服务（回显请求方法和路径，返回 200），再启动 `envoyproxy/envoy:v1.40.2` 加载由 Go 代码生成的 `bootstrap.json` 与 `routes.json`（配置规则：`exact /v1/chat/completions [POST]` + `prefix /v1/models [GET]`），逐条执行并断言结果：

| # | 测试请求（经代理 `:3128`） | 期望结果 | 验证目的 |
| :--- | :--- | :--- | :--- |
| 1 | `POST http://<ip>:<port>/v1/chat/completions` | **200** | 精确路径 + 授权方法放行 |
| 2 | `POST http://<ip>:<port>/v1/chat/completions?stream=true` | **200** | 带 Query String 正常匹配精确路径 |
| 3 | `GET http://<ip>:<port>/v1/chat/completions` | **403** (`server: envoy`) | 路径对但 Method 未授权 → 本地 403 |
| 4 | `GET http://<ip>:<port>/v1/models` 与 `/v1/models/qwen` | **200** | `path_separated_prefix` 放行自身及子路径 |
| 5 | `GET http://<ip>:<port>/v1/models-admin` | **403** (`server: envoy`) | 同前缀兄弟路径不被误放行 |
| 6 | `GET http://<ip>:<port>/v1/models/../admin`（`curl --path-as-is`） | **403** (`server: envoy`) | `normalize_path` 防目录穿越 |
| 7 | `GET http://<ip>:<port>/v1/models%2f..%2fadmin`（`curl --path-as-is`） | **400**（Envoy 拒绝） | `path_with_escaped_slashes_action: REJECT_REQUEST` 防编码斜杠绕过 |
| 8 | `CONNECT <ip>:<port>`（如 `curl -p -x http://...:3128 http://<ip>:<port>/v1/models`） | **403** (`server: envoy`) | 禁止通过 CONNECT 隧道绕过 L7 检查 |

---

## 七、与监控方案（`egress_prometheus_monitoring_design.md`）的衔接说明

1. **零额外改动即可纳入拒绝统计**：由于 `http_url_*` 虚拟主机末尾使用 `direct_response: 403`，所有路径不匹配、方法不匹配、或尝试 `CONNECT` 的请求在 Envoy `/stats` 中都会计入 `http.egress.rq_direct_response`，在访问日志中 `response_code=403` 且 `response_code_details="direct_response"`，监控看板的拒绝量与被拒主机排名自动生效。
2. **如需在门户明细里看“具体被拒了哪个接口路径”**（后续监控实施时可选扩展）：
   - **严禁把 `path` 放进 Prometheus 标签**（会导致高基数爆炸）；
   - 仅在门户详情（`access.log` → `egress-sync` 聚合表）中，可借助 Envoy 的 `%REQ_WITHOUT_QUERY(:PATH)%`（实施时在 v1.40.2 容器验证；或解析时按 `?` 截断）记录**不含 Query String** 的纯路径（长度截断 ≤128 字节），避免 `?token=...` 泄露。

---

## 八、不要做的事（给实施模型的明确禁令）

- **不要**修改 `internal/egress/guard.go` 或放宽 `EGRESS_PROTECTED_CIDRS`。
- **不要**在 `WorkspacePolicy()` 里为 `httpURLs` 生成任何 `IPBlock` 直连放行规则。
- **不要**使用 `safe_regex` 来匹配 URL 路径或 HTTP Method（用 `path` / `path_separated_prefix` / `prefix` + 逐 Method 精确匹配）。
- **不要**把 `httpURLs` 拆成多个同 `domains` 的 `virtual_host`。
- **不要**修改 `NO_PROXY` 或给现有 `ips`/`domains`/`services` 引入破坏性 JSON 变更。
- **不要**跳过 Envoy v1.40.2 真实容器验证直接宣称完成。
