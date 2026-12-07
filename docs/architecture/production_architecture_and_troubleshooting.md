# agent-deploy 生产架构全景与排障实战手册

> **文档定位**：面向**新接手项目的研发/运维工程师**与**生产值班排障人员**的总纲级手册。  
> **覆盖范围**：系统全景架构、Kubernetes 对象拓扑、**Workspace Operator**、**API-Server & Portal**、**入站/出站网络（Ingress + 统一出站 Envoy/NetworkPolicy/Guard）**、**OSS CSI + ossfs 1.0 存储与数据迁移**、**Agent Pod 生命周期**、**Prometheus/Grafana 可观测性** 以及 **生产发布红线与应急回退**。  
> **代码基线**：基于当前仓库主干（`workspace-operator:v1.0.46` + `workspace-gateway:v0.1.0` + `api-server:v1.0.42`，已合入统一入口网关、5 万级规模优化任务包 A & D 及 `EGRESS_ENABLED=true` 统一出站能力）源码与部署清单逐行核对编写。

---

## 目录

- [1. 项目全景与交接必读（30 分钟建立系统心智模型）](#1-项目全景与交接必读30-分钟建立系统心智模型)
  - [1.1 系统全景架构图](#11-系统全景架构图)
  - [1.2 Kubernetes Namespace 与核心对象拓扑](#12-kubernetes-namespace-与核心对象拓扑)
  - [1.3 全量组件、镜像、端口与 RBAC 总览表](#13-全量组件镜像端口与-rbac-总览表)
  - [1.4 接手必知的 10 个“反直觉”线上机制与历史差异](#14-接手必知的-10-个反直觉线上机制与历史差异)
- [2. 生产故障应急分诊总图与排障黄金流程](#2-生产故障应急分诊总图与排障黄金流程)
  - [2.1 总控故障分诊决策树](#21-总控故障分诊决策树)
  - [2.2 60 秒全集群健康巡检命令集](#22-60-秒全集群健康巡检命令集)
  - [2.3 一键采集工具：debug-workspace-startup.sh 实战](#23-一键采集工具debug-workspace-startupsh-实战)
- [3. Workspace Operator 深度架构与排障实战](#3-workspace-operator-深度架构与排障实战)
  - [3.1 Workspace 生命周期状态机](#31-workspace-生命周期状态机)
  - [3.2 Reconcile 核心调谐流程与快慢路径](#32-reconcile-核心调谐流程与快慢路径)
  - [3.3 Watch/Predicate、缓存裁剪、HA 选主与指标代理](#33-watchpredicate缓存裁剪ha-选主与指标代理)
  - [3.4 关键启动参数、环境变量与注解清单](#34-关键启动参数环境变量与注解清单)
  - [3.5 Operator 生产高频故障排查手册](#35-operator-生产高频故障排查手册)
- [4. API-Server 与 Portal 控制台深度架构与排障实战](#4-api-server-与-portal-控制台深度架构与排障实战)
  - [4.1 内部架构与双层缓存数据流](#41-内部架构与双层缓存数据流)
  - [4.2 HTTP 路由权限边界与核心机制](#42-http-路由权限边界与核心机制)
  - [4.3 API-Server 生产高频故障排查手册](#43-api-server-生产高频故障排查手册)
- [5. 网络体系深度架构与排障实战（入站 + 出站双防线）](#5-网络体系深度架构与排障实战入站--出站双防线)
  - [5.1 入站链路（外部 → 外层 Nginx → Ingress-Nginx → workspace-gateway → Agent Pod）](#51-入站链路外部--外层-nginx--ingress-nginx--workspace-gateway--agent-pod)
  - [5.2 入站网络生产高频故障排查手册](#52-入站网络生产高频故障排查手册)
  - [5.3 出站链路（统一出站白名单：Envoy + NetworkPolicy + egress-guard）](#53-出站链路统一出站白名单envoy--networkpolicy--egress-guard)
  - [5.4 出站网络生产高频故障排查手册](#54-出站网络生产高频故障排查手册)
- [6. 存储体系深度架构与排障实战（OSS CSI + ossfs 1.0 + 数据迁移）](#6-存储体系深度架构与排障实战oss-csi--ossfs-10--数据迁移)
  - [6.1 OSS 四组件架构与启停数据链路](#61-oss-四组件架构与启停数据链路)
  - [6.2 静态 PV/PVC、共享卷、ConfigMap 挂载与非 Root 守卫](#62-静态-pvpvc共享卷configmap-挂载与非-root-守卫)
  - [6.3 存储生产高频故障排查手册](#63-存储生产高频故障排查手册)
  - [6.4 数据迁移服务排障速查（migrate-server / oss-migrate-server）](#64-数据迁移服务排障速查migrate-server--oss-migrate-server)
- [7. Agent Pod 全生命周期深度排障实战](#7-agent-pod-全生命周期深度排障实战)
  - [7.1 Agent Pod 规格解剖与三段启动耗时定位](#71-agent-pod-规格解剖与三段启动耗时定位)
  - [7.2 Agent Pod 生产高频故障排查手册](#72-agent-pod-生产高频故障排查手册)
- [8. 可观测性（Prometheus / Grafana）、投产红线与应急回退](#8-可观测性prometheus--grafana投产红线与应急回退)
  - [8.1 核心指标口径、PromQL 告警与常见踩坑](#81-核心指标口径promql-告警与常见踩坑)
  - [8.2 生产升级门禁红线与安全回退手册](#82-生产升级门禁红线与安全回退手册)
- [附录：生产值班只读排障命令速查卡](#附录生产值班只读排障命令速查卡)

---

## 1. 项目全景与交接必读（30 分钟建立系统心智模型）

`agent-deploy` 本质上是一套 **Kubernetes 原生的云端 Agent 工作空间（Workspace-as-a-Service）编排与治理平台**。每个用户的云端开发环境/Agent 实例抽象为一个 `Workspace` CR（`ai.example.com/v1alpha1`），底层由 4 条相对独立又紧密协作的链路组成：

1. **控制面（Control Plane）**：`api-server` 接管前端 Portal 与外部系统请求，操作 `Workspace` CR 和出站配置 `ConfigMap`；`workspace-operator` 监听变更并调谐出所有底层 K8s 子资源（PV/PVC、Deployment、Service、NetworkPolicy；统一网关模式跳过单 Workspace Ingress）。
2. **入站数据面（Inbound Data Plane）**：浏览器/WebIDE 请求**不经过 API-Server**，而是经由「外层生产 Nginx → `ingress-nginx-controller`（唯一泛域名规则） → `workspace-gateway` → Agent Pod」。
3. **出站数据面（Outbound Data Plane）**：Agent Pod 访问外部大模型 API 或内网服务时，经由「`HTTP_PROXY` → 共享 Envoy 代理（+ `egress-guard` iptables 防 SSRF）」与「Calico NetworkPolicy 默认拒绝/白名单」双防线。
4. **持久化存储面（Storage Plane）**：生产唯一方案为 **OSS 对象存储 + ossfs 1.0**，没有独立的后台同步进程，数据经「Agent Pod `/workspace` → 内核 FUSE → `ack-csi-fuse` 命名空间内的独立 FUSE Pod（ossfs 1.0）→ OSS Bucket」。

### 1.1 系统全景架构图

```mermaid
flowchart TB
    subgraph Clients["外部入口层"]
        Browser["开发者浏览器 / WebIDE\nHTTP / WebSocket / SSE"]
        OpsUser["管理员 / 业务平台\nPortal / REST API"]
    end

    subgraph Gateway["网关与入站数据面"]
        OuterNginx["外层生产 Nginx (集群外)\n1. Cookie oa -> Host: ws-{user}.bocomcode\n2. X-Canary 灰度路由 (老/新集群)"]
        IC["ingress-nginx-controller\nns: ingress-nginx, 2副本\nService NodePort :32080/:32443"]
        WSGW["workspace-gateway\nns: agent-deploy-system, 4副本\n:8080 入口 / :9090 ops\nHost -> 内存路由表 -> PodIP"]
    end

    subgraph CtrlPlane["控制面 (不承载业务数据流)"]
        APISrv["api-server (ns: default, 3副本)\n:3000 / NodePort 30000\nInformer 本地缓存 + SSE + Portal + 批量重启"]
        K8sAPI[("Kubernetes API Server\n& etcd")]
        Operator["workspace-operator\nns: agent-deploy-system, 2副本 HA\nLeader Election + 缓存裁剪 + 指标代理"]
        EgressCM["ConfigMaps (agent-deploy-system)\nworkspace-egress-config / history / boundary"]
    end

    subgraph Compute["Agent 计算面 (ns: bocomwork)"]
        Deploy["Deployment: {ws}-deploy\nStrategy: Recreate, RevHistory: 0"]
        Pod["Agent Workspace Pod\n可选 Kata MicroVM / 非Root 10001\nStartupProbe 60s / ReadinessProbe 2s"]
    end

    subgraph Outbound["出站双防线 (Pod -> 外部/内网)"]
        NetPol["Calico NetworkPolicy\nworkspace-egress-v1 (allowlist)\nworkspace-shared-netpol (legacy)"]
        EgressSvc["Service: workspace-egress:3128\nns: agent-deploy-system"]
        EgressPod["workspace-egress Pod (2副本)\ninit: egress-guard (iptables UID 101)\ninit: initialize-config\nmain: Envoy :3128 (admin :9901)\nsidecar: egress-sync (:9902)"]
        ExtAPI["外部 LLM API / 白名单内网服务"]
    end

    subgraph Storage["OSS CSI + ossfs 1.0 存储四组件"]
        CSICtrl["csi-controller-oss (ns: default, 1副本)\nAttach/Detach & 启停 FUSE Pod"]
        CSIPlugin["csi-plugin-oss (ns: default, DaemonSet)\nNodePublish bind-mount"]
        FusePod["ossfs 1.0 FUSE Pod\nns: ack-csi-fuse (每卷1个)"]
        OSS[("OSS Bucket\n/workspaces/{ws}\n/shared-assets")]
    end

    subgraph ObsMig["可观测性与迁移工具"]
        Prom["Prometheus & Grafana\n抓取 :8080/metrics"]
        Mig["migrate-server (DaemonSet :30080)\noss-migrate-server (Deploy :30081)"]
    end

    Browser -->|"GET/WS /bocomwork/ws/{user}/"| OuterNginx
    OuterNginx -->|"Host: ws-{user}.bocomcode"| IC
    IC -->|"静态泛域名 *.bocomcode"| WSGW
    WSGW -->|"EndpointSlice/Pod Ready 过滤"| Pod

    OpsUser -->|"Portal / API"| APISrv
    APISrv <-->|"Informer Watch + 写 CR/CM"| K8sAPI
    Operator <-->|"Watch & Reconcile"| K8sAPI
    APISrv -.->|"读/写 policy.json"| EgressCM
    WSGW -.->|"Watch Workspace + EndpointSlice/Pod"| K8sAPI
    Operator -.->|"Watch 策略 & 编排子资源"| Deploy
    Deploy --> Pod

    Pod -->|"路径A: HTTP_PROXY :3128"| EgressSvc --> EgressPod
    Pod -->|"路径B: 直连 IP/DNS/基础服务"| NetPol
    EgressCM -.->|"watch 热更 routes.json"| EgressPod
    EgressPod -->|"白名单放行 + guard 禁内网"| ExtAPI
    NetPol -->|"匹配放行 / 否则丢包"| ExtAPI

    Pod ---|"内核 FUSE (/workspace)"| FusePod
    CSICtrl -.->|"创建/删除"| FusePod
    CSIPlugin -.->|"bind-mount /run/fuse.ossfs"| Pod
    FusePod <-->|"异步缓存上传/下载"| OSS

    Operator -->|"HTTP :8080"| Prom
    Mig -->|"ossutil 数据迁移"| OSS
```

### 1.2 Kubernetes Namespace 与核心对象拓扑

排查问题时，**先记住资源都在哪个命名空间**，能省去一半定位时间：

```mermaid
flowchart LR
    subgraph NS_SYS["Namespace: agent-deploy-system (核心控制与出站)"]
        MGR["Deploy: agent-deploy-controller-manager (2副本)"]
        GWD["Deploy & Svc: workspace-gateway (4副本)\nIngress: workspace-unified-wildcard-ingress"]
        LEASE["Lease: fcd9fd4d.example.com (选主锁)"]
        MSVC["Svc: agent-deploy-controller-manager-metrics-service (:8080)"]
        EGRP["Deploy & Svc: workspace-egress (2副本, :3128)"]
        ECM["CM: workspace-egress-config\nCM: workspace-egress-history\nCM: workspace-egress-boundary"]
    end

    subgraph NS_DEF["Namespace: default (API、CSI 与迁移)"]
        API["Deploy: api-server (3副本, PDB min=1)\nSvc: api-server-svc (NodePort 30000)\nIngress: api-server-ingress"]
        BCM["CM: api-server-batch-restart\nCM: api-server-batch-restart-shard-0..N"]
        CSIC["Deploy: csi-controller-oss (1副本)"]
        CSIP["DaemonSet: csi-plugin-oss (每节点1个)"]
        OSECRET["Secret: oss-secret (akId / akSecret)"]
        SHPVC["PVC: global-oss-share-pvc (静态共享卷)"]
        MIGS["DS: migrate-server (:30080)\nDeploy: oss-migrate-server (:30081)"]
    end

    subgraph NS_ING["Namespace: ingress-nginx (入站网关)"]
        INGC["Deploy: ingress-nginx-controller (2副本, NodePort :32080)\nSvc: ingress-nginx-controller (NodePort 32080/32443)"]
        INGCM["CM: ingress-nginx-controller"]
    end

    subgraph NS_FUSE["Namespace: ack-csi-fuse (存储数据面)"]
        FPOD["Pods: ossfs FUSE Pod (每个挂载卷1个)\nSA: csi-fuse-ossfs"]
    end

    subgraph NS_BIZ["Namespace: bocomwork (业务租户主命名空间)"]
        WSCR["Workspace CR: ws-{userId}"]
        WSD["Deployment: ws-{userId}-deploy\nPod: ws-{userId}-deploy-xxx"]
        WSN["Svc: ws-{userId}-svc (Phase 1 数据源)\n新 Workspace 不再创建 {ws}-ingress"]
        WSPVC["PVC: ws-{userId}-pvc (RWX, 无OwnerRef)"]
        WSNP["Shared NetPols:\nworkspace-shared-netpol\nworkspace-egress-v1\nworkspace-shared-ingress\nworkspace-egress-unrestricted"]
    end

    subgraph CLUSTER["Cluster-Scoped (集群级对象)"]
        CRD["CRD: workspaces.ai.example.com"]
        SC["StorageClass: alicloud-oss"]
        PV["PV: ws-{userId}-pv (Retain, /workspaces/ws-{userId})\nPV: global-oss-share-pv (/shared-assets)"]
        CSID["CSIDriver: ossplugin.csi.alibabacloud.com (attachRequired=true)"]
        VWH["ValidatingWebhook: ingress-nginx-admission"]
    end

    NS_SYS -.-> NS_BIZ
    NS_DEF -.-> NS_SYS
    NS_DEF -.-> NS_FUSE
    NS_ING -.-> NS_BIZ
    NS_BIZ -.-> CLUSTER
    NS_FUSE -.-> CLUSTER
```

### 1.3 全量组件、镜像、端口与 RBAC 总览表

| 组件 | Namespace | 控制器 / 副本 | 生产镜像（基线） | 端口与探针 | ServiceAccount / 关键 RBAC |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **Workspace Operator** | `agent-deploy-system` | Deploy `agent-deploy-controller-manager`（2 副本，硬反亲和，`maxSurge: 0`） | `workspace-operator:v1.0.46` | `:8080/metrics`（明文 HTTP）<br>`:8081/healthz`, `/readyz` | SA `agent-deploy-controller-manager`；ClusterRole `agent-deploy-manager-role` + Role `agent-deploy-leader-election-role`（含本 ns ConfigMap 写权限） |
| **Workspace Gateway** | `agent-deploy-system` | Deploy `workspace-gateway`（4 副本，PDB `minAvailable: 2`） | `workspace-gateway:v0.1.0` | 入口 `:8080`<br>Ops `:9090/metrics,/readyz,/healthz` | SA `workspace-gateway`；可读 Workspace/Pod/EndpointSlice，转发目标仅来自内存路由表 |
| **API-Server** | `default` | Deploy `api-server`（3 副本，PDB `minAvailable: 1`） | `api-server:v1.0.42`（内嵌 `portal.html`） | `:3000` / NodePort `30000`<br>Live: `/health`<br>Ready: `/healthz`（缓存就绪） | SA `api-server-sa`；ClusterRole `api-server-clusterrole` + Role `api-server-egress` (`agent-deploy-system`) + Role `api-server-batch-restart` (`default`) |
| **Ingress Controller** | `ingress-nginx` | Deploy `ingress-nginx-controller`（2 副本，Pod 网络，反亲和） | `ingress-nginx/controller` | Service NodePort `32080` / `32443`<br>Webhook `:8443`<br>Health `:10254/healthz` | SA `ingress-nginx`；ValidatingWebhook `ingress-nginx-admission`（`failurePolicy: Fail`） |
| **Egress Proxy** | `agent-deploy-system` | Deploy `workspace-egress`（2 副本） | init `workspace-egress-guard:v1.0.1`<br>init/sync `api-server:v1.0.42`<br>main `envoyproxy/envoy:v1.40.2` | Proxy `:3128`<br>Envoy Admin `127.0.0.1:9901`<br>Sync Ready `127.0.0.1:9902/ready` | SA `workspace-egress`（关闭自动挂载，仅 `sync` 挂载 projected `api-token`）；Role `workspace-egress-sync` |
| **OSS CSI Controller** | `default` | Deploy `csi-controller-oss`（1 副本） | `acs/csi-plugin:v1.36.2`<br>`csi-attacher:v4.4.3` | Unix Socket `/csi/csi.sock` | SA `csi-oss-admin`（ClusterRole 管理 `pods`/`volumeattachments`/`secrets`/`leases`） |
| **OSS CSI Node Plugin** | `default` | DaemonSet `csi-plugin-oss`（每节点 1 个，`hostNetwork`/`hostPID`） | `acs/csi-plugin:v1.36.2`<br>`csi-node-driver-registrar:v2.8.0` | `/var/lib/kubelet/csi-plugins/ossplugin.csi.alibabacloud.com/csi.sock` | SA `csi-oss-admin`；`privileged: true`；`/var/lib/kubelet` & `/run/fuse.ossfs` `Bidirectional` |
| **ossfs FUSE Pod** | `ack-csi-fuse` | 每挂载卷动态建 1 个 Pod | `acs/csi-ossfs:v1.91.11.ack.1-f3157f4` | 内核 FUSE 挂载到宿主机 `/run/fuse.ossfs/...` | SA `csi-fuse-ossfs` |
| **migrate-server** | `default` | DaemonSet `migrate-server`（每节点 1 个） | `migrate-server:<ver>`（含 `ossutil v1.7.19`） | `:3000` / NodePort `30080` (`externalTrafficPolicy: Local`) | SA `migrate-server-sa`（ClusterRole 读节点/删本地存储 CR/PVC/PV） |
| **oss-migrate-server** | `default` | Deploy `oss-migrate-server`（1 副本） | `oss-migrate-server:<ver>`（含 `ossutil v1.7.19`） | `:3000` / NodePort `30081` | 无 K8s API 依赖，读取 `default/oss-secret` |

### 1.4 接手必知的 10 个“反直觉”线上机制与历史差异

新手接手最容易因为“凭经验猜测”走弯路，以下 10 条全部经过源码逐行核实：

1. **`idleTimeout` 不是“无流量闲置检测”**：Operator **不监听 Ingress 流量**，只看 `now > status.lastActiveTime + spec.idleTimeout`（加 0~30s 确定性抖动）。`lastActiveTime` 仅在首次初始化、API 唤醒/更新、或 Phase 从非 Running 切入 Running 时刷新。用户一直在浏览器里用着，到了固定窗口时间依然会休眠。
2. **Workspace 永远不会自动变成 `Failed` 状态**：尽管 CRD 枚举里定义了 `Failed` 和 `status.conditions`，但**控制器代码从未写过 `Phase = Failed`，也从未写过 `Conditions`**。Pod 镜像拉取失败、OOM、挂载卡死、调度失败时，Workspace 会一直停在 **`Starting`**（PVC 创建报错时停在 **`Pending`**）。
3. **删除 Workspace 不会删 PV/PVC/OSS 数据**：Operator 刻意不对 PVC/PV 设置 `OwnerReference`，且会主动剥离旧版遗留的 `ai.example.com/workspace-cleanup` Finalizer。删除 CR 只级联清理 Deployment/Service/Ingress，用户数据永久保留。
4. **改注解 `ai.example.com/run-as-user` 不会立刻触发 Reconcile**：`workspacePredicate` 过滤掉了所有纯注解变更和多数状态变更；只放行 `Generation`、`DeletionTimestamp`、`Finalizers`、`Labels`、`Status.LastActiveTime` 变更。修改注解后必须等下一次修改模板的调谐（如停→启）才会生效。
5. **单 Workspace 级 `spec.networkPolicy.{blockedCIDRs,allowedCIDRs,allowedNamespaces}` 已废弃且被忽略**：当前采用**命名空间级共享策略**，单实例自定义规则会触发 Warning 事件 `NetworkPolicyOverridden` 并被忽略；全局例外请用 `NETPOL_ALLOWED_NAMESPACES`（legacy）或统一出站白名单（allowlist）。
6. **`deploy/install.yaml` 里的 `EGRESS_ENABLED` 必须与线上一致，且 `__CLUSTER_PROTECTED_CIDRS__` 是刻意留的占位符**：直接拿未替换的模板或旧版 `install.yaml` 执行 `kubectl apply` 会导致**静默关闭出站接管**或所有 allowlist 调谐报错。
7. **`workspace-operator` 缓存里的 Deployment 没有容器 Spec**：为了压降 5 万存量下的内存，Informer 缓存会剥离 Pod `Spec` 和 Deployment `Template.Spec`（仅留 `spec-hash` 注解与 `SecurityContext`）。任何修改 Deployment 的逻辑必须经由 `APIReader` 直连回源。
8. **入口已收敛为统一网关，计算仍是 Deployment 模式**：`workspace-gateway` 与静态泛域名 Ingress 已投产；新 Workspace 不再创建独立 Ingress，存量 Ingress 需分批清理。Phase 1 仍保留 Service/EndpointSlice 作为网关数据源；Phase 2 去 Service 化尚未实施。
9. **`api-server` 文档与实际代码的三处差异**：
   - `docs/reference/api_manual.md` 写 `/api/workspaces*` 受登录鉴权保护，但实际代码仅对 `/api/egress/*` 和 `/api/workspaces/batch-restart` 启用 `requireAuth`，普通 `/api/workspaces*` 均为公开接口；
   - 文档写创建/唤醒轮询超时 90s，实际代码 `WORKSPACE_POLL_TIMEOUT` 默认 **30s**（Ingress `proxy-read-timeout` 为 90s）；
   - 文档写缓存 1 分钟 resync，实际代码已放宽至 **15 分钟**。
10. **关闭 Workspace 存在极短的异步刷盘丢尾风险**：Workspace Pod 的 `terminationGracePeriodSeconds` 仅为 **2 秒**，且没有 `preStop` 执行 `sync`，而 `ossfs 1.0` 为异步上传；大文件未关闭或仍在后台上传时立即点“停止”，可能丢失尾部数据。

---

## 2. 生产故障应急分诊总图与排障黄金流程

线上收到报障后，**切忌盲目重启 Pod 或直接翻海量日志**。按下面决策树，先定界（控制面 vs 入站面 vs 出站面 vs 存储面 vs 业务容器），再进入对应章节精准排查。

### 2.1 总控故障分诊决策树

```mermaid
flowchart TD
    Start["收到线上故障报告"] --> Q1{"用户能打开 Portal\n或调用 API 吗？"}

    Q1 -->|"否：502/503/504/401/页面异常"| A1["定界：API-Server / Ingress\n跳转第 4 章 & 5.2 节"]
    Q1 -->|"是"| Q2{"Workspace CR 状态\n(kubectl get ws) 是什么？"}

    Q2 -->|"长时间 Pending"| B1["定界：PVC 未创建/未绑定\n或 Operator 调谐阻塞\n跳转第 3.5 & 6.3 节"]
    Q2 -->|"长时间 Starting"| Q3{"看 Pod 状态\n(kubectl describe pod)"}
    Q2 -->|"Stopped / Sleeping"| B2["正常缩容状态 (replicas=0)\n查是否命中 idleTimeout\n或被批量重启/手动停止"]
    Q2 -->|"Running"| Q4{"具体故障现象是什么？"}

    Q3 -->|"Pending / FailedScheduling"| C1["节点资源不足 / 亲和性 / Kata\n跳转第 7.2 节"]
    Q3 -->|"ContainerCreating / FailedMount"| C2["定界：OSS CSI / FUSE Pod\n跳转第 6.3 节"]
    Q3 -->|"ImagePullBackOff / CrashLoop / OOM"| C3["镜像未导入(-n k8s.io) / 非Root权限\n/ 启动探针 60s 误杀 / OOM\n跳转第 7.2 节"]
    Q3 -->|"Running 但 0/1 Ready"| C4["应用初始化慢 /health 超时\n或 ossfs I/O 卡顿\n跑 debug-workspace-startup.sh"]

    Q4 -->|"浏览器访问 400/404/502/503/断连"| D1["定界：入站网络\n外层 Nginx / Ingress-Nginx / Service\n跳转第 5.2 节"]
    Q4 -->|"Agent 调大模型/外部API/DNS 不通"| D2["定界：出站网络\nEnvoy 403/503 / NetPol 丢包 / Guard\n跳转第 5.4 节"]
    Q4 -->|"读写 /workspace 报错/卡顿/权限拒绝"| D3["定界：OSS 存储与 FUSE\nENOTCONN / UID 10001 / /tmp 满\n跳转第 6.3 节"]
    Q4 -->|"创建/唤醒接口超时 504"| D4["定界：API 探活失败或冷启动 >30s\n查 api-server 日志 Ingress probe\n跳转第 4.3 节"]
```

### 2.2 60 秒全集群健康巡检命令集

值班接手故障时，直接按序跑完以下只读命令即可拼出全集群健康画像：

```bash
# 1. 确认当前集群上下文（多集群环境防误判！）
kubectl config current-context

# 2. 核心控制面 & 出站代理健康度（Operator 2副本反亲和 + workspace-egress 2副本）
kubectl -n agent-deploy-system get deploy,pods -o wide
kubectl -n agent-deploy-system top pods

# 3. API-Server & OSS CSI 控制面/节点面健康度
kubectl -n default get deploy api-server csi-controller-oss -o wide
kubectl -n default get ds csi-plugin-oss -o wide
kubectl -n default get pods -l 'app in (api-server,csi-controller-oss,csi-plugin-oss)' -o wide

# 4. 入站网关健康度（注意观察内存是否逼近限额、有无频繁重启）
kubectl -n ingress-nginx get deploy,pods -o wide
kubectl -n ingress-nginx top pods

# 5. 存储 FUSE Pod 异常巡检（只看非 Running/Ready 的异常卷）
kubectl -n ack-csi-fuse get pods --no-headers | grep -v '1/1.*Running' | head -n 30

# 6. 业务 Workspace 状态分布统计（快速发现大量 Starting/Pending）
kubectl -n bocomwork get workspaces --no-headers | awk '{print $2}' | sort | uniq -c

# 7. 最近 15 分钟 Warning 事件总览
kubectl -n bocomwork get events --field-selector type=Warning --sort-by=.lastTimestamp | tail -n 30
kubectl -n agent-deploy-system get events --field-selector type=Warning --sort-by=.lastTimestamp | tail -n 20
```

### 2.3 一键采集工具：`debug-workspace-startup.sh` 实战

针对生产最常见的 **“工作空间唤醒慢、卡在 Starting、偶发超时 504”** 问题，仓库内置了 `hack/debug-workspace-startup.sh`，能自动拆解 **T1(创建) → T2(容器启动) → T3(Ready)** 三段耗时并打包全链路证据（事件、Pod、PV/PVC、FUSE Pod、节点 `csi-plugin` 日志、`/health` 实测延迟）：

```bash
# 终端 1：开启实时观测（自动按 label 发现重建后的新 Pod，不刷屏）
NS=bocomwork WS=ws-9526043 ./hack/debug-workspace-startup.sh watch

# 终端 2：执行一次停止再唤醒（控制台点击或 kubectl patch）
# 待 Pod Ready 或确认卡死后，在终端 1 按 Ctrl-C 结束监听

# 终端 2：采集不会过期的全量快照并打包 .tgz（输出在 /tmp/ws-startup-debug/）
NS=bocomwork WS=ws-9526043 ./hack/debug-workspace-startup.sh collect
```

**如何看懂 `SUMMARY.txt`（最关键的三行）**：
- **`T1 创建 -> T2 容器启动` 很长（>10s）**：瓶颈在 **K8s 调度 / 镜像拉取 / OSS FUSE Pod 创建与 NodePublish 挂载** → 看同目录 `events-fuse.log`、`fuse-pod.log`、`csi-plugin.log`。
- **`T2 启动 -> T3 就绪` 很长（>15s）**：瓶颈在 **容器内应用启动、`postStartScript`、或 Startup/Readiness 探针慢** → 看 `app.log`、`health-probe.txt`。
- **`restartCount > 0`**：容器被 **StartupProbe（~60s）或 OOMKilled** 杀过重启，总时长是多次累加 → 必看 `app.previous.log` 与 `lastTerminatedReason`。

---

## 3. Workspace Operator 深度架构与排障实战

`workspace-operator`（Deployment `agent-deploy-system/agent-deploy-controller-manager`）是整套系统的大脑。它以**2 副本高可用**运行（1 主 1 备，仅 Leader 干活，Standby 热备 Informer 缓存）。

### 3.1 Workspace 生命周期状态机

```mermaid
stateDiagram-v2
    [*] --> Pending : 创建 Workspace CR<br/>初始化 Phase=Pending 与 LastActiveTime
    Pending --> Starting : 创建静态 PV/PVC + Deployment(1)<br/>+ Service + Ingress + NetPol
    Starting --> Running : ReadyReplicas > 0<br/>记录 PodName / StartedAt / LastActiveTime
    Running --> Sleeping : 超过 LastActiveTime + idleTimeout (+0~30s抖动)<br/>Patch Deployment replicas=0
    Running --> Stopped : spec.stopped=true<br/>Patch Deployment replicas=0
    Starting --> Stopped : spec.stopped=true
    Starting --> Sleeping : idleTimeout 到期
    Sleeping --> Starting : API 唤醒 (刷新 LastActiveTime)<br/>Deployment replicas=1
    Stopped --> Starting : API 启动 (stopped=false + 刷新 LastActiveTime)<br/>Deployment replicas=1
    Running --> [*] : 删除 CR (级联删 Deploy/Svc/Ingress，保留 PV/PVC/OSS)
    Sleeping --> [*] : 删除 CR (保留存储)
    Stopped --> [*] : 删除 CR (保留存储)

    note right of Starting
        重要陷阱：控制器永不写入 Phase=Failed！
        镜像拉取失败 / FailedMount / CrashLoop / OOM
        都会一直停留在 Starting
    end note
```

### 3.2 Reconcile 核心调谐流程与快慢路径

为支撑 5 万存量不压垮 K8s API Server，Operator 在 v1.0.45（任务包 A）引入了**休眠稳态短路**与 **`spec-hash` 缓存比对**，将绝大多数调谐压到 **0 次直连 API 读**：

```mermaid
flowchart TD
    R0["Reconcile(req) 触发\n计时 workspace_reconcile_duration_seconds"] --> R1["从本地 Informer 缓存 Get Workspace"]
    R1 -->|"NotFound"| R_GONE["清理内存相位计数\n尝试清理命名空间共享 NetPol\n(不计入耗时直方图)"]
    R1 -->|"DeletionTimestamp 非空"| R_DEL["移除遗留 finalizer\n清理相位计数 & 共享 NetPol\n(不删 PV/PVC/OSS)"]
    R1 -->|"正常存活"| R2["初始化 Phase=Pending & LastActiveTime\nbocomwork 命名空间自动补 oa 标签"]

    R2 --> R3{"Idle 稳态短路检查？\ndesiredReplicas==0 且 Phase/PodName/PVC/Endpoint\n与缓存 Deploy(replicas=0, RunAsUser)全一致"}
    R3 -->|"是 (快路径：0 次直连读)"| R_NET["仅调谐 NetworkPolicy\n更新相位指标并退出"]

    R3 -->|"否"| R4["1. reconcilePVC (直连 APIReader)\nOSS 自动建静态 PV(RWX,Retain) + 绑定 PVC\n检测扩容并同步 PV Capacity"]
    R4 --> R5["2. reconcileDeployment\n先读裁剪后的本地缓存 Deployment"]

    R5 --> R6{"desiredReplicas == 0 ?"}
    R6 -->|"是 (缩容快路径)"| R_SCALE0["直接 MergePatch replicas=0\n绕过 Egress 代理检查 (故障期仍可止血)"]

    R6 -->|"否 (desiredReplicas == 1)"| R7["构建期望 PodSpec (卷/资源/探针/非Root守卫/代理Env)\n计算 SHA-256 spec-hash"]
    R7 --> R8{"缓存 Deploy 的 spec-hash\n副本/策略/标签/SecurityContext 全匹配？"}
    R8 -->|"是 (稳态活跃快路径：0 次回源)"| R_FAST["若 EGRESS_ENABLED=true\n仅确保 NetPol (不直连校验代理)"]
    R8 -->|"否 (新建或漂移慢路径)"| R_SLOW["若 allowlist：执行 Preflight + requireLoadedProxy\nAPIReader 回源拉完整 Deploy\n逐字段 syncDeploymentSpec 后 Update"]

    R_SCALE0 --> R9["3. reconcileService & reconcileIngress\n(直连 APIReader 校验/修复)"]
    R_FAST --> R9
    R_SLOW --> R9
    R9 --> R10["4. reconcileNetworkPolicy\n维护共享策略 & 清理旧模式策略"]
    R10 --> R11["5. 计算 Phase / PodName / StartedAt / RunAsUser\nRetryOnConflict 写回 Status\n若 Running 且配了 idleTimeout 则加 0~30s 抖动 RequeueAfter"]
```

### 3.3 Watch/Predicate、缓存裁剪、HA 选主与指标代理

1. **Watch 与 Predicate（为什么某些变更不触发调谐）**：
   - `Workspace`（`workspacePredicate`）：只放行 `Generation`、`DeletionTimestamp`、`Finalizers`、`Labels`、`Status.LastActiveTime` 变更；**纯 Annotations 变更（含 `ai.example.com/run-as-user`）与其他 Status 字段变更全部忽略**。
   - `Deployment`（`deploymentPredicate`）：只放行 `Status.ReadyReplicas`、`Generation`、`DeletionTimestamp` 变更。
   - `NetworkPolicy`：关闭统一出站时仅 Watch `workspace-shared-netpol`（仅入队字典序最小的 1 个 Workspace）；开启 `EGRESS_ENABLED=true` 后 Watch 全量 NetworkPolicy 并经 `broadcastPacer`（默认每批 500 个、间隔 2s、5s 合并防抖）限速入队。
   - `ConfigMap`：仅缓存 `EGRESS_CONFIG_NAMESPACE`（`agent-deploy-system`），`workspace-egress-config` 变化时全集群广播（经 `broadcastPacer` 限速）。
   - `Service` 与 `Ingress` **不建 Watch**（仅在活跃 Reconcile 时按需回源修复）。
2. **内存裁剪与防 OOM 机制（`cmd/main.go`）**：
   - 全局剥离 `ManagedFields`（省 30%~50% 内存）。
   - `PersistentVolume`、`PersistentVolumeClaim` 加入 `DisableFor`（不进缓存，避免 10 万级存储对象撑爆内存）；`StorageClass` 保留缓存。
   - `Pod` 缓存：仅缓存 `app=workspace`，剥离 `Annotations`、`Spec` 与冗长容器状态，仅留 `Labels`、`DeletionTimestamp`、`Status.{Phase, PodIP, StartTime}`，并建 `metadata.workspace` 索引实现 O(1) 查找。
   - `Deployment` 缓存：仅缓存 `app=workspace`，剥离 `Spec.Template.Spec`（仅保留 `SecurityContext` 给 `status.runAsUser`）与除 `ai.example.com/spec-hash` 外的所有注解。
   - 生产容器配置：`requests: 500m / 1Gi`，`limits: 2 / 4Gi`，配合 **`GOMEMLIMIT=3200MiB`**（约 limits 的 80%），防止冷启动全量 List 触发 cgroup OOMKill。
3. **高可用选主与 `LeaderMetricsProxy`**：
   - 2 副本 + `requiredDuringSchedulingIgnoredDuringExecution` 节点硬反亲和 + `RollingUpdate (maxSurge: 0, maxUnavailable: 1)`。
   - 选主 Lease 名称为 `agent-deploy-system/fcd9fd4d.example.com`。未开启 `LeaderElectionReleaseOnCancel`，主节点滚动替换或异常退出后，备节点需等待 Lease 租约过期（约 15 秒）接管。
   - **指标代理（`metrics_proxy.go`）**：Prometheus 通过 Service VIP / NodePort / SLB 抓取 `:8080/metrics` 时，若流量落到备副本（Standby），备副本会读取 Lease 找到 Leader Pod IP 并反向代理请求（响应头 `X-Metrics-Role: standby`, `X-Metrics-Proxied-To: <leader-pod>`）；若是直连 Pod IP 抓取（如 ServiceMonitor / `role: endpoints`），备副本直接返回自身本地指标防双倍统计。若主备切换期间找不到 Leader，返回 **HTTP 503** 而非返回 0，避免监控出现假掉零悬崖。

### 3.4 关键启动参数、环境变量与注解清单

| 参数 / 环境变量 | 生产默认值 | 作用与排障要点 |
| :--- | :--- | :--- |
| `--leader-elect` | `true` | 开启主备选主（Lease `fcd9fd4d.example.com`） |
| `--metrics-bind-address` / `--metrics-secure` | `:8080` / `false` | 明文 HTTP 暴露 `/metrics`（无需 Token/TLS）；`:8081` 为 `/healthz` & `/readyz`，抓错 8081 会 404 |
| `--default-run-as-user` | `0`（目标迁移值 `10001`） | 全局非 Root UID/GID 开关；为 0 时全量保持镜像默认用户（root） |
| `--max-concurrent-reconciles` | `30` | 调谐并发 Worker 数；队列积压且 API 有余量时可调大 |
| `--kube-api-qps` / `--kube-api-burst` | `300` / `600` | 访问 K8s API Server 的客户端限流上限 |
| `--active-instances-sync-interval` | `15m`（传 0 即用默认） | 全量重算 `workspace_active_instances` 指标的兜底周期 |
| `GOMEMLIMIT` | `3200MiB` | **必须与 `limits.memory` 按 ~80% 同步调整**；4Gi 限额配 800MiB 会导致 GC 狂转 CPU 跑满 |
| `WORKSPACE_DOMAIN` | `bocomcode` | 拼接 `<ws>.<domain>` Ingress Host 与 `status.endpoint` |
| `NETPOL_ALLOWED_NAMESPACES` | `[{"namespace":"monitoring",...,"ports":[4318]}]` | `legacy` 模式下全局出站白名单（如放行 OTLP Collector 4318） |
| `EGRESS_ENABLED` | `"true"` | 统一出站总开关；**严禁在 apply 时意外变回 false/空** |
| `EGRESS_CONFIG_NAMESPACE` | `agent-deploy-system` | **切勿随意改到其他 NS**：Operator 的 ConfigMap 写权限仅来自本命名空间的 `leader-election-role` |
| `EGRESS_PROTECTED_CIDRS` | 各集群独立（旧 9 条 / 新 10 条） | Pod/Service/节点保护网段；模板中为 `__CLUSTER_PROTECTED_CIDRS__`，未替换直接导致 allowlist 报错 |
| `EGRESS_BROADCAST_{BATCH_SIZE,BATCH_INTERVAL,COALESCE}` | `500` / `2s` / `5s` | 出站配置或策略变更时的全量广播限速参数 |
| `USE_HOSTPATH` / `WORKSPACE_DATA_DIR` | 未设置 | **排障注意**：本地非集群运行（`KUBERNETES_SERVICE_HOST` 为空）或误配此变量会静默退化为 HostPath 挂载而非 PVC |

### 3.5 Operator 生产高频故障排查手册

#### 故障 O1：Operator 新 Pod 长期 `Pending` 或滚动升级卡在 `1/2`
- **常见根因**：
  1. 集群可用节点不足 2 个，或第二节点可分配内存 `< 4Gi`（硬反亲和无法调度）。
  2. **线上 UAT 真实踩坑**：有人曾手动给 Operator Deployment 加过 `nodeSelector` 钉死到单节点，升级 2 副本时三向合并保留了 live-only 的 `nodeSelector`，与硬反亲和死锁！
  3. 离线节点漏导镜像导致 `ImagePullBackOff`（`maxSurge: 0` 不会先杀旧 Pod，Rollout 卡住）。
- **排查与定位**：
  ```bash
  kubectl -n agent-deploy-system describe pod -l control-plane=controller-manager
  # 看 Events：若出现 "didn't match pod anti-affinity rules" + "node affinity/selector"
  kubectl -n agent-deploy-system get deploy agent-deploy-controller-manager -o jsonpath='{.spec.template.spec.nodeSelector}'; echo
  ```
- **处置**：确认无特殊绑定原因后移除 `nodeSelector`：
  ```bash
  kubectl -n agent-deploy-system patch deploy agent-deploy-controller-manager --type json \
    -p '[{"op":"remove","path":"/spec/template/spec/nodeSelector"}]'
  ```

#### 故障 O2：Operator 反复 `OOMKilled` 或冷启动 CPU 跑满变慢
- **常见根因**：
  1. `limits.memory` 被错误 apply 回 `1Gi`/`2Gi`（3600+ 用户冷启动实测 2Gi 即 OOM）。
  2. `limits.memory` 调到 `4Gi` 但 `GOMEMLIMIT` 仍停留在 `800MiB`，导致 Go 频繁 GC 吃满 CPU。
  3. 出站模式切换/冷启动未收敛期，30 并发 Worker 触发大列表拷贝（Task E 已知隐患）。
- **排查**：
  ```bash
  kubectl -n agent-deploy-system top pods
  kubectl -n agent-deploy-system get deploy agent-deploy-controller-manager \
    -o jsonpath='{.spec.template.spec.containers[0].resources}{"\n"}{.spec.template.spec.containers[0].env}{"\n"}'
  kubectl -n agent-deploy-system logs <pod> -c manager --previous --tail=100
  ```

#### 故障 O3：两个 Operator Pod 都显示 `failed to acquire lease` 或不干活
- **常见根因**：旧 Leader Pod 正在 Terminating 尚未退出，而未开启 `LeaderElectionReleaseOnCancel`，需等待 Lease 15 秒自然过期；或 `agent-deploy-leader-election-role` 权限异常/apiserver 网络抖动。
- **排查**：
  ```bash
  kubectl -n agent-deploy-system get lease fcd9fd4d.example.com -o yaml
  kubectl -n agent-deploy-system logs -l control-plane=controller-manager -c manager --since=5m | grep -iE "lease|leader|elected"
  # 正常应看到一个 Pod "successfully acquired lease"，另一个 "failed to acquire lease"
  ```

#### 故障 O4：升级或变更后出现“存量 Workspace Pod 被批量重建”
- **常见根因**：
  1. 无意改了 `EGRESS_ENABLED` 或把出站模式从 `legacy` 切成了 `allowlist`/`unrestricted`（模式切换会变更 Pod 标签和代理环境变量，触发重建）。
  2. 无意开启了 `--default-run-as-user=10001` 且存量 PV 已含 uid/gid。
  3. 改动了 `WORKSPACE_DOMAIN` 之外影响 Pod 模板的全局参数导致 `ai.example.com/spec-hash` 全量变化。
- **排查**：
  ```bash
  kubectl -n agent-deploy-system logs -l control-plane=controller-manager -c manager --since=15m | grep -iE "Updating Deployment|spec-hash|egress|run-as-user"
  kubectl -n bocomwork get events --sort-by=.metadata.creationTimestamp | grep -iE "ScalingReplicaSet|Killing" | tail -n 30
  ```
- **止血**：若属于非预期升级事故，**立即按 8.2 节 `rollout undo --to-revision=<基线>` 回退 Operator**。

#### 故障 O5：队列积压、Workspace 唤醒延迟高（Reconcile 慢或报错风暴）
- **排查指标与日志**：
  ```bash
  # 端口转发直接看 Leader 实时指标（备机会自动代理给主）
  kubectl -n agent-deploy-system port-forward svc/agent-deploy-controller-manager-metrics-service 8080:8080 &
  curl -s http://127.0.0.1:8080/metrics | grep -E '^(workqueue_depth|controller_runtime_reconcile_errors_total|workspace_active_instances)'
  # 查高频报错原因
  kubectl -n agent-deploy-system logs -l control-plane=controller-manager -c manager --since=10m | grep -iE "Reconciler error|Failed to|Forbidden|TooManyRequests" | tail -n 50
  ```
- **根因定位规律**：
  - 队列深度上涨 + 错误率=0 → Worker 并发（默认 30）或 K8s API QPS（默认 300）饱和，或者 `requireLoadedProxy` 频繁直连回源。
  - 错误率同步飙升 → 下游故障（如 `EGRESS_PROTECTED_CIDRS` 未替换、`workspace-egress` 代理未就绪、ConfigMap 403、Ingress Admission Webhook 超时）。

---

## 4. API-Server 与 Portal 控制台深度架构与排障实战

`api-server`（Deployment `default/api-server`，3 副本，NodePort `30000` / 容器 `:3000`）是前端控制台（单文件内嵌 `portal.html`）与三方业务系统的唯一 HTTP 入口，**不承载用户的 WebIDE 业务流量**，且**没有暴露 `/metrics` 接口**。

### 4.1 内部架构与双层缓存数据流

```mermaid
flowchart LR
    subgraph Client["调用方"]
        Portal["内置 Web Portal (React 19)\nDirectory / Studio / Egress / BatchRestart"]
        ExtSys["三方平台 / 脚本"]
    end

    subgraph APIServer["api-server Pod (3副本, limits 4C/4Gi, GOMEMLIMIT=3200MiB)"]
        Gzip["gzipMiddleware\n(跳过 SSE / 204 / 304)"]
        Auth["requireAuth 中间件\nCookie: session_token\n仅保护 /api/egress/* & /api/workspaces/batch-restart"]

        subgraph Cache["workspaceCache (Informer 15m Resync, 裁剪大字段)"]
            Pending["pending map (RWMutex)\n实时同步事件\n服务 /status & summary=true & poll"]
            Snap["atomic.Pointer Snapshot\n500ms 防抖重建 + 5大倒排索引\n服务 List分页 / stats O(1) / export-oa"]
            Sub["SSE Pub/Sub (buffer=8)\n服务 /api/workspaces/events"]
        end

        Direct["直连 k8sClient (QPS=300, Burst=600)\n写 CR / 读全量 Spec / 写 Egress CM / 批量重启"]
        Probe["probeWorkspaceViaIngress\n连接池(500 idle, 2s timeout)\n带 Cookie: oa={userId}"]
        Batch["runBatchLoop (单副本内存协程, 5s tick)\n16并发 + 50 QPS 限流器"]
    end

    subgraph Cluster["Kubernetes 后端"]
        K8s[("K8s API Server")]
        BatchCM["CM: api-server-batch-restart\n+ shard-0..15 (gzip)"]
        EgressCM["CM: workspace-egress-config\n& history (agent-deploy-system)"]
        Ingress["Ingress / 外层网关"]
    end

    Portal --> Gzip --> Auth
    ExtSys --> Gzip
    Auth --> Cache
    Auth --> Direct
    Pending -->|"500ms debounce"| Snap
    Pending -->|"notify"| Sub
    K8s -.->|"Watch Workspace CR"| Pending
    Direct <--> K8s
    Direct -.->|"每5s全量List 3表!"| K8s
    Batch <--> BatchCM
    Batch --> Direct
    Direct --> EgressCM
    Direct -->|"同步等待 Running 后探活"| Probe --> Ingress
```

### 4.2 HTTP 路由权限边界与核心机制

| 路由 | 方法 | 鉴权 | 核心实现与生产注意点 |
| :--- | :--- | :--- | :--- |
| `/` | `GET` | 公开 | 返回内嵌 `portal.html`（`Cache-Control: no-cache` + SHA-256 `ETag`） |
| `/health` / `/healthz` | `GET` | 公开 | `/health` 存活探针恒 200；`/healthz` 就绪探针在 `workspaceCache.isReady()` 前返回 **503** |
| `/api/login` / `/api/logout` / `/api/auth/check` | `POST`/`GET` | 公开 | 仅当环境变量 `USERNAME` 非空时开启鉴权；Cookie `session_token = sha256(USERNAME:PASSWORD)` |
| `/api/workspaces` | `GET` | **公开** | 无 `userId`：读 `Snap` 分页/过滤（`pageSize` 上限默认 `200`）；有 `userId` 且 `summary=true` 读 `Pending`，否则直连 K8s 取全量 Spec |
| `/api/workspaces` | `POST` | **公开** | 创建/更新 CR；`?async=true` 立即返 `202`；默认同步阻塞轮询（`WORKSPACE_POLL_TIMEOUT` 默认 **30s**）+ 入口探活，成功 `200`、失败 `503`、超时 `504` |
| `/api/workspaces/stats` / `status` / `events` / `export-oa` | `GET` | **公开** | `stats` O(1) 统计；`status` 单实例摘要；`events` SSE 推送（15s 心跳，不走 gzip）；`export-oa` 导出 CSV |
| `/api/workspaces/stop` / `wakeup` | `POST` | **公开** | `stop` 设 `spec.stopped=true`；`wakeup` 置 `false` + 刷 `lastActiveTime`（不存在返 `404`，同步默认等 `30s` + 探活） |
| `/api/workspaces/batch-restart` | `GET`/`POST`/`DELETE` | **需登录** | 批量分批唤醒 `Sleeping`/`Stopped` 工作空间；状态 gzip 存 `default/api-server-batch-restart`（超 800KiB 自动拆分 `shard-0..15`） |
| `/api/egress/config` | `GET`/`PUT` | **需登录** | 读写 `agent-deploy-system/workspace-egress-config`；乐观锁 `resourceVersion` 冲突返 `409`；切换模式须 `confirmModeChange: true`（否则 `422`） |
| `/api/egress/status` | `GET` | **需登录** | **高频大查询风险点**：每次请求直连 K8s 全量 List `Deployment`、`Pod`、`Workspace` 三张表 + 检查 `workspace-egress` 副本注解，前端每 5s 轮询一次 |

### 4.3 API-Server 生产高频故障排查手册

#### 故障 A1：Pod 启动 `CrashLoopBackOff` 或一直 `0/1 Ready`
- **常见根因**：
  1. `startWorkspaceCache()` 在 `srv.ListenAndServe()` **之前同步阻塞**等待首次全量 LIST 完成。在 5 万 Workspace 规模下若首次 LIST 耗时超过 `livenessProbe` 宽限期（`10 + 3×20 = 70s`），kubelet 会因 `:3000` `connection refused` 反复杀掉 Pod！
  2. RBAC 缺失导致 Informer Watch/List 失败退出（`Failed to start Workspace informer cache`）。
  3. 离线升级时漏在 API-Server 调度节点执行 `ctr -n k8s.io images import api-server.tar`。
- **排查**：
  ```bash
  kubectl -n default describe pod -l app=api-server
  kubectl -n default logs -l app=api-server --previous --tail=100
  kubectl auth can-i list workspaces.ai.example.com --as=system:serviceaccount:default:api-server-sa
  kubectl auth can-i watch workspaces.ai.example.com --as=system:serviceaccount:default:api-server-sa
  ```

#### 故障 A2：创建/唤醒接口返回 `504 Gateway Timeout`（但 Pod 其实已经 Running！）
- **这是生产极高频问题，重点看入口探活是否匹配或超时**：
  1. **探活 Cookie 不匹配**：在 `bocomwork` 命名空间，入口探活发送的探活头是 `Cookie: oa=<userId>; WorkspaceUser=<userId>`（取的是 `userId` 而非 `oa` 标签）。若外层 Nginx 路由规则依赖与 `userId` 不同的 OA 值，探活会持续失败直至 30s 超时！
  2. **探活地址集群内不可达**：未设置 `WORKSPACE_INGRESS_PROBE_URL`，而 `WORKSPACE_BASE_URL` 指向集群内无法回环访问的外部 VIP，导致每次探活 2s 网络超时。
  3. **灰度集群忘配 `CANARY` 环境变量**：灰度集群未设 `CANARY=new`，探活请求被打到老集群，找不到新集群刚起的工作空间返回 404/502。
  4. **冷启动本身超过 30s**：默认 `WORKSPACE_POLL_TIMEOUT=30s`；若将其调大到 >90s 却未同步调大 `api-server-ingress` 的 `proxy-read-timeout: "90"`，Nginx 会直接截断返回 HTML 504。
- **排查**：
  ```bash
  # 1. 直接查探活失败精确日志（会打印目标 URL 和 HTTP 状态码）
  kubectl -n default logs -l app=api-server --since=10m | grep "Ingress probe"
  # 典型日志：
  #   "Workspace: ws-xxx Ingress probe to http://... failed (network/connect): ..."
  #   "Workspace: ws-xxx Ingress probe to http://... waiting for route sync (status: 502)"

  # 2. 核对 api-server 环境变量
  kubectl -n default get deploy api-server -o jsonpath='{range .spec.template.spec.containers[0].env[*]}{.name}={.value}{"\n"}{end}'

  # 3. 核对目标 Workspace 状态（确认是 K8s 慢还是探活不通）
  kubectl -n bocomwork get ws ws-<userId> -o jsonpath='{.status}'
  ```

#### 故障 A3：打开出站管理页卡顿、报 `503 Workspace observation unavailable` 或打高 APIServer 负载
- **常见根因**：
  1. `/api/egress/status` 当前实现每次请求都会绕过缓存直连 K8s 全量 List `Deployment`、`Pod`、`Workspace` 三张表，前端每 5 秒轮询一次；多人同时打开出站页或在 5 万存量下极易触发客户端 300 QPS 或 K8s APIServer 429 限流。
  2. `workspace-egress-config` 在初始化后被误删（`workspace-egress-history` 仍在），触发 fail-closed 保护导致 `/api/egress/config` 500、`/api/egress/status` 503。
  3. 缺少 `agent-deploy-system` 下的 `Role api-server-egress`。
- **排查**：
  ```bash
  kubectl -n default logs -l app=api-server --since=5m | grep -iE "egress|observation|forbidden|too many"
  kubectl -n agent-deploy-system get role,rolebinding api-server-egress
  kubectl -n agent-deploy-system get cm workspace-egress-config workspace-egress-history
  ```

#### 故障 A4：批量重启（Batch Restart）出现 `orphaned: true`、部分失败或 `403/409`
- **常见根因**：
  1. **孤儿任务（`orphaned: true`）**：批量重启协程 `runBatchLoop` 运行在接收 `POST` 的那一个 Pod 内存中（`Owner = os.Hostname()`）。若该副本在任务期间重启/驱逐，其他副本**不会自动接管**；90 秒无心跳后接口报 `orphaned: true`，此时已唤醒的实例会继续运行直到 `idleTimeout` 到期，需要重新发起任务覆盖。
  2. **409 冲突**：已有另一活跃任务正在运行（不可并行发起两个批量重启）。
  3. **403 分片 RBAC 上限**：`Role api-server-batch-restart` 仅授权 `shard-0` 到 `shard-15`；若海量失败日志撑爆 16 个分片会报 Forbidden。
  4. **单实例 `start timed out`**：目标在 `runTimeout`（默认 5m）内未进 `Running`，引擎会自动将其 Stop 并记入 `failedSamples`（最多保留 50 条）。
- **排查**：
  ```bash
  # 查看批量重启主控状态与失败样例
  kubectl -n default get cm api-server-batch-restart -o jsonpath='{.data.status\.json}' | jq .
  kubectl -n default get cm | grep api-server-batch-restart
  kubectl -n default logs -l app=api-server --since=15m | grep "Batch restart"
  ```

#### 故障 A5：Portal 页面反复弹出登录框（401 死循环）或样式仍是旧版
- **常见根因**：
  1. 滚动升级期间 3 个副本的 `USERNAME`/`PASSWORD` 环境变量不一致，导致 `sha256` token 校验在副本间漂移。
  2. 浏览器经 HTTPS 拿到 `Secure` 属性 Cookie 后又切回 HTTP 访问（或反向代理漏传 `X-Forwarded-Proto`）。
  3. 单出口 IP（如办公网 NAT 或压测机）触发 `api-server-ingress` 的 `limit-connections: "1000"`，Nginx 直接返回 503。
  4. 升级 `api-server:v1.0.42` 后页面样式未变 → 浏览器缓存，强刷 `Ctrl+F5`（确认构建镜像时未错误加 `SKIP_PORTAL=1` 导致嵌入旧 `portal.html`）。
- **排查**：
  ```bash
  curl -i http://<nodeIP>:30000/api/auth/check
  kubectl -n ingress-nginx logs -l app.kubernetes.io/component=controller --since=10m | grep -E "limiting connections|api-server"
  ```

---

## 5. 网络体系深度架构与排障实战（入站 + 出站双防线）

生产上网络问题占比最高，排查前务必先区分**方向**：
- **入站问题（用户打不开页面 / WebSocket 断连 / 502 / 504）** → 查「外层 Nginx → `ingress-nginx`（泛域名规则） → `workspace-gateway` → Pod」。
- **出站问题（Agent 调大模型失败 / DNS 超时 / `403 server: envoy` / 503）** → 查「`HTTP_PROXY` → `workspace-egress`（Envoy + `egress-guard` + `egress-sync`）与 Calico NetworkPolicy」。

### 5.1 入站链路（外部 → 外层 Nginx → Ingress-Nginx → workspace-gateway → Agent Pod）

```mermaid
sequenceDiagram
    autonumber
    participant Browser as 开发者浏览器 / WebIDE
    participant Outer as 外层生产 Nginx (集群外)
    participant IC as ingress-nginx-controller (NodePort 32080)
    participant GW as workspace-gateway (:8080)
    participant Pod as Agent Pod ({port})

    Browser->>Outer: HTTP/WS/SSE GET /bocomwork/ws/user01/...<br/>Cookie oa=user01 (可选 X-Canary=new)
    Note over Outer: 1. 从 Cookie oa (兜底 Referer) 提取 $ws_user_id<br/>   缺失直接返回 HTTP 400<br/>2. 改写 Host = ws-user01.bocomcode<br/>3. 剥离 /bocomwork 前缀<br/>4. 按 X-Canary 选老集群 / 新集群 upstream
    Outer->>IC: :32080 (NodePort) Host=ws-user01.bocomcode URI=/ws/user01/...<br/>Upgrade / Connection / X-Accel-Buffering=no
    Note over IC: 命中唯一静态泛域名 Ingress<br/>*.bocomcode -> workspace-gateway:8080<br/>入口配置不随用户数变化
    IC->>GW: 转发至 workspace-gateway
    Note over GW: Host 解析 Workspace<br/>内存路由表选择 Ready 后端<br/>路由表切换不影响已建立长连接
    GW->>Pod: 转发至 Ready Pod IP:containerPort<br/>(spec.runtime.port / 80 / 8080)
    Pod-->>Browser: 返回页面 / 保持 WebSocket & SSE 长连接
```

**入站关键架构细节**：
- **一站点一泛域名 Ingress**：`agent-deploy-system/workspace-unified-wildcard-ingress` 将 `*.bocomcode` 统一转给 `workspace-gateway`；Workspace 增删不再改写入口配置，不触发 ingress-nginx reload。
- **存量精确 Ingress 优先**：nginx 精确 `server_name` 优先于泛域名，未清理的 `<ws>-ingress` 仍走旧链路；删除后自然切换到网关。
- **Phase 1 后端发现**：网关监听 Workspace 与 `app=workspace` 的 EndpointSlice，复用 readiness/Terminating 语义；Service 仍由 Operator 创建和维护。
- **未就绪语义**：Workspace 休眠/停止或启动中时返回 `503`，带 `Retry-After: 3` 与 `X-Gateway-Reason: backend-not-ready`。
- **网关保护**：按 Workspace 限并发（默认 200）、请求体 100MiB、可选 Pod CIDR 白名单与 Owner 校验；4 副本多活，滚动发布先摘 readiness 再排空连接。
- **`type: NodePort`（方案 B）**：`ingress-nginx-controller`（2 副本）以 Service NodePort `32080`/`32443` 暴露在全集群每个节点，`dnsPolicy: ClusterFirst`（Pod 网络）；外层 Nginx upstream 写全集群节点 `:32080`（多 server + `max_fails`，见 `dist/outer-nginx/`），副本漂移不断流。
- **长连接配置**：泛域名 Ingress 保留 `proxy-read/send-timeout: 86400`、`buffering: off`、HTTP/1.1；不再按客户端 IP 做 `limit-connections`，改由网关按 Workspace 限流。

### 5.2 入站网络生产高频故障排查手册

#### 入站错误码速查表

| HTTP 状态码 | 谁返回的 | 高概率根因 | 第一排查命令 |
| :--- | :--- | :--- | :--- |
| **400** | 外层 Nginx | 缺失 Cookie `oa` 且 Referer 中无 `/bocomwork/ws/<user>` | 浏览器 F12 看 Request Cookie `oa` 与外层 Nginx access log |
| **404** | `workspace-gateway` | Workspace 不存在或 Host 不是 Workspace 域名 | `kubectl -n bocomwork get ws <ws>`；网关指标看 `reason="route-not-found"` |
| **502 / 503** | `workspace-gateway` | ① Workspace 休眠/停止/启动中（`backend-not-ready`）<br>② Pod 未通过 Readiness<br>③ 上游连接失败（`upstream-error`）或单 Workspace 超并发（`ws-conn-limit`） | `kubectl -n agent-deploy-system logs deploy/workspace-gateway --tail=100`<br>`kubectl -n bocomwork get pod -l workspace=<ws>` |
| **504** | `ingress-nginx` 或外层 Nginx | 后端连接超过 `proxy-connect-timeout: 10s`，或 API 同步轮询超 `90s` | `kubectl -n bocomwork describe pod -l workspace=<ws>` |

#### 故障 N1：大规模新建 Workspace 失败，报错 `validate.nginx.ingress.kubernetes.io: context deadline exceeded` 或 `ingress-nginx` OOM
- **生产级致命瓶颈（实测已发生）**：
  - 当集群累积数千至上万个独立 `<ws>-ingress` 时，全局 `nginx.conf` 膨胀到数十 MB。
  - 每次创建 Ingress 都会触发同步 Admission Webhook（`ingress-nginx-admission`，`failurePolicy: Fail`）执行 `nginx -t`，一旦超过 10 秒超时即导致 **100% 新建 Workspace 失败**。
  - 同时，频繁 `nginx -s reload` 叠加上 `proxy-read-timeout: 86400`（24h 长连接），旧 Nginx Worker 长期滞留 `shutting down` 无法退出，内存飙升至 8GiB+ 触发 OOMKilled 与全员 WebSocket 断连！
- **排查**：
  ```bash
  # 1. 看全集群 Ingress 总数与 ingress-nginx 内存水位
  kubectl get ingress -A --no-headers | wc -l
  kubectl -n ingress-nginx top pods

  # 2. 查滞留的 shutting down 老 Worker 数量（正常应为 0 或极少）
  kubectl -n ingress-nginx exec deploy/ingress-nginx-controller -- ps aux | grep "shutting down" | wc -l

  # 3. 查 reload 频率与 webhook 报错
  kubectl -n ingress-nginx logs -l app.kubernetes.io/component=controller --since=10m | grep -iE "reloading|error|webhook|oom" | tail -n 50
  ```
- **治本方案（已落地）**：`workspace-gateway` + 静态泛域名 Ingress；新 Workspace 不再创建独立 Ingress。若生产仍出现本故障，说明存量精确 Ingress 未清理完或回滚过配置，按
  `docs/runbooks/releases/v1.0.46-production-runbook.md` 分批执行 `workspace-gateway-cleanup --delete`。

#### 故障 N2：WebSocket / SSE 长连接频繁中断
- **常见根因**：
  1. 存量精确 Ingress 仍在被频繁增删/修改，或清理存量 Ingress 引发 reload。
  2. 外层 Nginx 漏配 `Upgrade`/`Connection`、`proxy_buffering off`、`X-Accel-Buffering: no`。
  3. 外层 Nginx 存在配置瑕疵（如重复 `location` 导致 reload 失败；旧配置曾有该问题，新配置 `dist/outer-nginx/` 已修复）或多节点 upstream 中**全部节点**同时不可达（如安全组误收 `:32080`）。
  4. Agent 出站访问外部 SSE/流式模型接口空闲超过 Envoy `stream_idle_timeout: 300s`。
  5. `workspace-gateway` 副本不足或路由表未同步；先用 `kubectl -n agent-deploy-system get pods -l app.kubernetes.io/name=workspace-gateway` 与 `/readyz` 判断。

---

### 5.3 出站链路（统一出站白名单：Envoy + NetworkPolicy + `egress-guard`）

生产环境已默认开启 `EGRESS_ENABLED=true`，核心设计哲学是 **“两条腿互补 + 物理防 SSRF 兜底”**——任何单层失效都不会放行未授权流量：

```mermaid
flowchart TD
    subgraph Control["控制面与配置闭环 (ns: agent-deploy-system)"]
        Portal["Portal 出站页\nPUT /api/egress/config\n(带 resourceVersion 乐观锁)"]
        CMCfg["ConfigMap: workspace-egress-config\npolicy.json (mode + ips + domains + services)"]
        CMHis["ConfigMap: workspace-egress-history\ninitialized=true (防误删 fail-closed)"]
        CMBnd["ConfigMap: workspace-egress-boundary\nEGRESS_DNS_SERVERS + EGRESS_PROTECTED_CIDRS"]
        Op["Workspace Operator\nwatch CM -> broadcastPacer 限速广播"]
    end

    subgraph ProxyPod["代理 Pod: workspace-egress (2副本, 4容器)"]
        Guard["1. init: egress-guard (UID 0, NET_ADMIN)\niptables EGRESS_ENVOY 链锁死 UID 101 出站\n仅放 DNS:53 + 非保护段 IPv4 TCP，禁 IPv6/元数据/内网"]
        InitCfg["2. init: initialize-config (UID 102)\n写 bootstrap.json + 全拒绝 routes.json (fail-closed)"]
        Envoy["3. main: envoy (UID 101, drop ALL)\n监听 :3128 (正向代理 + CONNECT 隧道)\n文件 RDS 热加载 routes.json，Admin 127.0.0.1:9901"]
        Sync["4. sidecar: egress-sync (UID 102)\nwatch CM -> 原子 rename routes.json\n查 :9901/config_dump 验证加载版本\n写 Pod 注解 egress-status，探针 127.0.0.1:9902/ready"]
    end

    subgraph DataPath["数据面 (ns: bocomwork)"]
        WP["Agent Workspace Pod\nallowlist 下注入 HTTP_PROXY=workspace-egress:3128\n标签 egress-version=envoy-v1"]
        NetPol["Calico NetworkPolicy\nworkspace-egress-v1 (仅放行代理:3128 + IP白名单 + 基础服务 + DNS)\n其余直连包一律静默丢弃"]
        Ext["外部域名 API / 白名单内网目标"]
    end

    Portal -->|"校验 + 写"| CMCfg
    Portal -.->|"标记已初始化"| CMHis
    CMBnd -->|"仅 Pod 启动时读一次"| Guard
    CMCfg -.->|"watch"| Op
    CMCfg -.->|"watch 热更"| Sync
    Sync -->|"原子写 routes.json"| Envoy
    Sync -.->|"GET /config_dump 核验"| Envoy
    Op -->|"生成/更新 NetPol & 切模式时重建 Pod"| NetPol

    WP -->|"腿1: HTTP/HTTPS 走代理"| Envoy
    Envoy -->|"域名在白名单 -> 代为解析转发\n不在 -> 403 server: envoy"| Guard
    Guard -->|"目标 IP 落保护段 -> REJECT (503)\n合法目标 -> 放行"| Ext
    WP -->|"腿2: 直连 IP / .svc / 绕开代理的程序"| NetPol
    NetPol -->|"命中放行 / 否则丢包超时"| Ext
```

**三种模式核心差异速查**：

| 模式 (`mode`) | 是否注入 `HTTP_PROXY` | Pod 模式标签 | 生效的 NetworkPolicy | 切换 / 修改影响 |
| :--- | :--- | :--- | :--- | :--- |
| **`legacy`**（首次上线默认） | 否 | 无 | `workspace-shared-netpol`（放行公网 + DNS + `NETPOL_ALLOWED_NAMESPACES`；拦截私网/CGNAT/链路本地；兼容 `disabled`） | 维持原有网络行为 |
| **`allowlist`**（严格白名单） | **是**（覆盖用户自定义 proxy 变量） | `workspace.bocom.io/egress-version=envoy-v1` | `workspace-egress-v1`（默认拒绝，仅放代理 3128 + IP + Services + DNS）+ `workspace-shared-ingress` | **改规则热更新（不重建 Pod）**；**切模式滚动重建全部活跃 Pod** |
| **`unrestricted`**（应急全放开） | 否 | `workspace.bocom.io/egress-version=unrestricted-v1` | `workspace-egress-unrestricted`（Egress 全放行） | 切模式重建 Pod |

> **关键认知**：
> 1. 授权某 IP 直连 **不等于** 授权“解析到该 IP 的域名”（两条独立路径）。
> 2. `NO_PROXY`（默认 `localhost,127.0.0.1,::1,$(WORKSPACE_POD_IP),.svc,.svc.cluster.local`）**只决定不走代理，不授予网络放行权限**，直连仍受 NetworkPolicy 管束。
> 3. `Services` 白名单规则自动附加 `app NotIn [workspace]`，**绝对禁止 Workspace 之间横向互访**。

### 5.4 出站网络生产高频故障排查手册

#### 故障 E1：Agent 访问外部接口报错，怎么判断是谁拦的？

在 Workspace Pod 内做两次 `curl` 实验，**10 秒定界**：

```bash
# 实验 1：显式走代理测域名
kubectl -n bocomwork exec <ws-pod> -- \
  curl -v --noproxy '' --proxy http://workspace-egress.agent-deploy-system.svc:3128 https://api.example.com

# 实验 2：绕过代理直连 IP/端口
kubectl -n bocomwork exec <ws-pod> -- \
  curl -v --max-time 5 --noproxy '*' http://<target-ip>:<port>
```

**对照判别表**：

| 现象 | 拦路虎 | 处置方法 |
| :--- | :--- | :--- |
| 返回 `HTTP 403` 且响应头带 **`server: envoy`** | **Envoy 白名单拒绝**（域名不在 `domains` 或端口不匹配；CONNECT 必须精确带端口） | 在 Portal 出站页添加对应 `域名:端口`（小写 FQDN，不支持通配符） |
| 返回 `HTTP 403/404` 但响应头**无 `server: envoy`** | **目标业务服务自身拒绝**（网络已完全打通！） | 检查 API Key、鉴权头、业务路径 |
| 代理返回 `HTTP 503` / 连接重置 | **① `egress-guard` iptables 拦截**（域名解析到了 `EGRESS_PROTECTED_CIDRS` 或 127/169.254 私网）<br>**② Envoy DNS 解析失败或上游 10s 连接超时** | 查 `workspace-egress` `envoy` 日志与 `workspace-egress-boundary` 的 DNS/保护网段配置 |
| 直连**一直卡住直到连接超时**（非 Connection Refused） | **Calico NetworkPolicy 丢包**（目标 IP/端口或基础服务未授权） | 在 Portal 出站页添加 IP/CIDR+协议+端口，或核对 `workspace-egress-v1` / `workspace-shared-netpol` |
| 连接 `workspace-egress:3128` 失败/超时 | 代理 Pod 未就绪（从 Service Endpoints 摘除）或 `workspace-egress-v1` 缺失 | 见下方故障 E2 |

#### 故障 E2：出站代理 Pod `workspace-egress` 卡在 `Init:CrashLoopBackOff` 或 `1/2 Running`
- **`Init:Error` / `Init:CrashLoopBackOff`（`egress-guard` 失败）**：
  - 典型日志：`explicit protected networks and DNS servers are required` 或 `invalid protected network "__PRODUCTION_PROTECTED_CIDRS__"`。
  - 根因：`workspace-egress-boundary` ConfigMap 存在未替换占位符、为空或格式错误。
  - 修复：修正 `workspace-egress-boundary` 后**必须重启代理 Pod**（`initContainer` 只在启动时读一次）：
    ```bash
    kubectl -n agent-deploy-system rollout restart deployment/workspace-egress
    ```
- **`1/2 Running`（`sync` 容器就绪探针失败，白名单不收敛）**：
  - **排障铁律：`egress-sync` 日志通常很少，真正错误信息写在 Pod 注解 `workspace.bocom.io/egress-status` 里！**
  - 排查命令：
    ```bash
    # 第一时间看两副本的 egress-status 注解（看 state / error / desiredRevision vs loadedRevision / observedAt）
    kubectl -n agent-deploy-system get pods -l app.kubernetes.io/name=workspace-egress \
      -o go-template='{{range .items}}{{.metadata.name}}{{"\n"}}{{index .metadata.annotations "workspace.bocom.io/egress-status"}}{{"\n\n"}}{{end}}'
    kubectl -n agent-deploy-system logs -l app.kubernetes.io/name=workspace-egress -c sync --tail=100
    kubectl -n agent-deploy-system logs -l app.kubernetes.io/name=workspace-egress -c envoy --tail=100
    ```
  - 常见错误字符串：
    - `"Unified policy is missing"` → `workspace-egress-config` 不存在。
    - `"Envoy rejected route configuration: ..."` → 规则触发 Envoy 校验拒绝（如 RE2 正则超限）。
    - `"Replica report is stale or invalid"` → `sync` 心跳停滞超 30 秒或节点时钟漂移超 5 秒。
    - `"Status report failed: ..."` → `Role workspace-egress-sync` 或 projected `api-token` 缺失。

#### 故障 E3：切 `allowlist` 或调谐时被 Preflight 门禁阻断（Operator 报错）
查看 Operator 日志：`kubectl -n agent-deploy-system logs -l control-plane=controller-manager -c manager --since=10m | grep -iE "egress|migration|proxy|protected"`

| Operator 精确报错 | 根因 | 修复 |
| :--- | :--- | :--- |
| `migration requires explicit TCP and UDP port 53 rules for the same DNS destination` | `policy.json` 未对同一 DNS 目标同时配 TCP 53 和 UDP 53（常见漏配其一，或集群装了 NodeLocal DNSCache `169.254.20.10`） | 在白名单补全 DNS 的 TCP+UDP 53 规则；若用 NodeLocal DNS 需确认 `egress-guard` 是否冲突 |
| `invalid protected network "__CLUSTER_PROTECTED_CIDRS__"` 或 `protected network inventory is required` | `install.yaml` 里的 `EGRESS_PROTECTED_CIDRS` 占位符未替换成当前集群网段 | 按集群实际 Pod/Service/Node 网段更新 Operator env（与 `workspace-egress-boundary` 一致） |
| `direct rule <cidr> targets protected addresses` | 管理员把集群内网/节点保护段写进了业务 IP 白名单 | 从业务白名单移除该保护段 |
| `migration blocked by additive egress policy <ns>/<name>` | 业务命名空间存在第三方 NetworkPolicy 也选中了 Workspace Pod 且带 Egress 规则（会叠加放大权限） | 缩小第三方策略的 podSelector 或移除冲突策略 |
| `proxy is not ready for migration` / `proxy <pod> has not loaded revision <rev>` | `workspace-egress` 副本数不齐或任一副本 `egress-status` 非 `loaded` | 按故障 E2 修复代理 Pod |
| `egress configuration missing after initialization; restore the saved configuration` | `workspace-egress-config` 被误删但 `workspace-egress-history` 仍在（fail-closed 保护） | 从备份恢复 `workspace-egress-config`；仅当确需重装初始化时才同时删 history |

#### 故障 E4：新 Pod 没注入 `HTTP_PROXY`（接管疑似静默关闭）或节点扩容后内网可被代理穿透
- **静默关接管**：有人拿旧版或 `EGRESS_ENABLED=false` 的 `install.yaml` 执行了 `kubectl apply`，静默覆盖了环境变量！
  ```bash
  kubectl -n agent-deploy-system get deploy agent-deploy-controller-manager \
    -o jsonpath='{range .spec.template.spec.containers[0].env[*]}{.name}={.value}{"\n"}{end}' | grep '^EGRESS_'
  # 紧急恢复：
  kubectl -n agent-deploy-system set env deploy/agent-deploy-controller-manager EGRESS_ENABLED=true
  ```
- **节点扩容保护缺口**：K8s 扩容新节点后不会报错，但新节点 IP 未加入保护网段。必须同步把新节点 `/32` 追加到 **Operator 的 `EGRESS_PROTECTED_CIDRS`** 和 **`workspace-egress-boundary` ConfigMap**（并 `rollout restart deploy/workspace-egress`）。
- **OTLP 指标上报不通（legacy 模式）**：检查 `NETPOL_ALLOWED_NAMESPACES` 中的 `podSelector`（默认 `monitoring` + `app.kubernetes.io/name=otel-collector` + TCP `4318`）是否与集群实际 collector Pod 标签一致。

---

## 6. 存储体系深度架构与排障实战（OSS CSI + ossfs 1.0 + 数据迁移）

生产环境**唯一存储方案为阿里云 OSS 对象存储 + ossfs 1.0**（`StorageClass: alicloud-oss`，`fuseType: ossfs`）。严禁混用 `ossfs2`（随机写密集场景不适用）或 `direct`（containerd 集群下会跳过 FUSE Pod 创建导致挂载失败）。

### 6.1 OSS 四组件架构与启停数据链路

![OSS 工作空间存储四组件架构](oss-csi-architecture.png)

> 一句话记住四组件分工：**`csi-controller-oss` 搭台/拆台（建删 FUSE Pod），`csi-plugin-oss` 负责把台子接进 Pod（bind-mount，不跑 ossfs、不连 OSS），`ack-csi-fuse` 里的 `ossfs FUSE Pod` 真正搬运数据，`Workspace Pod` 只管读写 `/workspace`。**

```mermaid
sequenceDiagram
    autonumber
    participant Op as Workspace Operator
    participant K8s as K8s API / kubelet
    participant CSIC as csi-controller-oss (default, 1副本)
    participant Fuse as ossfs 1.0 FUSE Pod (ack-csi-fuse)
    participant CSIP as csi-plugin-oss (default, DaemonSet)
    participant WP as Agent Pod (bocomwork)
    participant OSS as OSS Bucket

    Note over Op,OSS: 启动 / 唤醒挂载链路
    Op->>K8s: 建静态 PV {ws}-pv (path=/workspaces/{ws}, RWX, Retain)<br/>+ 建 PVC {ws}-pvc 精确绑定
    K8s->>CSIC: Pod 调度到节点 N -> 创建 VolumeAttachment<br/>external-oss-attacher 调 ControllerPublishVolume
    CSIC->>Fuse: 在节点 N 的 ack-csi-fuse NS 创建专属 FUSE Pod
    Fuse->>OSS: ossfs 1.0 挂载 bucket:/workspaces/{ws}<br/>到宿主机 /run/fuse.ossfs/...
    K8s->>CSIP: kubelet 调节点 N 的 NodePublishVolume
    CSIP->>WP: 将 /run/fuse.ossfs/... bind-mount 到<br/>/var/lib/kubelet/pods/{uid}/volumes/... (subPath=workspace)
    WP->>Fuse: 应用写 /workspace -> 内核 FUSE -> 本地缓存
    Fuse-->>OSS: ossfs 异步 flush / 上传对象

    Note over Op,OSS: 停止 / 休眠回收链路 (存在 2s 异步刷盘窗口!)
    Op->>K8s: spec.stopped=true 或 idleTimeout -> Patch replicas=0
    K8s->>WP: 删除 Pod (terminationGracePeriodSeconds=2, 无 preStop sync)
    K8s->>CSIP: NodeUnpublishVolume (umount bind-mount, 触发 ossfs flush)
    K8s->>CSIC: 删除 VolumeAttachment -> ControllerUnpublishVolume
    CSIC->>Fuse: 销毁该卷的 FUSE Pod (PV/PVC Retain 保留，OSS 数据不动)
```

**四组件故障域速查**：

| 异常组件 | 对已运行 Workspace 的影响 | 对新启动 / 停止 Workspace 的影响 |
| :--- | :--- | :--- |
| **`csi-controller-oss`**（当前仅 1 副本） | **无影响**（不在数据路径） | 新 Pod 卡 `ContainerCreating`（建不出 FUSE Pod）；已停止卷的 FUSE Pod 无法回收 |
| **`csi-plugin-oss`**（某节点 DaemonSet） | **已挂载 I/O 通常不受影响**（内核直连 FUSE Pod） | 该节点新 Pod 卡 `ContainerCreating`（NodePublish 失败）；删除中的 Pod 卡 `Terminating`（NodeUnpublish 失败） |
| **单个 `ossfs FUSE Pod`** | **对应单个 Workspace `/workspace` 报 I/O 错误（`ENOTCONN`）**，未上传缓存可能丢失 | 需重建或重启 Pod 恢复挂载 |
| **OSS 服务端限流 / 网络抖动** | 读写延迟飙升、`/health` 阻塞超时被探针误杀 | 新建 FUSE Pod 挂载慢或报 `503 SlowDown` |

### 6.2 静态 PV/PVC、共享卷、ConfigMap 挂载与非 Root 守卫

1. **个人工作空间卷**：Operator 检测到 StorageClass provisioner 为 `ossplugin.csi.alibabacloud.com`（或名称含 `oss`）时，自动创建集群级静态 PV `<ws>-pv`（`path: /workspaces/<ws>`，`ReadWriteMany`，`Retain`，同时写入 `controllerPublishSecretRef` 和 `nodePublishSecretRef` → `default/oss-secret`）与 PVC `<ws>-pvc`（附带 `volume.kubernetes.io/storage-provisioner: ossplugin.csi.alibabacloud.com` 注解支持在线扩容）。
2. **默认子路径挂载**：未显式传 `spec.runtime.volumeMounts` 时默认挂 `/workspace`（`subPath: workspace`）；若镜像含 `smanx/opencode`，额外挂 `config`/`share`/`state`/`cache` 到 `/root/{.config,.local/share,.local/state,.cache}/opencode`。
3. **公共共享卷（`sharedVolumeMounts`）**：引用预先建好的静态 RWX PVC（模板为 `global-oss-share-pv` → `path: /shared-assets` + `global-oss-share-pvc`，`storageClassName: ""`）。**注意：共享 PVC 必须位于 Workspace 所在的同一 Namespace 下**（`bocomwork` 里的 Pod 无法直接挂载 `default` 下的 PVC！）。
4. **ConfigMap 卷（`configMapVolumeMounts`）**：默认文件权限 `0755`；**注意**：使用 `subPath` 挂载 ConfigMap 单文件时，K8s 不会自动热更新内容，必须重启 Pod。
5. **非 Root（UID `10001`）PV 安全守卫**：
   - `otherOpts` 必须包含 `-o allow_other -o uid=10001,gid=10001,umask=022`。
   - 当 Operator 开启 `--default-run-as-user=10001` 时，仅当绑定 PV 是 OSS 且 `otherOpts` 同时含 `uid=10001` 与 `gid=10001` 才切换非 Root（`drop: [ALL]`、`allowPrivilegeEscalation: false`、**不设 `fsGroup`**）；存量老 PV 自动保持 Root 并打 Warning 事件 `RunAsUserSkipped`。
   - **PV 的 `volumeAttributes` 不可变**：存量卷迁移非 Root 必须按铁律「**先停 Pod（确认完全消失）→ 核对 PV 为 `Retain` 且 `path=/workspaces/<ws>` → 删 PVC → 删 PV → 再启动由 Operator 按新 SC 重建**」。

### 6.3 存储生产高频故障排查手册

#### 故障 S1：PVC 长期处于 `Pending`
- **常见根因**：
  1. `alicloud-oss` StorageClass 不存在，或 `spec.storage.storageClass` 留空且集群无默认 StorageClass / 未设 `DEFAULT_STORAGE_CLASS`。
  2. **极常见——`ClaimRef` 冲突（PV 处于 `Released`）**：人为删了 `<ws>-pvc` 但没删 `<ws>-pv`，由于 `reclaimPolicy: Retain`，旧 PV 留着旧 PVC UID 的 `claimRef` 变为 `Released`，Operator 重建同名 PVC 指定 `volumeName: <ws>-pv` 时 K8s 拒绝绑定！
- **排查**：
  ```bash
  kubectl -n bocomwork describe pvc <ws>-pvc
  kubectl get pv <ws>-pv -o custom-columns=NAME:.metadata.name,STATUS:.status.phase,RECLAIM:.spec.persistentVolumeReclaimPolicy,CLAIM:.spec.claimRef.namespace/.spec.claimRef.name
  # 一键列出全集群所有卡在 Released 的 OSS PV
  kubectl get pv -o json | jq -r '.items[] | select(.status.phase=="Released") | "\(.metadata.name)\t\(.spec.csi.driver)\t\(.spec.claimRef.namespace)/\(.spec.claimRef.name)"'
  ```
- **修复**：确认 Pod 已停止且 `reclaimPolicy == Retain` 后，清理 `claimRef` 或直接删除该 Released PV（不动 OSS 数据）让 Operator 重建。

#### 故障 S2：Pod 卡在 `ContainerCreating`，事件报 `MountVolume.SetUp failed`
按以下 7 步从上到下秒杀：

```bash
# 1. 看 Pod 事件精确报错
kubectl -n bocomwork describe pod <ws-pod> | tail -n 30

# 2. 查 VolumeAttachment 是否已 Attach 成功
kubectl get volumeattachment | grep <ws>-pv

# 3. 查 csi-controller-oss 是否正常运行及建 FUSE Pod 日志
kubectl -n default get pods -l app=csi-controller-oss -o wide
kubectl -n default logs deploy/csi-controller-oss -c csi-controller --tail=100
kubectl -n default logs deploy/csi-controller-oss -c external-oss-attacher --tail=100

# 4. 查 ack-csi-fuse 命名空间下对应 FUSE Pod 状态与日志
kubectl -n ack-csi-fuse get pods -o wide | grep <ws>
kubectl -n ack-csi-fuse describe pod <fuse-pod>
kubectl -n ack-csi-fuse logs <fuse-pod> --all-containers=true --tail=200

# 5. 查目标节点上的 csi-plugin-oss 日志（NodePublishVolume）
NODE=$(kubectl -n bocomwork get pod <ws-pod> -o jsonpath='{.spec.nodeName}')
CSI_POD=$(kubectl -n default get pod -l app=csi-plugin-oss --field-selector spec.nodeName=$NODE -o jsonpath='{.items[0].metadata.name}')
kubectl -n default logs $CSI_POD -c csi-plugin --tail=100
kubectl -n default logs $CSI_POD -c driver-registrar --tail=50
```

**典型报错对照表**：
- **`Unable to connect(host=https://...)`**：内网 HTTP OSS 漏配 `PRIVATE_CLOUD_TAG="true"`（Controller 和 Plugin 两边都要配）或 SC `url` 漏写 `http://`。
- **`AccessDenied` / `SignatureDoesNotMatch`**：`default/oss-secret` AK/SK 错误、PV 缺少 `controllerPublishSecretRef`、或公共云新 Bucket（V4）与专有云旧 Bucket（V1）的 `sigVersion`/`region` 错配。
- **FUSE Pod `ImagePullBackOff`**：节点未导入 `csi-ossfs` 镜像，或 `csi-controller-oss` 的 `DEFAULT_REGISTRY` + `OSS_FUSE_OSSFS` 拼出的地址与节点 `ctr -n k8s.io images ls | grep csi-ossfs` 不一致。
- **根本没建 FUSE Pod**：`csi-controller-oss` 挂了，或 `CSIDriver` `attachRequired` 不是 `true`，或 PV 误填 `fuseType: direct`。
- **找不到驱动 Socket**：登录节点核对 `ls -la /var/lib/kubelet/plugins_registry/ | grep oss`。

#### 故障 S3：容器内读写报 `Transport endpoint is not connected` (`ENOTCONN`) 或 Pod 卡 `Terminating`
- **根因**：`ack-csi-fuse` 里对应的 FUSE Pod 崩溃/OOM/被误删，导致内核 FUSE 失去用户态守护进程；或节点上 `csi-plugin-oss` 挂掉/挂载点僵死，导致 `NodeUnpublishVolume` 失败卡死 `Terminating`。
- **排查（含节点级命令）**：
  ```bash
  # 集群侧：查 FUSE Pod 是否 OOM/重启
  kubectl -n ack-csi-fuse logs <fuse-pod> --previous --all-containers=true --tail=100

  # 节点侧（SSH 登录目标 Worker 节点）：
  ps aux | grep -i ossfs
  findmnt -t fuse.ossfs
  ls -la /run/fuse.ossfs/
  dmesg -T | grep -iE "oom|killed process|ossfs|fuse" | tail -n 30
  # 检查 kubelet 挂载目录（必须加 timeout 防止僵死 FUSE 挂住终端！）
  timeout 3 ls /var/lib/kubelet/pods/<pod-uid>/volumes/kubernetes.io~csi/
  ```
- **恢复**：业务 Pod 报 `ENOTCONN` 时，通常**停止并重新唤醒 Workspace**（让 Controller 重建 FUSE Pod 与新挂载）是最干净的恢复方式。

#### 故障 S4：容器内写文件报 `Permission Denied`
- **根因排查顺序**：
  1. 查 `kubectl -n bocomwork get ws <ws>` 的 `RunAs` 列与 `kubectl -n bocomwork get events --field-selector reason=RunAsUserSkipped`。
  2. 若 Pod 以 `10001` 运行，但写 `/workspace` 失败 → 检查 PV `otherOpts` 是否含 `uid=10001,gid=10001` 与 `allow_other`（注意是否有人在镜像里硬编码了 `USER 10001` 绕过了 Operator 守卫！）。
  3. 若写 `/root` 或 `/app` 失败 → **镜像未升级到适配 10001 属主的新版镜像**，却提前跑在了非 Root 模式。
  4. 若写共享卷（如 `/opt/bocom-defaults`）失败 → 共享卷设计为 `readOnly: true`，不可在容器内原地写入。
  5. 若写 `/etc`、`/usr` 或执行 `apt`/`apk`/`sudo`/`chown` → 非 Root + `drop ALL` + `NoNewPrivs` 下的预期安全限制。

#### 故障 S5：磁盘读写极慢、`/health` 超时、OSS `503 SlowDown` 或节点 `/tmp` 满（`ENOSPC`）
- **常见根因**：
  - `node_modules`/`pip`/大量小文件随机写打满 ossfs，或单 OSS Bucket 在数千并发在线下触发 OSS 服务端 `503 SlowDown`。
  - ossfs 临时缓存写满节点 `/tmp` 或根分区，导致业务写入 `ENOSPC` 甚至触发节点 `DiskPressure` 驱逐。
  - 误用了公网 OSS Endpoint 导致高延迟/带宽瓶颈。
- **排查**：
  ```bash
  # 1. 查 FUSE Pod 资源与限流/磁盘满日志
  kubectl -n ack-csi-fuse top pods | sort -k3 -hr | head -n 20
  kubectl -n ack-csi-fuse logs <fuse-pod> --all-containers=true --tail=200 | grep -iE "503|SlowDown|timeout|space|full|error"

  # 2. 容器内压测一次 16MB 写+sync 耗时
  kubectl -n bocomwork exec <ws-pod> -- sh -c 'time sh -c "dd if=/dev/zero of=/workspace/.io_test bs=1M count=16; sync; rm -f /workspace/.io_test"'

  # 3. 节点侧查磁盘与 inode 水位
  df -h / /tmp /var/lib/kubelet /var/lib/containerd /run/fuse.ossfs
  df -i / /tmp /var/lib/kubelet
  ```

#### 故障 S6：共享 PVC 挂载失败或 `subPath` 异常
- **共享 PVC 报错 `persistentvolumeclaim "global-oss-share-pvc" not found`**：检查共享 PVC 所在 Namespace 是否与 Workspace 一致（`deploy/oss-public/` 默认建在 `default`，业务在 `bocomwork` 时必须在 `bocomwork` 也建对应静态共享 PVC 或调整配置）。
- **静态共享 PVC 一直 Pending**：核对 `storageClassName: ""` 是否漏写为空字符串，以及 `volumeName` 是否精确匹配共享 PV 名称。
- **`subPath` 报错 `not a directory` / ConfigMap 改了不生效**：确认挂载目标路径类型一致；带 `subPath` 的 ConfigMap 修改后需重启 Workspace Pod 生效。

### 6.4 数据迁移服务排障速查（`migrate-server` / `oss-migrate-server`）

| 服务 | 形态与端口 | 典型故障与排查要点 |
| :--- | :--- | :--- |
| **`migrate-server`**<br>（LocalPath → OSS） | `default` DaemonSet<br>NodePort `30080`<br>`externalTrafficPolicy: Local` | - **HTTP 409**：请求打到了错误的节点 Pod（`targetNode != NODE_NAME`），检查外层 Nginx `/node/<name>/` upstream 映射是否配错节点 IP。<br>- **Pod 启动即退出**：`OSS_ENDPOINT` 为空或 `default/oss-secret` 缺失，entrypoint 生成 `~/.ossutilconfig` 失败。<br>- **迁移跳过不上传**：远端 OSS 已有非空对象（默认安全跳过，需显式勾 `force` 才覆盖）。<br>- **清理被拒（`FAIL`）**：安全门禁强制要求 TSV 审计日志有 `OK` 记录或实时 OSS 探测有对象，且只允许删 `local-path` 类型的 PVC/PV。 |
| **`oss-migrate-server`**<br>（OSS → OSS） | `default` Deployment<br>NodePort `30081` | - **路径校验拒绝（Scope Error）**：内置 `ValidateScope` 禁止 `..`、禁止越出 `OSS_SOURCE_*`/`OSS_TARGET_*` 配置边界、禁止直接操作 `workspaces/` 根目录。<br>- **反代后登录跳转 400/404**：外层 Nginx 必须使用 `location ^~ /bocomwork/oss-migrate/`（放在 `location /bocomwork/` 之前，避免被校验 Cookie `oa`）并传 `X-Forwarded-Prefix: /bocomwork/oss-migrate`。 |

---

## 7. Agent Pod 全生命周期深度排障实战

### 7.1 Agent Pod 规格解剖与三段启动耗时定位

每个运行中的 Agent Pod 由 `<ws>-deploy`（`Strategy: Recreate`、`RevisionHistoryLimit: 0`）创建，关键运行时约束如下：
- **资源超卖（Burstable QoS）**：`limits` = 规格值（默认 `500m` CPU / `1Gi` 内存），`requests` = 自动取 `limits` 的 **50%**。
- **双探针设计**：
  - `StartupProbe`：`initialDelay=1s, timeout=3s, period=2s, failureThreshold=30` → 最多给 **~60 秒**冷启动缓冲期。
  - `ReadinessProbe`：`initialDelay=1s, timeout=5s, period=2s, failureThreshold=3` → 就绪后每 2 秒探一次，连败 3 次摘除 Endpoints（`period=2s` 保障 `StartupProbe` 通过后快速就绪，不白等长周期）。
  - 探针方式：配了 `spec.runtime.healthPath` 走 HTTP GET；否则走 TCP Socket 探 `http` 端口。
- **默认安全上下文**：`SeccompProfile: RuntimeDefault`、`AllowPrivilegeEscalation: false`、`AutomountServiceAccountToken: false`、`EnableServiceLinks: false`、`TerminationGracePeriodSeconds: 2`；默认 Root 态丢弃 11 项高危能力（`SYS_ADMIN`/`NET_ADMIN`/`SYS_PTRACE`/`BPF` 等）；非 Root 态 `drop: [ALL]`。
- **可选 Kata 沙箱**：`spec.runtime.runtimeClassName: "kata"` 时运行在独立 MicroVM 内核中。

**三段启动耗时定位模型（对应 `hack/debug-workspace-startup.sh`）**：

```mermaid
flowchart LR
    T1["T1: Pod 创建\ncreationTimestamp"] -->|"阶段 A (K8s 与存储面)\n1. Scheduler 调度 (资源/Kata)\n2. 容器镜像检查 (IfNotPresent)\n3. OSS Attach -> 建 FUSE Pod -> NodePublish\n4. InitContainers 执行"| T2["T2: 主容器启动\ncontainer.startedAt"]
    T2 -->|"阶段 B (应用与探针面)\n1. entrypoint / move.sh 初始化\n2. postStartScript 异步执行\n3. StartupProbe (~60s 窗口)\n4. ReadinessProbe 首次通过"| T3["T3: Pod Ready\n加入 Service Endpoints"]
    T3 -->|"阶段 C (网关路由面)\n1. EndpointSlice Ready 并同步到 workspace-gateway 路由表\n2. api-server 入口探活通过"| T4["T4: API 返回 200\n用户可访问"]

    style T1 fill:#f9e0a2,stroke:#b8860b
    style T2 fill:#a9d5f5,stroke:#1f6fb2
    style T3 fill:#b7e4c7,stroke:#2d6a4f
    style T4 fill:#e6d4f5,stroke:#6a4c93
```

### 7.2 Agent Pod 生产高频故障排查手册

#### 故障 P1：Workspace 一直卡在 `Starting`（最常见）
因为控制器不设 `Failed`，任何 Pod 启动异常都会表现为 `Starting`。按 4 步定界：

```bash
NS=bocomwork
WS=ws-<userId>
# 1. 看 Deployment 和 Pod 状态、重启次数、所在节点
kubectl -n $NS get ws,deploy,pod -l workspace=$WS -o wide
# 2. 抓出最新 Pod 名并看完整事件
POD=$(kubectl -n $NS get pod -l app=workspace,workspace=$WS --sort-by=.metadata.creationTimestamp -o jsonpath='{.items[-1].metadata.name}')
kubectl -n $NS describe pod $POD
# 3. 看当前日志与上一次被杀日志（含 initContainers）
kubectl -n $NS logs $POD --all-containers=true --prefix=true --timestamps --tail=200
kubectl -n $NS logs $POD --all-containers=true --prefix=true --timestamps --previous --tail=200
```

- **`Pending` + `FailedScheduling`**：节点 CPU/内存不足、缺少 `kata` RuntimeClass 对应标签节点、或节点存在 `DiskPressure`/污点。
- **`ImagePullBackOff` / `ErrImagePull`**：离线环境忘记在目标节点执行 `ctr -n k8s.io images import <image>.tar`，或镜像 tag 拼错。
- **`Init:CrashLoopBackOff`**：自定义 `initContainers` 执行失败（常见如从共享卷复制文件时共享卷未挂好或权限拒绝），查 `kubectl -n $NS logs $POD -c <init-name>`。
- **`CrashLoopBackOff` / `OOMKilled`**：
  - `lastState.terminated.reason == OOMKilled` → 调大 `spec.runtime.memory`（注意 `npm`/`webpack`/Python 大模型工具链很容易打爆 `1Gi`）。
  - `restartCount > 0` 且事件有 `Startup probe failed` → 应用启动超过 60s（常因 ossfs I/O 慢、大 tar 解压、或 `postStartScript` 阻塞端口监听），立即运行 `./hack/debug-workspace-startup.sh collect` 检查 `health-probe.txt`。
- **`FailedPostStartHook`**：`postStartScript` 返回非 0 退出码导致 kubelet 杀容器重试（非 Root 下脚本尝试写 `/etc` 或装包会必败）。

#### 故障 P2：如何排查运行中的非 Root Pod（`exec` 没有 root 权限）
开启非 Root（UID 10001）后，`kubectl exec` 进入容器默认是 10001，无法执行 `apt`/`apk` 或修改系统文件；另外默认 `drop: [ALL]` 移除了 `NET_RAW`，因此容器内 **`ping` 命令不可用属于正常现象**（测连通性请用 `curl`/`nc`/TCP 连接）。
- 查看当前安全状态：
  ```bash
  kubectl -n bocomwork exec $POD -c runtime -- sh -c 'id; env | grep -i proxy; grep -E "NoNewPrivs|CapEff" /proc/self/status'
  ```
- 需要临时诊断工具（如抓包/高级调试）时使用临时调试容器：
  ```bash
  kubectl -n bocomwork debug -it $POD --target=runtime --image=<cluster-available-debug-image> -- sh
  ```

---

## 8. 可观测性（Prometheus / Grafana）、投产红线与应急回退

### 8.1 核心指标口径、PromQL 告警与常见踩坑

Operator 在 `:8080/metrics`（明文 HTTP，无 Token）暴露自定义指标与 controller-runtime 内置指标；Grafana 看板文件位于 `deploy/grafana/dashboards/workspace-operator.json`（13 面板，支持多集群 `$cluster` 切换）。

**四大高频排障/监控踩坑**：
1. **`workqueue_*` 标签是 `name="workspace"`，不是 `controller="workspace"`！** 写错 `controller` 标签会静默返回 `No data` 而不报错；只有 `controller_runtime_*` 系列使用 `controller="workspace"`。
2. **看板数字大于门户页面数字是正常口径差异**：Operator 指标统计**全集群所有命名空间**（无 `namespace` 标签），而 Portal 默认只查 `bocomwork` 命名空间。核对命令：`kubectl get ws -A --no-headers | wc -l` vs `kubectl get ws -n bocomwork --no-headers | wc -l`。
3. **峰值时间戳 `workspace_running_peak_timestamp_seconds` 单位是秒**：Grafana `dateTimeAsIso` 需 **`* 1000`** 转为毫秒，否则显示 1970 年；且该峰值是**进程内存态**，Operator 重启/主备切换后归零（跨重启历史峰值请看 `max_over_time(workspace_running_instances[24h])`）。
4. **Prometheus 抓到 `:8081` 报 404**：Manager 容器声明了 `8080(http)` 和 `8081(health)` 两个端口，`role: pod` 抓取必须按端口名 keep `http`；集群外抓取务必使用独立 Service `deploy/prometheus/metrics-external-service.yaml`（NodePort `30080`），**切勿直接修改 `install.yaml` 里的官方 metrics Service**（下次升级会被覆盖回 ClusterIP）。

**生产核心告警 PromQL**：

```promql
# 1. 调谐错误持续出现
sum(rate(controller_runtime_reconcile_errors_total{controller="workspace"}[5m])) > 0.1

# 2. 队列积压：排队延迟 P95 > 2s（注意标签是 name 不是 controller！）
histogram_quantile(0.95, sum by (le, cluster) (rate(workqueue_queue_duration_seconds_bucket{name="workspace"}[5m]))) > 2

# 3. 调谐耗时 P99 > 5s
histogram_quantile(0.99, sum by (le, cluster) (rate(workspace_reconcile_duration_seconds_bucket[5m]))) > 5

# 4. 大量 Workspace 卡在 Pending/Starting
sum(workspace_active_instances{phase=~"Pending|Starting"}) > 100

# 5. 同时 Running 逼近集群容量红线（按实际集群容量调整）
max(workspace_running_instances) > 4500
```

### 8.2 生产升级门禁红线与安全回退手册

结合历次生产投产复盘（`docs/runbooks/releases/v1.0.45-production-runbook.md` & `egress-production-runbook.md`），以下 6 条为**一票否决红线**：

1. **严禁直接手改 `deploy/install.yaml`**：必须改源头 `config/manager/manager.yaml` 后重新生成，且按集群替换 `__CLUSTER_PROTECTED_CIDRS__` 占位符（`grep "__CLUSTER" install-<cluster>.yaml` 必须无输出）。
2. **离线导镜像必须带 `-n k8s.io`**：`ctr -n k8s.io images import <file>.tar`，且需覆盖所有可能调度到的节点（`docker load` 对 kubelet 无效）。
3. **升级 Operator 前必须过两道预检**：
   - 检查线上 Operator Deployment 无手加的 `nodeSelector`（防与 2 副本硬反亲和死锁）。
   - 执行 `kubectl diff -f install-<cluster>.yaml`：**若出现 `EGRESS_ENABLED -true/+false`、非预期内存降配（如 4Gi 被打回 1Gi）或 RBAC 删除行，立刻停手！**
4. **切勿 `apply` StorageClass 变更**：K8s 中 StorageClass `parameters` 创建后不可变，非 Root 迁移窗口外不要动 `storageclass.yaml`。
5. **绝对不要用旧版 `install.yaml` 回退！** 旧版文件可能缺失 `EGRESS` 三件套或 4Gi 内存限额，会把线上打坏。
6. **标准安全回退命令**（先记下 `rollout history` 基线 revision）：
   ```bash
   # Operator 回退到升级前基线 revision（注意 rollout undo 不改 replicas，节点紧张时可手动 scale=1）
   kubectl -n agent-deploy-system rollout undo deployment/agent-deploy-controller-manager --to-revision=<基线revision>
   kubectl -n agent-deploy-system rollout status deployment/agent-deploy-controller-manager --timeout=180s

   # API-Server 回退到升级前基线 revision
   kubectl -n default rollout undo deployment/api-server --to-revision=<基线revision>
   kubectl -n default rollout status deployment/api-server --timeout=180s
   ```
   > CRD 新增字段（如 `status.runAsUser`）均为可选字段，旧版 Operator 会自动忽略，**不需要回退 CRD**。

---

## 附录：生产值班只读排障命令速查卡

以下命令**全部为只读操作**，可安全在生产集群直接执行：

```bash
# ==================== 1. Operator & Egress 控制面 ====================
kubectl -n agent-deploy-system get deploy,pods,lease -o wide
kubectl -n agent-deploy-system top pods
kubectl -n agent-deploy-system logs -l control-plane=controller-manager -c manager --since=10m --tail=150
kubectl -n agent-deploy-system get deploy agent-deploy-controller-manager \
  -o jsonpath='{range .spec.template.spec.containers[0].env[*]}{.name}={.value}{"\n"}{end}' | grep -E 'GOMEMLIMIT|EGRESS_|NETPOL_|WORKSPACE_DOMAIN'
kubectl -n agent-deploy-system get cm workspace-egress-config workspace-egress-history workspace-egress-boundary -o yaml
kubectl -n agent-deploy-system get pods -l app.kubernetes.io/name=workspace-egress \
  -o go-template='{{range .items}}{{.metadata.name}}{{"\n"}}{{index .metadata.annotations "workspace.bocom.io/egress-status"}}{{"\n\n"}}{{end}}'

# ==================== 2. API-Server & 批量重启 ====================
kubectl -n default get deploy,pods,pdb -l app=api-server -o wide
kubectl -n default logs -l app=api-server --since=10m --tail=150
kubectl -n default logs -l app=api-server --since=10m | grep -E "Ingress probe|Batch restart|egress|Failed"
kubectl -n default get cm api-server-batch-restart -o jsonpath='{.data.status\.json}' 2>/dev/null | jq .

# ==================== 3. 单 Workspace 全链路体检 ====================
export NS=bocomwork WS=ws-<userId>
kubectl -n $NS get ws $WS -o yaml
kubectl -n $NS get deploy,rs,pod,svc,ep,ingress,pvc -l workspace=$WS -o wide
kubectl -n $NS get pvc ${WS}-pvc -o wide
kubectl get pv ${WS}-pv -o yaml
kubectl -n $NS get networkpolicy
kubectl -n $NS get events --sort-by=.lastTimestamp | grep $WS | tail -n 30

# ==================== 4. OSS CSI & FUSE 存储面 ====================
kubectl -n default get deploy csi-controller-oss && kubectl -n default get ds csi-plugin-oss -o wide
kubectl -n ack-csi-fuse get pods -o wide | grep -E "NAME|${WS}"
kubectl get volumeattachment | grep ${WS}-pv
kubectl get csidriver ossplugin.csi.alibabacloud.com -o yaml

# ==================== 5. 入站链路 ingress-nginx + workspace-gateway ====================
kubectl -n ingress-nginx get deploy,pods -o wide
kubectl -n ingress-nginx top pods
kubectl get ingress -A --no-headers | wc -l
kubectl -n ingress-nginx logs -l app.kubernetes.io/component=controller --since=10m --tail=100 | grep -iE "error|warn|limiting|reloading"
kubectl -n agent-deploy-system get deploy,pods -l app.kubernetes.io/name=workspace-gateway -o wide
kubectl -n agent-deploy-system logs deploy/workspace-gateway --since=10m --tail=100
```
