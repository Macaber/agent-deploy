# Workspace 自定义资源 (CRD) 使用配置手册

本文档是 `Workspace` 自定义资源的完整参数配置和状态监控使用手册。它详细列出了 Spec (规格配置) 和 Status (状态反馈) 的全部参数作用、格式规范及配置示例。

---

## 1. 资源声明基础模版

在 Kubernetes 中，工作空间的定义采用如下标准声明：

```yaml
apiVersion: ai.example.com/v1alpha1
kind: Workspace
metadata:
  name: ws-alice               # 1. 工作空间资源的唯一标识（建议用 ws-<username>）
  namespace: default           # 2. 部署的 Namespace 命名空间
spec:
  owner: alice                 # 3. 拥有者用户 ID
  idleTimeout: 30m             # 4. 自 lastActiveTime 起的最长运行窗口（到时休眠）
  stopped: false               # 5. 手动启停状态位
  runtime:                     # 6. 容器运行规格定义
    image: smanx/opencode:latest
    port: 4096
    cpu: "1"
    memory: "2Gi"
    env:
      - name: OPENCODE_SERVER_PASSWORD
        value: "mysecret123"
  storage:                     # 8. 存储配额与策略
    size: 10Gi
    storageClass: alicloud-oss # 当前生产定版：OSS + ossfs 1.0
```

> 存储方案已定版为 **OSS 对象存储卷 + ossfs 1.0**（见 [storage_plan.md](../architecture/storage_plan.md)）。NAS/NFS 与 Local Path 仅作为附录备选，不建议在新工作空间中指定。

---

## 2. 配置参数详解 (Spec)

`spec` 字段用于定义您期望该工作空间达到的运行规格，包含容器、存储、休眠、网络等属性。

### A. 基础管理参数

| 参数名 | 数据类型 | 是否必填 | 作用描述 | 示例值 |
| :--- | :--- | :--- | :--- | :--- |
| **`owner`** | `string` | **是** | 声明该独立工作空间归属的用户 ID。 | `"alice"`, `"user_1001"` |
| **`stopped`** | `boolean` | 否 | 手动启停控制开关。<br>设为 `true`：触发手动挂起，副本数降为 0（容器销毁以释放 CPU/内存算力，数据保存在 OSS 持久卷中）。<br>设为 `false` 或不填：处于正常激活运行状态。 | `true`, `false` |
| **`idleTimeout`** | `string` | 否 | **会话/最大运行窗口**：自 `status.lastActiveTime` 起经过该时长后自动缩容至 0（`Sleeping`）。**不是**“检测用户停止操作后的闲置”。`lastActiveTime` 在创建、API 唤醒/创建更新、以及从 Sleeping/Stopped 等进入 Running 时刷新；**不会**因业务 HTTP 流量自动刷新。省略则不会按该规则自动休眠。Go 时长格式。 | `"15m"` (15分钟)<br>`"2h"` (2小时) |

---

### B. 运行环境配置 (Spec.Runtime)

`spec.runtime` 定义工作空间使用的基础容器镜像、端口和系统算力资源限额：

| 子参数名 | 数据类型 | 是否必填 | 作用描述 | 示例值 |
| :--- | :--- | :--- | :--- | :--- |
| **`image`** | `string` | **是** | 启动开发空间所用的基础容器镜像。 | `"smanx/opencode:latest"`<br>`"codercom/code-server:v2"` |
| **`port`** | `int32` | 否 | 容器内开发服务监听的端口号。<br>若缺省：对于 `nginx` 镜像自动使用 `80`，对于其他镜像自动使用 `8080`（API-Server 创建 `opencode` 时会设为 `4096`）。 | `4096`, `8080` |
| **`cpu`** | `string` | 否 | 分配给该容器的 CPU 计算限额（Limit）。请求配额（Request）自动设为限额的 50%（Burstable QoS，支持超卖弹性调度）。<br>若缺省：默认为 `"500m"` (0.5核 limit / 0.25核 request)。 | `"1"` (1核 limit / 0.5核 request)<br>`"2"` (2核 limit / 1核 request) |
| **`memory`** | `string` | 否 | 分配给该容器的内存计算限额（Limit）。请求配额（Request）自动设为限额的 50%（Burstable QoS，支持超卖弹性调度）。支持纯数字（自动补齐 Gi）或带单位。<br>若缺省：默认为 `"1Gi"` (1Gi limit / 512Mi request)。 | `"2"` 或 `"2Gi"` (2Gi limit / 1Gi request)<br>`"4Gi"` |
| **`runtimeClassName`** | `string` | 否 | **容器运行时沙箱名称**（例如 `"kata"`、`"kata-qemu"` 等）。指定后由 Kata Containers 独立 MicroVM 内核沙箱运行 Pod，从物理底层彻底防止宿主机内核逃逸。 | `"kata"`, `"kata-qemu"` |
| **`env`** | `array` | 否 | 注入该开发容器中的环境变量键值对列表。常用于传递 API Key、初始化密码或系统配置。 | 见下文示例 |

