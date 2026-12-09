# Agent Workspace 部署架构设计与组件作用解析

本项目基于 Kubernetes 构建了一套面向企业/团队的**动态开发工作空间（Workspace On Demand）**托管平台。系统通过 API-Server 网关和 Operator 控制器，实现了开发环境的一键拉起、资源限额与会话超时休眠。

> **存储底座已定版**：生产环境统一采用 **OSS 对象存储卷 + ossfs 1.0**（CSI `fuseType: ossfs`）；NAS/NFS 与 Local Path 仅作为附录备选，阿里云 ACK 部署包暂不启用。结论与依据见 [storage_plan.md](storage_plan.md)。

以下是系统的整体部署架构设计以及各核心组件在其中扮演的角色与协同工作原理。

---

## 1. 整体架构与流量拓扑

系统分为**控制面**（生命周期管理）与**数据面**（业务访问，不经过 API-Server），核心组件关系如下：

```mermaid
flowchart TD
    User["用户 / 前端"]

    subgraph K8s["Kubernetes 集群"]
        subgraph Control["控制面（生命周期管理）"]
            APIServer["API-Server\n平台管理网关"]
            WS["Workspace CR\n工作空间声明"]
            Operator["Workspace Operator\n监听并调和"]
        end

        subgraph Data["数据面（业务访问，不经 API-Server）"]
            Ingress["Ingress\n统一入口（经 workspace-gateway）"]
            Pod["Workspace Pod\n用户开发环境"]
        end

        subgraph Storage["持久化存储（Workspace 删除后保留）"]
            PVC["PVC\n存储声明"]
            PV["静态 PV\n映射 OSS 子路径"]
        end
    end

    OSS[("OSS 对象存储\n/workspaces/{ws}")]

    User -->|"创建 / 启停 / 唤醒"| APIServer
    APIServer -->|"读写 CR（经 K8s API）"| WS
    Operator <-->|"监听并更新状态"| WS
    Operator -->|"编排 Deployment"| Pod
    Operator -->|"创建"| PVC
    Operator -->|"创建"| PV

    User -->|"访问开发环境 HTTP/WS"| Ingress
    Ingress -->|"按 Host 路由转发"| Pod

    Pod -->|"挂载 /workspace"| PVC
    PVC -->|"静态绑定"| PV
    PV -->|"CSI / ossfs 读写"| OSS
```

> 详细链路拆解见：[入站网络流量路径](network_flow_external_to_pod.md)（外层 Nginx / 泛域名 Ingress / `workspace-gateway`）、[OSS 存储架构](oss_storage_architecture.md)（CSI 控制面 / 节点插件 / ossfs FUSE Pod）。

---

## 2. 核心组件作用与职责解析

整个部署方案由 **CRD 与 Operator**、**Ingress 与统一入口网关（workspace-gateway）**、**OSS CSI 存储层（ossfs 1.0）** 以及 **API-Server** 四大板块构成，它们各司其职、紧密配合：

### 🧬 (1) CRD (自定义资源) 与 Workspace Operator

* **组件构成**：自定义资源声明 `workspaces.ai.example.com`（CRD）与后台控制器 `controller-manager`（Operator）。
* **核心作用**：**整个工作空间生命周期的“大脑”与执行引擎。**
* **具体职责**：
  * **资源状态监听**：不断轮询监听 K8s 集群中 Workspace 实例的创建、修改和删除事件。
  * **子资源编排（一键拉起）**：根据 Workspace 的声明规格，自动创建并管理对应的 `PersistentVolumeClaim`（持久化卷）、`Deployment`（计算负载）和 `Service`（为网关提供 EndpointSlice 后端发现）。在当前默认的统一入口网关模式下（`--disable-per-workspace-ingress=true --unified-gateway-namespaces=bocomwork`），Operator **跳过为每个 Workspace 创建独立 `Ingress`**（仅非统一网关命名空间或关闭开关时走旧模式创建 `<ws>-ingress`）。计算与网络子资源建立 **Owner Reference（所有者引用）** 确保级联删除，而存储卷（PVC/PV）不绑定 Owner Reference，Workspace 删除后数据与卷对象持久保留。
  * **OSS 静态卷自动创建**：当 `spec.storage.storageClass`（或集群默认存储类）命中 OSS 时，Operator 直接创建静态 PV（名称 `<workspace>-pv`，子路径 `/workspaces/<workspace-name>`，`ReadWriteMany`，`reclaimPolicy: Retain`），再创建精确绑定该 PV 的 PVC（`<workspace>-pvc`）。SC 中的 `bucket` / `url` / `otherOpts` / `fuseType` / `sigVersion` / `region` / Secret 引用会被透传到 PV。非 root 运行（`--default-run-as-user`）要求 `otherOpts` 含 `uid=<UID>,gid=<UID>`，operator 仅对满足该条件的 OSS PV 切换非 root，详见 `docs/runbooks/workspace-nonroot-migration.md`。
  * **会话超时自动休眠（`idleTimeout`）**：以 `Status.LastActiveTime` 为起点计时（创建/API 唤醒/从非 Running 进入 Running 时更新），**不是**根据 Ingress 实时流量判断“是否有人在用”。超过 `idleTimeout` 后 Operator 将 Deployment 副本缩至 `0`，状态为 `Sleeping`。唤醒需通过 API（更新 `lastActiveTime`）或将 `stopped` 置回 false 后由控制器拉起。
  * **副本管理**：Deployment 的 `replicas` 始终由 Operator 根据 `stopped` / `idleTimeout` 写入，无需额外扩缩容组件。

