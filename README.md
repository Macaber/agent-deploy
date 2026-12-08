# agent-deploy (Workspace Operator Platform)

基于 Kubernetes 自定义资源（CRD `workspaces.ai.example.com`）构建的企业级 **Agent 云端工作空间托管平台**。围绕 `Workspace` 声明式 API，系统集成了 **Workspace Operator 控制器**、**API-Server 与内置 Web Portal**、**统一入口网关（Ingress-Nginx + workspace-gateway）**、**统一出站双防线控制（Envoy + NetworkPolicy + iptables SSRF Guard）**、**OSS CSI + ossfs 1.0 持久化存储底座**、**数据迁移服务（LocalPath→OSS / OSS→OSS）** 以及 **Prometheus/Grafana 可观测性体系**，面向数万存量、数千并发在线 Agent 工作空间场景打造。

> **新接手项目 / 生产值班必读**：完整的系统架构图解、各组件内部机制与全链路生产排障实战指南请直接阅读 **[生产架构全景与排障实战手册](docs/architecture/production_architecture_and_troubleshooting.md)**。

---

## 系统全景架构

平台遵循**控制面与数据面解耦**原则：API-Server 与 Workspace Operator 负责声明式编排与状态收敛，业务流量由外层 Nginx → Ingress-Nginx → workspace-gateway（入站）和共享 Envoy / Calico NetworkPolicy（出站）承载，持久化数据由 OSS CSI 四组件（ossfs 1.0 FUSE Pod）直接落盘到对象存储。

```mermaid
flowchart TB
    subgraph ClientLayer["用户与运维入口"]
        User["开发者浏览器 / WebIDE / SSE"]
        Admin["平台管理员 / 三方系统"]
    end

    subgraph ControlPlane["控制面 (Control Plane)"]
        APISrv["api-server (ns: default, 3副本)\n内置 Web Portal / 缓存分页 / SSE / 批量重启 / 出站配置"]
        K8sAPI[("Kubernetes API Server & etcd")]
        Op["workspace-operator (ns: agent-deploy-system, 2副本 HA)\nLeader Election / 缓存裁剪 / spec-hash / 休眠短路 / 指标代理"]
    end

    subgraph InboundPlane["入站数据面 (External -> Pod)"]
        OuterNginx["外层 Nginx (生产网关)\nCookie oa -> Host 改写 & Canary 分流"]
        Ingress["ingress-nginx-controller (Service NodePort :32080/:32443)"]
        Gateway["workspace-gateway (4副本)\nHost -> Workspace -> Ready Pod"]
    end

    subgraph WorkloadPlane["Agent 计算与存储面 (ns: bocomwork / ack-csi-fuse)"]
        Pod["Agent Workspace Pod\n(Deployment / 可选 Kata MicroVM / 非Root就绪)"]
        CSIPlugin["csi-plugin-oss (DaemonSet)\nNodePublish bind-mount"]
        FusePod["ossfs 1.0 FUSE Pod (ns: ack-csi-fuse)\n每卷独立挂载"]
        CSICtrl["csi-controller-oss (Deployment)\nAttach/Detach & FUSE Pod 管理"]
        OSS[("OSS 对象存储 Bucket\n/workspaces/{ws} & /shared-assets")]
    end

    subgraph EgressPlane["出站双防线 (Pod -> External)"]
        NetPol["Calico NetworkPolicy\nworkspace-egress-v1 / workspace-shared-netpol"]
        Proxy["workspace-egress (ns: agent-deploy-system, 2副本)\nEnvoy :3128 + egress-guard(iptables) + egress-sync(RDS)"]
        ExtTarget["外部模型 API / 白名单内网服务"]
    end

    subgraph OpsPlane["可观测性与数据迁移"]
        Prom["Prometheus & Grafana\n13 面板规模/调谐水位看板"]
        Migrate["migrate-server (LocalPath->OSS)\noss-migrate-server (OSS->OSS)"]
    end

    User -->|"HTTP/WS/SSE"| OuterNginx
    OuterNginx -->|"Host: ws-{user}.bocomcode"| Ingress
    Ingress -->|"静态泛域名 *.bocomcode"| Gateway
    Gateway --> Pod

    Admin -->|"Portal / REST API"| APISrv
    APISrv -->|"Informer Watch + 写 CR/CM"| K8sAPI
    Op <-->|"Watch & Reconcile"| K8sAPI
    Op -.->|"编排 Deploy/Svc/PV/PVC/NetPol (跳过新用户 Ingress)"| Pod
    Gateway -.->|"Watch Workspace/EndpointSlice"| K8sAPI

    Pod -->|"HTTP_PROXY :3128 (域名白名单)"| Proxy
    Pod -->|"直连 (IP白名单 / DNS / 基础服务)"| NetPol
    Proxy -->|"egress-guard 防 SSRF 校验"| ExtTarget
    NetPol --> ExtTarget

    Pod ---|"内核 FUSE /workspace"| FusePod
    CSIPlugin -.->|"bind-mount"| Pod
    CSICtrl -.->|"创建/回收"| FusePod
    FusePod <-->|"异步读写"| OSS

    Op -->|"HTTP :8080/metrics"| Prom
    Migrate -->|"ossutil 迁移"| OSS
```