#### Env 变量配置语法示例：
```yaml
env:
  - name: OPENCODE_SERVER_USERNAME
    value: "admin"
  - name: OPENCODE_SERVER_PASSWORD
    value: "password123"
```

---

### C. 存储持久化配置 (Spec.Storage)

`spec.storage` 用于控制用户的持久化卷（PVC）的分配大小及类型：

| 子参数名 | 数据类型 | 是否必填 | 作用描述 | 示例值 |
| :--- | :--- | :--- | :--- | :--- |
| **`size`** | `string` | **是** | 持久化卷的容量声明。OSS 方案下该值是 **PVC/PV 的声明容量**，不代表 OSS 实际上限（对象存储按实际用量计费）。 | `"1Gi"`, `"20Gi"` |
| **`storageClass`** | `string` | 否 | 绑定的 Kubernetes StorageClass 名称。**生产环境填写 `alicloud-oss`**（OSS + ossfs 1.0）。省略时按以下顺序解析：① controller 的 `DEFAULT_STORAGE_CLASS` 环境变量；② 集群默认 StorageClass（带 `storageclass.kubernetes.io/is-default-class="true"` 注解）。 | `"alicloud-oss"` |

> **OSS 方案下的卷语义（重要）**
>
> * Operator 检测到 StorageClass 的 provisioner 为 `ossplugin.csi.alibabacloud.com`（或名称含 `oss`）时，会为该 Workspace 自动创建**静态 PV**（名称 `<workspace>-pv`，子路径固定 `/workspaces/<workspace-name>`，`ReadWriteMany`，`reclaimPolicy: Retain`），再创建精确绑定的 PVC `<workspace>-pvc`。
> * 容器内 `/workspace` 挂载该 OSS 卷的 `workspace` 子路径；opencode 镜像还会额外挂载 `config` / `share` / `state` / `cache` 子路径。
> * **删除 Workspace 不会删除 PV/PVC，也不会清空 OSS 数据**；如需彻底清理，必须由管理员显式删除 PVC/PV 并清理 OSS 前缀。
> * 写入由 ossfs（1.0 客户端）异步上传；写完大文件后建议在容器内执行 `sync` 再停止工作空间，详见 [oss_storage_architecture.md](../architecture/oss_storage_architecture.md) 第 5 节。
> * NAS/NFS 与 Local Path 为附录备选方案（见 [offline_deployment_guide.md](../runbooks/offline_deployment_guide.md) 附录 A/B），不作为生产默认。

---

### D. 高级卷挂载配置 (Shared & ConfigMap Volume Mounts)

支持将已有的共享 PVC 磁盘或 Kubernetes ConfigMap 挂载至容器（及初始化容器）：

| 参数名 | 数据类型 | 作用描述 | 示例 |
| :--- | :--- | :--- | :--- |
| **`sharedVolumeMounts`** | `array` | 预先存在的共享存储卷 (PVC) 挂载列表。 | `[{"pvcName": "shared-pvc", "mountPath": "/shared", "readOnly": true}]` |
| **`configMapVolumeMounts`** | `array` | Kubernetes ConfigMap 配置文件挂载列表。 | `[{"configMapName": "bocomwork-config", "mountPath": "/etc/bocomwork", "readOnly": true}]` |

#### 配置示例：
```yaml
sharedVolumeMounts:
  - pvcName: "global-oss-share-pvc"   # 公共共享 OSS PVC（OSS + ossfs 1.0）
    mountPath: "/data/oss-shared"
    readOnly: true
configMapVolumeMounts:
  - configMapName: "bocomwork-config"
    mountPath: "/etc/bocomwork"
    readOnly: true
```

> 共享 PVC 由管理员预先创建（生产默认 `global-oss-share-pvc`，对应 OSS PV `global-oss-share-pv`，`path: /shared-assets`）。同一 PV 使用 `ReadWriteMany`，可被多个 Workspace 同时挂载。

---

### E. 网络隔离策略配置 (Spec.NetworkPolicy)

Operator 默认会为每个 Workspace 创建 NetworkPolicy，禁止 Workspace Pod 之间直接访问；您可以在 `spec.networkPolicy` 中声明出站规则，或显式关闭隔离：