### 🌐 (2) Ingress 与统一入口网关（workspace-gateway）

* **组件构成**：`ingress-nginx-controller` + 单条静态泛域名规则 `workspace-unified-wildcard-ingress`（`*.bocomcode`）+ `workspace-gateway`（`agent-deploy-system` 命名空间，4 副本）。
* **核心作用**：**南北向统一流量入口与按 Host 的动态路由转发。**
* **具体职责**：
  * **端口绑定与网络透传**：`ingress-nginx-controller` 以 Service NodePort `:32080`/`:32443`（Pod 网络）运行，流量可从全集群任意节点进入（方案 B，外层 Nginx upstream 指向全集群节点 `:32080`），实现高性能、可漂移的流量接入。
  * **泛域名统一路由（零 reload）**：`ingress-nginx` 只需维护一条静态泛域名规则 `*.bocomcode`，将所有工作空间流量统一转给 `workspace-gateway`，新 Workspace 启停不再触发 `ingress-nginx` 配置重载。`workspace-gateway` 通过 Watch `Workspace` 与 `EndpointSlice` 在内存中维护路由表，按请求 `Host`（如 `ws-user01.bocomcode`）直接转发到对应的 Ready Pod IP；存量未清理的 `<ws>-ingress`（精确匹配优先于泛域名）仍保持兼容，并可通过 `workspace-gateway-cleanup` 平滑迁移或回滚。
  * **长连接（WebSocket / SSE）支持**：`ingress-nginx` 与 `workspace-gateway` 全程透传 WebSocket 与 SSE 流式响应，为网页终端（Terminal）、Agent 实时输出与代码热编译提供低延迟双向通道。

### 💾 (3) OSS 存储层：CSI 驱动 + ossfs 1.0（当前唯一生产方案）

* **组件构成**：
  * `deploy/oss/csi-controller.yaml`：CSI **控制面** Deployment `csi-controller-oss`（1 副本），负责 Attach/Detach，并在目标节点创建/删除 FUSE Pod；
  * `deploy/oss/csi-plugin.yaml`：CSI **节点面** DaemonSet `csi-plugin-oss`（每节点 1 个），向 kubelet 注册驱动、执行 NodePublish/Unpublish、把 FUSE 挂载点 bind-mount 进业务 Pod；
  * **FUSE Pod**：每个卷一个，运行在 `ack-csi-fuse` 命名空间，内部运行 **ossfs 1.0** 客户端，真正完成 OSS 挂载与读写；
  * `deploy/oss/storageclass.yaml`：StorageClass `alicloud-oss`，声明 Bucket、内网 Endpoint 与 ossfs 1.0 挂载参数；
  * `deploy/oss-public/`：公共共享 OSS PV/PVC（`global-oss-share-pv` / `global-oss-share-pvc`）。
* **核心作用**：**数据持久化、跨节点漂移与多用户物理隔离。**
* **具体职责**：
  * **个人空间隔离**：Operator 为每个 Workspace 固定使用 `/workspaces/<workspace-name>` 子路径，天然实现按用户/工作空间的目录隔离；容器内表现为 `/workspace`（以及 opencode 的 `config` / `share` / `state` / `cache` 子路径）。
  * **工作现场持久化**：开发人员在 `/workspace` 中写入的代码、会话日志、插件配置或 LLM 聊天记录，经内核 FUSE 由 ossfs 异步上传至 OSS Bucket。
  * **无损休眠与重启**：工作空间休眠（副本缩 0）或漂移到其他节点重启时，计算资源被销毁重建，但 OSS 上数据不受影响；新 Pod 重新挂载同一子路径即可恢复现场。
  * **共享资产**：公共工具包等读多写少资源通过独立共享 Bucket 前缀与 RWX PVC 下发，挂载到 `/data/oss-shared` 等路径，与个人数据隔离。
  * **删除保护**：删除 Workspace 时 Operator **不删除** PV/PVC，也不清空 OSS 前缀；数据由管理员显式清理。
