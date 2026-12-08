# 统一出站控制投产手册（双集群 · 2026-11-20）

> 更新：2026-11-16。**本手册完全替代 2026-11-12 版**，是 11-20 投产的唯一执行依据。Harbor 入库路线已删除（现场无仓库，走 tar + ctr 导入）。
> 写给执行人自己看：每一步都说明**干什么、怎么算成功、失败了查哪里**。概念看不懂翻第 3 节速查表。
> 原理与设计细节见 [network_flow_pod_to_external.md](../../architecture/network_flow_pod_to_external.md)（出站架构评审文档），本手册只保留执行所需的最小原理。

## 0. 本次投产的范围

**一句话**：两个生产集群（新/旧）各新增一套共享出站代理组件（workspace-egress），同时把 Operator/API 升级到支持白名单的版本；首次上线保持 **legacy（默认）模式，网络行为与现在完全一致**。

当天流程一览：

```
体检 → 备份 → 导镜像 → CRD比对 → create初始配置 → apply装代理 → 权限自检
     → 升级Operator → 升级API → 开接管(EGRESS_ENABLED) → legacy验收
```

**不做的事**：

- 不启用白名单。legacy 模式下不注入代理、不修改现有 NetworkPolicy，所有 Workspace 保持原有网络行为。
- 不重新安装 OSS/Ingress/DNS/Kata/存储，不重跑 [offline_deployment_guide.md](../offline_deployment_guide.md) 步骤 1-8。
- 不覆盖原 install.yaml / API 全量 YAML——已有 Operator/API 用 `kubectl set image` 换镜像升级。
- 不点页面上的模式切换按钮。白名单启用（allowlist）是后续单独的变更窗口，见第 8 节。

**前提条件**（步骤 1 体检验证，任一不满足就停）：

| # | 前提 | 验证方式 |
| --- | --- | --- |
| 1 | 集群已运行 Operator/API | 体检脚本列出两个 Deployment 且 READY |
| 2 | 从未装过出站功能 | 无 workspace-egress Deployment；无 workspace-egress-config / workspace-egress-history ConfigMap |
| 3 | 镜像已导入实际调度节点 | 步骤 3 的 ctr 核对 |

新集群如果连 Operator/API 基础平台都没装，先走 offline_deployment_guide.md 主线安装，完成后再回来执行本手册。

**生产基线**：不假定 v1.0.42/v1.0.39。上周五（2026-11-13）刚投产过一次，当天用体检脚本记录**实际镜像 tag 和 revision**——那就是回退基线（回退时按记录选版本，不盲目 rollout undo）。

**离线方式**：无 Harbor。tar 传到节点后 `ctr -n k8s.io images import` 导入；YAML 保持本地镜像 tag（所有 imagePullPolicy 均为 IfNotPresent，kubelet 见本地有镜像就不拉）。

**两集群**：流程完全相同，参数各自收集（附录 A 两张表，**不能互相复制**——DNS、网段、节点都是每集群自己的）。建议先完整走完一个集群并验收再做第二个；人手充足且接受风险时可并行。

## 1. 原理速览（给两周后忘光的我）

### 1.1 白名单怎么生效：两条腿

```
管理员在页面保存白名单 → ConfigMap(workspace-egress-config) 的 policy.json
   │
   ├─ 腿1：Operator 生成 NetworkPolicy（管 IP 直连）
   │        allowlist 下 Workspace 默认拒绝所有出站，
   │        仅放行白名单 IP/CIDR+端口、基础服务、DNS、代理端口 3128
   │
   └─ 腿2：共享 Envoy 正向代理（管域名）
            allowlist 下 Pod 注入 HTTP_PROXY=http://workspace-egress:3128
            HTTP/HTTPS 请求先到代理，域名在名单→转发；不在→403
```

guard（iptables init 容器）锁死**代理自身**的出站：只能用指定 DNS、禁止访问保护 CIDR（集群 Pod/Service/节点/管理网段）。这是独立于业务白名单的物理底线，防"借代理之手摸内网"（SSRF）——即使管理员失手把内网段加进业务白名单，guard 照拦。

### 1.2 四个镜像

| 镜像 | 干什么 | 跑在哪 |
| --- | --- | --- |
| `workspace-operator:v1.0.44` | Operator：监听 Workspace，建 Pod/PVC/NetworkPolicy、注入代理变量、执行模式切换 | agent-deploy-system（升级） |
| `api-server:v1.0.41` | API + 管理页面 + egress-sync 三合一（代理的 init/sidecar 也用它，靠参数区分身份） | default/api-server（升级）＋ 代理 Pod |
| `envoyproxy/envoy:v1.40.2` | 代理本体，监听 3128 | 代理 Pod 主容器（新增） |
| `workspace-egress-guard:v1.0.1` | iptables 保镖 | 代理 Pod init 容器（新增） |

### 1.3 三种模式

| 模式 | 行为 | 本次 |
| --- | --- | --- |
| legacy | 保持原有网络行为：不注入代理、沿用原共享策略及 disabled 语义 | ★ 首次上线用它 |
| allowlist | 所有 Workspace 严格出站：IP 走 NetworkPolicy 白名单，HTTP/HTTPS 走代理域名白名单 | 后续窗口 |
| unrestricted | 全部出站放开（不注入代理），应急用 | — |

两种生效方式：**改 IP/域名规则 = 热更新**（Pod 不重建）；**切模式 = 重建所有 Workspace Pod**（环境变量只有重建才能注入/移除）。

### 1.4 代理 Pod 内部（一个 Pod 四个容器）

```
Pod workspace-egress（2 副本，nodeSelector 指定节点，agent-deploy-system）
├─ init: egress-guard        iptables 锁死本 Pod 出站（读 boundary 参数），失败则整个 Pod 起不来
├─ init: initialize-config   生成 Envoy 启动配置 bootstrap.json（跑完就退出）
├─ envoy                     正向代理本体（UID 101，被 guard 规则约束）
└─ sync (sidecar)            盯白名单 ConfigMap → 热更新路由文件 → 回报实际加载版本
   共享卷 dynamic：init 写 bootstrap.json，sync 写 routes.json，envoy 读
```

### 1.5 关键对象

| 对象 | 位置 | 作用 | 谁创建 |
| --- | --- | --- | --- |
| workspace-egress-config | agent-deploy-system | policy.json：模式 + 白名单 | **我们 create**（步骤 5） |
| workspace-egress-history | agent-deploy-system | `initialized=true` 标记：防配置误删后被当成首次安装而清空白名单 | Operator 首次协调（步骤 10 之后自动出现，正常） |
| workspace-egress-boundary | agent-deploy-system | 代理的 DNS + 保护 CIDR（部署期填好；**改它需重启代理 Pod**） | egress-install（步骤 6） |
| Deployment/Service workspace-egress | agent-deploy-system | 代理本体 + 固定门牌 `workspace-egress:3128` | egress-install（步骤 6） |
| CRD workspaces.ai.example.com | 集群级 | Workspace 类型定义（ai.example.com 是本项目自定义资源的"姓"） | 步骤 4 diff / 按需 apply |

## 2. 交付物清单（每个集群一个发布目录）

