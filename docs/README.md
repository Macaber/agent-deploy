# agent-deploy 文档中心（总索引）

本目录收录 `agent-deploy` 平台的全部文档，按**文档性质**（技术说明 / 架构分析与演进设计 / 接口与工具手册 / 部署与投产 Runbook / 监控与告警 / 合规材料）分类存放于六个子目录中。

---

## 目录结构

```text
docs/
├── README.md                          # 本文档：分类索引与阅读导航
├── architecture/                      # 【技术说明 · 架构与原理】线上系统架构、选型定版、网络与存储原理
├── design/                            # 【架构分析 · 评估与演进】可行性评估、瓶颈分析、方案对比与扩容设计
├── reference/                         # 【技术说明 · 参考手册】API 接口、Workspace CRD 参数与迁移工具指南
├── runbooks/                          # 【运维操作 · 部署与迁移】离线全量部署 SOP、专项迁移与版本投产手册
│   └── releases/                      #   单次版本投产 Runbook 与历史封板记录
├── prometheus/                        # 【监控与告警 · 观测】Prometheus 指标、Grafana 看板与告警使用指南
└── egress-licenses/                   # 【合规材料 · 开源审计】出站代理镜像依赖清单与版权声明
```

---

## 按角色与场景快速入口

| 阅读场景 | 推荐起点 | 补充阅读 |
| :--- | :--- | :--- |
| **新接手项目 / 生产值班排障** | [生产架构全景与排障实战手册](architecture/production_architecture_and_troubleshooting.md) | [系统部署架构与组件职责](architecture/deployment_architecture.md) |
| **监控看板与告警排障** | [监控看板使用指南](prometheus/monitoring-dashboard-guide.md) | [Prometheus 指标抓取与告警配置](../deploy/prometheus/README.md) |
| **研发对接 API / 编写 Workspace YAML** | [API-Server 接口手册](reference/api_manual.md) | [Workspace CRD 配置手册](reference/workspace_user_manual.md) |
| **网络架构评审 / 出入站排查** | [入站流量路径与压力分析](architecture/network_flow_external_to_pod.md) | [统一出站白名单架构说明](architecture/network_flow_pod_to_external.md) |
| **存储底座选型与 OSS 原理** | [存储方案定版结论（权威）](architecture/storage_plan.md) | [OSS 存储运行期四组件详解](architecture/oss_storage_architecture.md) |
| **万级架构演进 / 性能改造** | [5 万级规模改造执行方案](design/scale_50k_plan.md) | [统一入口网关设计实施稿](design/workspace_gateway_design.md) |
| **离线集群首次部署** | [离线生产环境部署手册](runbooks/offline_deployment_guide.md) | [非 Root 化迁移 Runbook](runbooks/workspace-nonroot-migration.md) |
| **版本升级与双集群投产** | [v1.0.46 升级与网关投产手册](runbooks/releases/v1.0.46-production-runbook.md) | [v1.0.45 投产手册](runbooks/releases/v1.0.45-production-runbook.md) / [统一出站投产手册](runbooks/releases/egress-production-runbook.md) |
| **开源许可证与镜像合规审计** | [Proxy Guard/Sync 许可证说明](egress-licenses/README.md) | [新增包版权声明](egress-licenses/guard-added-package-copyrights.txt) |

---

## 全量文档分类索引

### 一、系统架构与技术原理说明（`architecture/`）

> **性质**：技术说明（部分包含现网瓶颈与压力分析）。用于理解“当前生产系统是如何设计、如何运行的”。

