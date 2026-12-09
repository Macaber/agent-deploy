# Agent 工作空间 Operator - 离线生产环境部署手册（OSS + ossfs 1.0 主线）

本文档提供在**完全离线（Air-Gapped / 孤岛网络）**的自建 Kubernetes 集群上完成平台部署的完整指南，覆盖镜像打包、离线导入、**OSS 对象存储卷（CSI + ossfs 1.0）存储层**、Ingress 网关、内网 DNS 解析、**统一出站控制（Unified Egress）**、**统一入口网关（`workspace-gateway`）**、Operator / API-Server 安装、**Prometheus + Grafana 监控可观测性**、Kata + RBAC + NetworkPolicy 三维安全加固，以及逐项验收清单。

> **存储方案结论（已定版，2026-11-04）**
>
> * 生产环境**统一使用 OSS 对象存储卷 + ossfs 1.0**（CSI `fuseType: ossfs`）作为工作空间持久化存储，**不启用 ossfs 2.0**。
> * 个人工作空间卷由 Operator 按 StorageClass `alicloud-oss` 自动创建**静态 PV**（子路径 `/workspaces/<workspace-name>`）+ RWX PVC；公共资产使用共享 PV/PVC `global-oss-share-pv` / `global-oss-share-pvc`（`path: /shared-assets`）。
> * **NAS / NFS 与 Local Path 不再是生产方案**，仅作为文末 **附录 A**（Local Path）/ **附录 B**（NAS / NFS）的备选保留；**阿里云 ACK 部署包 `deploy-ack/` 暂不启用**（**附录 C**）。
> * 唯一权威依据：[`docs/architecture/storage_plan.md`](../architecture/storage_plan.md)；运行期数据链路、四组件关系与排障：[`docs/architecture/oss_storage_architecture.md`](../architecture/oss_storage_architecture.md)。

---

## 增量升级参考入口

* **仅在已有集群升级 Unified Egress**（2026-11-20 增量路线）：参考文末 **附录 D** 与 [统一出站投产手册](releases/egress-production-runbook.md)，无需重跑存储、Ingress、DNS 与 Kata 步骤。
* **仅在已有集群升级 v1.0.46（`workspace-gateway` + 统一边界 ConfigMap）**：参考 [v1.0.46 升级投产手册](releases/v1.0.46-production-runbook.md)，注意必须先部署并验收 `workspace-gateway`，再升级 Operator。
* **全新离线集群部署**：按本文 **步骤 1 – 步骤 11** 线性执行即可，已包含 Unified Egress、`workspace-gateway` 与监控接入的完整主线步骤。

## 方案结论与适用范围

### 结论速览

| 决策项 | 结论 |
| :--- | :--- |
| 存储介质 | OSS 对象存储（Bucket + 前缀），**不落本地盘、不挂 NAS** |
| 挂载客户端 | **ossfs 1.0**（`fuseType: ossfs`），全集群统一，不启用 ossfs 2.0 |
| 个人工作空间卷 | SC `alicloud-oss` → Operator 自动创建静态 PV `<workspace>-pv`（`path: /workspaces/<workspace-name>`）+ RWX PVC `<workspace>-pvc`，`reclaimPolicy: Retain` |
| 公共共享卷 | 静态 PV `global-oss-share-pv` + PVC `global-oss-share-pvc`（`default` 命名空间，`path: /shared-assets`），供 `spec.sharedVolumeMounts` 引用 |
| 删除 Workspace | **不删除** PV / PVC / OSS 数据，也**不清理** OSS 前缀 |
| 默认存储类 | `DEFAULT_STORAGE_CLASS` 环境变量优先，其次集群默认 SC 注解；生产应指向 `alicloud-oss` |
| 阿里云 ACK 部署包 | `deploy-ack/` **暂不启用**，仅作附录 C 参考 |
| NAS / NFS、Local Path | **附录备选**，仅用于离线演练、性能对照、存量迁移过渡或应急回退 |

### 为何选 OSS + ossfs 1.0

1. **随机写安全**：Workspace 内运行的 Agent（opencode 等）存在大量 edit、编译、`npm/pip` 安装等随机写操作。ossfs 2.0 官方明确不建议用于随机写场景，ossfs 1.0 对随机写成熟稳定，因此**统一锁定 1.0**。
2. **容量与运维成本**：OSS 容量按需扩展，无需维护 NFS 服务端或单机目录；Pod 可在任意节点漂移，不受 Local Path 节点绑定限制。
3. **与 Operator 能力匹配**：Operator 已内建 OSS 静态 PV 自动创建（`reconcilePVC`）、子路径隔离、RWX 共享与 `Retain` 保留语义，无需额外组件。
4. **共享资产复用**：公共工具包通过独立 Bucket 前缀 + RWX 共享 PVC 下发，与个人数据物理隔离。

> 历史演进、备选方案对比与迁移路径见 [`docs/architecture/storage_plan.md`](../architecture/storage_plan.md) 与 [`docs/storage_migration_guide.md`](storage_migration_guide.md)；本文只描述**已定版主线**。

### ossfs 1.0 固定参数（不得与 2.0 参数混用）

| 位置 | 参数 | 说明 |
| :--- | :--- | :--- |
| `StorageClass alicloud-oss` | `fuseType: "ossfs"` | 指定 1.0 客户端；`ossfs2`、`direct` 均不使用 |
| SC / PV | `otherOpts: "-o max_stat_cache_size=100000 -o allow_other"` | 1.0 参数；`allow_other` 保证容器内非 root 用户可读写 |
| SC / PV | `url: "http://<oss-endpoint>"` | 专有云/内网 OSS 显式写协议与内网 Endpoint（不写协议会被驱动强制补 `https://`） |
| SC（按需） | `sigVersion: "v4"` + `region` | 仅当 Bucket 为公共云新建 Bucket（2025-09-01 起强制 V4）时添加；存量专有云 Bucket 保持 V1，不要加 |

> ⚠️ **禁止混用**：1.0 与 2.0 的挂载参数不兼容。在 `fuseType: ossfs` 的 SC/PV 中出现 2.0 专属参数（或反之）会导致挂载失败。

### 组件与清单对照

| 层次 | 组件 / 清单 | 职责 |
| :--- | :--- | :--- |
| CSI 控制面 | [csi-controller.yaml](../../deploy/oss/csi-controller.yaml)（`csi-controller-oss`，1 副本） | Attach/Detach，在 `ack-csi-fuse` 命名空间创建/删除 FUSE Pod |
| CSI 节点面 | [csi-plugin.yaml](../../deploy/oss/csi-plugin.yaml)（`csi-plugin-oss` DaemonSet） | 向 kubelet 注册驱动、NodePublish/Unpublish、bind-mount 到 Workspace Pod |
| 数据面 | FUSE Pod（每卷一个，运行 ossfs 1.0） | 真正挂载 OSS，负责缓存与上传下载 |
| 凭证 | [secret.yaml](../../deploy/oss/secret.yaml)（`default/oss-secret`） | OSS AccessKey，供 SC 与 PV 的 secret 引用 |
| 个人卷 | [storageclass.yaml](../../deploy/oss/storageclass.yaml)（`alicloud-oss`） | 声明 Bucket / Endpoint / ossfs 1.0 参数；Operator 据此创建静态 PV |
| 共享卷 | [shared_pv_template.yaml](../../deploy/oss-public/shared_pv_template.yaml)、[shared_pvc_template.yaml](../../deploy/oss-public/shared_pvc_template.yaml) | 公共资产 RWX 共享（`global-oss-share-pv` / `global-oss-share-pvc`） |
| 统一出站控制 | [egress-install.yaml](../../deploy/production-egress/egress-install.yaml)、[egress-boundary.old.yaml](../../deploy/production-egress/egress-boundary.old.yaml)（新集群复制一份填网段）、[egress-legacy-initial.yaml](../../deploy/production-egress/egress-legacy-initial.yaml) | `workspace-egress-boundary` 网段清单、Envoy + `egress-guard` + `egress-sync` 共享出站代理 |
| 统一入口网关 | [workspace-gateway-deploy.yaml](../../deploy/workspace-gateway-deploy.yaml) | 4 副本路由网关 + `*.bocomcode` 泛域名 Ingress，替代单 Workspace 独立 Ingress |
| 监控与看板 | [prometheus-agent-deploy.yaml](../../deploy/prometheus/prometheus-agent-deploy.yaml)、[workspace-operator.json](../../deploy/grafana/dashboards/workspace-operator.json)、[workspace-gateway.json](../../deploy/grafana/dashboards/workspace-gateway.json) | 集群内轻量 Prometheus Agent 推送（或 ServiceMonitor/Scrape）+ Grafana 全链路看板与网关专属看板 |

> 四个运行期组件（控制面 / 节点面 / ossfs FUSE Pod / Workspace Pod）的调用链与故障域，见 [`docs/architecture/oss_storage_architecture.md`](../architecture/oss_storage_architecture.md)。

---

## 部署工作流总览

```mermaid
graph TD
    subgraph ONLINE["有网环境 · 开发机 / 中转机"]
        A["1. 打包主线镜像与部署清单"] --> B["导出镜像 tar 与 YAML 清单"]
    end

    subgraph OFFLINE["离线生产环境 · 自建 K8s 集群"]
        C["2. 导入私有镜像仓库 Harbor / 节点"] --> D["3. 部署 OSS 存储层"]
        D --> E["4. 部署 Ingress 路由网关"]
        E --> F["5. 配置内网 DNS 泛域名"]
        F --> G["6. 部署统一出站控制 (Unified Egress)"]
        G --> H["7. 部署统一入口网关 (workspace-gateway)"]
        H --> I["8. 部署 Operator 与 API-Server"]
        I --> J["9. 部署监控 (Prometheus + Grafana)"]
        J --> K["10. Kata + RBAC + NetworkPolicy 安全加固"]
        K --> L["11. 验收：存储 / 出站 / 网关 / 监控 / 安全 / 持久化"]
    end

    B -->|U 盘 / 移动硬盘中转| C
```

| 步骤 | 目标 | 关键产物 |
| :--- | :--- | :--- |
| 步骤 1 | 在联网环境准备镜像与清单 | `deploy/` 下的 `.tar` 与 YAML |
| 步骤 2 | 镜像入库到内网 Harbor（或节点直导） | 全部镜像可从内网拉取 |
| 步骤 3 | 打通 OSS 存储层 | `alicloud-oss` SC、`oss-secret`、共享 PV/PVC |
| 步骤 4 | 部署 Ingress 入口控制器 | `ingress-nginx` + `worker-shutdown-timeout` |
| 步骤 5 | 域名解析 | `*.yourdomain.local` A 记录 |
| 步骤 6 | 部署统一出站控制（前置网段 ConfigMap 与代理） | `workspace-egress-boundary`、`workspace-egress`、`workspace-egress-config` |
| 步骤 7 | 部署统一入口网关（**必须在 Operator 之前**） | `workspace-gateway`（4 副本）+ `workspace-unified-wildcard-ingress` |
| 步骤 8 | 部署控制器与控制台 | CRD、Operator（`install.yaml`）、API-Server（3 副本） |
| 步骤 9 | 部署监控与看板 | Prometheus Agent / ServiceMonitor、Grafana 看板 |
| 步骤 10 | 加固 Agent 运行环境 | Kata RuntimeClass、RBAC 默认值、NetworkPolicy |
| 步骤 11 | 逐项验收 | 存储生效 + 出站/网关就绪 + 监控出数 + 安全隔离 + 数据持久化 |