| 文件 | 来源 | 用途 |
| --- | --- | --- |
| workspace-operator.tar | 4.1 本机构建 | Operator 镜像（内含 workspace-operator:v1.0.44） |
| api-server.tar | 4.1 本机构建 | API/代理 init/sync 镜像（内含 api-server:v1.0.41） |
| egress-proxy-base-20261120.tar | 4.2 本机导出 | Envoy v1.40.2 + guard v1.0.1 两镜像（沿用已验证版本，包名带新日期仅表示本次投产） |
| egress-legacy-initial.yaml | deploy/production-egress/ | 首次初始化（**kubectl create，绝不能 apply**）。无占位符，两集群通用一份 |
| egress-install.\<集群名\>.yaml | deploy/production-egress/（已定稿：old/new 两份） | **唯一要 apply 的安装文件**（RBAC + boundary + 代理 SA/Deployment/Service） |
| install.yaml（镜像行改 v1.0.44） | deploy/install.yaml | **步骤 3.5** 提前升级用（2026-11-17 团队决定）；⚠️ 文件 env 不含 EGRESS 三件套，apply 前必须过步骤 3.5 的 diff 门禁；**EGRESS 三件套只由步骤 10 set env 注入，本文件下次投产再纳入** |
| api-server-deploy.yaml（镜像行改 v1.0.41） | deploy/api-server-deploy.yaml | **步骤 3.5** 升级用，门禁同上 |
| ai.example.com_workspaces.yaml | config/crd/bases/ | 与线上 CRD 比对，有合理差异才 apply |
| egress-production-inspect.sh | deploy/ | 只读体检脚本 |
| 本手册 | docs/runbooks/releases/egress-production-runbook.md | 执行与排障依据 |
| SHA256SUMS | 发布目录生成 | 传输完整性校验，改任何文件后重新生成 |

⚠️ deploy/production-egress/ 下另有 `egress-proxy.production.yaml` 和 `egress-boundary.production.yaml` 两个旧分文件，内容已全部合并进 egress-install.production.yaml，**本次不使用**（文件头已加 SUPERSEDED 标记，防拿错）。

## 3. 概念速查（看不懂时翻这里）

| 术语 | 一句话 |
| --- | --- |
| Pod | 最小部署单元；一个 Pod 里多个容器共享网络和存储 |
| Deployment | Pod 的控制器：保持副本数、滚动更新、挂了自动拉起。生产从不裸创建 Pod |
| init 容器 | Pod 主容器启动前按序执行、必须全部成功的一次性容器（guard / initialize-config） |
| sidecar | 同 Pod 里辅助主容器常驻干活的容器（sync） |
| ConfigMap | 存配置的对象（键值对），以文件或环境变量进 Pod |
| Service | 一组 Pod 的固定访问入口（DNS 名 + 转发），Pod 重建 IP 变了入口不变 |
| ServiceAccount / Role / RoleBinding | Pod 调 k8s API 的身份和权限。Role=单命名空间门禁，ClusterRole=全集群 |
| CRD | 自定义资源类型定义；装一次，之后 kubectl 就认识 Workspace 这种资源 |
| rollout | Deployment 的发布过程；set image / set env 都会触发一次 rollout |
| ctr -n k8s.io images import | 往 containerd 的 k8s 命名空间导镜像（kubelet 只看这个命名空间；**忘 -n k8s.io 等于没导**） |
| imagePullPolicy: IfNotPresent | 本地已有镜像就不去仓库拉——离线部署能跑的关键 |
| kubectl diff 退出码 1 | 表示"有差异"，不是命令出错；退出码 0 才是无差异 |

## 4. 投产前准备（现在 ～ 11-19，开发机）

### 4.0 提交代码

投产前把当前未提交的修改（YAML、手册、文档）全部提交，保证发布内容与仓库一致、可追溯：

```bash
git status   # 应无未提交内容
```

### 4.1 构建 Operator / API 镜像（PowerShell，目录 D:\E\Code\TS\agent-deploy）

每条成功再执行下一条。注意 Docker 数据盘在 C 盘，先确认剩余空间。

```powershell
Push-Location web\portal
npm ci
npm run build
Pop-Location
docker build --platform linux/amd64 -f Dockerfile -t workspace-operator:v1.0.44 .
docker build --platform linux/amd64 -f Dockerfile.api-server -t api-server:v1.0.41 .
docker save workspace-operator:v1.0.44 -o <发布目录>\workspace-operator.tar
docker save api-server:v1.0.41 -o <发布目录>\api-server.tar
```

验证：`docker image inspect workspace-operator:v1.0.44 api-server:v1.0.41` 两个都能查到。

### 4.2 准备基础镜像 tar

本机已有已验证的两个标签就直接导出；inspect 失败说明本机没有，按命令块补齐后再导出：

```powershell
docker image inspect envoyproxy/envoy:v1.40.2 workspace-egress-guard:v1.0.1
docker save -o <发布目录>\egress-proxy-base-20261120.tar envoyproxy/envoy:v1.40.2 workspace-egress-guard:v1.0.1
```

缺镜像时的准备步骤（guard 需本机 Go 交叉编译，Dockerfile 安装固定 iptables 依赖软件源可达）：

```powershell
docker pull --platform linux/amd64 envoyproxy/envoy@sha256:8de97e654644827d62afdbf7e1d3dc9fee01a8690d410dd1c63a30dc6b6cecbb
docker tag envoyproxy/envoy@sha256:8de97e654644827d62afdbf7e1d3dc9fee01a8690d410dd1c63a30dc6b6cecbb envoyproxy/envoy:v1.40.2
powershell -NoProfile -Command '$env:CGO_ENABLED="0"; $env:GOOS="linux"; $env:GOARCH="amd64"; & "C:\Program Files\Go\bin\go.exe" build -buildvcs=false -o bin/egress-guard-linux-amd64 ./cmd/egress-guard; exit $LASTEXITCODE'
docker build --platform linux/amd64 -f Dockerfile.egress-guard -t workspace-egress-guard:v1.0.1 .
```

### 4.3 填写每个集群的安装文件

**2026-11-17 定稿：两份集群文件已生成、预填并清完占位符（FINAL）**——`deploy/production-egress/egress-install.old.yaml`（旧集群，9 条 CIDR = 2 网段 + 7 节点）/ `egress-install.new.yaml`（新集群，10 条 = 2 网段 + 8 节点）。相对模板的差异：DNS、Pod/Service 网段、节点 /32 按附录 A 勘察值预填；nodeSelector 已按 B 方案**删除**（双副本由调度器分散，前提**全部节点导入镜像**）；**管理员已确认无独立管理网**，占位符已删。两文件 `grep "__"` 零残留，无需再改；当天仅需按附录 A 核对框逐项复核。

原始占位符说明（保留备查，两份集群文件中前三项已填/删除）：