---

## 核心组件一览

| 组件 | 源码入口 | 生产部署位置 | 副本 / 形态 | 核心职责 |
| :--- | :--- | :--- | :--- | :--- |
| **Workspace Operator** | `cmd/main.go`<br>`internal/controller/` | `agent-deploy-system`<br>`agent-deploy-controller-manager` | Deployment 2 副本<br>（1 主 1 备，硬反亲和） | 监听 `Workspace` CR，编排静态 OSS PV/PVC、Deployment、Service、共享 NetworkPolicy；统一网关模式跳过新用户 Ingress；管理 `idleTimeout` 休眠、非 Root 守卫、统一出站接管、Prometheus 指标与主备指标代理 |
| **API-Server & Portal** | `cmd/api-server/`<br>`web/portal/` | `default`<br>`api-server` | Deployment 3 副本<br>NodePort `30000` / `:3000` | 对外暴露 RESTful API 与单文件内嵌 Web 控制台（目录分页、Studio 编排、出站白名单管理、批量重启）；内置 5 万级 Informer 本地物化缓存、SSE 事件推送与 Ingress 探活 |
| **统一入口网关** | `cmd/workspace-gateway/`<br>`deploy/workspace-gateway-deploy.yaml` | `agent-deploy-system`<br>`workspace-gateway` + 静态泛域名 Ingress | Deployment 4 副本<br>PDB `minAvailable: 2` | 承接 `*.bocomcode` 全部 Workspace HTTP/WebSocket/SSE 请求；按 Host 查内存路由表并转发到 Ready Pod，支持长连接、限流、优雅下线与 Prometheus 指标 |
| **Ingress-Nginx** | `deploy/ingress-deploy.yaml` | `ingress-nginx`<br>`ingress-nginx-controller` | Deployment 2 副本<br>Service NodePort `32080/32443` | 以 NodePort 承接外层 Nginx（`dist/outer-nginx/`，全集群节点 `:32080`）流量，通过唯一泛域名规则把 Workspace 流量转给 `workspace-gateway`；入口配置不随用户数变化 |
| **统一出站代理体系** | `internal/egress/`<br>`cmd/egress-guard/`<br>`cmd/egress-sync/` | `agent-deploy-system`<br>`workspace-egress` | Deployment 2 副本<br>Service `:3128` | `allowlist` 模式下承接 HTTP/HTTPS 域名白名单代理；`egress-guard` 通过 iptables（UID 101）防 SSRF；`egress-sync` 监听 ConfigMap 原子热更新 Envoy 文件 RDS 路由并上报加载状态 |
| **OSS CSI 存储四组件** | `deploy/oss/`<br>`deploy/oss-public/` | `default` (`csi-controller-oss` / `csi-plugin-oss`)<br>`ack-csi-fuse` (FUSE Pod) | Controller 1 副本<br>Node Plugin DaemonSet<br>每卷 1 个 FUSE Pod | **生产唯一存储底座（OSS + ossfs 1.0）**；支持独立工作区静态 PV（`/workspaces/<ws>`，RWX，Retain）、公共共享卷（`global-oss-share-pvc`）与 ConfigMap 挂载 |
| **数据迁移服务** | `cmd/migrate-server/`<br>`cmd/oss-migrate-server/` | `default` | `migrate-server` DaemonSet (`:30080`)<br>`oss-migrate-server` Deploy (`:30081`) | `migrate-server` 负责节点 LocalPath→OSS 迁移与安全清理；`oss-migrate-server` 负责 OSS→OSS 跨前缀/跨 Bucket 迁移，均内置独立 Web 控制台与安全防覆盖语义 |
| **可观测性与诊断工具** | `deploy/prometheus/`<br>`deploy/grafana/`<br>`hack/debug-workspace-startup.sh` | 集群内/外 Prometheus + Grafana | ServiceMonitor / Scrape / 13 面板看板 | 监控工作空间规模、Running 实时与历史峰值、Reconcile 耗时与队列水位；提供停→启全链路三段耗时一键采集脚本 |