---

## 步骤 1：有网环境资源打包 (开发机)

> 只有**主线必需**的镜像与清单必须打包；Local Path、NAS/NFS 的镜像属于**附录选装**，仅在需要启用附录 A / 附录 B 时才需要准备。

### 1.1 拉取与构建镜像

```bash
# 0. 创建离线资源目录（kata 为可选安全加固包）
mkdir -p ./deploy/kata

# 1. Kata Containers 静态运行环境包（可选但推荐，用于步骤 7 的内核隔离）
# 官方下载: wget -P ./deploy/kata/ https://github.com/kata-containers/kata-containers/releases/download/3.2.0/kata-static-3.2.0-amd64.tar.xz
# 加速下载: curl -Lo ./deploy/kata/kata-static-3.2.0-amd64.tar.xz https://ghfast.top/https://github.com/kata-containers/kata-containers/releases/download/3.2.0/kata-static-3.2.0-amd64.tar.xz

# 2. 【主线必需】Agent 运行镜像与 Ingress 组件
#    注意：开发机为 Mac 时必须指定 --platform linux/amd64，确保拉取 x86 镜像
docker pull --platform linux/amd64 smanx/opencode:latest
docker pull --platform linux/amd64 registry.k8s.io/ingress-nginx/controller:v1.9.4
docker pull --platform linux/amd64 registry.k8s.io/ingress-nginx/kube-webhook-certgen:v1.4.0

# 3. 【主线必需】OSS CSI 存储驱动镜像（v1.36.2 新架构 = 节点插件 + 控制器 + FUSE Pod）
#    OSS 挂载自 v1.30.4+ 起由独立的 FUSE Pod（csi-ossfs 镜像）完成，不依赖宿主机 OpenSSL 等库，
#    必须同时打包以下 4 个镜像
docker pull --platform linux/amd64 registry.cn-hangzhou.aliyuncs.com/acs/csi-plugin:v1.36.2
docker pull --platform linux/amd64 registry.k8s.io/sig-storage/csi-node-driver-registrar:v2.8.0
docker pull --platform linux/amd64 registry.k8s.io/sig-storage/csi-attacher:v4.4.3
docker pull --platform linux/amd64 registry-cn-hangzhou.ack.aliyuncs.com/acs/csi-ossfs:v1.91.11.ack.1-f3157f4

# 4. 【主线必需】Unified Egress 代理与监控基础镜像
#    注：/egress-sync 二进制已内嵌在 api-server 镜像中，无需单独打包 egress-sync 镜像
docker pull --platform linux/amd64 envoyproxy/envoy:v1.40.2
docker pull --platform linux/amd64 prom/prometheus:v3.5.3

# 5. 【附录选装】仅在启用附录 A / 附录 B 时才需要
#    Local Path 本地盘镜像
docker pull --platform linux/amd64 rancher/local-path-provisioner:v0.0.30
docker pull --platform linux/amd64 rancher/library-busybox:1.31.1
#    NAS / NFS 动态存储镜像
docker pull --platform linux/amd64 registry.k8s.io/sig-storage/nfs-subdir-external-provisioner:v4.0.2

# 6. 本地构建 Operator、API Server、workspace-gateway 与 egress-guard 镜像（针对生产 x86 架构交叉编译）
cd /path/to/agent-deploy
# 构建 Operator（建议与 deploy/install.yaml 中镜像 tag 保持一致，例如 v1.0.46）
docker build --platform linux/amd64 -t workspace-operator:v1.0.46 .
# 构建 API Server（控制台页面与 /egress-sync 已内嵌在镜像中）
# 如修改过 web/portal/ 前端源码，请先执行 make portal 重新生成 cmd/api-server/portal.html
docker build --platform linux/amd64 -f Dockerfile.api-server -t api-server:v1.0.46 .
# 构建统一入口网关 workspace-gateway
docker build --platform linux/amd64 -f Dockerfile.workspace-gateway -t workspace-gateway:v0.1.0 .
# 构建统一出站代理 initContainer（workspace-egress-guard）
docker build --platform linux/amd64 -f Dockerfile.egress-guard -t workspace-egress-guard:v1.0.1 .
cd -
```

> 💡 **签名版本提醒**：阿里云 OSS 自 2025-09-01 起新建 Bucket 强制 V4 签名。若目标 Bucket 为存量专有云 Bucket（仅支持 V1），步骤 3.5 的 StorageClass 中**不要**添加 `sigVersion` / `region`；若为新建公共云 Bucket，则必须添加。

### 1.2 导出镜像与收集 YAML 部署清单

```bash
# 1. 【主线必需】导出镜像 tar
docker save smanx/opencode:latest -o ./deploy/opencode.tar
docker save registry.k8s.io/ingress-nginx/controller:v1.9.4 -o ./deploy/ingress-controller.tar
docker save registry.k8s.io/ingress-nginx/kube-webhook-certgen:v1.4.0 -o ./deploy/ingress-certgen.tar
docker save registry.cn-hangzhou.aliyuncs.com/acs/csi-plugin:v1.36.2 \
            registry.k8s.io/sig-storage/csi-node-driver-registrar:v2.8.0 \
            registry.k8s.io/sig-storage/csi-attacher:v4.4.3 \
            registry-cn-hangzhou.ack.aliyuncs.com/acs/csi-ossfs:v1.91.11.ack.1-f3157f4 \
            -o ./deploy/oss-csi-plugin.tar
docker save envoyproxy/envoy:v1.40.2 workspace-egress-guard:v1.0.1 -o ./deploy/egress-proxy-base.tar
docker save prom/prometheus:v3.5.3 -o ./deploy/prometheus-agent.tar
docker save workspace-operator:v1.0.46 -o ./deploy/workspace-operator.tar
docker save api-server:v1.0.46 -o ./deploy/api-server.tar
docker save workspace-gateway:v0.1.0 -o ./deploy/workspace-gateway.tar

# 2. 【附录选装】仅在启用附录 A / 附录 B 时导出
docker save rancher/local-path-provisioner:v0.0.30 rancher/library-busybox:1.31.1 -o ./deploy/local-path-provisioner.tar
docker save registry.k8s.io/sig-storage/nfs-subdir-external-provisioner:v4.0.2 -o ./deploy/nfs-provisioner.tar

# 3. 【主线必需】生成 Operator 一键安装包（内嵌 IMG 镜像地址）
cd /path/to/agent-deploy
GOWORK=off make build-installer IMG=workspace-operator:v1.0.46
# 当前 Makefile 已直接输出 deploy/install.yaml，无需从 dist/install.yaml 复制。
```

此时 `deploy` 目录即成为离线交付包。主线需要用到的清单如下（均在仓库 [deploy/](../../deploy) 下）：

| 清单 | 用途 | 主线必需 |
| :--- | :--- | :--- |
| `deploy/oss/csi-plugin.yaml` | CSI 节点面 DaemonSet + RBAC + `ack-csi-fuse` 命名空间 + CSIDriver | ✅ |
| `deploy/oss/csi-controller.yaml` | CSI 控制面 Deployment（创建 FUSE Pod） | ✅ |
| `deploy/oss/secret.yaml` | `oss-secret`（AK 凭证） | ✅ |
| `deploy/oss/storageclass.yaml` | `alicloud-oss` StorageClass | ✅ |
| `deploy/oss-public/shared_pv_template.yaml`、`shared_pvc_template.yaml` | 共享 PV/PVC（`global-oss-share-pv` / `global-oss-share-pvc`） | ✅ |
| `deploy/ingress-deploy.yaml` | Ingress 控制器 | ✅ |
| `deploy/production-egress/egress-legacy-initial.yaml`、`egress-boundary.<集群>.yaml`、`egress-install.yaml` | 统一出站默认策略、边界 ConfigMap（`workspace-egress-boundary`）与共享 Envoy 代理 | ✅ |
| `deploy/workspace-gateway-deploy.yaml` | 统一入口网关（4 副本）+ `*.bocomcode` 泛域名 Ingress | ✅ |
| `deploy/install.yaml` | CRD + Operator 一键安装包 | ✅ |
| `deploy/api-server-deploy.yaml` | API-Server（3 副本）/ Service / Ingress | ✅ |
| `deploy/prometheus/prometheus-agent-deploy.yaml` | 集群内轻量 Prometheus Agent（外部 Prometheus 推荐方案） | ✅（外部 Prometheus） |
| `deploy/prometheus/servicemonitor*.yaml`、`prometheus-scrape.yaml` | 集群内 Prometheus Operator / 原生 Prometheus 抓取配置 | 按需（集群内 Prometheus） |
| `deploy/grafana/dashboards/workspace-operator.json` | Grafana 全链路看板（Operator + 网关汇总） | ✅ |
| `deploy/grafana/dashboards/workspace-gateway.json` | Grafana 统一网关专属看板（按 4 副本 Pod 拆分观测） | ✅ |
| `deploy/local/*` | Local Path 清单 | ❌ 附录 A 选装 |
| `deploy/nfs/*`、`deploy/nfs-public/*` | NAS / NFS 清单 | ❌ 附录 B 选装 |

---

## 步骤 2：离线导入私有镜像仓库（或节点直导）

将整个 `deploy` 目录拷贝到离线环境的镜像节点上，导入镜像并推送（Push）到内部私有镜像仓库（如 Harbor）；若无 Harbor 仓库，也可把 `.tar` 直接传到各节点用 `ctr -n k8s.io images import <filename>.tar` 导入，并在后续 YAML 中保持本地 tag 且 `imagePullPolicy: IfNotPresent`：

```bash
cd ./deploy

# 1. 导入镜像到本地 docker / ctr 引擎
docker load -i opencode.tar
docker load -i ingress-controller.tar
docker load -i ingress-certgen.tar
docker load -i oss-csi-plugin.tar
docker load -i egress-proxy-base.tar
docker load -i prometheus-agent.tar
docker load -i workspace-operator.tar
docker load -i api-server.tar
docker load -i workspace-gateway.tar

# （附录 A / 附录 B 选装镜像）
# docker load -i local-path-provisioner.tar
# docker load -i nfs-provisioner.tar

# (若是 containerd/ctr 环境: ctr -n=k8s.io image import <filename>.tar)
```

> ⚠️ **`csi-ossfs` 的仓库路径与 Tag 不可更改**：CSI 控制器通过 `DEFAULT_REGISTRY` 环境变量把 FUSE Pod 镜像解析为 `{DEFAULT_REGISTRY}/acs/csi-ossfs:v1.91.11.ack.1-f3157f4`。推送到 Harbor 时必须保留 `acs/csi-ossfs` 目录结构与同名 Tag。