| 占位符 | 填什么 | 从哪来 |
| --- | --- | --- |
| `__PRODUCTION_DNS_IPV4__` | 该集群 kube-dns 的 ClusterIP | `kubectl -n kube-system get svc kube-dns`（是 IP 地址，不是"coredns"字样）。⚠️ 若集群装有 NodeLocal DNSCache（体检脚本有专门一节），改填 Pod 实际使用的节点本地地址并记录，将来切 allowlist 时白名单 DNS 规则（§8.0）须与之同址 |
| `__PRODUCTION_PROTECTED_CIDRS__` | 该集群 Pod 网段 + Service 网段 + 节点 IP + 管理/VIP 网段，逗号分隔 | 体检脚本的 ippools 输出 + **集群管理员逐段确认**（宁多勿漏，不能按节点 /24 猜总网段） |
| `__PRODUCTION_NODE_NAME__`（nodeSelector） | 代理调度节点名 | 体检脚本节点清单；必须是导入了 3 个 tar 的节点 |

同时核对：

- 4 处 image 保持本地 tag 原样（无 Harbor 不加前缀），与 tar 内标签一致：`workspace-egress-guard:v1.0.1`、两处 `api-server:v1.0.41`、`envoyproxy/envoy:v1.40.2`。
- namespace（agent-deploy-system）与步骤 1 体检记录的实际 namespace 一致；不一致先改 YAML 再往下。
- 不给 envoy 容器加 NET_ADMIN；该权限只属于 guard init 容器（YAML 已配好，别动）。
- 调度：集群文件已按 B 方案删除 nodeSelector（双副本由调度器分散），所以**全部节点**都必须导入 3 个 tar（见附录 A 核对框）。若现场临时改回固定节点调度，须重新加回 nodeSelector 并保证目标节点已导镜像。

体检脚本可以提前一天拿到集群上跑（只读），把附录 A 两张表先填了，当天只做核对。

### 4.4 生成 SHA256SUMS

发布目录内（PowerShell），之后**改任何文件都必须重新生成**：

```powershell
Get-ChildItem -File | Where-Object { $_.Name -ne 'SHA256SUMS' } | ForEach-Object {
  $digest = (Get-FileHash -LiteralPath $_.FullName -Algorithm SHA256).Hash.ToLowerInvariant()
  "$digest  $($_.Name)"
} | Set-Content -LiteralPath SHA256SUMS -Encoding ascii
```

## 5. 投产当天（11-20）

以下 11 步，每个集群按顺序执行一遍。**任何一步"怎么算成功"没达到，先按该步"失败怎么查"排查，不要带病往下走。**

排障通用三板斧（后面反复用到）：

```bash
kubectl -n agent-deploy-system get pods -o wide        # ① 看 Pod 状态/所在节点
kubectl -n agent-deploy-system describe pod <pod名>    # ② 看 Events（调度失败、镜像拉取失败都在这）
kubectl -n agent-deploy-system logs <pod名> -c <容器名> # ③ 看容器日志；--previous 看上一次挂掉的
```

### 步骤 1：只读体检

**干什么**：不动集群，摸清现状；填/核附录 A 参数表；记录回退基线（实际镜像 + revision）；验证第 0 节三个前提。

```bash
cd 发布目录
bash egress-production-inspect.sh 2>&1 | tee inspect-$(date +%H%M).txt
kubectl -n agent-deploy-system rollout history deployment/agent-deploy-controller-manager
kubectl -n default rollout history deployment/api-server
```

**怎么算成功**：

- 找到 Operator/API 两个 Deployment（记录：namespace、Deployment 名、容器名、当前镜像 tag、serviceAccountName、所在节点）；
- `workspace-egress-config` / `workspace-egress-history` 输出为空（不存在）；
- kube-dns IP、节点清单、ippools 拿到，附录 A 表填好。

**失败怎么查**：

- 脚本里 NodeLocal DNS / Calico ippools 显示 NotFound 是**正常**（没装而已）；Forbidden 或超时表示"未知"，不等于"不存在"——换有权限的账号重跑。
- 发现已存在 workspace-egress-config 或 history → **不是首次环境，停止**。查 `kubectl -n agent-deploy-system get cm workspace-egress-config -o yaml` 看内容，保住已有规则，改走升级路线（本手册不覆盖该场景）。
- Operator/API 的实际名字与手册默认（agent-deploy-controller-manager / api-server）不符 → 后续所有命令用实际名替换。

### 步骤 2：备份

**干什么**：出事能回去。回退按这里的记录选版本，不盲目 rollback。

```bash
BACKUP_DIR="backup-$(date +%Y%m%d-%H%M%S)"
mkdir -p "$BACKUP_DIR"
kubectl -n agent-deploy-system get deployment agent-deploy-controller-manager workspace-egress --ignore-not-found -o yaml > "$BACKUP_DIR/operator-proxy.yaml"
kubectl -n default get deployment api-server -o yaml > "$BACKUP_DIR/api.yaml"
kubectl -n agent-deploy-system get cm workspace-egress-config workspace-egress-history workspace-egress-boundary --ignore-not-found -o yaml > "$BACKUP_DIR/configmaps.yaml"
kubectl get networkpolicy -A -o yaml > "$BACKUP_DIR/networkpolicies.yaml"
kubectl get workspaces -A -o yaml > "$BACKUP_DIR/workspaces.yaml"
kubectl get crd workspaces.ai.example.com -o yaml > "$BACKUP_DIR/workspace-crd.yaml"
kubectl -n agent-deploy-system rollout history deployment/agent-deploy-controller-manager > "$BACKUP_DIR/operator-revisions.txt"
kubectl -n default rollout history deployment/api-server > "$BACKUP_DIR/api-revisions.txt"
```

**怎么算成功**：每条命令退出码 0，文件非空（`wc -l $BACKUP_DIR/*` 抽查）。networkpolicies.yaml / workspaces.yaml 行数为 0 说明命令失败或集群为空，必须查清。

**失败怎么查**：某条失败通常是资源名不对（用步骤 1 记录的实际名）或权限不足（换管理账号）。**备份不完整不继续后面的步骤。**

### 步骤 3：传输校验 + 镜像导入

**干什么**：让 kubelet 在调度节点上能找到 4 个镜像。

管理机先校验：

```bash
sha256sum -c SHA256SUMS    # 必须全部 OK，否则重传
```

目标节点 = 步骤 1 记录的 Operator 所在节点 + API 副本所在节点（2 副本可能跨 2 节点）+ 代理 nodeSelector 指定节点。把 3 个 tar 传到每个目标节点，逐节点执行：

```bash
ctr -n k8s.io images import workspace-operator.tar
ctr -n k8s.io images import api-server.tar
ctr -n k8s.io images import egress-proxy-base-20261120.tar
ctr -n k8s.io images ls | grep -E "workspace-operator:v1.0.44|api-server:v1.0.41|envoy:v1.40.2|egress-guard:v1.0.1"
```

**怎么算成功**：每个目标节点上最后一条 grep 输出 4 行（4 个镜像都在）。

**失败怎么查**：

- import 报 "already exists" 类提示 → 无害，只要最终 ls 对得上。
- ls 少了镜像 → 检查是否漏了 `-n k8s.io`（导到默认命名空间 kubelet 看不见，重导）；或 tar 传错版本。
- 不确定哪些节点会调度 → 所有工作节点全导一遍，最稳妥。
- `docker load` 对 kubelet 无效，必须 ctr（或 crictl）。

### 步骤 3.5：升级 Operator / API（提前 apply 路线，2026-11-17 团队决定）

