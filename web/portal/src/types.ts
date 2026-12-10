export type Phase =
  | 'Pending'
  | 'Starting'
  | 'Running'
  | 'Sleeping'
  | 'Stopped'
  | 'Failed'
  | 'Unknown';

export interface WorkspaceItem {
  userId: string;
  name: string;
  namespace?: string;
  oa?: string;
  phase: Phase | string;
  url: string;
  image: string;
  cpu: string;
  memory: string;
  startedAt?: string;
}

export interface WorkspaceListResponse {
  items: WorkspaceItem[];
  total: number;
  page: number;
  pageSize: number;
  totalPages: number;
}

export interface WorkspaceStats {
  running: number;
  idle: number;
  failed: number;
  total: number;
}

export interface VolumeMount {
  id: string;
  mountPath: string;
  subPath: string;
}

export interface SharedVolumeMount {
  id: string;
  pvcName: string;
  mountPath: string;
  subPath: string;
  readOnly: boolean;
}

export interface ConfigMapVolumeMount {
  id: string;
  configMapName: string;
  mountPath: string;
  subPath: string;
  readOnly: boolean;
}

export interface EnvVar {
  id: string;
  name: string;
  value: string;
}

export interface InitContainer {
  id: string;
  name: string;
  image: string;
  command: string[];
  args: string[];
}

export interface Payload {
  userId: string;
  namespace: string;
  image: string;
  port: number;
  cpu: string;
  memory: string;
  storageSize: string;
  storageClass: string;
  idleTimeout: string;
  healthPath: string;
  command: string[];
  args: string[];
  postStartScript: string;
  env: EnvVar[];
  volumeMounts: VolumeMount[];
  sharedVolumeMounts: SharedVolumeMount[];
  configMapVolumeMounts: ConfigMapVolumeMount[];
  initContainers: InitContainer[];
}

export interface WorkspaceSpec {
  owner?: string;
  idleTimeout?: string;
  runtime?: {
    image?: string;
    port?: number;
    cpu?: string;
    memory?: string;
    healthPath?: string;
    command?: string[];
    args?: string[];
    postStartScript?: string;
    env?: Array<{ name: string; value: string }>;
    volumeMounts?: Array<{ mountPath: string; subPath?: string }>;
    initContainers?: Array<{
      name: string;
      image: string;
      command?: string[];
      args?: string[];
    }>;
  };
  storage?: { size?: string; storageClass?: string };
  sharedVolumeMounts?: Array<{
    pvcName: string;
    mountPath: string;
    subPath?: string;
    readOnly?: boolean;
  }>;
  configMapVolumeMounts?: Array<{
    configMapName: string;
    mountPath: string;
    subPath?: string;
    readOnly?: boolean;
  }>;
}

export interface WorkspaceDetail {
  exists: boolean;
  phase?: string;
  url?: string;
  oa?: string;
  spec?: WorkspaceSpec;
}

export type ToastTone = 'success' | 'error' | 'info';

export interface Toast {
  id: string;
  tone: ToastTone;
  title: string;
  description?: string;
}

export interface Operation {
  title: string;
  detail?: string;
}

export interface ConfirmRequest {
  title: string;
  description: string;
  confirmLabel?: string;
  tone?: 'default' | 'destructive';
  onConfirm: () => void | Promise<void>;
}

export type DirectoryFilter = 'all' | 'running' | 'idle' | 'failed';
export type MainTab = 'directory' | 'studio' | 'egress' | 'batch' | 'oss';
export type InspectorTab = 'json' | 'yaml' | 'curl';

export interface OssComponentHealth {
  name: string;
  namespace: string;
  desired: number;
  ready: number;
  available: number;
  status: 'healthy' | 'degraded' | 'down' | string;
  issues?: string[];
}

export interface OssAnomalyItem {
  id: string;
  category: string;
  severity: 'critical' | 'warning' | string;
  workspace?: string;
  namespace?: string;
  fusePod?: string;
  node?: string;
  pv?: string;
  volumeAttachment?: string;
  summary: string;
  rootCause: string;
  recommendation: string;
  detectedAt: string;
  details?: Record<string, string>;
}

export interface OssOrphanFusePod {
  podName: string;
  namespace: string;
  node?: string;
  pvName?: string;
  volumeHandle?: string;
  workspace?: string;
  orphanDurationSeconds: number;
  trafficCheckState: 'idle' | 'active' | 'unknown' | string;
  rxBytesPerSec: number;
  txBytesPerSec: number;
  cleanable: boolean;
  blockedReason?: string;
  createdAt: string;
}

export interface OssCanaryStepResult {
  name: string;
  sizeBytes: number;
  objectKey: string;
  writeDurationMs: number;
  verifyDurationMs: number;
  cleanupDurationMs: number;
  checksum?: string;
  verified: boolean;
  cleanedUp: boolean;
  error?: string;
}

export interface OssCanaryResult {
  runId: string;
  trigger: 'scheduled' | 'manual' | string;
  success: boolean;
  startedAt: string;
  finishedAt: string;
  totalDurationMs: number;
  steps: OssCanaryStepResult[];
  error?: string;
}

export interface OssStatusSummary {
  runningWorkspaces: number;
  fusePodsTotal: number;
  fusePodsReady: number;
  fusePodsUnhealthy: number;
  fusePodsOOM: number;
  fakeRunningCount: number;
  orphanFuseCount: number;
  cleanableOrphanCount: number;
  stuckAttachCount: number;
  stuckDetachCount: number;
}

export interface OssStatusResponse {
  generatedAt: string;
  cluster: string;
  summary: OssStatusSummary;
  components: OssComponentHealth[];
  anomalies: OssAnomalyItem[];
  orphans: OssOrphanFusePod[];
  latestCanary?: OssCanaryResult;
  prometheusQueryEnabled: boolean;
  canaryConfigured: boolean;
}

export interface OssLogErrorMatch {
  category: string;
  count: number;
  sample: string;
  rootCause: string;
  recommendation: string;
}

export interface OssWorkspaceDiagnosis {
  workspace: string;
  namespace: string;
  phase: string;
  workspacePod?: string;
  workspaceNode?: string;
  pvcName?: string;
  pvName?: string;
  volumeHandle?: string;
  volumeAttachment?: string;
  attached: boolean;
  fusePod?: string;
  fuseNode?: string;
  fusePhase?: string;
  fuseReady: boolean;
  fuseRestarts: number;
  fuseLastTerminatedReason?: string;
  recentLogs?: string[];
  matchedErrors?: OssLogErrorMatch[];
  healthy: boolean;
  anomalies?: OssAnomalyItem[];
  recommendations?: string[];
}

export interface OssOrphanCleanupResponse {
  results: Array<{
    podName: string;
    deleted: boolean;
    reason: string;
  }>;
}

export interface BatchFailedSample {
  name: string;
  error?: string;
}

export interface BatchStatus {
  active: boolean;
  state: 'none' | 'running' | 'stopping' | 'completed' | 'stopped' | string;
  orphaned: boolean;
  serverTime: string;
  timezone: string;
  namespace?: string;
  image?: string;
  total: number;
  pending: number;
  submitted: number;
  running: number;
  stopped: number;
  failed: number;
  skipped: number;
  inFlight: number;
  batchSize?: number;
  wakeWindow?: string;
  startTime?: string;
  deadline?: string;
  startedAt?: string;
  updatedAt?: string;
  failedSamples?: BatchFailedSample[];
}