```bash
# 2. 打内网 Tag 并推送（示例 HARBOR=yourharbor.domain.com；无 Harbor 时跳过此步）
HARBOR=yourharbor.domain.com

docker tag smanx/opencode:latest                                            $HARBOR/library/opencode:latest
docker tag registry.k8s.io/ingress-nginx/controller:v1.9.4                  $HARBOR/ingress-nginx/controller:v1.9.4
docker tag registry.k8s.io/ingress-nginx/kube-webhook-certgen:v1.4.0        $HARBOR/ingress-nginx/kube-webhook-certgen:v1.4.0
docker tag registry.cn-hangzhou.aliyuncs.com/acs/csi-plugin:v1.36.2         $HARBOR/acs/csi-plugin:v1.36.2
docker tag registry.k8s.io/sig-storage/csi-node-driver-registrar:v2.8.0     $HARBOR/sig-storage/csi-node-driver-registrar:v2.8.0
docker tag registry.k8s.io/sig-storage/csi-attacher:v4.4.3                  $HARBOR/sig-storage/csi-attacher:v4.4.3
docker tag registry-cn-hangzhou.ack.aliyuncs.com/acs/csi-ossfs:v1.91.11.ack.1-f3157f4 \
           $HARBOR/acs/csi-ossfs:v1.91.11.ack.1-f3157f4
docker tag envoyproxy/envoy:v1.40.2                                         $HARBOR/library/envoy:v1.40.2
docker tag workspace-egress-guard:v1.0.1                                    $HARBOR/library/workspace-egress-guard:v1.0.1
docker tag prom/prometheus:v3.5.3                                          $HARBOR/library/prometheus:v3.5.3
docker tag workspace-operator:v1.0.46                                       $HARBOR/library/workspace-operator:v1.0.46
docker tag api-server:v1.0.46                                               $HARBOR/library/api-server:v1.0.46
docker tag workspace-gateway:v0.1.0                                         $HARBOR/library/workspace-gateway:v0.1.0

docker push $HARBOR/library/opencode:latest
docker push $HARBOR/ingress-nginx/controller:v1.9.4
docker push $HARBOR/ingress-nginx/kube-webhook-certgen:v1.4.0
docker push $HARBOR/acs/csi-plugin:v1.36.2
docker push $HARBOR/sig-storage/csi-node-driver-registrar:v2.8.0
docker push $HARBOR/sig-storage/csi-attacher:v4.4.3
docker push $HARBOR/acs/csi-ossfs:v1.91.11.ack.1-f3157f4
docker push $HARBOR/library/envoy:v1.40.2
docker push $HARBOR/library/workspace-egress-guard:v1.0.1
docker push $HARBOR/library/prometheus:v3.5.3
docker push $HARBOR/library/workspace-operator:v1.0.46
docker push $HARBOR/library/api-server:v1.0.46
docker push $HARBOR/library/workspace-gateway:v0.1.0
```

---

## 步骤 3：部署 OSS 存储层（CSI + ossfs 1.0）

这是生产存储底座，**必须完整部署**。OSS 从 CSI v1.30.4 起采用新架构：挂载由控制器在目标节点创建的 **FUSE Pod**（`ack-csi-fuse` 命名空间，镜像 `csi-ossfs`）完成，宿主机只需有 `systemd`，无需安装任何 ossfs 依赖库。

### 3.1 修改清单中的镜像地址与仓库参数

部署前按内网 Harbor 地址修改两处清单（若已用 `sed` 批量替换可跳过）：

* [csi-plugin.yaml](../../deploy/oss/csi-plugin.yaml)：DaemonSet 中 `csi-plugin` 与 `driver-registrar` 的 `image:` 改为内网 Harbor 地址。
* [csi-controller.yaml](../../deploy/oss/csi-controller.yaml)：`csi-controller` 与 `external-oss-attacher` 的 `image:` 改为内网地址；`DEFAULT_REGISTRY` 环境变量改为 Harbor 地址（如 `yourharbor.domain.com`）。若节点上导入的 `csi-ossfs` Tag 与默认值 `v1.91.11.ack.1-f3157f4` 不同，同步修改 `OSS_FUSE_OSSFS` 环境变量的 `image-tag=` 值（与 `ctr -n k8s.io images list | grep csi-ossfs` 的输出保持一致）。

> **内网 http 环境注意**：driver 默认会给不带协议的 URL 强制拼 `https://` 前缀。如果内部 OSS/对象存储只支持 **http**（如专有云 OSS），必须：
> 1. 在 `csi-controller.yaml` 与 `csi-plugin.yaml` 中保持环境变量 `PRIVATE_CLOUD_TAG: "true"`（专有云开关，禁止 driver 改写 URL 与协议）；
> 2. StorageClass 与 PV 的 `url` 参数显式写成 `http://oss-cn-xxx.internal...`。
> 否则挂载报错 `ossfs: Failed to check bucket and directory for mount point: Unable to connect(host=https://...)`。

### 3.2 部署 CSI 节点插件（含 RBAC / 命名空间 / CSIDriver）

`csi-plugin.yaml` 同时包含 ServiceAccount、`ack-csi-fuse` 命名空间、ClusterRole/Binding、CSIDriver 与 DaemonSet，因此**必须先部署它**：

```bash
kubectl apply -f ./deploy/oss/csi-plugin.yaml
```

### 3.3 部署 CSI 控制器（FUSE Pod 创建者）

```bash
# v1.30.4+ 必须：FUSE Pod 由 ControllerPublishVolume 创建，缺了它挂载必然失败
kubectl apply -f ./deploy/oss/csi-controller.yaml
```

验证组件就绪：

```bash
kubectl get ds -n default csi-plugin-oss -o wide          # 每个节点 1 个 Pod，全部 Ready
kubectl get deploy -n default csi-controller-oss          # 1/1 Ready
kubectl get ns ack-csi-fuse                               # FUSE Pod 专用命名空间
kubectl get csidriver ossplugin.csi.alibabacloud.com -o jsonpath='{.spec.attachRequired}{"\n"}'  # 必须为 true
```

### 3.4 创建 OSS 凭证 Secret (`oss-secret`)

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: oss-secret
  namespace: default              # 统一 default 命名空间，SC / PV 均引用它
type: Opaque
stringData:
  akId: "YOUR_ACCESS_KEY_ID"
  akSecret: "YOUR_ACCESS_KEY_SECRET"