**干什么**：在初始化、装代理之前，用**改好 tag** 的 `install.yaml` + `api-server-deploy.yaml` 把两个组件升到 v1.0.44 / v1.0.41。此刻 EGRESS_ENABLED 未开，新版 Operator 行为与旧版一致。

```bash
# ① 门禁（一票否决）：diff 只允许出现镜像行（- 旧tag / + v1.0.44 或 v1.0.41）。
#    出现任何其他 - / + 行 = 现场配置将被文件的旧快照值覆盖（replicas、env、资源限制等）
#    → 停手，把 diff 输出抄进附录 A 投产记录，评估清楚再继续
kubectl diff -f install.yaml
kubectl diff -f api-server-deploy.yaml
# ② 前提：镜像 tar 已导入对应节点（本步骤在步骤 3 之后，否则 ImagePullBackOff 起不来）
kubectl apply -f install.yaml
kubectl -n agent-deploy-system rollout status deployment/agent-deploy-controller-manager --timeout=180s
kubectl apply -f api-server-deploy.yaml
kubectl -n default rollout status deployment/api-server --timeout=180s
```

**怎么算成功**：两个 rollout 完成；管理页面能打开能登录；镜像确认新 tag：
`kubectl -n agent-deploy-system get deployment agent-deploy-controller-manager -o jsonpath='{.spec.template.spec.containers[0].image}'` 输出 `workspace-operator:v1.0.44`，API 同理输出 `api-server:v1.0.41`。

**失败怎么查**：镜像拉不到 → 步骤 3 没导够节点（提前 apply 的典型翻车点）；新版起不来 → `rollout undo --to-revision=<步骤2备份的 revision>` 回退并找开发。

**已知代价与对后续的影响**：两个组件各滚动重启一次；11-06 快照字段按 ① 的 diff 覆盖现场值（**diff 看到什么变化，投产记录写什么**）；revision 链各插一版。步骤 8/9 的 set image 将变为**空操作确认**（见各步说明）。

### 步骤 4：CRD 比对（按需升级）

**干什么**：确认线上 Workspace CRD 与当前代码一致。仓库 CRD 已与代码同步（2026-11-05 后类型无改动），但线上是 11-13 投产版本，可能有差异。

```bash
kubectl diff -f ai.example.com_workspaces.yaml
```

**怎么算成功 / 怎么读输出**：

- 无输出（退出码 0）→ 线上一致，**跳过 apply**，本步骤结束。
- 有输出（退出码 1）→ **正常现象不是报错**。逐行看差异：只是**新增**列（printer columns）或可选字段 → 执行 `kubectl apply -f ai.example.com_workspaces.yaml`；出现**删除或修改**已有字段、收紧旧对象校验 → 停下找开发确认，不要 apply。

**失败怎么查**：Forbidden → 用有权限的账号；连接错误 → kubeconfig/context 指错集群（`kubectl config current-context` 核对）。

### 步骤 5：首次初始化（create，不能 apply）

**干什么**：显式建立出厂设置 `mode=legacy`、空白名单。和代码自动首次初始化结果一致，但显式做可控。

先演练再正式：

```bash
kubectl create --dry-run=server -f egress-legacy-initial.yaml   # 演练：应返回 configmap/workspace-egress-config created (server dry run)
kubectl create -f egress-legacy-initial.yaml                    # 正式
```

**怎么算成功**：输出 `configmap/workspace-egress-config created`。

**失败怎么查**：

- `AlreadyExists` → **停止**。说明该集群已有配置（谁配过？）。绝不能改成 apply"强行过"——会覆盖历史白名单。核对内容后走升级路线。
- dry-run 报 schema 错误 → 文件被改动过，与仓库 `deploy/production-egress/egress-legacy-initial.yaml` 比对恢复。

### 步骤 6：安装代理（唯一 apply 的安装文件）

**干什么**：一次 apply 建立全部基础设施：10 个 RBAC（给 API/Operator/代理发权限）+ boundary ConfigMap + 代理的 SA/Deployment/Service，共 14 个资源。

先演练再正式：

```bash
kubectl apply --dry-run=server -f egress-install.<集群名>.yaml
kubectl apply -f egress-install.<集群名>.yaml
kubectl -n agent-deploy-system rollout status deployment/workspace-egress --timeout=180s
```

**怎么算成功**：rollout 输出 `successfully rolled out`；`kubectl -n agent-deploy-system get pods -o wide` 两个 Pod 均 `2/2 Running`（2/2 = envoy + sync 两个主容器）。

**失败怎么查**（本步骤最容易出问题，按 Pod 状态对号入座）：

```bash
kubectl -n agent-deploy-system get pods -o wide
kubectl -n agent-deploy-system describe pod <pod名>
```

| Pod 状态 | 看哪 | 常见原因 |
| --- | --- | --- |
| Pending | describe 的 Events | nodeSelector 节点名写错 / 节点资源不足 / 节点 NotReady |
| Init:ImagePullBackOff | describe 的 Events | 镜像没导到该节点或 tag 打错 → 回步骤 3 补导 |
| Init:Error / Init:CrashLoopBackOff | `logs <pod> -c egress-guard` | boundary 值没填还是 `__XXX__`、CIDR 格式非法、DNS 填了非 IP——guard 校验 fail closed（宁可不启动也不裸奔）。改好 YAML 重新 apply 后还需 `kubectl -n agent-deploy-system rollout restart deployment/workspace-egress`（boundary 是 init 一次性读取的） |
| envoy CrashLoopBackOff | `logs <pod> -c envoy` | 前面的 init 曾失败过（bootstrap 没生成）；describe 确认 init 都 Completed 再看 |
| 1/2 Running（sync 不就绪） | `logs <pod> -c sync` | sync 连不上 API（RBAC 未生效/卷挂载问题）；再看 Pod 注解 `workspace.bocom.io/egress-status` |
| rollout 超时 | get pods 卡在上述某种状态 | 对号入座处理后重跑 rollout status |

### 步骤 7：权限自检

**干什么**：验证 RBAC 真的绑对了人。apply 成功 ≠ 权限生效（比如 SA 名和实际不一致）。

```bash
kubectl auth can-i create configmaps -n agent-deploy-system --as=system:serviceaccount:agent-deploy-system:agent-deploy-controller-manager
kubectl auth can-i create configmaps -n agent-deploy-system --as=system:serviceaccount:default:api-server-sa
kubectl auth can-i get configmaps/workspace-egress-history -n agent-deploy-system --as=system:serviceaccount:default:api-server-sa
kubectl auth can-i list pods --all-namespaces --as=system:serviceaccount:default:api-server-sa
kubectl auth can-i list deployments.apps --all-namespaces --as=system:serviceaccount:default:api-server-sa
```

**怎么算成功**：5 条全部 `yes`。

**失败怎么查**：有 `no` → 步骤 1 记录的实际 serviceAccountName 与 YAML 里 RBAC subjects 的名字对不上（改 YAML 重新 apply）；管理账号不允许 impersonate → 让集群管理员执行这 5 条，**不能把命令被拒绝当成权限已具备**。

### 步骤 8：升级 Operator

**干什么**：把 Operator 换到 v1.0.44（此刻 EGRESS_ENABLED 未开，行为与旧版一致）。容器名 manager 以步骤 1 记录为准。