| 文档 | 类型 | 核心内容摘要 | 状态 |
| :--- | :--- | :--- | :--- |
| [production_architecture_and_troubleshooting.md](architecture/production_architecture_and_troubleshooting.md) | 总纲手册（架构 + 排障） | 面向新接手研发与值班人员的全局手册：系统全景、对象拓扑、10 个反直觉机制、60 秒巡检与分诊流程 | 生效中 |
| [deployment_architecture.md](architecture/deployment_architecture.md) | 架构概述 | CRD/Operator、Ingress、OSS CSI 与 API-Server 四大核心组件的职责边界与协同工作流 | 生效中 |
| [storage_plan.md](architecture/storage_plan.md) | 选型定版（ADR） | 存储底座唯一权威结论：统一采用 OSS + ossfs 1.0，明确固定参数并降级 NAS/LocalPath/ACK 为备选 | 权威定版 |
| [oss_storage_architecture.md](architecture/oss_storage_architecture.md) | 存储专题原理 | 拆解 `csi-controller-oss`、`csi-plugin-oss`、FUSE Pod 与 Workspace Pod 四组件链路及停机丢数边界 | 生效中 |
| [oss-csi-architecture.html](architecture/oss-csi-architecture.html) | 交互式架构图 | OSS 存储四组件架构的可交互 HTML/SVG 图解（支持明暗主题与导出） | 配套图示 |
| [oss-csi-architecture.png](architecture/oss-csi-architecture.png) | 静态架构图 | OSS 存储四组件架构 PNG 导出图，被架构与排障文档直接引用 | 配套图示 |
| [network_flow_external_to_pod.md](architecture/network_flow_external_to_pod.md) | 网络专题（原理 + 瓶颈分析） | 外部请求经外层 Nginx、Ingress-Nginx、Service 到 Pod 的逐跳解析、探活语义与规模放大瓶颈 | 生效中 |
| [network_flow_pod_to_external.md](architecture/network_flow_pod_to_external.md) | 网络专题（架构评审稿） | 统一出站双防线（Envoy + NetworkPolicy + guard SSRF 防护）、三模式状态机与热更新时序 | 生效中 |

---

### 二、架构分析、评估与演进设计（`design/`）

> **性质**：架构分析与方案设计。聚焦“为什么要改、备选方案可行性如何、规模化演进怎么落地”。

| 文档 | 类型 | 核心内容摘要 | 状态 |
| :--- | :--- | :--- | :--- |
| [scale_50k_plan.md](design/scale_50k_plan.md) | 演进总规划 | 面向 50,000+ 存量与 2,000~5,000 在线并发的硬天花板数学推演，拆分任务包 A~G 与推进路线 | 演进中 |
| [workspace_gateway_design.md](design/workspace_gateway_design.md) | 详细设计实施稿 | 对应任务包 B：纯 Go 统一入口网关 `workspace-gateway` 的路由契约、双后端数据源与泛域名灰度方案 | Phase 1 已落地 |
| [bare_pod_orchestration_evaluation.md](design/bare_pod_orchestration_evaluation.md) | 纯架构评估 | 对应任务包 C（Task 2.2）：评估跳过 Deployment + ReplicaSet 直编裸 Pod 的语义等价性、收益与风险 | 评估调研 |
| [loopforge_reference_evaluation.md](design/loopforge_reference_evaluation.md) | 竞品/外部参考评估 | 对照 `Tencent/LoopForge` 拆解架构差异，列出高/中参考价值清单（零密钥代理、SSRF 防护、OTLP 等）及不建议项 | 评估调研 |
| [large_scale_optimization_todo.md](design/large_scale_optimization_todo.md) | 早期演进 TODO | 早期 3,000~5,000 规模瓶颈分析与 5 阶段任务清单（已被 `scale_50k_plan.md` 承接演进，保留历史实现记录） | 已被替代 |

---

### 三、接口、CRD 与工具使用说明（`reference/`）

> **性质**：参考型技术说明。面向接口调用方、CRD 配置人员及数据迁移工具使用者。

| 文档 | 类型 | 核心内容摘要 | 状态 |
| :--- | :--- | :--- | :--- |
| [api_manual.md](reference/api_manual.md) | API 参考手册 | `api-server` 运行参数、认证机制、RESTful 接口定义与请求/响应示例（附录含三维安全隔离说明） | 生效中 |
| [workspace_user_manual.md](reference/workspace_user_manual.md) | CRD 配置手册 | `Workspace` 自定义资源的 YAML 基础模板、`Spec` 全参数详解、`Status.Phase` 状态流转说明 | 生效中 |
| [migrate-server-guide.md](reference/migrate-server-guide.md) | 工具使用指南 | `migrate-server`（DaemonSet）将老集群 `local-path` 数据迁移至 OSS 的部署、Nginx 配置与 API 说明 | 生效中 |
| [oss-migrate-server-guide.md](reference/oss-migrate-server-guide.md) | 工具使用指南 | `oss-migrate-server` 跨 OSS Bucket/前缀同步服务的部署、反代配置及 Web / API / CLI 三种用法 | 生效中 |

---

### 四、部署、迁移与版本投产 Runbook（`runbooks/`）

> **性质**：非技术原理说明（面向运维执行的 SOP、变更窗口手册与历史投产记录）。

#### 4.1 常青部署与专项迁移手册（`runbooks/`）