| 参数名 | 数据类型 | 是否必填 | 作用描述 | 示例值 |
| :--- | :--- | :--- | :--- | :--- |
| **`disabled`** | `boolean` | 否 | 是否禁用 NetworkPolicy。默认 `false`；即使省略整个 `networkPolicy` 字段也会创建策略。 | `false`, `true` |
| **`blockedCIDRs`** | `array` | 否 | **额外禁止出站的网段列表**。默认已拦截 RFC1918 私网、`100.64.0.0/10` 和链路本地网段，防止访问其他 Pod、节点、VPC 服务及云元数据。 | `["203.0.113.0/24"]` |
| **`allowedCIDRs`** | `array` | 否 | **精准白名单放行的 IP/网段列表**。用于特批放行企业内部大模型推理服务（LLM Gateway）或内网 GitLab。 | `["10.10.20.5/32", "192.168.1.100/32"]` |
| **`allowedNamespaces`** | `array` | 否 | **按命名空间放行的出站规则列表**，用于访问被私网默认拦截的集群内共享服务（如 `monitoring` 命名空间的 OpenTelemetry Collector）。每条规则包含 `namespace`（目标命名空间名）、`podSelector`（Pod 标签选择，可省略表示全部 Pod）、`ports`（放行的 TCP 端口列表，可省略表示全部端口）。按标签匹配，目标 Pod 重建换 IP 后依然生效。 | `[{"namespace": "monitoring", "podSelector": {"app.kubernetes.io/name": "otel-collector"}, "ports": [4318]}]` |

#### 网络策略配置示例：
```yaml
networkPolicy:
  blockedCIDRs:
    - "10.0.0.0/8"
    - "192.168.0.0/16"
  allowedCIDRs:
    - "10.10.20.5/32"      # 企业私有大模型网关
    - "192.168.1.100/32"   # 内网自建 GitLab
  allowedNamespaces:
    - namespace: monitoring
      podSelector:
        app.kubernetes.io/name: otel-collector   # 与 collector Service 的 spec.selector 保持一致
      ports: [4318]           # OTLP/HTTP（gRPC 为 4317）
```

> **平台管理员（controller 级全局放行）**：如需对**所有** Workspace 统一放行而无需逐个修改 CR，可在 controller-manager 部署上设置环境变量 `NETPOL_ALLOWED_NAMESPACES`（或启动参数 `--netpol-allowed-namespaces`），取值为与 `allowedNamespaces` 完全相同结构的 JSON 数组。Operator 会在每次调谐时自动把该规则并入每个 Workspace 的 NetworkPolicy，并与 CR 级 `allowedNamespaces` 去重合并。示例见 `config/manager/manager.yaml` 中的注释配置。

---

## 3. 运行状态反馈详解 (Status)

`status` 字段由 Operator 控制器实时观测和更新，您可以通过查询 status 来得知当前空间处于什么阶段、如何访问。

| 状态参数名 | 数据类型 | 作用描述 | 示例值 |
| :--- | :--- | :--- | :--- |
| **`phase`** | `string` | 当前生命周期的状态阶段（详细定义见下表）。 | `"Running"`, `"Sleeping"` |
| **`podName`** | `string` | 当前集群中实际运行的容器 Pod 的名称。当处于休眠或停止时，此值为空。 | `"ws-alice-deploy-66bfdfb459-vrwsn"` |
| **`pvcName`** | `string` | 绑定到该工作空间的存储卷（PersistentVolumeClaim）名称。 | `"ws-alice-pvc"` |
| **`endpoint`** | `string` | 工作空间对外的 HTTP 访问链接域名入口。 | `"ws-alice.localhost"`, `"ws-alice.domain.com"` |
| **`lastActiveTime`**| `datetime` | `idleTimeout` 计时起点。创建、API 唤醒/更新启动、以及 phase 转入 Running 时写入；**非**实时流量活跃探测。 | `"2026-06-25T10:14:01Z"` |

### 状态阶段 (Status.Phase) 转换定义

* **`Pending`**: 准备中。Operator 正在处理基础资源（例如等待 OSS 持久卷 PVC 绑定、FUSE Pod 就绪）。
* **`Starting`**: 启动中。正在调度 Pod、拉取镜像或初始化存储子路径。
* **`Running`**: 运行中。容器内部的服务已准备就绪，可以通过 `endpoint` 域名正常打开网页访问。
* **`Sleeping`**: 休眠中。因自 `lastActiveTime` 起已超过 `idleTimeout`（会话运行窗口到期），容器已销毁释放算力，数据仍在 OSS 持久卷。通过 API「唤醒」更新 `lastActiveTime` 后可再拉起。
* **`Stopped`**: 已停止。用户手动点击了“关闭工作空间”，副本数被安全缩容到 0，数据完整保留。
* **`Failed`**: 运行失败。可能由于镜像拉取失败、CPU/内存配额不足或持久化挂载出错等原因导致。