* **为什么固定 ossfs 1.0**：Agent 的 edit、编译、`npm/pip` 安装均为随机写密集场景，ossfs 2.0 官方不建议该场景使用；1.0 的 `-o max_stat_cache_size=100000 -o allow_other` 参数成熟稳定。

### 🔌 (4) API-Server (轻量级网关)

* **组件构成**：一个独立编译部署的 Go Web 服务，挂载了专用的 ServiceAccount `api-server-sa`。
* **核心作用**：**前端 Portal 与 Kubernetes 底层集群之间的通信桥梁。**
* **具体职责**：
  * **屏蔽集群复杂度**：对外（面向网页 Launcher 或三方平台）提供简洁的 HTTP RESTful 接口（创建、唤醒、停止、查询状态），避免外部系统直接使用复杂的 Kubernetes 证书和 SDK。
  * **用户身份与参数映射**：接收 HTTP 请求中的自定义参数（如自定义镜像、环境变量、挂载路径 `volumeMounts`、容器入口 `command`、容器后置脚本 `postStartScript` 以及调度命名空间 `namespace`），并在校验后组装成标准的 K8s CR 结构体提交给集群。
  * **状态轮询与阻塞等待**：在拉起或唤醒时，提供阻塞机制（默认 30 秒超时，可通过 `WORKSPACE_POLL_TIMEOUT` 调整），API-Server 会在后台监听 Pod 是否 Ready，并在容器完全可以提供服务时才向请求端返回成功状态，确保极佳的用户体验。

---

## 3. 组件间的生命周期协同工作流

我们以一个典型的**创建工作空间**过程，展示各组件的协同配合：

```text
 1. 外部请求 -> API-Server (带参数 {"userId": "user1", "namespace": "bocomwork", "port": 1234})
 2. API-Server -> 在 K8s 对应命名空间创建名为 "ws-user1" 的 Workspace 自定义对象
 3. Operator (监听到事件) -> 开始调和：
    a. 创建静态 PV ws-user1-pv（path=/workspaces/ws-user1，RWX，Retain）并创建 PVC ws-user1-pvc 精确绑定
    b. 创建 Deployment (注入用户指定的镜像、端口 1234、挂载参数及 postStart 脚本，/workspace 使用子路径 workspace)
    c. 创建 Service (供 EndpointSlice 暴露 Ready Pod 端点；统一入口网关模式下跳过单 Workspace Ingress)
 4. Pod 调度到节点 -> kubelet 发起 Attach：
    a. csi-controller-oss 在目标节点 ack-csi-fuse 命名空间创建 FUSE Pod
    b. FUSE Pod 内 ossfs 1.0 挂载 bucket:/workspaces/ws-user1 到宿主机挂载点
    c. csi-plugin-oss 执行 NodePublish，把挂载点 bind-mount 到 Pod 卷目录
 5. Pod 启动成功 -> 运行后置脚本 (postStartScript) -> 容器服务就绪 (处于 Running)
 6. workspace-gateway 监听到 Workspace 与 EndpointSlice 就绪 -> 内存路由表即时生效（无需 Ingress reload）
 7. API-Server 轮询检测到 Workspace 状态变为 Running -> 向外部返回 "http://ws-user1.bocomcode" 访问入口
 8. 开发人员经外部 Nginx 访问 IP/bocomwork/ws/user1/ -> 改写 Host=ws-user1.bocomcode 命中静态泛域名 Ingress -> workspace-gateway 直达目标 Pod
```

> 停止/休眠链路是上述流程的逆过程：副本缩至 0 → NodeUnpublish 触发 ossfs flush → Controller 删除该卷的 FUSE Pod → PVC/PV 保留（Retain），OSS 数据不动。写入/关闭的时序风险与缓解建议见 [oss_storage_architecture.md](oss_storage_architecture.md)。

---

## 4. 存储方案边界（定版）

| 方案 | 当前定位 | 文档位置 |
| :--- | :--- | :--- |
| **OSS + ossfs 1.0** | **生产唯一方案** | [offline_deployment_guide.md](../runbooks/offline_deployment_guide.md) 主线、[oss_storage_architecture.md](oss_storage_architecture.md) |
| Local Path 本地物理盘 | 附录备选（演练/性能对照/临时环境） | [offline_deployment_guide.md](../runbooks/offline_deployment_guide.md) 附录 A |
| NAS / NFS 网络共享 | 附录备选（存量迁移过渡/应急回退） | [offline_deployment_guide.md](../runbooks/offline_deployment_guide.md) 附录 B |
| 阿里云 ACK 部署包 | **暂不启用**（后续上云参考） | [offline_deployment_guide.md](../runbooks/offline_deployment_guide.md) 附录 C、[../deploy-ack/README.md](../../deploy-ack/README.md) |