| 文档 | 类型 | 核心内容摘要 | 状态 |
| :--- | :--- | :--- | :--- |
| [offline_deployment_guide.md](runbooks/offline_deployment_guide.md) | 离线全量部署 SOP | Air-Gapped 自建 K8s 集群从零打包、镜像导入、OSS CSI、Ingress、出站代理、网关、监控与验收全流程 | 生效中 |
| [workspace-nonroot-migration.md](runbooks/workspace-nonroot-migration.md) | 专项迁移 Runbook | Workspace 非 Root 化（UID/GID `10001`）切换发布顺序、存量 PV/PVC 重建铁律与回滚步骤 | 生效中 |

#### 4.2 单次版本投产与历史指令（`runbooks/releases/`）

| 文档 | 类型 | 核心内容摘要 | 状态 |
| :--- | :--- | :--- | :--- |
| [v1.0.46-production-runbook.md](runbooks/releases/v1.0.46-production-runbook.md) | 版本投产手册 | 2026-12-04 双集群升级：`workspace-gateway:v0.1.0` + 泛域名 Ingress 前置部署与 Operator 升 v1.0.46 | 最新投产 |
| [v1.0.45-production-runbook.md](runbooks/releases/v1.0.45-production-runbook.md) | 版本投产手册 | 2026-11-27 双集群升级：Operator v1.0.44 → v1.0.45、API v1.0.42 与 HA 2 副本门禁 diff 流程 | 已封板 |
| [egress-production-runbook.md](runbooks/releases/egress-production-runbook.md) | 首次安装手册 | 2026-11-20 双集群首次部署 `workspace-egress` 共享代理并开启 `EGRESS_ENABLED` 接管（第 3 节含概念速查） | 已封板 |
| [egress-env-into-installer.md](runbooks/releases/egress-env-into-installer.md) | 一次性执行指令 | 将 `EGRESS` 三件套纳入 `install.yaml` 的变更执行指令书（步骤 3 按集群 sed 方案已废止，保留作历史记录） | 部分废止 |

---

### 五、监控与告警（`prometheus/`）

> **性质**：运维观测手册。用于理解监控指标、配置告警与值班排障。

| 文档 | 类型 | 核心内容摘要 | 状态 |
| :--- | :--- | :--- | :--- |
| [monitoring-dashboard-guide.md](prometheus/monitoring-dashboard-guide.md) | 监控看板使用指南 | Operator / Gateway 看板逐项含义、指标字典、告警线与 3 分钟排障顺序 | 生效中 |

---

### 六、合规与开源许可证材料（`egress-licenses/`）

> **性质**：非技术文档，面向镜像发布前法务与开源许可证合规审计。

| 文件 | 类型 | 核心内容摘要 | 状态 |
| :--- | :--- | :--- | :--- |
| [README.md](egress-licenses/README.md) | 审计说明 | 说明 `egress-guard` / `egress-sync` 基础镜像（Envoy Apache-2.0 + Ubuntu/iptables GPL/LGPL）及待补齐的 SBOM 审计要求 | 合规材料 |
| [guard-added-package-copyrights.txt](egress-licenses/guard-added-package-copyrights.txt) | 版权原文汇总 | `guard` 镜像新增 Debian/Ubuntu 软件包 copyright 文件原文归档 | 合规材料 |
| [guard-packages.tsv](egress-licenses/guard-packages.tsv) | 软件包清单 | `guard` 镜像安装包名称与精确版本号列表（TSV 格式） | 合规材料 |

---

## 延伸文档（仓库内其他目录）

- [项目总览与快速开发指南](../README.md)
- [Prometheus 指标抓取、Recording Rules 与告警配置](../deploy/prometheus/README.md)
- [Grafana 监控看板说明（Operator & Gateway）](../deploy/grafana/README.md)
- [阿里云 ACK 部署参考包（暂不启用）](../deploy-ack/README.md)

---

## 文档维护约定

1. **按性质归类**：原理/现状架构进 `architecture/`，方案评估与演进设计进 `design/`，API/CRD/工具手册进 `reference/`，可重复操作 SOP 进 `runbooks/`，单次版本升级记录进 `runbooks/releases/`。
2. **权威来源**：存储选型以 [architecture/storage_plan.md](architecture/storage_plan.md) 为唯一权威；历史封板 Runbook 保留在 `runbooks/releases/` 作为审计追溯依据，新版本投产请新建独立 Runbook 而非回改已封板版本。
3. **索引同步**：新增、移动或废弃文档时，同步更新本索引文件及根目录 [README.md](../README.md) 的文档地图。
