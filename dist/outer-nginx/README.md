# 方案 B 零中断切换手册：`ingress-nginx` 改 NodePort (:32080) + 外层 Nginx 优化

> 目标：将老集群、新集群的 `ingress-nginx` 统一从 `hostNetwork: true (:80)` 切换为 **Pod 网络 + 固定 `NodePort (:32080 / :32443)`**，同步上线两台外层 Nginx 的高并发配置。
>
> **核心原则**：按 **“① 先开 NodePort `:32080` → ② 切外层 Nginx 到 `:32080` → ③ 再去掉 `hostNetwork: true`”** 的顺序执行，整个切换过程 **`:80` 与 `:32080` 双活并行，实现零中断**。

---

## 目录清单

- `nginx.conf`：替换两台外层 Nginx 部署目录下的 `./config/nginx.conf`（挂载到容器 `/etc/nginx/nginx.conf`）
- `bocomwork.conf`：替换两台外层 Nginx 部署目录下的 `./config/conf.d/bocomwork.conf`（挂载到容器 `/etc/nginx/conf.d/bocomwork.conf`）
- `docker-compose.yml`：外层 Nginx 容器编排（新增 `ulimits.nofile=131072` 与 `/var/cache/nginx` 4G `tmpfs`）
- 集群清单（仓库内已同步修改）：`../../deploy/ingress-deploy.yaml`

---

## 步骤 0：前置检查（两套 K8s 集群 + 安全组）

```bash
# 1. 确认两套集群里 32080 和 32443 均未被占用（输出应为空）
kubectl get svc -A -o jsonpath='{range .items[*]}{range .spec.ports[*]}{.nodePort}{"\n"}{end}{end}' | grep -E '^(32080|32443)$'

# 2. 备份现网 ingress-nginx Service / Deployment / ConfigMap
kubectl -n ingress-nginx get svc,deploy,cm ingress-nginx-controller -o yaml > ingress-nginx-backup-$(date +%Y%m%d).yaml
```

- **安全组/防火墙前置确认**：确认两台外层 Nginx 节点到老集群（6 台 `182.232.103.*`）和新集群（8 台 `182.232.101.*` / `100.*`）的 **TCP `32080`** 全部放行（同现有 `:30000` 放行范围一致）。

---

## 步骤 1：先固定 Service NodePort 为 `:32080`（此时保留 `hostNetwork: true`，双活零中断）

在**老集群**和**新集群**分别执行：

```bash
# 将 ingress-nginx-controller Service 设为 NodePort 并固定 32080 / 32443
kubectl -n ingress-nginx patch svc ingress-nginx-controller --type='merge' -p '{
  "spec": {
    "type": "NodePort",
    "ports": [
      {"name": "http",  "appProtocol": "http",  "port": 80,  "protocol": "TCP", "targetPort": "http",  "nodePort": 32080},
      {"name": "https", "appProtocol": "https", "port": 443, "protocol": "TCP", "targetPort": "https", "nodePort": 32443}
    ]
  }
}'

# 确认 NodePort 已生效
kubectl -n ingress-nginx get svc ingress-nginx-controller
```

**逐台节点验证 `:32080` 连通性（在两台外层 Nginx 上执行）**：

```bash
# 老集群 6 台节点
for ip in 182.232.103.17 182.232.103.30 182.232.103.32 182.232.103.36 182.232.103.38 182.232.103.40; do
  printf "%-16s -> HTTP %s\n" "$ip" "$(curl -s -o /dev/null -w '%{http_code}' --connect-timeout 2 http://${ip}:32080/)"
done

# 新集群 8 台节点
for ip in 182.232.101.15 182.232.101.27 182.232.101.31 182.232.101.35 182.232.101.43 182.232.101.51 182.232.100.231 182.232.100.241; do
  printf "%-16s -> HTTP %s\n" "$ip" "$(curl -s -o /dev/null -w '%{http_code}' --connect-timeout 2 http://${ip}:32080/)"
done
```

> **期望**：每一台节点都立刻返回 `404`（ingress-nginx 默认后端响应），**绝不能出现 `000`（超时/被拒）**。若有节点返回 `000`，先放行防火墙/安全组 TCP `32080` 再继续。

---

## 步骤 2：更新两台外层 Nginx 配置并重载（逐台切流）

**先切第 1 台外层 Nginx，验证正常后再切第 2 台**（以下命令在各自外层 Nginx 的 Compose 部署目录执行）：

```bash
# 1. 备份当前线上配置与编排文件
TS=$(date +%Y%m%d%H%M)
cp ./config/nginx.conf ./config/nginx.conf.bak.$TS
cp ./config/conf.d/bocomwork.conf ./config/conf.d/bocomwork.conf.bak.$TS
cp ./docker-compose.yml ./docker-compose.yml.bak.$TS

# 2. 覆写为本目录下的新配置
# ⚠️ 注意：docker-compose.yml 将 ./config/nginx.conf 作为单文件 bind mount 进容器，
# 必须用 cp / cat > 原地覆写（切勿 mv 替换，否则 inode 变化导致容器内看不到新配置）。
cp /path/to/dist/outer-nginx/nginx.conf ./config/nginx.conf
cp /path/to/dist/outer-nginx/bocomwork.conf ./config/conf.d/bocomwork.conf
cp /path/to/dist/outer-nginx/docker-compose.yml ./docker-compose.yml

# 3a. 若仅改了 nginx.conf / bocomwork.conf：确认容器内已生效后平滑重载（不断现有长连接）
docker exec bocomwork-nginx head -n 15 /etc/nginx/nginx.conf
docker exec bocomwork-nginx nginx -t && docker exec bocomwork-nginx nginx -s reload

# 3b. 若同步更新了 docker-compose.yml（ulimits + /var/cache/nginx tmpfs）：
# 需逐台重建容器一次（先在容器内校验语法，再重建，避免配置有误导致容器启动失败）
docker exec bocomwork-nginx nginx -t
docker compose up -d   # 若宿主机为旧版 Compose v1 则执行：docker-compose up -d

# 4. 确认新 worker 已加载且错误日志无 Connection refused / timeout
tail -n 50 ./logs/bocomwork-80-error.log
```