---

## 核心特性与设计边界

- **声明式生命周期与休眠语义**：
  - `spec.stopped=true`：Operator 将 Deployment 副本置为 `0`（`Stopped`），释放算力并保留存储。
  - `spec.idleTimeout`：自 `status.lastActiveTime` 起超过该时长后缩容为 `0`（`Sleeping`），并附带 `0~30s` 确定性抖动防惊群。**注意**：`lastActiveTime` 仅在创建、API 唤醒或状态从非 Running 切入 Running 时更新，**并非**实时流量闲置检测。
  - 省略 `idleTimeout`：除非手动停止，否则副本保持为 `1`。
- **存储底座定版（OSS + ossfs 1.0）**：
  - 生产统一锁定 **OSS 对象存储卷 + ossfs 1.0**（`StorageClass: alicloud-oss`，`fuseType: ossfs`），禁用 `ossfs2`（随机写不适用）与 `direct`。
  - Operator 自动为每个 Workspace 创建静态 PV（`<ws>-pv`，`/workspaces/<ws>`，`ReadWriteMany`，`Retain`）与 PVC（`<ws>-pvc`），且**不设置 OwnerReference、不删除存储对象或 OSS 数据**。
  - 支持公共共享卷 `sharedVolumeMounts`、配置文件挂载 `configMapVolumeMounts`、初始化容器 `initContainers` 与在线 PVC 扩容。
  - Local Path、NAS/NFS 已降级为附录备选，`deploy-ack/` 暂不启用。
- **统一出站双防线（`EGRESS_ENABLED=true`）**：
  - 支持 `legacy`（默认，沿用命名空间级共享策略 `workspace-shared-netpol`）、`allowlist`（严格白名单）、`unrestricted`（应急全放开）三种模式。
  - `allowlist` 模式下 **Envoy 管域名（`HTTP_PROXY:3128`，文件 RDS 秒级热更新）+ Calico NetworkPolicy 管 IP/基础服务与默认拒绝 + `egress-guard` iptables 物理兜底防 SSRF**，且内置 DNS TCP+UDP 53、保护网段与代理就绪前置门禁。
  - 增删白名单规则热更新不重启业务 Pod；切换模式会通过 `broadcastPacer` 分批限速滚动重建 Pod。
- **非 Root 运行能力（默认关闭，平滑演进）**：
  - 通过 `--default-run-as-user`（当前默认 `0`，目标 `10001`）与单实例注解 `ai.example.com/run-as-user` 控制。
  - 内置 PV 守卫：仅当 OSS PV 的 `otherOpts` 包含匹配 `uid`/`gid` 时才启用非 Root（`drop ALL`、`allowPrivilegeEscalation=false`），存量旧 PV 自动保持 Root 并上报 `RunAsUserSkipped` 事件，零中断平滑迁移。
- **大规模性能优化（已落地任务包 A & D）**：
  - **Operator**：Informer 缓存全面裁剪（剥离 `managedFields`、Pod `Spec`、Deployment `Template.Spec`），PV/PVC 跳过缓存，`GOMEMLIMIT=3200MiB`（4Gi Limit）；休眠态稳态短路（0 次直连读）；Deployment `ai.example.com/spec-hash` 缓存比对免回源；`RevisionHistoryLimit=0`。
  - **API-Server**：Informer 双层内存物化缓存 + 防抖索引（5 万条分页实测 P99 `2.28ms`），gzip 响应压缩，异步 `202` + SSE `/api/workspaces/events`，Ingress 探活连接复用率 `97.4%`，`batch-restart` 支持 gzip 压缩与 ConfigMap 自动分片。