```

```bash
# 先编辑 deploy/oss/secret.yaml 填入真实 AK，再执行
kubectl apply -f ./deploy/oss/secret.yaml
```

> 建议为该 AK 单独创建 RAM 用户并授予最小权限：`oss:GetObject`、`oss:PutObject`、`oss:DeleteObject`、`oss:ListObjects`、`oss:GetBucketInfo`，资源范围限定为个人 Bucket 与共享 Bucket（含 `/*`）。Kubernetes 侧权限仅限读取 `default/oss-secret`。

### 3.5 部署 StorageClass `alicloud-oss`

`alicloud-oss` 不是普通动态供给模板：Operator 检测到其 `provisioner` 为 `ossplugin.csi.alibabacloud.com` 后，会读取其中的参数**自动创建静态 PV**（子路径 `/workspaces/<workspace-name>`）并精确绑定 PVC。换 Bucket / Endpoint 只需改本文件，无需改 Operator。

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: alicloud-oss              # 全集群通用名称，Workspace CR 中引用它
provisioner: ossplugin.csi.alibabacloud.com
parameters:
  bucket: "your-user-workspaces-bucket"
  # 内网/专有云 OSS 显式写协议，缺省会被 driver 强制补 https://
  url: "http://oss-cn-hangzhou-internal.aliyuncs.com"
  otherOpts: "-o max_stat_cache_size=100000 -o allow_other"   # ossfs 1.0 参数
  fuseType: "ossfs"               # 1.0 客户端；不能填 ossfs2 / direct
  # 若 Bucket 为 2025-09-01 后新建的公共云 Bucket，追加以下两行（存量专有云 Bucket 不要加）：
  # sigVersion: "v4"
  # region: "cn-hangzhou"
  csi.storage.k8s.io/provisioner-secret-name: "oss-secret"
  csi.storage.k8s.io/provisioner-secret-namespace: "default"
  csi.storage.k8s.io/node-publish-secret-name: "oss-secret"
  csi.storage.k8s.io/node-publish-secret-namespace: "default"
reclaimPolicy: Retain             # 保障数据安全
allowVolumeExpansion: true
```

```bash
# 先编辑 bucket / url（及按需的 sigVersion / region），再执行
kubectl apply -f ./deploy/oss/storageclass.yaml
```

SC 参数与 Operator 自动生成 PV 的对应关系（`reconcilePVC` 的实现语义）：

| SC 参数 | 是否透传到 PV `volumeAttributes` | 缺省值（未配置时） |
| :--- | :--- | :--- |
| `bucket` | ✅ | `your-user-workspaces-bucket` |
| `url` | ✅ | `oss-cn-hangzhou-internal.aliyuncs.com` |
| `otherOpts` | ✅ | `-o max_stat_cache_size=100000 -o allow_other` |
| `fuseType` | ✅ | `ossfs` |
| `sigVersion` / `region` | ✅（仅当 SC 中显式配置） | 不写入，走 V1 签名 |
| `csi.storage.k8s.io/provisioner-secret-name` / `-namespace` | ✅（写入 PV 的 `nodePublishSecretRef` 与 `controllerPublishSecretRef`） | `oss-secret` / `default` |

### 3.6 将 `alicloud-oss` 设为集群默认存储类

Workspace CR 省略 `spec.storage.storageClass` 时，Operator 按以下顺序解析：**① `DEFAULT_STORAGE_CLASS` 环境变量 → ② 集群默认 StorageClass 注解**。生产环境建议二者之一指向 `alicloud-oss`，避免落到其他 SC。

```bash
# 方式一：把 alicloud-oss 标记为集群默认 StorageClass
# 若集群里已有其他默认 SC（如 local-path / standard），先摘掉它的默认标记
kubectl annotate storageclass <other-default-sc> storageclass.kubernetes.io/is-default-class- --overwrite
kubectl annotate storageclass alicloud-oss storageclass.kubernetes.io/is-default-class="true" --overwrite
```

```bash
# 方式二：给 controller 显式指定默认存储类（优先级高于集群默认注解）
kubectl -n agent-deploy-system set env deployment/agent-deploy-controller-manager DEFAULT_STORAGE_CLASS=alicloud-oss
```

验证（`DEFAULT` 列应为 `true`）：

```bash
kubectl get storageclass -o custom-columns=NAME:.metadata.name,PROVISIONER:.provisioner,DEFAULT:.metadata.annotations.storageclass\.kubernetes\.io/is-default-class
```

### 3.7 创建公共共享 PV 与 PVC（`global-oss-share-pv` / `global-oss-share-pvc`）

公共工具包等共享资产使用独立 Bucket 前缀，通过 RWX 静态 PV 下发：

**`deploy/oss-public/shared_pv_template.yaml`**：

```yaml
apiVersion: v1
kind: PersistentVolume
metadata:
  name: global-oss-share-pv
spec:
  capacity:
    storage: 100Gi                # 声明容量，不影响 OSS 实际无上限使用
  accessModes:
    - ReadWriteMany               # 支持多 Pod 同时读写
  persistentVolumeReclaimPolicy: Retain
  csi:
    driver: ossplugin.csi.alibabacloud.com
    volumeHandle: global-oss-share-pv-id
    nodePublishSecretRef:
      name: oss-secret
      namespace: default
    controllerPublishSecretRef:   # v1.30.4+ 必需：FUSE Pod 在 ControllerPublish 阶段创建，需要凭证
      name: oss-secret
      namespace: default
    volumeAttributes:
      bucket: "your-shared-bucket-name"
      url: "http://oss-cn-hangzhou-internal.aliyuncs.com"
      path: "/shared-assets"
      otherOpts: "-o max_stat_cache_size=100000 -o allow_other"
      fuseType: "ossfs"
```

**`deploy/oss-public/shared_pvc_template.yaml`**：

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: global-oss-share-pvc     # Workspace spec.sharedVolumeMounts[].pvcName 引用此名称
  namespace: default
spec:
  accessModes:
    - ReadWriteMany
  resources:
    requests:
      storage: 100Gi
  volumeName: global-oss-share-pv # 精确绑定共享 PV
  storageClassName: ""           # 静态绑定必须留空 ""，避免动态 StorageClass 干预
```

```bash
# 先编辑 bucket / url，再执行
kubectl apply -f ./deploy/oss-public/shared_pv_template.yaml
kubectl apply -f ./deploy/oss-public/shared_pvc_template.yaml

kubectl get pv global-oss-share-pv
kubectl get pvc -n default global-oss-share-pvc   # 应为 Bound
```

### 3.8 在 Workspace CR 中引用 OSS 存储

创建 Workspace 时用 `spec.storage.storageClass: alicloud-oss` 指定个人卷，并通过 `spec.sharedVolumeMounts` 挂载公共共享卷：

```yaml
apiVersion: ai.example.com/v1alpha1
kind: Workspace
metadata:
  name: ws-alice
  namespace: default
spec:
  owner: "alice"
  runtime:
    image: "smanx/opencode:latest"
    port: 4096
    runtimeClassName: "kata"        # 可选：开启 Kata 独立内核沙箱（见步骤 10）
  storage:
    size: "10Gi"                    # PVC/PV 的声明容量，不是 OSS 上限
    storageClass: "alicloud-oss"    # 生产定版：OSS + ossfs 1.0
  sharedVolumeMounts:
    - pvcName: "global-oss-share-pvc"   # 公共共享 OSS PVC
      mountPath: "/data/oss-shared"
      readOnly: false
```

Operator 会据此自动创建以下资源（**无需手工创建**）：

| 资源 | 名称 | 关键属性 |
| :--- | :--- | :--- |
| PV | `<workspace-name>-pv`（如 `ws-alice-pv`） | `driver: ossplugin.csi.alibabacloud.com`、`volumeHandle: <pv>-handle`、`path: /workspaces/<workspace-name>`、`ReadWriteMany`、`Retain`、`storageClassName: alicloud-oss` |
| PVC | `<workspace-name>-pvc`（如 `ws-alice-pvc`） | `volumeName: ws-alice-pv`（精确绑定）、`ReadWriteMany`、`storageClassName: alicloud-oss` |
| Deployment/Pod | `<workspace-name>` | 容器内 `/workspace` 挂载该 OSS 卷的 `workspace` 子路径 |

> `sharedVolumeMounts` 中的 `pvcName` 与 Workspace 需在**同一命名空间**（共享 PVC 位于 `default`）。共享 PV 为 `ReadWriteMany`，可被多个 Workspace 同时挂载。

### 3.9 删除 Workspace 时的存储保留语义

删除 Workspace（`kubectl delete workspace` 或控制台删除）**不会**删除 PV / PVC，也**不会清理 OSS 数据**：

1. PVC 创建时不绑定 Workspace 的 Owner Reference，Kubernetes 垃圾回收器不会级联删除 PVC。
2. PVC 持续存在并保持 `Bound`，底层 PV 不会触发回收策略（且 PV 为 `Retain`）。
3. Operator **不注入删除 finalizer**，也不会清空 OSS 上 `/workspaces/<workspace-name>` 前缀，工作空间重建或数据迁移时历史数据完好无损（若对象上残留旧版本 finalizer，控制器仅移除该 finalizer，不做任何数据清理）。
4. 如需彻底清理，必须由管理员显式执行 `kubectl delete pvc <workspace>-pvc`、`kubectl delete pv <workspace>-pv`，并用 ossutil 清理对应 OSS 前缀。
5. 公共共享 PV（`global-oss-share-pv`）不属于任何 Workspace，其数据同样不受影响。

> 存量 Local Path 数据切换到 OSS 的一次性迁移步骤，见 [`docs/storage_migration_guide.md`](storage_migration_guide.md) 与 [`hack/migrate-localpath-to-oss.sh`](../../hack/migrate-localpath-to-oss.sh)。

---

## 步骤 4：部署 Ingress 路由网关 (Kubeadm 集群适配)

1. **修改配置文件**：
   打开 [`deploy/ingress-deploy.yaml`](../../deploy/ingress-deploy.yaml)，将所有 `image:` 字段替换为您私有镜像仓库对应的内网地址。
2. **执行基础部署**：

   ```bash
   kubectl apply -f ./deploy/ingress-deploy.yaml
   ```

 3. **网络模式确认（可选）**：
    当前 `deploy/ingress-deploy.yaml` 默认已是 **Service NodePort `:32080/:32443`**（Pod 网络，与生产方案 B 一致），无需额外 patch。
    若您的离线环境希望让 ingress 直接占用节点 `80/443` 省去一层转发，可改回 hostNetwork 模式（需确认节点端口无冲突）：

   ```bash
   kubectl patch deployment ingress-nginx-controller -n ingress-nginx -p '{"spec":{"template":{"spec":{"hostNetwork":true,"dnsPolicy":"ClusterFirstWithHostNet"}}}}'
   ```

4. **开启 Ingress Snippet 注解权限并配置长连接排空超时**：

   ```bash
   kubectl patch configmap ingress-nginx-controller -n ingress-nginx \
     --type merge -p '{"data":{"allow-snippet-annotations":"true","worker-shutdown-timeout":"120s"}}'
   ```

5. **验证 Ingress Admission Webhook 可用**：
   `ingress-nginx` 默认通过 `ValidatingWebhookConfiguration` 校验新创建的 Ingress（通常 `failurePolicy: Fail`）。确保 `ingress-nginx-controller` Pod 就绪后再继续后续泛域名 Ingress 部署。

---

## 步骤 5：企业内网 DNS 泛域名解析

为方便用户访问各自独立的工作空间，在内网 DNS 服务器（或局域网 CoreDNS）中配置泛域名解析（Wildcard A Record）：

```text
*.yourdomain.local    IN    A    <Ingress 物理节点 IP>
```

---

## 步骤 6：部署统一出站控制（Unified Egress）

新版 `deploy/install.yaml` 默认开启 `EGRESS_ENABLED=true`，并通过 `workspace-egress-boundary` ConfigMap 读取受保护的内网网段清单。因此在部署 Operator 之前，需先初始化出站边界与共享代理 `workspace-egress`（详见 [统一出站投产手册](releases/egress-production-runbook.md)）。

1. **创建系统命名空间（若尚未创建）**：

   ```bash
   kubectl create namespace agent-deploy-system --dry-run=client -o yaml | kubectl apply -f -
   ```

2. **准备集群边界清单**：复制 `deploy/production-egress/egress-boundary.old.yaml` 为该集群一份（如 `egress-boundary.<集群>.yaml`），填 `workspace-egress-boundary` ConfigMap 的两个值：
     * `EGRESS_DNS_SERVERS`：集群内 CoreDNS / 上游 DNS 的明确 IPv4 地址（逗号分隔）；
     * `EGRESS_PROTECTED_CIDRS`：集群 Pod CIDR、Service CIDR、所有节点管理 IP（/32）及内网管理网段（逗号分隔），`egress-guard` 和 Operator 共用此清单。
   * `egress-install.yaml` 两集群通用、无需改；代理落在 3 个 master 上（master 没有 control-plane/master 角色标签时，给它们打 `workspace.bocom.io/egress-node=true`，见 261211 投产手册步骤 3b）。
   * 按实际镜像源在 `egress-install.yaml` 里调整 `egress-guard`、`api-server`（`/egress-sync`）和 `envoyproxy/envoy` 的镜像地址。

3. **初始化默认出站策略（仅首次安装使用 `kubectl create`）**：

   ```bash
   # ⚠️ 必须使用 create（而不是 apply），保证已有配置不会被覆盖
   kubectl create -f ./deploy/production-egress/egress-legacy-initial.yaml
   ```

   该文件仅初始化默认 `legacy` 模式；后续如需切为 `allowlist` 白名单模式或维护域名/IP 放行清单，可通过 API-Server 门户的出站管理页热更新。

4. **部署代理与边界配置并验证就绪**：

   ```bash
   kubectl apply -f ./deploy/production-egress/egress-boundary.<集群>.yaml   # 先建边界 ConfigMap
   kubectl apply -f ./deploy/production-egress/egress-install.yaml
   kubectl -n agent-deploy-system get cm workspace-egress-boundary workspace-egress-config
   kubectl -n agent-deploy-system rollout status deploy/workspace-egress --timeout=180s
   kubectl -n agent-deploy-system get pods -l app.kubernetes.io/name=workspace-egress -o wide
   ```

   期望所有 `workspace-egress` Pod 处于 `Running` 且 `initContainers`（`egress-guard`、`initialize-config`）无反复重启。

---

## 步骤 7：部署统一入口网关（`workspace-gateway`）

> ⚠️ **硬前置要求**：`deploy/install.yaml` 默认对 `bocomwork` 命名空间开启 `--disable-per-workspace-ingress=true --unified-gateway-namespaces=bocomwork`，Operator 将不再为每个 Workspace 创建 `<ws>-ingress`。**必须先完成本步骤并验收网关就绪，再执行步骤 8 部署 Operator**，否则新创建的 Workspace 流量会返回 404（设计细节见 [`docs/design/workspace_gateway_design.md`](../design/workspace_gateway_design.md) 与 [v1.0.46 升级投产手册](releases/v1.0.46-production-runbook.md)）。

1. **编辑网关清单**（[`deploy/workspace-gateway-deploy.yaml`](../../deploy/workspace-gateway-deploy.yaml)）：
   * 将 `image: workspace-gateway:v0.1.0` 替换为实际镜像地址（若走 Harbor 则写 `$HARBOR/library/workspace-gateway:v0.1.0`）；
   * 将 `WORKSPACE_DOMAIN`（如 `bocomcode` / `yourdomain.local`）、`DEFAULT_NAMESPACE`（如 `bocomwork`）以及 `workspace-unified-wildcard-ingress` 中的 `host: "*.bocomcode"` 改为与步骤 5 一致的域名；
   * **禁止修改 Pod 标签引入隔离标记**：`workspace-gateway` Pod **绝对不能**携带 `app.kubernetes.io/managed-by=workspace-operator` 或 `workspace.bocom.io/egress-version`，否则会被 Workspace 出站 NetworkPolicy 拦截导致网关无法连接任何 Workspace Pod。

2. **部署网关、PDB 与静态泛域名 Ingress**：

   ```bash
   kubectl apply -f ./deploy/workspace-gateway-deploy.yaml
   kubectl -n agent-deploy-system rollout status deployment/workspace-gateway --timeout=300s
   kubectl -n agent-deploy-system get pods -l app.kubernetes.io/name=workspace-gateway -o wide
   kubectl -n agent-deploy-system get ingress workspace-unified-wildcard-ingress
   ```

   期望 4 个 `workspace-gateway` Pod 均分布在不同节点且为 `Running/Ready`。

3. **验证网关就绪与路由接口**：

   ```bash
   kubectl -n agent-deploy-system port-forward deploy/workspace-gateway 9090:9090 &
   PF_PID=$!
   curl -s http://127.0.0.1:9090/readyz          # 必须返回 ready
   curl -s http://127.0.0.1:9090/metrics | grep -E 'workspace_gateway_(cache_synced|route_entries)'
   kill $PF_PID
   ```

---

## 步骤 8：部署 Operator 与 API Server

1. **部署自定义 CRD 及 Operator 控制器**：

   `deploy/install.yaml` 已内置以下生产默认配置：
   * `EGRESS_ENABLED=true`，`EGRESS_PROTECTED_CIDRS` 自动通过 `valueFrom` 读取步骤 6 创建的 `workspace-egress-boundary` ConfigMap（多集群通用一份清单）；
   * `--disable-per-workspace-ingress=true --unified-gateway-namespaces=bocomwork`（依赖步骤 7 已部署的 `workspace-gateway`）；
   * `--zap-devel=false`（生产结构化 JSON 日志）与 `:8080/metrics` 明文指标端点。

   ```bash
   # 如使用了私有 Harbor，请先将 deploy/install.yaml 中的 image: workspace-operator:... 替换为 Harbor 地址
   kubectl apply -f ./deploy/install.yaml
   kubectl -n agent-deploy-system rollout status deploy/agent-deploy-controller-manager --timeout=180s
   kubectl -n agent-deploy-system get pods -l control-plane=controller-manager -o wide   # 2 副本反亲和 Running
   ```

2. **部署并启动 API Server 管理后台**：

   ```bash
   # 先按实际环境编辑 deploy/api-server-deploy.yaml：
   #   - image 改为内网 Harbor 地址（或与本地导入 tag 一致）
   #   - WORKSPACE_DOMAIN / WORKSPACE_BASE_URL 改为实际域名
   kubectl apply -f ./deploy/api-server-deploy.yaml
   ```

   API-Server 默认以 **3 副本** + PDB 方式部署，通过 NodePort `30000`（`http://<节点IP>:30000`）或 Ingress 域名 `launcher.workspace.<yourdomain>` 访问。

> 如果采用步骤 3.6 的「方式二」设置默认存储类，`kubectl set env` 会触发 controller-manager 滚动重启，属正常现象。

---

## 步骤 9：部署监控与可观测性（Prometheus + Grafana）

系统提供两种 Prometheus 接入模式（按实际监控基础设施二选一），完整参数与排错见 [`deploy/prometheus/README.md`](../../deploy/prometheus/README.md) 与 [`deploy/grafana/README.md`](../../deploy/grafana/README.md)。

### 9.1 场景 A：Prometheus 部署在集群外（推荐用集群内轻量 Agent 统一推送）

由于 `workspace-gateway` 为 **4 副本多活**、每个副本独立计数，直接暴露单个 NodePort 会被 `kube-proxy` 轮询导致指标跳变；同时使用集群内轻量 **Prometheus Agent** 可一并按 Pod 抓取 `workspace-operator`（主备 2 副本）和 `workspace-gateway`（4 副本），无需在节点上开放任何 NodePort 或配置安全组白名单。

1. **在集群外 Prometheus 开启 Remote Write 接收**：
   在外部 Prometheus 启动参数加上 `--web.enable-remote-write-receiver` 并重启/重载，确保集群内节点/Pod 可连通外部 Prometheus 端口（如 `9090`）。

2. **修改配置并部署 Agent**（[`deploy/prometheus/prometheus-agent-deploy.yaml`](../../deploy/prometheus/prometheus-agent-deploy.yaml)）：
   * 修改 `global.external_labels.cluster` 为当前集群唯一标识（如 `prod` / `prod1`，对应 Grafana 看板顶部「集群」变量）；
   * 修改 `remote_write[0].url` 为 `http://<外部Prometheus地址>:9090/api/v1/write`（如开启鉴权/TLS 可按文件内注释取消对应字段）；
   * 将 `image: prom/prometheus:v3.5.3` 替换为内网 Harbor 地址（节点直导离线模式保留原 tag 即可）；
   * 若之前曾为 `workspace-operator` 配置过外部 NodePort `static_configs` 抓取，请同步从外部 `prometheus.yml` 删除旧 job，避免重复采集导致 `rate()` 翻倍。

   ```bash
   kubectl apply -f ./deploy/prometheus/prometheus-agent-deploy.yaml
   kubectl -n agent-deploy-system rollout status deploy/workspace-metrics-agent --timeout=120s
   kubectl -n agent-deploy-system logs -l app.kubernetes.io/name=workspace-metrics-agent --tail=30
   ```

### 9.2 场景 B：Prometheus 部署在集群内（备选）

* **Prometheus Operator（`kube-prometheus-stack`）**：确认 `metadata.labels` 匹配 Prometheus CR 的 `spec.serviceMonitorSelector` 后执行：

  ```bash
  kubectl apply -n monitoring -f ./deploy/prometheus/servicemonitor.yaml
  kubectl apply -n monitoring -f ./deploy/prometheus/servicemonitor-workspace-gateway.yaml
  ```

* **原生自建 Prometheus**：将 [`deploy/prometheus/prometheus-scrape.yaml`](../../deploy/prometheus/prometheus-scrape.yaml) 中的 `workspace-operator` 与 `workspace-gateway` 两个 job 追加到 `prometheus.yml` 并 reload。

### 9.3 导入 Grafana 看板与（可选）规则

1. 在 Grafana 中依次进入 **Dashboards → New → Import**，分别上传以下两张看板并选择接入的 Prometheus 数据源（`uid` 固定，重复导入直接覆盖）：
   - [`deploy/grafana/dashboards/workspace-operator.json`](../../deploy/grafana/dashboards/workspace-operator.json)（`uid: workspace-operator`）：工作空间规模与启动 SLO（支持 `$namespace` 对齐门户视图）、分路径/子阶段调谐耗时与错误、APIServer QPS/延迟/限流等待、进程内存/GC/HA 主备状态，以及最底部默认折叠的 **「统一网关 workspace-gateway」** 集群汇总区。
   - [`deploy/grafana/dashboards/workspace-gateway.json`](../../deploy/grafana/dashboards/workspace-gateway.json)（`uid: workspace-gateway`）：统一网关专属看板，支持 `$cluster` 与 `$pod` 筛选，按 4 个副本拆分展示实例健康对比表、请求 QPS / 活跃连接负载均衡、路由表一致性、状态码/延迟/错误归因与 Go 进程资源。
2. **（可选）Recording Rules 与告警规则**：[`deploy/prometheus/recording-rules.yaml`](../../deploy/prometheus/recording-rules.yaml) 与 [`deploy/prometheus/alert-rules.yaml`](../../deploy/prometheus/alert-rules.yaml) 为 `PrometheusRule` 格式（集群内 Prometheus Operator 可直接 `kubectl apply -n monitoring -f ...`；外部原生 Prometheus 可将 `spec.groups` 段复制到 `rule_files` 中启用）。

---

## 步骤 10：Agent Sandbox 三维安全隔离配置 (Kata + RBAC + NetworkPolicy)

在运行自主型 AI Agent（如 OpenCode、Pi 等具有代码执行、系统 Shell 与网络访问能力的 Agent）时，为了彻底防范容器逃逸、内网横向移动与环境变量凭据泄露，系统已内置三维安全沙箱：

```
                Agent Sandbox
                     │
        ┌────────────┼────────────┐
        │            │            │
      Kata          RBAC       NetworkPolicy
        │            │            │
        │            │            │
   Kernel隔离     API隔离       网络隔离
        │            │            │
        └────────────┼────────────┘
                     │
                 Workspace
```

---

### 10.1 维度一：Kernel 隔离 (Kata Containers 离线部署与 containerd 配置)

适用于 Kubernetes v1.25.5 + containerd + linux/amd64 生产宿主机环境：

#### 1. 检查物理节点虚拟化支持
在所有 Worker 物理节点上检查 CPU 硬件虚拟化支持：
```bash
# 确认 CPU 开启 VT-x / AMD-V 支持 (输出大于 0 即支持)
grep -E -c '(vmx|svm)' /proc/cpuinfo

# 加载宿主机 KVM 内核模块
modprobe kvm
modprobe kvm_intel # 若为 AMD CPU 则为 modprobe kvm_amd
ls -l /dev/kvm     # 确认设备文件存在 (crw-rw---- 1 root kvm ...)
```

#### 2. 离线安装 Kata Containers 静态运行环境 (`kata-static-3.2.0-amd64.tar.xz`)

> 💡 **版本与兼容性说明**：`kata-static-3.2.0-amd64.tar.xz`（体积仅 388MB）兼容各主流企业 Linux 系统（CentOS 7/8、RHEL 7/8、Ubuntu 等，兼容 glibc 2.17+），与 K8s v1.25.5 + containerd 深度适配，且解压使用系统原生 `tar` 即可，无需额外安装其他工具。

##### 【步骤 1：解压部署到根目录】
将 `kata-static-3.2.0-amd64.tar.xz` 拷贝至目标节点，执行解压（文件会自动释放到 `/opt/kata/`）：

```bash
sudo tar -xvf kata-static-3.2.0-amd64.tar.xz -C /
```

##### 【步骤 2：配置 containerd-shim 软链接】
```bash
sudo ln -sf /opt/kata/bin/containerd-shim-kata-v2 /usr/local/bin/containerd-shim-kata-v2
```

##### 【步骤 3：执行 Kata 运行环境健康自检】
```bash
/opt/kata/bin/kata-runtime kata-check
```

**自检成功标志（标准输出）**：
```text
WARN[0000] Not running network checks as super user      arch=amd64 name=kata-runtime pid=632626 source=runtime
System is capable of running Kata Containers
System can currently create Kata Containers
```
> 📌 **输出说明**：
> * `System is capable of running Kata Containers` 和 `System can currently create Kata Containers` 表示该物理节点的 CPU 硬件虚拟化（VT-x / AMD-V）、宿主机 `/dev/kvm` 驱动以及 glibc 依赖已 **100% 就绪**！
> * 开头的 `WARN... Not running network checks as super user` 是因为未以 root 权限检查底层网桥，对实际运行没有任何影响。

##### 【步骤 4：配置 Kata 运行参数 (`/opt/kata/share/defaults/kata-containers/configuration.toml`)】
编辑 `/opt/kata/share/defaults/kata-containers/configuration.toml` 文件，在 `[hypervisor.qemu]` 段配置高性能 `virtio-fs` 与 chroot 安全沙箱参数（避开 namespace 限制并确保启动稳定）：

```toml
[hypervisor.qemu]
shared_fs = "virtio-fs"
virtio_fs_daemon = "/opt/kata/libexec/virtiofsd"

# 关键配置：指定 4 线程与 chroot 沙箱模式（避开 Linux user namespace 限制，确保 virtiofsd 稳定启动）
virtio_fs_extra_args = ["--thread-pool-size=4", "--sandbox=chroot"]

# 设为 0 或注释掉（避开 QEMU 静态版本的 DAX 内存申请冲突）
virtio_fs_cache_size = 0
```

---

#### 3. 配置 containerd (`/etc/containerd/config.toml`)
编辑 containerd 配置文件（通常位于 `/etc/containerd/config.toml`），找到原有的 `runc` 配置段，在其下方**平级对齐**注册 `kata` 运行时：

```toml
        # 1. 宿主机原有的 runc
        [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc]
          runtime_type = "io.containerd.runc.v2"
          privileged_without_host_devices = false

        # 2. 紧随 runc 下方注册 kata 运行时（层级平级对齐）
        [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.kata]
          runtime_type = "io.containerd.kata.v2"
          privileged_without_host_devices = true
          [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.kata.options]
            ConfigPath = "/opt/kata/share/defaults/kata-containers/configuration.toml"
```

重启 containerd 引擎使配置生效：
```bash
sudo systemctl daemon-reload
sudo systemctl restart containerd
```

---

#### 4. 在 K8s 集群中创建 `RuntimeClass`
在 Master 节点执行，注册集群级 `kata` RuntimeClass：

```yaml
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: kata
handler: kata
```
```bash
kubectl apply -f - <<EOF
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: kata
handler: kata
EOF
```

验证 RuntimeClass 注册成功：
```bash
kubectl get runtimeclass
# 输出应包含: kata   kata   ...
```

---

### 10.2 维度二：API & 服务发现隔离 (RBAC & 环境变量阻断)

* **环境变量自动注入阻断 (`EnableServiceLinks: false`)**：
  Kubernetes 默认会在 Pod 启动时将同命名空间下**所有已存在的 Service** 注入为容器的环境变量（例如 `WS_B_SVC_SERVICE_HOST` 等）。Operator 默认在生成的 Pod 中注入 `enableServiceLinks: false`，彻底杜绝 `ws-a` 获取 `ws-b` 的服务内网 IP 与端口。
* **K8s API 凭据阻断 (`AutomountServiceAccountToken: false`)**：
  默认关闭 ServiceAccount Token 自动挂载，Agent 容器内无法获取 `/var/run/secrets/kubernetes.io/serviceaccount/token`，杜绝调用 K8s API 进行集群侦察或提权。

---

### 10.3 维度三：网络隔离（历史版本说明）

> **版本说明（2026-11-12）**：以下内容为早期版本行为，不能作为本次新版网络验收标准。当前默认策略为命名空间共享 `workspace-shared-netpol`，入站不限制；CR 级 `blockedCIDRs`、`allowedCIDRs`、`allowedNamespaces` 已不再生效，仅保留 `disabled` 语义和控制器全局基础服务例外。新版全局三模式及 IP/域名规则以附录 D 和增量投产手册为准。不要用本节旧 CR 字段配置新白名单。


Operator 默认会为每个 Workspace 创建专属的 `<workspace-name>-netpol` 网络策略（仅当 `spec.networkPolicy.disabled: true` 时关闭）：
1. **入站 (Ingress) 按端口放行**：允许 Ingress Controller、节点转发及外部来源访问 Workspace 的 HTTP 端口；其他端口与 ICMP 不放行，兼容会 SNAT 或使用宿主机网络的 Ingress 实现。
2. **东西向横向阻断**：严禁 `ws-a` 与 `ws-b` 等多个 Agent Pod 之间相互直接探测与直连通信。
3. **出站安全出口 (Egress)**：
   * 允许访问集群 CoreDNS（UDP/TCP 53）进行正常域名解析；
   * Ingress 入站连接的响应回包由 NetworkPolicy 有状态连接自动放行；
   * **默认阻断内部网段**：从公网放行规则中排除 RFC1918 私网、`100.64.0.0/10` 与链路本地网段，阻止访问其他 Pod、节点、VPC 服务及云元数据；`blockedCIDRs` 可追加其他禁止网段。
   * **白名单放行 (`allowedCIDRs`)**：可在 `spec.networkPolicy.allowedCIDRs` 中添加明确放行的 IP/CIDR（如私有 LLM 网关 `10.10.20.5/32`、内网自建 GitLab `192.168.1.100/32`）。
   * **命名空间放行 (`allowedNamespaces`)**：可在 `spec.networkPolicy.allowedNamespaces` 中按「命名空间 + Pod 标签 + TCP 端口」放行集群内共享服务（如 `monitoring` 命名空间的 OpenTelemetry Collector `4318` 端口）。规则按标签匹配而非裸 IP，目标 Pod 重调度换 IP 后依然生效。
   * **全局放行 (`NETPOL_ALLOWED_NAMESPACES`)**：在 controller-manager 部署上设置该环境变量（或启动参数 `--netpol-allowed-namespaces`），即可对所有 Workspace 自动生效同样的命名空间放行规则，无需逐个修改 Workspace CR；该全局规则与 CR 级 `allowedNamespaces` 合并去重。

> **CNI 插件要求**：确保集群 CNI 插件支持 NetworkPolicy（如 Calico、Cilium、Kube-router 或阿里云 ACK Terway）。

---

### 10.4 在 Workspace 中启用 Kata 沙箱与自定义网络策略（历史示例）

> 本次升级继续保留 Kata 配置；下列示例中的 CR 级网络例外不适用于新版。新规则在全局网络页面配置，不能依赖这些已废弃字段放行生产依赖。


在提交 Workspace CR 时，通过 `spec.runtime.runtimeClassName: "kata"` 启用 MicroVM 内核沙箱；NetworkPolicy 默认启用，也可以在 `spec.networkPolicy` 中灵活指定拦截/放行网段：

```yaml
apiVersion: ai.example.com/v1alpha1
kind: Workspace
metadata:
  name: ws-agent-secure
  namespace: default
spec:
  owner: "user-001"
  runtime:
    image: "smanx/opencode:latest"
    runtimeClassName: "kata"       # 核心参数：开启 Kata 独立内核沙箱
    cpu: "2"
    memory: "4Gi"
  storage:
    size: "10Gi"
    storageClass: "alicloud-oss"   # 生产定版：OSS + ossfs 1.0
  sharedVolumeMounts:
    - pvcName: "global-oss-share-pvc"
      mountPath: "/data/oss-shared"
      readOnly: true
  networkPolicy:
    # 追加禁止出站的网段；常用私网与链路本地网段已默认阻断
    blockedCIDRs:
      - "10.0.0.0/8"
      - "192.168.0.0/16"
    # 精准白名单放行（如公司内网私有大模型网关或内网代码库）
    allowedCIDRs:
      - "10.10.20.5/32"           # 内部 LLM Gateway
      - "192.168.1.100/32"        # 内部私有 GitLab
    # 按命名空间放行集群内共享服务（如 OTLP 上报到 monitoring 的 otel-collector）
    allowedNamespaces:
      - namespace: monitoring
        podSelector:
          app.kubernetes.io/name: otel-collector   # 与 collector Service 的 spec.selector 保持一致
        ports: [4318]
```

---

## 步骤 11：部署验证与验收

### 11.1 存储层验证（OSS + ossfs 1.0）

先创建一次 Workspace（示例 `ws-alice`，见步骤 3.8），待其 `Running` 后逐项检查：

```bash
# 1. StorageClass 生效：provisioner 必须为 ossplugin.csi.alibabacloud.com
kubectl get sc alicloud-oss -o jsonpath='{.provisioner}{"\n"}'

# 2. Operator 自动创建的静态 PV：子路径隔离 + ossfs 1.0 参数
kubectl get pv ws-alice-pv -o jsonpath='{.spec.csi.volumeAttributes}' | tr ',' '\n'
# 期望包含：path:/workspaces/ws-alice、fuseType:ossfs、otherOpts 含 max_stat_cache_size=100000 与 allow_other、bucket、url
kubectl get pv ws-alice-pv -o jsonpath='{.spec.csi.volumeAttributes.fuseType}{"\n"}'   # 必须输出 ossfs
kubectl get pv ws-alice-pv -o jsonpath='{.spec.csi.volumeAttributes.path}{"\n"}'       # 必须输出 /workspaces/ws-alice
kubectl get pv ws-alice-pv -o jsonpath='{.spec.accessModes}{" "}{.spec.persistentVolumeReclaimPolicy}{"\n"}'  # [ReadWriteMany] Retain

# 3. PVC Bound 且精确绑定到自动创建的 PV
kubectl get pvc ws-alice-pvc -n default          # STATUS=Bound，VOLUME=ws-alice-pv

# 4. FUSE Pod：每个卷一个，运行在 ack-csi-fuse 命名空间
kubectl -n ack-csi-fuse get pods -o wide         # 对应 ws-alice 的 FUSE Pod 必须 Running
kubectl -n ack-csi-fuse get pods -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.status.phase}{"\n"}{end}'

# 5. CSI 组件健康
kubectl get ds -n default csi-plugin-oss -o wide
kubectl get deploy -n default csi-controller-oss

# 6. 共享 PVC 可读（共享 PV 为 RWX，path=/shared-assets）
kubectl get pvc -n default global-oss-share-pvc  # Bound，VOLUME=global-oss-share-pv
kubectl exec -it <workspace-pod-name> -n default -- ls -l /data/oss-shared
kubectl exec -it <workspace-pod-name> -n default -- cat /data/oss-shared/<任一共享文件>
```

### 11.2 平台运行验证

1. 打开浏览器访问 API Server Launcher 管理页面（`http://<节点IP>:30000` 或 Ingress 域名）。
2. 创建或启动一个工作空间，观察 Pod 启动日志，确认 Workspace 进入 `Running`。
3. 确认 NetworkPolicy 已创建（注：`bocomwork` 命名空间由统一网关 `workspace-unified-wildcard-ingress` 承接流量，不再单独生成 `<ws>-ingress`；非统一网关命名空间仍生成独立 Ingress）：

   ```bash
   kubectl get ingress -A
   kubectl get netpol -n default
   ```

### 11.3 安全隔离验证

```bash
# 1. 验证独立 Guest OS 内核 (Kata Pod 的内核版本与宿主机独立)
kubectl exec -it <workspace-pod-name> -- uname -r

# 2. 验证环境变量隔离 (确认不再包含其他 Workspace 的 SERVICE_HOST/PORT 变量)
kubectl exec -it <workspace-pod-name> -- env | grep _SERVICE_

# 3. 验证 API Token 阻断 (确认不存在 SA token 挂载)
kubectl exec -it <workspace-pod-name> -- ls /var/run/secrets/kubernetes.io/serviceaccount

# 4. 验证云元数据与内网拦截 (请求 169.254.169.254 与内网 IP 将被丢弃超时)
kubectl exec -it <workspace-pod-name> -- curl --connect-timeout 2 http://169.254.169.254/latest/meta-data/
```

### 11.4 数据持久化验证（停止 / 唤醒）

```bash
# 1. 写入文件并落盘（ossfs 为异步上传，建议 sync）
kubectl exec -it <workspace-pod-name> -- sh -c 'echo persist-check > /workspace/persist-check.txt; sync'

# 2. 停止工作空间（也可在控制台点击“关闭”）
kubectl patch workspace ws-alice --type merge -p '{"spec":{"stopped":true}}'
kubectl get pods -n default -l workspace=ws-alice   # Pod 应被删除（Pod 标签 app=workspace, workspace=<name>）
kubectl -n ack-csi-fuse get pods                  # 该卷的 FUSE Pod 随之删除

# 3. 确认 PVC / PV 仍存在且 Bound
kubectl get pvc ws-alice-pvc -n default
kubectl get pv ws-alice-pv

# 4. 重新唤醒后读取文件
kubectl patch workspace ws-alice --type merge -p '{"spec":{"stopped":false}}'
kubectl exec -it <new-workspace-pod-name> -- cat /workspace/persist-check.txt   # 内容应为 persist-check

# 5.（可选）从 OSS 侧确认对象已上传
ossutil ls oss://your-user-workspaces-bucket/workspaces/ws-alice/
```

> 写入与上传是异步的：大文件或仍在持有 fd 时立即停止工作空间，尾部数据有丢失风险，详见 [`docs/architecture/oss_storage_architecture.md`](../architecture/oss_storage_architecture.md) 第 5 节。

### 11.5 统一出站控制验证

```bash
# 1. 边界与策略 ConfigMap 在位
kubectl -n agent-deploy-system get cm workspace-egress-boundary workspace-egress-config workspace-egress-history

# 2. 代理 Pod 就绪且 initContainer 无异常重启
kubectl -n agent-deploy-system get pods -l app.kubernetes.io/name=workspace-egress -o wide
```

### 11.6 统一入口网关验证

```bash
# 1. 4 副本跨节点 Running
kubectl -n agent-deploy-system get pods -l app.kubernetes.io/name=workspace-gateway -o wide

# 2. 泛域名 Ingress 在位且网关路由表已同步
kubectl -n agent-deploy-system get ingress workspace-unified-wildcard-ingress
kubectl -n agent-deploy-system port-forward deploy/workspace-gateway 9090:9090 &
PF_PID=$!
curl -s http://127.0.0.1:9090/readyz
curl -s http://127.0.0.1:9090/metrics | grep -E 'workspace_gateway_(cache_synced|route_entries)'
kill $PF_PID
```

### 11.7 监控与可观测性验证

```bash
# 1. 若采用 Prometheus Agent 方案，确认 Agent Pod 运行正常且日志无 remote_write 报错
kubectl -n agent-deploy-system get pods -l app.kubernetes.io/name=workspace-metrics-agent
kubectl -n agent-deploy-system logs -l app.kubernetes.io/name=workspace-metrics-agent --tail=30
```

在 Prometheus 查询框运行：

```promql
# Operator（2 副本）与 Gateway（4 副本）均在线
count by (cluster) (up{job="workspace-operator"} == 1)
count by (cluster) (up{job="workspace-gateway"} == 1)

# 规模与网关缓存同步指标正常
workspace_total_instances
min by (cluster) (workspace_gateway_cache_synced)
```

随后在 Grafana 中打开导入的 `workspace-operator` 看板，确认规模、调谐引擎、APIServer 交互、进程资源及底部折叠行「统一网关 workspace-gateway」均有实时曲线。

### 11.8 验收清单

| # | 检查项 | 验证方式 | 通过标准 |
| :--- | :--- | :--- | :--- |
| 1 | `alicloud-oss` StorageClass 生效 | `kubectl get sc alicloud-oss -o jsonpath='{.provisioner}'` | `ossplugin.csi.alibabacloud.com` |
| 2 | PV 使用 ossfs 1.0 | `kubectl get pv <ws>-pv -o jsonpath='{.spec.csi.volumeAttributes.fuseType}'` | `ossfs`（不得为 `ossfs2` / `direct`） |
| 3 | ossfs 1.0 参数正确 | 同上看 `volumeAttributes.otherOpts` | 含 `max_stat_cache_size=100000` 与 `allow_other`，不含 2.0 参数 |
| 4 | PV 子路径隔离 | `... volumeAttributes.path` | `/workspaces/<workspace-name>` |
| 5 | PVC Bound 且精确绑定 | `kubectl get pvc <ws>-pvc -n <ns>` | `Bound` 且 `VOLUME=<ws>-pv` |
| 6 | FUSE Pod Running | `kubectl -n ack-csi-fuse get pods` | 每个卷一个，`Running` |
| 7 | CSI 组件就绪 | `kubectl get ds csi-plugin-oss` / `kubectl get deploy csi-controller-oss` | 节点全 Ready；控制器 1/1 |
| 8 | CSIDriver 需 Attach | `kubectl get csidriver ossplugin.csi.alibabacloud.com -o jsonpath='{.spec.attachRequired}'` | `true` |
| 9 | 共享 PVC 可读 | `kubectl get pvc global-oss-share-pvc` + 容器内 `ls /data/oss-shared` | `Bound`，目录可读 |
| 10 | 停止 / 唤醒数据仍在 | 11.4 流程 | 文件内容一致 |
| 11 | 删除 Workspace 不删存储 | `kubectl delete ws <ws>` 后查 PV/PVC | PV/PVC 仍存在，OSS 前缀与对象仍在 |
| 12 | 安全隔离生效 | 11.3 四项检查 | 内核独立、无 `_SERVICE_` 变量、无 SA token、元数据请求超时 |
| 13 | 统一出站代理就绪 | 11.5 检查 | `workspace-egress-boundary` 与 `workspace-egress-config` 存在，`workspace-egress` Pod 全部 Ready |
| 14 | 统一入口网关就绪 | 11.6 检查 | 4 个 `workspace-gateway` Pod Running，`/readyz` 返回 `ready`，`workspace-unified-wildcard-ingress` 生效 |
| 15 | Prometheus + Grafana 监控就绪 | 11.7 检查 | `workspace-metrics-agent`（或 ServiceMonitor）采集正常，PromQL 与 Grafana 看板均出数 |

---

## 故障排查速查

| 现象 | 可能原因 | 处理 |
| :--- | :--- | :--- |
| `Unable to connect(host=https://...)` | Endpoint/协议错误，内网 OSS 被强制 https | 检查 `url` 是否显式带 `http://`，并确认 `PRIVATE_CLOUD_TAG: "true"` |
| `AccessDenied` | AK 无权限 | 检查 `oss-secret` 与 RAM 授权 |
| `SignatureDoesNotMatch` | 签名版本 / Region 不匹配 | 新建 Bucket 需 `sigVersion: v4` + `region` |
| 挂载失败，参数报错 | `fuseType` 与 `otherOpts` 混用（1.0 / 2.0） | 统一 ossfs 1.0 参数 |
| `ack-csi-fuse` 下无 FUSE Pod | 缺少 `csi-controller-oss` | 部署 [csi-controller.yaml](../../deploy/oss/csi-controller.yaml) |
| Pod 卡 `ContainerCreating` | Node Plugin 未注册 / Attach 失败 | 查看 `driver-registrar` 与 `csi-plugin` 容器日志 |
| Pod 卡 `Terminating` | NodeUnpublish 失败 | 查看节点插件日志与节点 mount 状态 |
| `workspace-egress` 启动失败或 Workspace 报代理未就绪 | 缺失 `workspace-egress-boundary` 或内网占位符未填 | 检查 `EGRESS_DNS_SERVERS` / `EGRESS_PROTECTED_CIDRS` 与 `workspace-egress` Pod 日志 |
| 统一网关返回 404 / 502 / 503 | 网关未在 Operator 前就绪，或误打隔离标签 | 检查 `workspace-unified-wildcard-ingress`、`workspace_gateway_cache_synced`，确认网关 Pod 无 `app.kubernetes.io/managed-by=workspace-operator` 标签 |
| Prometheus Agent 推送报错 404/405 或样本翻倍 | 外部 Prometheus 未开启接收参数，或未删旧 NodePort job | 在外部 Prometheus 启用 `--web.enable-remote-write-receiver`；若之前配过 NodePort 抓取，从外部 `prometheus.yml` 移除旧 job |

> 更完整的四组件排障路径（日志、FUSE Pod、挂载目录）见 [`docs/architecture/oss_storage_architecture.md`](../architecture/oss_storage_architecture.md) 第 4、6 节。

---

## 附录 A：Local Path 本地物理盘方案（备选）

> **状态：备选，不用于生产默认存储**。仅适用于离线演练、性能对照试验与临时环境（依据 [`docs/architecture/storage_plan.md`](../architecture/storage_plan.md) §3.2）。
> 本附录命令保持可用，但**不参与主线部署流程，也不在步骤 11 的验收清单中**。启用前请先确认 `alicloud-oss` 仍是集群默认 StorageClass 或 Workspace 显式指定了 `storageClass`。

### A.1 在【集群每台物理节点】上初始化目录

在集群的所有物理节点（含 Master / Worker）上运行：

```bash
# ① 个人独占存储根目录
mkdir -p /data/local-path-storage

# ② 公共工具包共享根目录及子目录
mkdir -p /data/bocomwork-share/skill
mkdir -p /data/bocomwork-share/bocomwork
mkdir -p /data/bocomwork-share/opencodedir
```

### A.2 在【Master 节点】部署 Local Path Provisioner

在仓库根目录执行（清单位于 [deploy/local](../../deploy/local)）：

```bash
# 部署本地动态分配器 (包含 Master 节点污点容忍与辅助 Pod RBAC 授权)
kubectl apply -f ./deploy/local/local-path-storage.yaml

# 部署公共工具包共享 PVC
kubectl apply -f ./deploy/local/public-toolkits-pvc.yaml
```

> **注意**：如果集群所有节点均为 Master 节点，部署的 [local-path-storage.yaml](../../deploy/local/local-path-storage.yaml) 中已自动包含了针对 `node-role.kubernetes.io/master` 和 `control-plane` 的 NoSchedule 容忍（Tolerations），以及创建辅助目录 Pod 的 `create`/`delete` 权限。
>
> `public-toolkits-pvc.yaml` 中的共享 PVC 声明在 `bocomwork` 命名空间（`ReadOnlyMany` + hostPath）。演练前请先 `kubectl create namespace bocomwork`，或按实际环境修改清单中的 `namespace`，否则第二条命令会失败。

### A.3 设置 `local-path` 为存储类（按需，演练环境）

```bash
# 取消其他 StorageClass 的默认标记 (若有)
kubectl annotate storageclass standard storageclass.kubernetes.io/is-default-class- --overwrite

# 将 local-path 设置为集群默认存储类
kubectl annotate storageclass local-path storageclass.kubernetes.io/is-default-class="true" --overwrite
```

> ⚠️ 在生产集群中**不要**执行 A.3：把默认 SC 切到 `local-path` 会让未显式指定 `storageClass` 的 Workspace 落到节点本地盘。演练结束后请把 `alicloud-oss` 重新标记为默认 SC，并清理 `local-path` 的默认注解。

---

## 附录 B：NAS/NFS 网络共享方案（备选）

> **状态：备选，不用于新建生产 Workspace 的默认存储**。仅用于存量数据迁移过渡期或 OSS 不可用时的应急回退（依据 [`docs/architecture/storage_plan.md`](../architecture/storage_plan.md) §3.2）。
> 本附录命令保持可用，但**不参与主线部署流程，也不在步骤 8 的验收清单中**。

如果在生产环境中搭建了外部 NAS 服务，或需要应急回退到 NFS：

### B.1 部署 NFS 动态卷授权 RBAC

```bash
kubectl apply -f ./deploy/nfs/rbac.yaml
```

### B.2 部署 NFS 动态卷供给器 (NFS Provisioner)

编辑 [deploy/nfs/deployment.yaml](../../deploy/nfs/deployment.yaml) 文件：

* 将 `image:` 修改为您内网私有 Harbor 仓库的地址：`yourharbor.domain.com/sig-storage/nfs-subdir-external-provisioner:v4.0.2`
* 配置 `env` 环境变量中的 `NFS_SERVER`（NAS 的 IP 地址）和 `NFS_PATH`（NAS 上共享的根路径，如 `/nfs/workspaces`）。
* 执行部署：

  ```bash
  kubectl apply -f ./deploy/nfs/deployment.yaml
  ```

### B.3 部署 NFS StorageClass（按需设为默认存储类）

[deploy/nfs/class.yaml](../../deploy/nfs/class.yaml) 定义了名为 `standard` 的 StorageClass：

```bash
# 部署 NFS 存储类
kubectl apply -f ./deploy/nfs/class.yaml

# 仅在应急回退场景下临时切换默认存储类
kubectl annotate storageclass local-path storageclass.kubernetes.io/is-default-class- --overwrite
kubectl annotate storageclass standard storageclass.kubernetes.io/is-default-class="true" --overwrite
```

> ⚠️ 应急回退结束后，请把 `alicloud-oss` 重新标记为默认存储类（见步骤 3.6），并摘掉 `standard` 的默认注解。

### B.4 创建 NAS 共享 PVC (针对公共工具包)

如果在 NAS 架构下需要挂载公共共享资源：

```bash
# 部署基于 NFS 的共享 PV 和 PVC 模板
kubectl apply -f ./deploy/nfs-public/shared_pv_template.yaml
kubectl apply -f ./deploy/nfs-public/shared_pvc_template.yaml
```

---

## 附录 C：阿里云 ACK 部署包（暂不启用）

> **状态：暂不启用**（依据 [`docs/architecture/storage_plan.md`](../architecture/storage_plan.md) §3.1）。

* **现状**：`deploy-ack/` 目录与 YAML 保留在仓库中，**当前生产部署不引用、不执行**，CI 也不涉及。
* **原因**：当前交付环境为自建/离线 Kubernetes 集群，不走 ACK 托管组件（托管 CSI、Nginx Ingress、SLB、ACR）。
* **何时重新启用**：确定上 ACK 时另行评审；启用前必须先校正该目录中的过时描述——尤其"删除 Workspace 会清理 OSS 前缀"与当前代码不一致（Operator 删除 Workspace 时**不清理** PV/PVC/OSS 数据，仅移除旧版遗留 finalizer）。
* **本手册不提供 ACK 部署命令**；如确需参考，请阅读该目录说明文档：[`deploy-ack/README.md`](../../deploy-ack/README.md)。

ACK 环境的差异点（托管 CSI / Ingress 无需自行部署）在该 README 中有完整描述，但与本文主线流程**互斥**，同一集群不要同时执行两套存储清单。

---

## 附录 D：在现有平台上新增统一出站控制（本次执行入口）

### D.1 与原部署步骤的对应关系

| 原步骤 | 本次怎么做 |
| --- | --- |
| 步骤 1：制包 | 更新 Operator/API，新增 Envoy/guard；不重打已有 OSS/Ingress/Kata/Workspace 镜像 |
| 步骤 2：离线导入 | 本次不走 Harbor：tar 直传目标节点，`ctr -n k8s.io images import` 导入（无仓库时的替代路线） |
| 步骤 3–5：存储/Ingress/DNS | 沿用生产现状，不重新安装 |
| 步骤 6：Operator/API | 增量权限、按需单独更新 CRD、set image 升级；不覆盖整份旧 install.yaml/API 清单 |
| 本次新增：共享出站代理 | 新建 SA/RBAC、默认配置、边界配置、Deployment、Service；当前无代理，不能仅 patch |
| 步骤 7：安全配置 | 保留现有 Kata/RBAC 基线；网络行为按新版三模式，不执行旧 CR 白名单示例 |
| 步骤 8：验收 | 先验收默认模式业务不变，后续验证全局切换与 IP/域名热更新 |

### D.2 本次离线交付内容

固定应用镜像版本：Operator `v1.0.44`、API `v1.0.41`；基础镜像 Envoy `v1.40.2`、guard `v1.0.1`（详见投产手册）。所有镜像均为 linux/amd64。

- `workspace-operator.tar`：新版 Operator，沿用原交付文件名。
- `api-server.tar`：新版 API，内含 `/api-server` 和 `/egress-sync`，不额外发送旧独立 sync 镜像。
- `egress-proxy-base-20261120.tar`：Envoy 与 guard 两个新增基础镜像。
- `egress-install.yaml`：两集群通用的安装文件（增量权限 + 代理 SA/Deployment/Service），不含集群数据；`egress-boundary.<old|new>.yaml`：各集群的边界 ConfigMap（DNS + 保护网段），首装**先 apply 它、再 apply egress-install.yaml**（12-08 起从安装文件拆出；新集群复制一份填网段）。
- `egress-legacy-initial.yaml`：默认模式初始化（create-only）。
- `ai.example.com_workspaces.yaml`：只用于比对/按需更新生产 CRD，不删除已有 CRD。
- `egress-production-inspect.sh`、`egress-production-runbook.md`、`SHA256SUMS`：现场只读核对、执行手册、校验清单。

生产 YAML 副本位于 `deploy/production-egress/`；DNS、保护范围和节点仍为明确占位符，投产当天填写并重新计算 SHA256。不得将测试节点/地址照搬生产。此次不使用 `deploy-ack/`，不传旧独立 sync 包，不对整个 deploy 目录一键 apply。

### D.3 执行与验收

严格按 [统一出站投产手册](releases/egress-production-runbook.md) 的固定路线：体检 → 备份 → 镜像导入 → CRD 比对 → create-only 默认配置 → 首次代理安装 → 权限自检 → Operator/API 升级 → 接管 → 默认模式验收。镜像保持本地 tag（imagePullPolicy 均为 IfNotPresent），API 新镜像同时用于 API Deployment、代理 initialize-config 和 sync。

默认模式保留原网络行为，白名单切换影响所有 Workspace 并允许重建 Pod；同模式新增/删除 IP、域名规则热更新，不重建 Pod。保存成功不是验收通过。真实服务器验证由现场执行，不能将本地单测当成生产验收。

---

## 相关文档

| 文档 | 定位 |
| :--- | :--- |
| [`docs/architecture/storage_plan.md`](../architecture/storage_plan.md) | 存储方案**定版结论**（唯一权威来源） |
| [`docs/architecture/oss_storage_architecture.md`](../architecture/oss_storage_architecture.md) | OSS 运行期数据链路、四组件关系与排障 |
| [`docs/architecture/deployment_architecture.md`](../architecture/deployment_architecture.md) | 系统部署架构与组件职责 |
| [`docs/runbooks/releases/egress-production-runbook.md`](releases/egress-production-runbook.md) | 统一出站控制投产与排障手册 |
| [`docs/design/workspace_gateway_design.md`](../design/workspace_gateway_design.md) | 统一入口网关设计与灰切方案 |
| [`docs/runbooks/releases/v1.0.46-production-runbook.md`](releases/v1.0.46-production-runbook.md) | v1.0.46 升级与统一网关投产手册 |
| [`deploy/prometheus/README.md`](../../deploy/prometheus/README.md) | Prometheus 接入与轻量 Agent 推送手册 |
| [`deploy/grafana/README.md`](../../deploy/grafana/README.md) | Grafana 看板指标与告警规则说明 |
| [`docs/reference/workspace_user_manual.md`](../reference/workspace_user_manual.md) | Workspace CR 参数手册（`storageClass` / `sharedVolumeMounts`） |
| [`README.md`](../../README.md) | 仓库总览与快速入门 |
| [`deploy-ack/README.md`](../../deploy-ack/README.md) | 阿里云 ACK 部署包（暂不启用） |

---

## 变更记录

| 日期 | 说明 |
| :--- | :--- |
| 2026-12-03 | 将 Unified Egress（步骤 6）、统一入口网关 `workspace-gateway`（步骤 7）、Prometheus + Grafana 监控（步骤 9）正式并入离线主线流程（重排为步骤 1–11），同步更新镜像打包清单、验收脚本与故障排查速查 |
| 2026-11-16 | 增量入口与附录 D 更新为 2026-11-20 双集群投产：镜像 tag 改为 egress-20261120，删除 Harbor 路线改为 tar + ctr 直导，安装清单合并为 egress-install.production.yaml 单文件，生产基线改为 11-13 投产后实际版本 |
| 2026-11-12 | 增加附录 D 统一出站增量发布入口；保留 OSS/Ingress/Kata 基线，修正 installer 输出路径并标注旧网络章节的版本边界 |
| 2026-11-04 | 重构为 OSS + ossfs 1.0 主线：删除"三方案可选"选型引导与对比表，改为「方案结论 + 为何选 OSS + ossfs 1.0」；步骤线性重排为 1–8；Local Path 移入附录 A、NAS/NFS 移入附录 B、ACK 部署包移入附录 C（暂不启用）；新增 SC/PV/FUSE Pod/共享卷/持久化的验收清单 |