- 在浏览器验证老集群与新集群（带 `X-Canary`）的页面加载、WebSocket Terminal、SSE 流式输出及 `/bocomwork/workspace-api/` 控制面接口全部正常后，对第 2 台外层 Nginx 重复上述操作。

---

## 步骤 2.5：16C/32G + MinIO 混部宿主机基线与部署后验收

> 容器使用 `network_mode: host`，且与 MinIO 共用宿主机磁盘、网卡与内核连接表；两台外层 Nginx 均需核对以下基线。

### 1. 宿主机内核参数（`/etc/sysctl.d/99-outer-nginx.conf`）

```ini
net.core.somaxconn = 65535
net.ipv4.tcp_max_syn_backlog = 65535
net.ipv4.ip_local_port_range = 10240 65535
net.netfilter.nf_conntrack_max = 524288
net.ipv4.tcp_tw_reuse = 1
net.ipv4.tcp_fin_timeout = 15
fs.file-max = 1048576
fs.nr_open = 1048576
```

执行 `sysctl --system` 生效（若节点未加载 `nf_conntrack` 模块导致 `nf_conntrack_max` 不存在，可忽略该行；若开启了 `firewalld`/iptables，则必须保证 ≥ `524288`）。

### 2. 访问日志轮转（`/etc/logrotate.d/bocomwork-nginx`）

`docker-compose.yml` 的 `logging.options.max-size` 只约束 Docker stdout，不约束挂载到 `./logs` 的文件。若 `./logs` 与 MinIO 同盘，必须配置轮转防止撑满磁盘（请将 `/path/to/outer-nginx/logs` 替换为实际绝对路径）：

```conf
/path/to/outer-nginx/logs/*.log {
    daily
    maxsize 500M
    rotate 10
    missingok
    notifempty
    compress
    delaycompress
    dateext
    sharedscripts
    postrotate
        docker exec bocomwork-nginx nginx -s reopen >/dev/null 2>&1 || true
    endscript
}
```

### 3. 部署后容器内验收命令

```bash
# 1. 确认 worker 数量固定为 8 个（加上 1 个 master 共 9 个进程）
docker exec bocomwork-nginx ps -ef | grep nginx

# 2. 确认容器内 Max open files 已生效为 131072
docker exec bocomwork-nginx sh -c 'cat /proc/$(pgrep -f "nginx: master" | head -n1)/limits | grep "Max open files"'

# 3. 确认 /var/cache/nginx 已挂载为 4G tmpfs（不与 MinIO 争抢宿主机磁盘 I/O）
docker exec bocomwork-nginx df -h /var/cache/nginx
```

---

## 步骤 3：去掉 `ingress-nginx` 的 `hostNetwork: true` 并扩容至 2 副本

确认两台外层 Nginx 已全部切到 `:32080` 后，在**老集群**和**新集群**分别执行：

```bash
# 1. 固定 worker-processes=4 + worker-shutdown-timeout=120s（避免大核宿主机内存膨胀）
kubectl -n ingress-nginx patch cm ingress-nginx-controller --type merge -p '{
  "data": {
    "worker-processes": "4",
    "worker-shutdown-timeout": "120s",
    "worker-connections": "65536"
  }
}'

# 2. 关闭 hostNetwork，恢复 ClusterFirst DNS，并确保 2 副本跨节点
kubectl -n ingress-nginx patch deploy ingress-nginx-controller --type='merge' -p '{
  "spec": {
    "replicas": 2,
    "template": {
      "spec": {
        "hostNetwork": false,
        "dnsPolicy": "ClusterFirst"
      }
    }
  }
}'

# 3. 观察滚动更新完成（滚动期间新旧 Pod 共挂在 :32080 Service Endpoints 下，零中断）
kubectl -n ingress-nginx rollout status deploy/ingress-nginx-controller --timeout=300s
kubectl -n ingress-nginx get pods,ep -o wide
```

> **验收期望**：
> - 2 个 `ingress-nginx-controller` Pod 均为 `Running` 且分布在不同节点，`IP` 为 Pod 网段 IP（不再是宿主机 IP）；
> - `ingress-nginx-controller-admission` Endpoints 指向 2 个 Pod IP `:8443`；
> - 两台外层 Nginx 错误日志零 `Connection refused`，业务读写、WebSocket、SSE 全部正常。

---

## 快速回滚

- **步骤 2 后回滚**：还原 `.bak` 配置文件并 `nginx -t && nginx -s reload`（若步骤 3 尚未执行，`:80` 仍在运行，秒级回切）。
- **步骤 3 后回滚**：先 `kubectl -n ingress-nginx patch deploy ingress-nginx-controller --type='merge' -p '{"spec":{"template":{"spec":{"hostNetwork":true,"dnsPolicy":"ClusterFirstWithHostNet"}}}}'` 等 Ready，再还原外层 Nginx 配置并 `nginx -s reload`。