- **统一入口网关（v1.0.46 已投产）**：
  - 新 Workspace 不再创建 `<ws>-ingress`，`ingress-nginx` 只保留一条 `*.bocomcode` 静态泛域名规则，入口配置规模与用户数脱钩。
  - `workspace-gateway` 4 副本多活，监听 Workspace 与 EndpointSlice，按 Host 查内存路由表并转发 Ready Pod；路由表原子替换，不影响已建立 WebSocket/SSE。
  - 休眠/停止/启动中返回 `503 + Retry-After: 3 + X-Gateway-Reason: backend-not-ready`；按 Workspace 限并发，发布时先摘 readiness 再排空连接。
  - 存量精确 Ingress 优先于泛域名，可分批删除完成迁移；`workspace-gateway-cleanup` 支持 `--phases/--limit/--workspaces` 与 `--rebuild` 回滚。

---

## 目录结构

```text
├── api/v1alpha1/                  # Workspace CRD 定义 (workspace_types.go) 与自动生成代码
├── cmd/
│   ├── main.go                    # workspace-operator 启动入口（缓存裁剪、选主、指标代理、参数解析）
│   ├── api-server/                # API-Server、workspaceCache、batch-restart、egress API、内嵌 portal.html
│   ├── workspace-gateway/         # 统一入口网关（Host 路由、内存路由表、长连接代理、指标）
│   ├── workspace-gateway-cleanup/ # 存量 Ingress 分批清理与回滚重建工具
│   ├── egress-guard/              # 代理 Pod init 容器：iptables 锁死 Envoy (UID 101) 防 SSRF
│   ├── egress-sync/               # 代理 Pod init/sidecar/探针三合一：watch ConfigMap 热更 Envoy 路由
│   ├── migrate-server/            # DaemonSet：节点 LocalPath -> OSS 迁移服务与内嵌控制台
│   └── oss-migrate-server/        # Deployment：OSS -> OSS 迁移服务、CLI 与内嵌控制台
├── internal/
│   ├── controller/                # WorkspaceReconciler 主调谐器、统一出站编排、广播限速、Prometheus 指标与主备代理
│   └── egress/                    # 出站策略模型校验、NetworkPolicy 生成、Envoy RDS 生成、guard 规则、状态观测与预检
├── web/portal/                    # API-Server 控制台前端源码（React 19 + Vite 7 + Tailwind CSS 4 + Zustand）
├── config/                        # Kubebuilder / Kustomize 源清单（CRD、RBAC、manager.yaml、samples）
├── deploy/                        # 生产离线交付包与运维清单
│   ├── install.yaml               # Operator 一键安装清单（由 config/default 生成，勿直接手改）
│   ├── api-server-deploy.yaml     # API-Server 3 副本 + PDB + Service/Ingress + Egress/BatchRestart RBAC
│   ├── ingress-deploy.yaml        # Ingress-Nginx 控制器（Service NodePort 32080/32443 + 高并发调优参数）
│   ├── workspace-gateway-deploy.yaml # 统一入口网关（4副本 + 泛域名 Ingress + Service/PDB/RBAC）
│   ├── production-egress/         # 统一出站生产安装清单（egress-install.yaml 两集群通用、egress-boundary.{old,new}.yaml 各集群网段清单 & legacy 初始配置）
│   ├── oss/ & oss-public/         # 【生产主线】OSS CSI Controller/Plugin/Secret/SC 及公共共享 PV/PVC 模板
│   ├── migrate-server-deploy.yaml # LocalPath -> OSS 迁移 DaemonSet 清单
│   ├── oss-migrate-server-deploy.yaml # OSS -> OSS 迁移 Deployment 清单
│   ├── prometheus/ & grafana/     # ServiceMonitor、Scrape 配置、Recording Rules 与 13 面板 Grafana 看板
│   ├── local/ & nfs/ & nfs-public/# 备选存储清单（仅演练/过渡使用）
│   └── egress-production-inspect.sh # 生产出站只读体检脚本
├── deploy-ack/                    # 阿里云 ACK 参考包（暂不启用）
├── hack/                          # 诊断与辅助脚本（含 debug-workspace-startup.sh 全链路耗时采集脚本）
├── docs/                          # 分类文档中心（架构/设计/参考手册/Runbook/合规，索引见 docs/README.md）
├── test/                          # 端到端测试（Kind E2E）与出站测试夹具
├── Dockerfile*                    # 各组件容器镜像构建文件（operator/api-server/egress-guard/egress-sync/migrate*）
└── Makefile                       # 代码生成、单测、前端构建、跨平台镜像与离线 tar 打包入口
```

---

## 文档地图（快速索引）