> **若步骤 3.5 已走 apply 路线**：镜像已是 v1.0.44，本步 set image 为**空操作**（输出 deployment ... not configured 之类即预期），不产生新滚动，照跑作确认即可。

```bash
kubectl -n agent-deploy-system set image deployment/agent-deploy-controller-manager manager=workspace-operator:v1.0.44
kubectl -n agent-deploy-system rollout status deployment/agent-deploy-controller-manager --timeout=180s
kubectl -n agent-deploy-system logs deployment/agent-deploy-controller-manager -c manager --since=5m --tail=100
```

**怎么算成功**：rollout 完成（或空操作）；`kubectl -n agent-deploy-system get deployment agent-deploy-controller-manager -o jsonpath='{.spec.template.spec.containers[0].image}'` 显示 v1.0.44；日志无持续报错刷屏。

**失败怎么查**：rollout 卡住 → 三板斧（get pods / describe / logs --previous）；镜像拉不到 → 步骤 3；新版起不来 → `kubectl -n agent-deploy-system rollout undo deployment/agent-deploy-controller-manager --to-revision=<步骤2备份的 revision>` 回退（回退后记录现象找开发）。

### 步骤 9：升级 API

**干什么**：同上，升级 API（含管理页面和 egress-sync）。

> **若步骤 3.5 已走 apply 路线**：本步同上，空操作确认。

```bash
kubectl -n default set image deployment/api-server api-server=api-server:v1.0.41
kubectl -n default rollout status deployment/api-server --timeout=180s
```

**怎么算成功**：rollout 完成（或空操作）；浏览器打开管理页面正常、能登录、Workspace 列表正常。

**失败怎么查**：同步骤 8；页面 502 → 先看 API Pod 是否 Ready、再查 Ingress 指向。

### 步骤 10：启用接管

**干什么**：让新版 Operator 开始管理出站模式。legacy 模式 = 行为不变，但这是"新逻辑接管"的分界线。

```bash
# 用本集群真实值（与 4.3 填的 boundary 保持一致），此示例值不得直接执行
PROTECTED_CIDRS='<本集群Pod网段,Service网段,节点IP/32,管理网段，逗号分隔>'
kubectl -n agent-deploy-system set env deployment/agent-deploy-controller-manager EGRESS_ENABLED=true EGRESS_CONFIG_NAMESPACE=agent-deploy-system EGRESS_PROTECTED_CIDRS="$PROTECTED_CIDRS"
kubectl -n agent-deploy-system rollout status deployment/agent-deploy-controller-manager --timeout=180s
kubectl -n agent-deploy-system get cm workspace-egress-config -o jsonpath='{.data.policy\.json}{"\n"}'
```

**怎么算成功**：rollout 完成；policy.json 输出 `"mode":"legacy"`；已有 Workspace Pod **没有**被重建（legacy 不触发重建）；Operator 日志无 egress 相关报错。

**预期内的正常现象**：`workspace-egress-history` ConfigMap 会在 Operator 首次协调 Workspace 时自动出现（`initialized=true`），不用管。

**失败怎么查**：

- Operator 日志报 egress 配置错误 → 检查 workspace-egress-config 是否被动过。
- 已有 Workspace Pod 开始重建 → **异常**（legacy 不应触发）：`kubectl -n agent-deploy-system rollout undo deployment/agent-deploy-controller-manager` 回退（此刻 undo 撤销的正是刚才的 set env；要连镜像一起回按 7.1），保留日志找开发。
- set env 只增改指定变量，原有 NETPOL_ALLOWED_NAMESPACES 等环境变量不受影响，不必担心。

### 步骤 11：legacy 验收

**干什么**：证明"升级 + 接管"之后业务与升级前无差别。

业务验收：

1. 管理页面正常、能登录。
2. 新建一个测试 Workspace → 正常 Running。
3. 挑一个已有 Workspace 休眠再唤醒 → 正常恢复。
4. 在 Workspace 里跑一个真实任务（模型调用等）。

无痕验收（证明 legacy 没注入任何东西）：

```bash
# 期望：无输出（没有 envoy-v1 迁移标签）
kubectl -n bocomwork get pods --show-labels | grep envoy-v1

# 期望：无输出（步骤 2 新建的 Workspace Pod 没有被注入代理变量；用户自配的除外）
kubectl -n bocomwork get pod <新建的Pod名> -o yaml | grep -iE "http_proxy|https_proxy|workspace-egress"
```

策略对比（与备份比，应无本次组件造成的变化）：

```bash
kubectl get networkpolicy -A -o yaml > networkpolicies-after.txt
diff backup-*/networkpolicies.yaml networkpolicies-after.txt
```

**怎么算成功**：以上全部符合预期。两个集群都完成 → 投产结束。白名单启用见第 8 节，**不在今天做**。

**失败怎么查**：Workspace 创建失败 → `kubectl -n bocomwork get events --sort-by=.metadata.creationTimestamp` + Operator 日志；网络策略意外变化 → diff 输出逐条核对，确属本次组件所为则按 7.1 回退（先 set env EGRESS_ENABLED=false 关接管，必要时再 set image 回旧 tag）。

## 6. 排障速查表（按现象查）

| 现象 | 第一查 | 常见原因 |
| --- | --- | --- |
| ImagePullBackOff / ErrImagePull | describe pod 的 Events | 镜像没导到该节点 / tag 打错 / ctr 没带 `-n k8s.io` |
| Pod 一直 Pending | describe 的 Events | nodeSelector 节点名错 / 资源不足 / 节点 NotReady |
| Init:Error / Init:CrashLoop | `logs -c egress-guard` | boundary 占位符没填 / CIDR 格式非法 / DNS 不是 IP（guard fail closed） |
| envoy CrashLoop | `logs -c envoy` | 前置 init 失败导致 bootstrap 缺失 |
| 代理 Pod 1/2 Ready | `logs -c sync` + Pod 注解 | sync 连不上 API（RBAC / token 卷） |
| rollout status 超时 | `get pods -o wide` 看卡在哪种状态 | 对号入座上行各行 |
| Operator 日志刷错 | `logs deployment/agent-deploy-controller-manager -c manager --since=10m` | 配置 CM 被动过 / 环境变量值非法 |
| 页面打不开 | API Pod Ready？Ingress？ | 步骤 9 回退 |
| create 报 AlreadyExists（步骤 5） | `get cm workspace-egress-config -o yaml` | 非首次环境，停止走升级路线 |
| kubectl diff "失败"（退出码 1） | 看输出内容 | 有差异是正常，不是命令坏 |
| sha256sum -c 不 OK | 重传 | 传输损坏或文件被改过没重算 SHA256SUMS |

代理状态注解（sync 只写注解不打日志，**日志为空不代表同步成功**）：

```bash
kubectl -n agent-deploy-system get pods -l app.kubernetes.io/name=workspace-egress -o go-template='{{range .items}}{{.metadata.name}}{{"\n"}}{{index .metadata.annotations "workspace.bocom.io/egress-status"}}{{"\n\n"}}{{end}}'
```

## 7. 回退（分级，按走到了哪一步）

### 7.0 回退原则（先读这五条再动手）

