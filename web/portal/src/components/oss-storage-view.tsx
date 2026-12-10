import { useCallback, useEffect, useState } from 'react';
import {
  Activity,
  CheckCircle2,
  CircleAlert,
  FileSearch,
  HardDrive,
  Loader2,
  Play,
  RefreshCw,
  ShieldAlert,
  Trash2,
} from 'lucide-react';
import { api } from '@/lib/api';
import { useApp } from '@/store';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';
import { Input } from '@/components/ui/input';
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table';
import { cn } from '@/lib/utils';
import type { OssStatusResponse, OssWorkspaceDiagnosis } from '@/types';

function formatTime(iso?: string): string {
  if (!iso) return '—';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString('zh-CN', { hour12: false });
}

function formatDurationSec(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds < 0) return '0s';
  if (seconds < 60) return `${Math.round(seconds)}s`;
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m${Math.round(seconds % 60)}s`;
  return `${Math.floor(seconds / 3600)}h${Math.floor((seconds % 3600) / 60)}m`;
}

function componentBadgeVariant(status: string): 'success' | 'warning' | 'destructive' {
  if (status === 'healthy') return 'success';
  if (status === 'degraded') return 'warning';
  return 'destructive';
}

export function OssStorageView() {
  const pushToast = useApp((s) => s.pushToast);
  const askConfirm = useApp((s) => s.askConfirm);

  const [status, setStatus] = useState<OssStatusResponse | null>(null);
  const [loading, setLoading] = useState(false);
  const [loadError, setLoadError] = useState('');
  const [probing, setProbing] = useState(false);

  const [selectedOrphans, setSelectedOrphans] = useState<string[]>([]);
  const [cleaning, setCleaning] = useState(false);

  const [diagName, setDiagName] = useState('');
  const [diagNamespace, setDiagNamespace] = useState('bocomwork');
  const [diagnosing, setDiagnosing] = useState(false);
  const [diagnosis, setDiagnosis] = useState<OssWorkspaceDiagnosis | null>(null);
  const [showRawLogs, setShowRawLogs] = useState(false);

  const fetchStatus = useCallback(async (refresh = false) => {
    setLoading(true);
    setLoadError('');
    try {
      const data = await api.ossStatus(refresh);
      setStatus(data);
      const cleanableSet = new Set(
        data.orphans.filter((o) => o.cleanable).map((o) => o.podName),
      );
      setSelectedOrphans((prev) => prev.filter((name) => cleanableSet.has(name)));
    } catch (err) {
      setLoadError(err instanceof Error ? err.message : '读取 OSS 存储状态失败');
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void fetchStatus(false);
  }, [fetchStatus]);

  const handleProbe = async () => {
    setProbing(true);
    try {
      const res = await api.ossProbe();
      pushToast(
        res.success ? 'success' : 'error',
        res.success ? 'OSS 同步探测通过' : 'OSS 同步探测失败',
        res.success
          ? `完成 4KB + 4MiB 双文件写入、OSS 校验与自动清理（耗时 ${res.totalDurationMs}ms）`
          : res.error || '请检查步骤详情',
      );
      await fetchStatus(false);
    } catch (err) {
      pushToast('error', '主动探测执行失败', err instanceof Error ? err.message : String(err));
    } finally {
      setProbing(false);
    }
  };

  const handleDiagnose = async (e: React.FormEvent) => {
    e.preventDefault();
    const ws = diagName.trim();
    if (!ws) {
      pushToast('info', '请输入 Workspace 名称');
      return;
    }
    setDiagnosing(true);
    try {
      const data = await api.ossDiagnose(ws, diagNamespace.trim() || 'bocomwork');
      setDiagnosis(data);
      setShowRawLogs(false);
    } catch (err) {
      setDiagnosis(null);
      pushToast('error', 'Workspace 诊断失败', err instanceof Error ? err.message : String(err));
    } finally {
      setDiagnosing(false);
    }
  };

  const toggleOrphan = (podName: string) => {
    setSelectedOrphans((prev) =>
      prev.includes(podName) ? prev.filter((n) => n !== podName) : [...prev, podName],
    );
  };

  const handleCleanupSelected = () => {
    if (selectedOrphans.length === 0) return;
    askConfirm({
      title: `确认清理 ${selectedOrphans.length} 个孤儿 FUSE Pod？`,
      description:
        '仅清理 ack-csi-fuse 命名空间中已确认无 VolumeAttachment、无活跃 Workspace Pod 且近 2 分钟网络流量为 0 的孤儿 FUSE Pod；不会操作任何 Workspace 业务 Pod 或 OSS Bucket 数据。',
      confirmLabel: '确认安全清理',
      tone: 'destructive',
      onConfirm: async () => {
        setCleaning(true);
        try {
          const resp = await api.ossCleanupOrphans(selectedOrphans);
          const deletedCount = resp.results.filter((r) => r.deleted).length;
          const rejectedCount = resp.results.length - deletedCount;
          pushToast(
            deletedCount > 0 ? 'success' : 'info',
            `孤儿 FUSE Pod 清理完成：成功 ${deletedCount}，拒绝 ${rejectedCount}`,
            resp.results
              .filter((r) => !r.deleted)
              .map((r) => `${r.podName}: ${r.reason}`)
              .join('；') || undefined,
          );
          setSelectedOrphans([]);
          await fetchStatus(true);
        } catch (err) {
          pushToast('error', '孤儿 FUSE Pod 清理失败', err instanceof Error ? err.message : String(err));
        } finally {
          setCleaning(false);
        }
      },
    });
  };

  const canary = status?.latestCanary;

  return (
    <div className="h-full overflow-y-auto px-6 py-6">
      <div className="mx-auto flex max-w-7xl flex-col gap-5">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div>
            <h1 className="flex items-center gap-2 text-lg font-semibold text-foreground">
              <HardDrive className="size-5 text-info" />
              OSS 存储四组件观测与同步验证
            </h1>
            <p className="mt-1 text-xs text-muted-foreground">
              覆盖 csi-controller-oss、csi-plugin-oss、ack-csi-fuse FUSE Pod 与 Workspace 挂载链；页面仅提供只读观测、主动同步探测及门禁受控的孤儿 FUSE 清理。
            </p>
          </div>
          <div className="flex items-center gap-2">
            <Button
              variant="outline"
              size="sm"
              onClick={() => void fetchStatus(true)}
              disabled={loading}
            >
              {loading ? <Loader2 className="mr-1.5 size-3.5 animate-spin" /> : <RefreshCw className="mr-1.5 size-3.5" />}
              刷新对账
            </Button>
            <Button
              size="sm"
              onClick={() => void handleProbe()}
              disabled={probing || (status !== null && !status.canaryConfigured)}
            >
              {probing ? <Loader2 className="mr-1.5 size-3.5 animate-spin" /> : <Play className="mr-1.5 size-3.5" />}
              立即执行同步测试
            </Button>
          </div>
        </div>

        {loadError && (
          <Card className="border-destructive/40 bg-destructive/5">
            <CardContent className="flex items-center gap-2 py-3 text-sm text-destructive">
              <CircleAlert className="size-4 shrink-0" />
              <span>{loadError}（请确认已部署 oss-watchdog 且 api-server 配置了 OSS_WATCHDOG_URL）</span>
            </CardContent>
          </Card>
        )}

        {status && (
          <>
            {/* Top summary & 4-component overview */}
            <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-6">
              {status.components.map((comp) => (
                <Card key={comp.name}>
                  <CardContent className="pt-4">
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-xs font-medium text-muted-foreground">{comp.name}</span>
                      <Badge variant={componentBadgeVariant(comp.status)}>{comp.status}</Badge>
                    </div>
                    <div className="mt-2 text-xl font-semibold tabular-nums">
                      {comp.ready} / {comp.desired}
                    </div>
                    <div className="mt-1 text-[11px] text-muted-foreground">
                      ns: {comp.namespace}
                    </div>
                  </CardContent>
                </Card>
              ))}

              <Card>
                <CardContent className="pt-4">
                  <div className="text-xs font-medium text-muted-foreground">活跃 FUSE Pod</div>
                  <div className="mt-2 text-xl font-semibold tabular-nums">
                    {status.summary.fusePodsReady} / {status.summary.fusePodsTotal}
                  </div>
                  <div className="mt-1 text-[11px] text-muted-foreground">
                    异常 {status.summary.fusePodsUnhealthy} · OOM {status.summary.fusePodsOOM}
                  </div>
                </CardContent>
              </Card>

              <Card className={cn(status.summary.fakeRunningCount > 0 && 'border-destructive/50 bg-destructive/5')}>
                <CardContent className="pt-4">
                  <div className="text-xs font-medium text-muted-foreground">假 Running Workspace</div>
                  <div className={cn('mt-2 text-xl font-semibold tabular-nums', status.summary.fakeRunningCount > 0 ? 'text-destructive' : 'text-foreground')}>
                    {status.summary.fakeRunningCount}
                  </div>
                  <div className="mt-1 text-[11px] text-muted-foreground">
                    总 Running: {status.summary.runningWorkspaces}
                  </div>
                </CardContent>
              </Card>

              <Card className={cn(status.summary.orphanFuseCount > 0 && 'border-warning/50 bg-warning/5')}>
                <CardContent className="pt-4">
                  <div className="text-xs font-medium text-muted-foreground">孤儿 FUSE Pod</div>
                  <div className="mt-2 text-xl font-semibold tabular-nums">
                    {status.summary.orphanFuseCount}
                  </div>
                  <div className="mt-1 text-[11px] text-muted-foreground">
                    可安全清理: {status.summary.cleanableOrphanCount}
                  </div>
                </CardContent>
              </Card>

              <Card>
                <CardContent className="pt-4">
                  <div className="text-xs font-medium text-muted-foreground">滞留 VolumeAttachment</div>
                  <div className="mt-2 text-xl font-semibold tabular-nums">
                    {status.summary.stuckAttachCount + status.summary.stuckDetachCount}
                  </div>
                  <div className="mt-1 text-[11px] text-muted-foreground">
                    Attach {status.summary.stuckAttachCount} · Detach {status.summary.stuckDetachCount}
                  </div>
                </CardContent>
              </Card>
            </div>

            {/* Active Sync Canary */}
            <Card>
              <CardHeader className="pb-3">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div>
                    <CardTitle className="flex items-center gap-2 text-base">
                      <Activity className="size-4 text-info" />
                      端到端同步金丝雀探针（FUSE 写入 → OSS 直连校验 → 自动清理）
                    </CardTitle>
                    <CardDescription>
                      测试文件隔离存放在独立前缀 /.oss-canary/ 下，每次测试完成后立即双保险删除；不接触 /workspaces/ 用户目录。
                    </CardDescription>
                  </div>
                  {canary ? (
                    <Badge variant={canary.success ? 'success' : 'destructive'}>
                      {canary.success ? '最新同步正常' : '同步异常'} · {canary.trigger === 'manual' ? '主动测试' : '定时巡检'}
                    </Badge>
                  ) : (
                    <Badge variant="warning">
                      {status.canaryConfigured ? '等待首次巡检' : '未配置测试卷'}
                    </Badge>
                  )}
                </div>
              </CardHeader>
              <CardContent>
                {canary ? (
                  <div className="space-y-3">
                    <div className="flex flex-wrap gap-4 text-xs text-muted-foreground">
                      <span>RunID: <code className="text-foreground">{canary.runId}</code></span>
                      <span>完成时间: {formatTime(canary.finishedAt)}</span>
                      <span>总耗时: {canary.totalDurationMs} ms</span>
                      {canary.error && <span className="text-destructive">错误: {canary.error}</span>}
                    </div>
                    <Table>
                      <TableHeader>
                        <TableRow>
                          <TableHead>测试项</TableHead>
                          <TableHead>对象路径</TableHead>
                          <TableHead>写入耗时</TableHead>
                          <TableHead>OSS 校验耗时</TableHead>
                          <TableHead>清理耗时</TableHead>
                          <TableHead>SHA-256 校验</TableHead>
                          <TableHead>自动清理</TableHead>
                        </TableRow>
                      </TableHeader>
                      <TableBody>
                        {canary.steps.map((step) => (
                          <TableRow key={step.name}>
                            <TableCell className="font-medium">
                              {step.name === 'small_file' ? '小文件直传 (4KB)' : '分片上传 (4MiB)'}
                            </TableCell>
                            <TableCell className="font-mono text-xs">{step.objectKey}</TableCell>
                            <TableCell className="tabular-nums">{step.writeDurationMs} ms</TableCell>
                            <TableCell className="tabular-nums">{step.verifyDurationMs} ms</TableCell>
                            <TableCell className="tabular-nums">{step.cleanupDurationMs} ms</TableCell>
                            <TableCell>
                              <Badge variant={step.verified ? 'success' : 'destructive'}>
                                {step.verified ? '一致' : '失败'}
                              </Badge>
                            </TableCell>
                            <TableCell>
                              <Badge variant={step.cleanedUp ? 'success' : 'warning'}>
                                {step.cleanedUp ? '已清理' : '待兜底'}
                              </Badge>
                            </TableCell>
                          </TableRow>
                        ))}
                      </TableBody>
                    </Table>
                  </div>
                ) : (
                  <p className="text-xs text-muted-foreground">
                    {status.canaryConfigured
                      ? '探针正在初始化，可点击右上角“立即执行同步测试”触发一次端到端测试。'
                      : '当前 oss-watchdog 未挂载 Canary OSS 卷或未配置 OSS 访问凭证，请先应用 deploy/oss/oss-watchdog-deploy.yaml。'}
                  </p>
                )}
              </CardContent>
            </Card>

            {/* Anomalies & Root Cause */}
            <Card>
              <CardHeader className="pb-3">
                <CardTitle className="flex items-center gap-2 text-base">
                  <ShieldAlert className="size-4 text-warning" />
                  异常发现、根因归因与排查建议（{status.anomalies.length}）
                </CardTitle>
                <CardDescription>
                  自动汇总四组件异常、假 Running、OOMKilled、VolumeAttachment 滞留与异常 FUSE 日志特征；页面不直接操作业务 Workspace Pod。
                </CardDescription>
              </CardHeader>
              <CardContent>
                {status.anomalies.length === 0 ? (
                  <div className="flex items-center gap-2 py-4 text-sm text-success">
                    <CheckCircle2 className="size-4" />
                    当前四组件对账未发现异常。
                  </div>
                ) : (
                  <Table>
                    <TableHeader>
                      <TableRow>
                        <TableHead>级别</TableHead>
                        <TableHead>异常现象</TableHead>
                        <TableHead>关联对象</TableHead>
                        <TableHead>根因归因</TableHead>
                        <TableHead>排查建议</TableHead>
                      </TableRow>
                    </TableHeader>
                    <TableBody>
                      {status.anomalies.map((item) => (
                        <TableRow key={item.id}>
                          <TableCell>
                            <Badge variant={item.severity === 'critical' ? 'destructive' : 'warning'}>
                              {item.severity}
                            </Badge>
                          </TableCell>
                          <TableCell className="font-medium">{item.summary}</TableCell>
                          <TableCell className="font-mono text-xs text-muted-foreground">
                            {[
                              item.workspace && `ws=${item.workspace}`,
                              item.fusePod && `fuse=${item.fusePod}`,
                              item.node && `node=${item.node}`,
                            ]
                              .filter(Boolean)
                              .join(' ') || '集群级'}
                          </TableCell>
                          <TableCell className="max-w-xs text-xs">{item.rootCause}</TableCell>
                          <TableCell className="max-w-sm text-xs text-muted-foreground">
                            {item.recommendation}
                          </TableCell>
                        </TableRow>
                      ))}
                    </TableBody>
                  </Table>
                )}
              </CardContent>
            </Card>

            {/* Orphan FUSE Pod safe cleanup */}
            <Card>
              <CardHeader className="pb-3">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div>
                    <CardTitle className="flex items-center gap-2 text-base">
                      <Trash2 className="size-4 text-muted-foreground" />
                      孤儿 FUSE Pod 排查与安全清理（ack-csi-fuse）
                    </CardTitle>
                    <CardDescription>
                      必须同时满足 4 道门禁：① 无 VolumeAttachment ② 无活跃 Workspace Pod ③ 孤立时长 &gt;= 5m ④ Prometheus 确认近 2 分钟读写流量为 0（未配置 Prometheus 时默认 fail-closed 禁止清理）。
                    </CardDescription>
                  </div>
                  <Button
                    variant="destructive"
                    size="sm"
                    disabled={selectedOrphans.length === 0 || cleaning}
                    onClick={handleCleanupSelected}
                  >
                    {cleaning ? <Loader2 className="mr-1.5 size-3.5 animate-spin" /> : <Trash2 className="mr-1.5 size-3.5" />}
                    清理已选孤儿 ({selectedOrphans.length})
                  </Button>
                </div>
              </CardHeader>
              <CardContent>
                {status.orphans.length === 0 ? (
                  <p className="py-3 text-xs text-muted-foreground">当前没有检测到孤儿 FUSE Pod。</p>
                ) : (
                  <Table>
                    <TableHeader>
                      <TableRow>
                        <TableHead className="w-10">选</TableHead>
                        <TableHead>FUSE Pod</TableHead>
                        <TableHead>节点 / PV / Workspace</TableHead>
                        <TableHead>孤立时长</TableHead>
                        <TableHead>OSS 网络流量 (rx/tx)</TableHead>
                        <TableHead>安全门禁状态</TableHead>
                      </TableRow>
                    </TableHeader>
                    <TableBody>
                      {status.orphans.map((orphan) => (
                        <TableRow key={orphan.podName}>
                          <TableCell>
                            <input
                              type="checkbox"
                              aria-label={`选择 ${orphan.podName}`}
                              disabled={!orphan.cleanable}
                              checked={selectedOrphans.includes(orphan.podName)}
                              onChange={() => toggleOrphan(orphan.podName)}
                              className="size-4 accent-info disabled:cursor-not-allowed disabled:opacity-40"
                            />
                          </TableCell>
                          <TableCell className="font-mono text-xs">{orphan.podName}</TableCell>
                          <TableCell className="font-mono text-xs text-muted-foreground">
                            {[orphan.node, orphan.pvName, orphan.workspace].filter(Boolean).join(' · ') || '—'}
                          </TableCell>
                          <TableCell className="tabular-nums text-xs">
                            {formatDurationSec(orphan.orphanDurationSeconds)}
                          </TableCell>
                          <TableCell className="text-xs">
                            <Badge
                              variant={
                                orphan.trafficCheckState === 'idle'
                                  ? 'success'
                                  : orphan.trafficCheckState === 'active'
                                    ? 'destructive'
                                    : 'warning'
                              }
                            >
                              {orphan.trafficCheckState}
                            </Badge>
                            <span className="ml-2 font-mono text-[11px] text-muted-foreground">
                              {orphan.rxBytesPerSec.toFixed(1)} / {orphan.txBytesPerSec.toFixed(1)} B/s
                            </span>
                          </TableCell>
                          <TableCell className="text-xs">
                            {orphan.cleanable ? (
                              <Badge variant="success">允许安全清理</Badge>
                            ) : (
                              <span className="text-muted-foreground">{orphan.blockedReason || '未满足门禁'}</span>
                            )}
                          </TableCell>
                        </TableRow>
                      ))}
                    </TableBody>
                  </Table>
                )}
              </CardContent>
            </Card>

            {/* Single Workspace Storage Diagnosis */}
            <Card>
              <CardHeader className="pb-3">
                <CardTitle className="flex items-center gap-2 text-base">
                  <FileSearch className="size-4 text-info" />
                  单 Workspace 存储链路按需体检
                </CardTitle>
                <CardDescription>
                  按需实时串联 Workspace → PVC → PV → VolumeAttachment → FUSE Pod 及最近 ossfs 日志，不增加 Prometheus 时序基数。
                </CardDescription>
              </CardHeader>
              <CardContent className="space-y-4">
                <form onSubmit={(e) => void handleDiagnose(e)} className="flex flex-wrap items-center gap-2">
                  <Input
                    value={diagName}
                    onChange={(e) => setDiagName(e.target.value)}
                    placeholder="输入 Workspace 名称（如 ws-alice）"
                    className="w-64"
                  />
                  <Input
                    value={diagNamespace}
                    onChange={(e) => setDiagNamespace(e.target.value)}
                    placeholder="命名空间（默认 bocomwork）"
                    className="w-44"
                  />
                  <Button type="submit" size="sm" disabled={diagnosing}>
                    {diagnosing ? <Loader2 className="mr-1.5 size-3.5 animate-spin" /> : <FileSearch className="mr-1.5 size-3.5" />}
                    开始体检
                  </Button>
                </form>

                {diagnosis && (
                  <div className="space-y-3 rounded-lg border border-border bg-muted/20 p-4 text-xs">
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <div className="flex flex-wrap items-center gap-2">
                        <span className="text-sm font-semibold text-foreground">
                          {diagnosis.namespace}/{diagnosis.workspace}
                        </span>
                        <Badge variant={diagnosis.healthy ? 'success' : 'destructive'}>
                          {diagnosis.healthy ? '存储链路健康' : '存在异常'}
                        </Badge>
                        <Badge variant="outline">Phase: {diagnosis.phase}</Badge>
                      </div>
                      {diagnosis.recentLogs && diagnosis.recentLogs.length > 0 && (
                        <Button
                          variant="outline"
                          size="sm"
                          onClick={() => setShowRawLogs((v) => !v)}
                        >
                          {showRawLogs ? '收起 FUSE 日志' : `查看最近 FUSE 日志 (${diagnosis.recentLogs.length} 行)`}
                        </Button>
                      )}
                    </div>

                    <div className="grid gap-2 sm:grid-cols-2 lg:grid-cols-4 font-mono">
                      <div>Workspace Pod: {diagnosis.workspacePod || '—'} ({diagnosis.workspaceNode || '—'})</div>
                      <div>PVC / PV: {diagnosis.pvcName || '—'} → {diagnosis.pvName || '—'}</div>
                      <div>VolumeAttachment: {diagnosis.volumeAttachment || '—'} (attached={String(diagnosis.attached)})</div>
                      <div>
                        FUSE Pod: {diagnosis.fusePod || '—'} ({diagnosis.fusePhase || '—'}, ready={String(diagnosis.fuseReady)}, restarts={diagnosis.fuseRestarts})
                      </div>
                    </div>

                    {diagnosis.matchedErrors && diagnosis.matchedErrors.length > 0 && (
                      <div className="space-y-1.5">
                        <div className="font-semibold text-destructive">识别到的 ossfs 错误特征：</div>
                        {diagnosis.matchedErrors.map((errItem) => (
                          <div key={errItem.category} className="rounded border border-destructive/30 bg-destructive/5 p-2">
                            <div className="font-medium">
                              [{errItem.category}] 命中 {errItem.count} 次 — {errItem.rootCause}
                            </div>
                            <div className="mt-1 font-mono text-[11px] text-muted-foreground">样本: {errItem.sample}</div>
                          </div>
                        ))}
                      </div>
                    )}

                    {diagnosis.recommendations && diagnosis.recommendations.length > 0 && (
                      <div className="space-y-1">
                        <div className="font-semibold text-foreground">排查建议：</div>
                        <ul className="list-disc space-y-0.5 pl-4 text-muted-foreground">
                          {diagnosis.recommendations.map((rec, idx) => (
                            <li key={idx}>{rec}</li>
                          ))}
                        </ul>
                      </div>
                    )}

                    {showRawLogs && diagnosis.recentLogs && (
                      <pre className="max-h-64 overflow-auto rounded bg-background p-3 font-mono text-[11px] leading-relaxed text-foreground">
                        {diagnosis.recentLogs.join('\n')}
                      </pre>
                    )}
                  </div>
                )}
              </CardContent>
            </Card>
          </>
        )}
      </div>
    </div>
  );
}