> **完整分类索引（含 26 份文档状态与角色入口）**：**[docs/README.md](docs/README.md)**

### 1. 架构总览与生产排障（推荐起点）
- **[生产架构全景与排障实战手册](docs/architecture/production_architecture_and_troubleshooting.md)** — **接手项目与生产值班首选**：含 10+ 架构/状态机/时序/排障决策树图表，覆盖 `workspace-operator`、`api-server`、入站/出站网络、OSS 存储、Agent Pod 与监控全链路排障。
- [系统部署架构与组件职责](docs/architecture/deployment_architecture.md) — 基础组件协作概览。
- [5 万存量与数千并发改造执行方案](docs/design/scale_50k_plan.md) — 大规模瓶颈分析与 A~G 任务包演进路线（A、D 已落地）。
- [统一入口网关设计方案（实施稿）](docs/design/workspace_gateway_design.md) & [裸 Pod 编排评估](docs/design/bare_pod_orchestration_evaluation.md) — 下一阶段路由与计算瘦身设计。

### 2. 使用与接口参考
- [Workspace CRD 参数与状态手册](docs/reference/workspace_user_manual.md) — `Workspace` Spec/Status 字段说明与示例。
- [API-Server 接口调用手册](docs/reference/api_manual.md) — REST API 参数与响应示例。

### 3. 网络与安全专题
- [入站网络流量全路径（外部 → Agent Pod）](docs/architecture/network_flow_external_to_pod.md) — 外层 Nginx、Ingress-Nginx、workspace-gateway 与统一入口路由解析。
- [出站网络与统一白名单架构（Agent Pod → 外部）](docs/architecture/network_flow_pod_to_external.md) — Envoy 正向代理、Calico NetworkPolicy 与 `egress-guard` 防 SSRF 原理。
- [Workspace 非 Root 化迁移 Runbook](docs/runbooks/workspace-nonroot-migration.md) — UID 10001 切换顺序、存量 PV 重建铁律与回滚方案。

### 4. 存储与数据迁移专题
- [存储方案定版结论（权威）](docs/architecture/storage_plan.md) — OSS + ossfs 1.0 选型结论与固定参数。
- [OSS 运行期四组件架构与排障](docs/architecture/oss_storage_architecture.md) — `csi-controller-oss`、`csi-plugin-oss`、FUSE Pod 链路与关闭丢数据风险分析。
- [migrate-server 使用指南（LocalPath → OSS）](docs/reference/migrate-server-guide.md) — DaemonSet 节点级数据迁移与清理。
- [oss-migrate-server 使用指南（OSS → OSS）](docs/reference/oss-migrate-server-guide.md) — OSS 跨前缀/跨 Bucket 同步服务。

### 5. 生产部署、升级与监控 Runbook
- [离线生产部署指南](docs/runbooks/offline_deployment_guide.md) — 从零搭建离线集群（OSS CSI + Ingress + Operator + API-Server；附录含 Local/NFS/ACK）。
- [v1.0.46 升级与网关投产手册](docs/runbooks/releases/v1.0.46-production-runbook.md) — 先部署验收 `workspace-gateway` + 泛域名 Ingress，再升级 Operator v1.0.46。
- [v1.0.45 双集群升级投产手册（已封板）](docs/runbooks/releases/v1.0.45-production-runbook.md) — HA 2 副本升级、门禁 diff checklist 与回退标准流程。
- [统一出站控制投产手册（已封板）](docs/runbooks/releases/egress-production-runbook.md) — 首次安装 `workspace-egress` 与开启接管全步骤。
- [Prometheus 接入手册](deploy/prometheus/README.md) & [Grafana 看板说明](deploy/grafana/README.md) — 监控抓取、指标口径与告警 PromQL。

---

## 开发、构建与部署速查

### 环境要求

- Go `v1.24.6+`（开发/单测）
- Node.js `v20.19+`（仅修改 `web/portal/` 重新构建 `portal.html` 时需要）
- Docker（支持 `--platform linux/amd64` 跨平台构建）
- `kubectl` 与目标 Kubernetes 集群（离线环境节点使用 `containerd` / `ctr`）

### 常用开发与测试命令