1. **按记录回退，不盲猜**：镜像用步骤 1/2 记录的旧 tag 显式 `set image`；要用 `rollout undo` 就必须带 `--to-revision=<记录的 revision>`。
2. **裸 `rollout undo` 是陷阱**：它只撤销**最后一次** spec 变更。步骤 3.5（apply 升级）和步骤 10（set env）各产生一个新 revision——做完步骤 10 后裸 undo 只会回到"新镜像＋旧环境变量"，**镜像根本没回退**；apply 路线让 revision 链更乱，更不可依赖。
3. **逆向逐步撤**：先关接管 → 再回镜像 → 再撤代理 → 最后删配置；每步撤完验证再继续，不要一步跳到底。
4. **配置与 history 同生共死**：只删 `workspace-egress-config` 留着 `workspace-egress-history`，下次启用时会触发"配置初始化后丢失"保护性报错（防误删设计，不是故障）。要删就一起删。
5. **将来切了 allowlist 之后，`EGRESS_ENABLED=false` 不构成网络回退**（已注入的环境变量不会自动清除），必须先走 7.3。

### 7.1 本次投产（全程 legacy）的分级回退

| 走到哪步 | 想撤什么 | 怎么撤 |
| --- | --- | --- |
| 步骤 5 前 | 什么都没改 | 直接停，无残留 |
| 步骤 5 后 | 撤初始配置 | `kubectl -n agent-deploy-system delete cm workspace-egress-config`。history 此时通常尚不存在（它由 Operator 启用接管后首次协调、或有人在页面首次保存白名单时才创建）；若已存在，与 config 一起删 |
| 步骤 6 后 | 撤代理及配套 | 按 7.2 的清单核对后删除，**不建议无脑 `delete -f`** |
| 步骤 8/9 后 | 回旧版镜像 | `kubectl -n agent-deploy-system set image deployment/agent-deploy-controller-manager manager=<步骤1记录的旧tag>`；API 同理（`-n default ... api-server=<旧tag>`）。之后 rollout status + 日志确认。**不用裸 rollout undo**（见 7.0 第 2 条） |
| 步骤 10 后 | 关接管 | `kubectl -n agent-deploy-system set env deployment/agent-deploy-controller-manager EGRESS_ENABLED=false`，然后 `kubectl -n agent-deploy-system rollout status deployment/agent-deploy-controller-manager --timeout=180s`。它只是停止协调，不删除已存在对象——legacy 下本无注入，无残留影响。要连镜像一起回，接着做上一行 |

### 7.2 撤销代理：删除清单与前提

`egress-install.<集群名>.yaml` 共 **14 个资源**：10 个 RBAC（4 Role + 1 ClusterRole + 4 RoleBinding + 1 ClusterRoleBinding）＋ boundary ConfigMap ＋ 代理 ServiceAccount ＋ Deployment ＋ Service。`delete -f` 会**全部**删掉。

本次投产前提是这 14 个资源全部为新建（步骤 1 已验证无代理无配置），整包删除本应安全——但投产过程中间状态（比如只 apply 了一部分、或现场曾手工 apply 过测试 RBAC）可能让某些资源并非本次新建。**删除前先核对 AGE**：

```bash
# 两集群各查一次。下列资源的 AGE 都应是投产当天；出现"几天/几周前"的必须停下查明来源再决定
kubectl -n agent-deploy-system get role,rolebinding,serviceaccount,configmap,deployment,service | grep -E "api-server-egress|workspace-egress"
kubectl get clusterrole,clusterrolebinding | grep workspace-egress
```

确认全部是本次新建后，整包删除并验证：

```bash
kubectl delete -f egress-install.<集群名>.yaml
# 验证：两条 grep 均无输出 = 删干净
kubectl -n agent-deploy-system get deploy,svc,sa,cm | grep workspace-egress
kubectl get clusterrole,clusterrolebinding | grep workspace-egress
```

若核对发现**确有升级前已存在的同名资源**：不要整包删。改为逐个删除确认属于本次新建的资源（`kubectl -n agent-deploy-system delete role api-server-egress ...` 逐条），升级前已存在的资源保留并记录，找开发确认归属。

只想撤代理、保留配置的（比如排查代理自身问题）：只删 Deployment 和 Service，boundary/RBAC/配置都留着：

```bash
kubectl -n agent-deploy-system delete deployment/workspace-egress service/workspace-egress
```

### 7.3 将来启用 allowlist 后的回退（完整流程）

先分清两种诉求，路径完全不同：

**诉求 A：应急恢复网络（不换程序版本，最快）**

新版页面直接把模式切到 legacy 或 unrestricted，等 Pod 替换完成即恢复。此路径不动镜像、不动代理，是首选应急手段。

**诉求 B：整体回退到不含 mode 概念的旧版程序（如 11-13 版镜像）**

旧程序读不懂 policy.json 里的 `mode` 字段。完整步骤（顺序不能乱）：

1. **先切模式并等全部完成**（用新版页面）：
   - 回退后想保留白名单管控（仅当目标旧版本本身支持 egress 白名单时才有意义）→ 切 **allowlist**（与旧程序的白名单语义对齐）；
   - 回退后想完全不受出站管控 → 切 **legacy**。
   - 等页面待完成列表清空、旧模式 Pod 全部退出。**迁移未完成时严禁回退镜像。**
2. **备份配置**：

   ```bash
   kubectl -n agent-deploy-system get cm workspace-egress-config -o yaml > egress-config-rollback-backup.yaml
   ```

3. **移除 policy.json 的 mode 字段（保留 ips/domains/services 全部规则）**：

   ```bash
   kubectl -n agent-deploy-system edit cm workspace-egress-config
   # 手工删除 policy.json 中 "mode":"xxx", 一段，保存前确认仍是合法 JSON
   # 改坏了用第 2 步的备份恢复：kubectl apply -f egress-config-rollback-backup.yaml
   ```

   目标旧版本完全不含 egress 功能时此步也无害（它根本不读这个 ConfigMap）；目标旧版本"懂 egress 但不懂 mode"时此步是**必需的**（否则旧程序读配置直接报错）。
4. **回退镜像**（显式旧 tag，不用裸 rollout undo；若要连代理一起撤，先按 7.2 删代理再回退这两个）：

   ```bash
   kubectl -n agent-deploy-system set image deployment/agent-deploy-controller-manager manager=<记录的旧tag>
   kubectl -n agent-deploy-system rollout status deployment/agent-deploy-controller-manager --timeout=180s
   kubectl -n default set image deployment/api-server api-server=<记录的旧tag>
   kubectl -n default rollout status deployment/api-server --timeout=180s
   ```

5. **验证**：旧 Operator 日志无 egress 相关报错；Workspace 创建/唤醒/网络行为与预期一致；页面正常（旧版页面没有出站管理入口，属预期）。

**新版已无法工作（页面切不了模式）时**：不要强行走上面的流程。按现场变更窗口处理：恢复投产前备份的整套 Deployment YAML 和镜像（步骤 2 的 backup 目录），`kubectl apply` 恢复；不能承诺无中断，恢复后逐项验收。

> 本次投产（11-20）全程 legacy、无 Workspace 注入，只可能用到 7.1/7.2；7.3 是为将来启用 allowlist 后预写的。

## 8. 后续：启用白名单（另行变更窗口，不在 11-20 做）

### 8.0 切换前置条件（不满足不切）

**1. 两份 DNS 配置都要就位——它们是不同的东西，缺一不可**

| | ① 代理边界 DNS<br>（11-20 已配） | ② 白名单 DNS 放行规则<br>（切换前在页面配） |
| --- | --- | --- |
| 配在哪 | `workspace-egress-boundary` 的 `EGRESS_DNS_SERVERS` | `policy.json` 的**必要基础服务规则**（`services`）条目；仅 NodeLocal DNS 场景例外用 IP 规则，见第 3 点 |
| 管谁 | **代理自己**：Envoy 解析白名单域名用哪个 DNS；guard 放行 Envoy→该地址:53 | **Workspace Pod 自己**：Pod 发出的 DNS 查询本身是出站连接，allowlist 默认全拒，不放行则连代理的 `.svc` 域名都解析不出来 |
| 谁执行 | guard（iptables） | NetworkPolicy（Calico） |

②的硬性格式（代码 MigrationCheck 强制，`internal/egress/preflight.go:11-36`）：**同一 DNS 目标必须同时配 TCP 53 和 UDP 53 两条**，缺任一协议切 allowlist 时会被拒绝迁移。标准 CoreDNS **填在页面"必要基础服务规则"板块（按标签选 CoreDNS Pod），不要填成 IP 规则**：

| 名称 | 命名空间 | Pod 标签 | 协议 | 端口 |
| --- | --- | --- | --- | --- |
| dns-tcp | kube-system | `k8s-app=kube-dns` | TCP | 53 |
| dns-udp | kube-system | `k8s-app=kube-dns` | UDP | 53 |

对应 `policy.json`：

```json
"services": [
  {"name": "dns-tcp", "namespace": "kube-system", "podSelector": {"k8s-app": "kube-dns"}, "protocol": "TCP", "port": 53},
  {"name": "dns-udp", "namespace": "kube-system", "podSelector": {"k8s-app": "kube-dns"}, "protocol": "UDP", "port": 53}
]
```

> ⚠️ **不要把 DNS 配成 IP 规则 `10.243.0.10/32`**，两道坎都过不去：① 该地址落在保护网段 `10.243.0.0/16` 内，Operator 生成策略时直接报 `direct rule 10.243.0.10/32 targets protected addresses`，所有 Workspace 迁移卡在 pending、切不过去；② 页面保存只做语法校验，不拦这种冲突，要等切模式才暴露，页面也只显示 pending 不显示原因。另外 Calico 对 Service ClusterIP 的策略匹配发生在 DNAT 之后（看的是 CoreDNS Pod IP，不是 10.243.0.10），按标签选 Pod 才放得通。**也不要为了绕开它把 Service 网段从保护清单里拿掉**——那会让 Workspace 能直连集群内任意 Service。

**2. 先配好业务规则再切，不能拿空白名单切**

切 allowlist 时白名单若是空的（只有 DNS）= 除 DNS 外全部业务断网。切换前在页面配齐：业务域名（模型 API 等）＋ IP/CIDR 直连目标 ＋ 基础服务规则，并逐条核对（页面保存时 API 做格式校验；MigrationCheck 只拦 DNS 缺失，不保证业务清单完整——**漏配业务目标 = 切过去该业务就断**，完整性靠人工核对）。

**3. 确认 Pod 实际使用的 DNS 地址（NodeLocal DNS 场景）**

```bash
# 体检脚本会显示；或单独查：
kubectl -n kube-system get daemonset node-local-dns --ignore-not-found
```

- 无 NodeLocal（NotFound）→ DNS 就是 kube-dns ClusterIP。① 用这个地址（11-20 已填，核对一致即可）；② 按第 1 点填"必要基础服务规则"（标签选 CoreDNS Pod，**不是**填 ClusterIP 的 IP 规则）。切换前核对标签和端口与所填一致：`kubectl -n kube-system get pods -l k8s-app=kube-dns` 能列出 CoreDNS Pod；`kubectl -n kube-system get deploy coredns -o jsonpath='{.spec.template.spec.containers[0].ports}'` 端口含 53。若端口不是 53（如 5353），**先找开发确认**——MigrationCheck 写死校验 53。
- **有 NodeLocal** → Pod 的 resolv.conf 实际指向节点本地 link-local 地址（常见 `169.254.20.10`），不是 kube-dns ClusterIP。这种场景 ② 才用 **IP 规则**放行 Pod 实际使用的地址（按 Pod 内 `cat /etc/resolv.conf` 核实，TCP+UDP 各一条；该地址不在保护网段内，不会被拒）；①建议同址。⚠️ link-local 地址与保护 CIDR/iptables 内置段的交互需先与开发确认再切，不要自行其是。

**4. 代理全部副本就绪且已加载当前版本**（MigrationCheck 一并强制；切换前页面确认无 pending）。

**5. 选维护窗口**：切换会**重建所有 Workspace Pod、连接中断**，且覆盖历史 disabled 的 Workspace。

### 8.1 切换操作与验收

操作：管理页面把全局模式切到 allowlist（页面会提示重建影响，需确认，`confirmModeChange=true`）。切换后按页面待完成列表等所有 Workspace 完成，再验收：

- 授权 IP 直连成功（`curl --noproxy '*' ...`）；授权域名经代理成功（`curl --noproxy '' --proxy http://workspace-egress.agent-deploy-system.svc:3128 ...`，在 Workspace 容器内执行）。
- 未授权 IP/域名**新连接**失败；DNS 正常（`nslookup` 任一域名不超时）；真实模型 POST/SSE/取消。
- 热更新：增删规则后 Pod UID 不变、新连接按新规则生效。
- 目标业务返回 403/404 ≠ 网络阻断（网络通但业务拒）；Envoy 的 403（响应头 server: envoy）才是代理拒绝。
- 六方向切换（legacy→allowlist→unrestricted→legacy→unrestricted→allowlist→legacy）每步等旧 Pod 消失、目标 Pod Ready、页面待完成清空。

**切完发现某业务断了**：第一时间在该业务目标补进白名单（热更新，秒级生效，不用回切模式）；判断不了就应急切回 legacy 恢复网络再排查（见 7.3 诉求 A）。

### 8.2 保护清单维护（节点扩缩容 / IP 变更后做）

**哪些成分天然免疫变化、哪些要维护**：

| 清单成分 | 会变吗 | 说明 |
| --- | --- | --- |
| Pod 网段 / Service 网段 | 集群级，基本不变 | 清单配的是**整段地址池**（ippools 全集 / service-cluster-ip-range）。单个 Pod、Service 的 IP 天天换（重建就重新领），换多少次都还在池内——**无需维护** |
| kube-dns ClusterIP | 几乎不变 | Service 对象不删就固定，只有集群级重建才变 |
| 节点 IP（/32 逐台） | **扩缩容必变** | 新增节点的 IP 不在清单里——本清单唯一现实的维护触发点 |
| 管理网段 | 极少 | 管理员调整时同步 |