```bash
# 修改 api/v1alpha1/*_types.go 或 RBAC/CRD 标记后重新生成
make manifests generate

# 运行格式化、静态检查与全量单元测试（使用 envtest，无需外部集群）
make fmt vet test

# 仅修改前端控制台后，重新构建并嵌入 cmd/api-server/portal.html
make portal

# 从 config/default 重新生成单文件安装清单 deploy/install.yaml
# 注意：永远修改 config/manager/manager.yaml 后再生成，不要直接手改 deploy/install.yaml
make build-installer IMG=workspace-operator:v1.0.45
```

### 构建离线镜像包（生产交付常用）

`Makefile` 内置 `linux/amd64` 构建并自动 `docker save` 到 `deploy/*.tar`：

```bash
# 1. 构建并导出 Operator 镜像 -> deploy/workspace-operator.tar
make workspace-operator VERSION=v1.0.45

# 2. 构建并导出 API-Server 镜像（自动先执行 make portal；无 Node 环境可加 SKIP_PORTAL=1）-> deploy/api-server.tar
make api-server VERSION=v1.0.42

# 3. 按需构建迁移服务镜像 -> deploy/migrate-server.tar / deploy/oss-migrate-server.tar
make migrate-server VERSION=v1.0.0
make oss-migrate-server VERSION=v1.0.0
```

在离线集群节点导入镜像（**必须指定 `-n k8s.io`**，`docker load` 对 kubelet 无效）：

```bash
ctr -n k8s.io images import workspace-operator.tar
ctr -n k8s.io images import api-server.tar
ctr -n k8s.io images ls | grep -E "workspace-operator|api-server"
```

### 部署与卸载概览

> 生产环境首次安装请按 [docs/runbooks/offline_deployment_guide.md](docs/runbooks/offline_deployment_guide.md) 顺序执行；版本升级前**务必先执行 `kubectl diff`** 核对 `EGRESS_ENABLED`、`EGRESS_PROTECTED_CIDRS` 与内存资源值（详见 [docs/runbooks/releases/v1.0.45-production-runbook.md](docs/runbooks/releases/v1.0.45-production-runbook.md)）。

```bash
# 1. 部署 OSS CSI 存储底座（Secret -> Plugin -> Controller -> StorageClass）
kubectl apply -f deploy/oss/secret.yaml
kubectl apply -f deploy/oss/csi-plugin.yaml
kubectl apply -f deploy/oss/csi-controller.yaml
kubectl apply -f deploy/oss/storageclass.yaml

# 2. 部署 Ingress-Nginx 与统一入口网关
kubectl apply -f deploy/ingress-deploy.yaml
kubectl apply -f deploy/workspace-gateway-deploy.yaml

# 3. 部署 Workspace Operator（请先将 deploy/install.yaml 中的 __CLUSTER_PROTECTED_CIDRS__ 替换为本集群实际网段）
kubectl apply -f deploy/install.yaml

# 4. 部署 API-Server & Portal（NodePort 30000 / Ingress launcher.workspace.bocomcode）
kubectl apply -f deploy/api-server-deploy.yaml

# 5. 创建示例 Workspace 验证
kubectl apply -k config/samples/
kubectl get workspaces -A
```

开发环境快速清理：

```bash
kubectl delete -k config/samples/
make undeploy
make uninstall
```

---

## 生产排障快速入口

遇到 Workspace 启动慢、卡 `Starting`、网络不通或存储异常时：

1. **查阅全景排障手册**：[docs/architecture/production_architecture_and_troubleshooting.md](docs/architecture/production_architecture_and_troubleshooting.md)
2. **一键抓取停→启三段耗时与全量证据包**（调度+FUSE 挂载 vs 应用初始化+探针）：
   ```bash
   # 终端 1：启动实时监听
   NS=bocomwork WS=ws-<userId> ./hack/debug-workspace-startup.sh watch
   # 终端 2：执行停止再唤醒后，Ctrl-C 结束终端 1，再采集打包
   NS=bocomwork WS=ws-<userId> ./hack/debug-workspace-startup.sh collect
   ```
3. **快速体检三板斧**：
   ```bash
   kubectl -n agent-deploy-system get pods -o wide                              # Operator & Egress 代理状态
   kubectl -n default get pods -l 'app in (api-server,csi-controller-oss,csi-plugin-oss)' -o wide
   kubectl -n bocomwork get workspaces,pods | head -n 30                        # 业务 Workspace 状态
   ```

---

## 开源协议

Copyright 2026.

本项目遵循 Apache 2.0 开源协议。详情参见 [LICENSE](http://www.apache.org/licenses/LICENSE-2.0)。