**过期不断网，但护不住**：保护区是**禁达区**——guard 在 iptables 层直接 REJECT（`internal/egress/guard.go:43`），白名单直连规则配了保护区目标也会被拒收（`internal/egress/policy.go:55`）。清单缺了新节点 IP：legacy 模式无影响；allowlist 模式下 Pod 能直连该节点（本该禁达的内网没禁）。**不产生任何告警，是静默的保护缺口**——只能靠流程兜底：扩缩容或网络调整当天更新本清单。

**更新步骤（v1.0.46 起：只有一个来源 `workspace-egress-boundary`，改一处、重启两边）**：

> v1.0.46 起 Operator 的 `EGRESS_PROTECTED_CIDRS` 改为 `valueFrom` 读同一 ConfigMap（见 [egress-env-into-installer.md](egress-env-into-installer.md) 文首更新），**不再用 `kubectl set env`**——那样会被下一次 `kubectl apply -f install.yaml` 冲掉，且与 ConfigMap 脱节。v1.0.45 及更早的线上仍需按文末"旧版"两处同步改。

```bash
NEW_CIDRS='<新完整串：Pod网段,Service网段,节点IP/32…,管理网段>'
# 1) 改 ConfigMap（Operator 与 guard 的唯一来源）
kubectl -n agent-deploy-system patch cm workspace-egress-boundary --type merge -p "{\"data\":{\"EGRESS_PROTECTED_CIDRS\":\"$NEW_CIDRS\"}}"
kubectl -n agent-deploy-system get cm workspace-egress-boundary -o jsonpath='{.data.EGRESS_PROTECTED_CIDRS}'; echo   # 核对
# 2) guard 侧（envFrom 在 Pod 启动时读 → 重启生效）
kubectl -n agent-deploy-system rollout restart deployment/workspace-egress
kubectl -n agent-deploy-system rollout status deployment/workspace-egress --timeout=180s
# 3) Operator 侧（valueFrom 同样只在 Pod 启动时读 → 重启生效）
kubectl -n agent-deploy-system rollout restart deployment/agent-deploy-controller-manager
kubectl -n agent-deploy-system rollout status deployment/agent-deploy-controller-manager --timeout=300s
# 4) 验证：guard init 容器无 fail（exit 0），代理 Pod 全部 Ready；Operator 日志无 invalid protected network
kubectl -n agent-deploy-system get pods -o wide
kubectl -n agent-deploy-system logs -l control-plane=controller-manager -c manager --since=5m | grep -ciE 'invalid protected network|protected network inventory'   # 期望 0
```

同步两件小事：发布目录里的 `egress-install.<集群>.yaml` 源文件也改一份（留档一致）；若 4.3 的参数表（附录 A）还在用，同步更新节点清单行。

<details><summary>旧版（v1.0.45 及更早的线上 Operator，env 还是字面量）</summary>

```bash
kubectl -n agent-deploy-system set env deployment/agent-deploy-controller-manager EGRESS_PROTECTED_CIDRS="$NEW_CIDRS"
kubectl -n agent-deploy-system rollout status deployment/agent-deploy-controller-manager --timeout=180s
kubectl -n agent-deploy-system edit cm workspace-egress-boundary   # 改成与上面完全一致的串
kubectl -n agent-deploy-system rollout restart deployment/workspace-egress
kubectl -n agent-deploy-system rollout status deployment/workspace-egress --timeout=180s
```

</details>

## 附录 A：双集群参数表（投产当天填/核）

### 旧集群

| 项 | 值 |
| --- | --- |
| kubeconfig context | |
| master 节点名（IP 已确认在节点清单内，2026-11-17） | wdceuvd11 |
| Operator Deployment（ns/name/容器名） | |
| Operator 当前镜像 tag（回退基线）+ revision | |
| API Deployment（ns/name/容器名/副本数） | |
| API 当前镜像 tag（回退基线）+ revision | |
| Workspace 命名空间（默认 bocomwork） | |
| kube-dns ClusterIP → `EGRESS_DNS_SERVERS` | **10.243.0.10**（勘察 2026-11-17） |
| Pod 网段（ippools 全集） | **10.244.0.0/16** |
| Service 网段 | **10.243.0.0/16** |
| 节点 IP 清单（/32 逐个） | 182.232.103.17/30/32/36/38/40 + 182.251.239.233（共 7 台） |
| 管理/VIP/其他保护网段（管理员确认） | **管理员确认无独立管理网（2026-11-17）** |
| → 合成 `EGRESS_PROTECTED_CIDRS` | **已定稿**（egress-install.old.yaml：9 条 = 2 网段 + 7 节点） |
| 代理调度 | **无 nodeSelector（B 方案）**：调度器自由分散双副本，全部节点须导镜像 |
| 目标节点镜像导入完成（4 镜像 × 节点数） | ☐ |
| 发布目录路径 / 备份目录名 | |

### 新集群

| 项 | 值 |
| --- | --- |
| kubeconfig context | |
| master 节点名（IP 已确认在节点清单内，2026-11-17） | tjyqcellm05 |
| Operator Deployment（ns/name/容器名） | |
| Operator 当前镜像 tag（回退基线）+ revision | |
| API Deployment（ns/name/容器名/副本数） | |
| API 当前镜像 tag（回退基线）+ revision | |
| Workspace 命名空间（默认 bocomwork） | |
| kube-dns ClusterIP → `EGRESS_DNS_SERVERS` | **10.243.0.10**（勘察 2026-11-17） |
| Pod 网段（ippools 全集） | **10.244.0.0/16** |
| Service 网段 | **10.243.0.0/16** |
| 节点 IP 清单（/32 逐个） | 182.232.101.15/27/31/35/43/51 + 182.232.100.231/241（共 8 台，跨 101.x 与 100.x 两段） |
| 管理/VIP/其他保护网段（管理员确认） | **管理员确认无独立管理网（2026-11-17）** |
| → 合成 `EGRESS_PROTECTED_CIDRS` | **已定稿**（egress-install.new.yaml：10 条 = 2 网段 + 8 节点） |
| 代理调度 | **无 nodeSelector（B 方案）**：调度器自由分散双副本，全部节点须导镜像 |
| 目标节点镜像导入完成（4 镜像 × 节点数） | ☐ |
| 发布目录路径 / 备份目录名 | |

> 两集群 DNS/Pod/Service 网段完全一致（同一部署模板，勘察已证实），但**节点清单绝不相同**——上表逐台核对，仍不得互相复制。

## 附录 B：只读命令速查（排障用，都不改集群）

```bash
kubectl -n agent-deploy-system get pods -o wide
kubectl -n agent-deploy-system describe pod <pod名>
kubectl -n agent-deploy-system logs <pod名> -c envoy --tail=50
kubectl -n agent-deploy-system logs <pod名> -c sync --tail=50
kubectl -n agent-deploy-system logs <pod名> -c egress-guard          # init 容器日志
kubectl -n agent-deploy-system logs deployment/agent-deploy-controller-manager -c manager --since=10m --tail=150
kubectl -n agent-deploy-system get cm workspace-egress-config workspace-egress-history workspace-egress-boundary
kubectl -n bocomwork get deployment,pods -o wide
kubectl -n bocomwork get pods --show-labels
kubectl -n bocomwork get networkpolicy
kubectl -n bocomwork get events --sort-by=.metadata.creationTimestamp
kubectl get nodes -o wide
kubectl -n kube-system get svc kube-dns -o wide
```
