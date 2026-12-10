/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package osswatchdog

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aiv1alpha1 "github.com/example/workspace-operator/api/v1alpha1"
)

const (
	ossCSIDriverName = "ossplugin.csi.alibabacloud.com"
)

// PodLogReader reads the tail lines of a container log on demand.
type PodLogReader interface {
	ReadTailLogs(ctx context.Context, namespace, podName string, tailLines int64) ([]string, error)
}

// ObserverConfig configures the 4-component OSS CSI observer and fail-closed orphan cleaner.
type ObserverConfig struct {
	ClusterName        string
	CSINamespace       string
	FuseNamespace      string
	CanaryPVName       string
	CanaryPVCName      string
	CanaryNamespace    string
	OrphanMinAge       time.Duration
	VAStuckThreshold   time.Duration
	MaxLogFetchPerSync int
	EmitFusePodInfo    bool
	LogTailLines       int64
}

func (c *ObserverConfig) applyDefaults() {
	if c.ClusterName == "" {
		c.ClusterName = "default"
	}
	if c.CSINamespace == "" {
		c.CSINamespace = "default"
	}
	if c.FuseNamespace == "" {
		c.FuseNamespace = "ack-csi-fuse"
	}
	if c.CanaryPVName == "" {
		c.CanaryPVName = "oss-watchdog-canary-pv"
	}
	if c.CanaryPVCName == "" {
		c.CanaryPVCName = "oss-watchdog-canary-pvc"
	}
	if c.CanaryNamespace == "" {
		c.CanaryNamespace = "agent-deploy-system"
	}
	if c.OrphanMinAge <= 0 {
		c.OrphanMinAge = 5 * time.Minute
	}
	if c.VAStuckThreshold <= 0 {
		c.VAStuckThreshold = 60 * time.Second
	}
	if c.MaxLogFetchPerSync <= 0 {
		c.MaxLogFetchPerSync = 10
	}
	if c.LogTailLines <= 0 {
		c.LogTailLines = 80
	}
}

// Observer reconciles OSS CSI state across all 4 components and serves diagnostics & safe orphan cleanup.
type Observer struct {
	cfg            ObserverConfig
	client         client.Client
	logReader      PodLogReader
	trafficChecker TrafficChecker
	canary         *CanaryRunner
	metrics        *Metrics
	nowFn          func() time.Time

	mu              sync.RWMutex
	latestStatus    *StatusResponse
	orphanFirstSeen map[string]time.Time
	lastLogCounted  map[string]map[string]int // podUID -> category -> last observed count
}

// NewObserver constructs an Observer.
func NewObserver(
	cfg ObserverConfig,
	c client.Client,
	logReader PodLogReader,
	trafficChecker TrafficChecker,
	canary *CanaryRunner,
	metrics *Metrics,
) *Observer {
	cfg.applyDefaults()
	return &Observer{
		cfg:             cfg,
		client:          c,
		logReader:       logReader,
		trafficChecker:  trafficChecker,
		canary:          canary,
		metrics:         metrics,
		nowFn:           time.Now,
		orphanFirstSeen: make(map[string]time.Time),
		lastLogCounted:  make(map[string]map[string]int),
	}
}

// LatestStatus returns a cached copy of the most recent StatusResponse.
func (o *Observer) LatestStatus() *StatusResponse {
	o.mu.RLock()
	defer o.mu.RUnlock()
	if o.latestStatus == nil {
		return nil
	}
	cp := *o.latestStatus
	cp.Components = append([]ComponentHealth(nil), o.latestStatus.Components...)
	cp.Anomalies = append([]AnomalyItem(nil), o.latestStatus.Anomalies...)
	cp.Orphans = append([]OrphanFusePod(nil), o.latestStatus.Orphans...)
	return &cp
}

type clusterSnapshot struct {
	now          time.Time
	csiCtrl      *appsv1.Deployment
	csiPlugin    *appsv1.DaemonSet
	fusePods     []corev1.Pod
	ossPVs       map[string]corev1.PersistentVolume
	pvByHandle   map[string]string
	pvcToPV      map[string]string // "ns/pvc" -> pvName
	pvToPVC      map[string]string // pvName -> "ns/pvc"
	vas          []storagev1.VolumeAttachment
	vasByPV      map[string][]storagev1.VolumeAttachment
	workspaces   []aiv1alpha1.Workspace
	wsByPVC      map[string]aiv1alpha1.Workspace
	wsByKey      map[string]aiv1alpha1.Workspace
	activeWSByPV map[string][]corev1.Pod // pvName -> non-terminating workload pods referencing PVC
	wsPodByWS    map[string]corev1.Pod   // "ns/wsName" -> pod
}

func (o *Observer) collectSnapshot(ctx context.Context) (*clusterSnapshot, error) {
	now := o.nowFn()
	snap := &clusterSnapshot{
		now:          now,
		ossPVs:       make(map[string]corev1.PersistentVolume),
		pvByHandle:   make(map[string]string),
		pvcToPV:      make(map[string]string),
		pvToPVC:      make(map[string]string),
		vasByPV:      make(map[string][]storagev1.VolumeAttachment),
		wsByPVC:      make(map[string]aiv1alpha1.Workspace),
		wsByKey:      make(map[string]aiv1alpha1.Workspace),
		activeWSByPV: make(map[string][]corev1.Pod),
		wsPodByWS:    make(map[string]corev1.Pod),
	}

	ctrlDep := &appsv1.Deployment{}
	if err := o.client.Get(ctx, client.ObjectKey{Namespace: o.cfg.CSINamespace, Name: "csi-controller-oss"}, ctrlDep); err == nil {
		snap.csiCtrl = ctrlDep
	} else if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("get csi-controller-oss: %w", err)
	}

	plugDS := &appsv1.DaemonSet{}
	if err := o.client.Get(ctx, client.ObjectKey{Namespace: o.cfg.CSINamespace, Name: "csi-plugin-oss"}, plugDS); err == nil {
		snap.csiPlugin = plugDS
	} else if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("get csi-plugin-oss: %w", err)
	}

	fuseList := &corev1.PodList{}
	if err := o.client.List(ctx, fuseList, client.InNamespace(o.cfg.FuseNamespace)); err != nil {
		return nil, fmt.Errorf("list fuse pods in %s: %w", o.cfg.FuseNamespace, err)
	}
	snap.fusePods = fuseList.Items

	pvList := &corev1.PersistentVolumeList{}
	if err := o.client.List(ctx, pvList); err != nil {
		return nil, fmt.Errorf("list persistentvolumes: %w", err)
	}
	for _, pv := range pvList.Items {
		if pv.Spec.CSI != nil && pv.Spec.CSI.Driver == ossCSIDriverName {
			snap.ossPVs[pv.Name] = pv
			if pv.Spec.CSI.VolumeHandle != "" {
				snap.pvByHandle[pv.Spec.CSI.VolumeHandle] = pv.Name
			}
			if pv.Spec.ClaimRef != nil {
				pvcKey := pv.Spec.ClaimRef.Namespace + "/" + pv.Spec.ClaimRef.Name
				snap.pvcToPV[pvcKey] = pv.Name
				snap.pvToPVC[pv.Name] = pvcKey
			}
		}
	}

	pvcList := &corev1.PersistentVolumeClaimList{}
	if err := o.client.List(ctx, pvcList); err != nil {
		return nil, fmt.Errorf("list persistentvolumeclaims: %w", err)
	}
	for _, pvc := range pvcList.Items {
		if pvc.Spec.VolumeName != "" {
			if _, ok := snap.ossPVs[pvc.Spec.VolumeName]; ok {
				pvcKey := pvc.Namespace + "/" + pvc.Name
				snap.pvcToPV[pvcKey] = pvc.Spec.VolumeName
				if _, exists := snap.pvToPVC[pvc.Spec.VolumeName]; !exists {
					snap.pvToPVC[pvc.Spec.VolumeName] = pvcKey
				}
			}
		}
	}

	vaList := &storagev1.VolumeAttachmentList{}
	if err := o.client.List(ctx, vaList); err != nil {
		return nil, fmt.Errorf("list volumeattachments: %w", err)
	}
	for _, va := range vaList.Items {
		if va.Spec.Attacher != ossCSIDriverName {
			continue
		}
		snap.vas = append(snap.vas, va)
		if va.Spec.Source.PersistentVolumeName != nil {
			pvName := *va.Spec.Source.PersistentVolumeName
			snap.vasByPV[pvName] = append(snap.vasByPV[pvName], va)
		}
	}

	wsList := &aiv1alpha1.WorkspaceList{}
	if err := o.client.List(ctx, wsList); err != nil {
		return nil, fmt.Errorf("list workspaces: %w", err)
	}
	snap.workspaces = wsList.Items
	for _, ws := range wsList.Items {
		snap.wsByKey[ws.Namespace+"/"+ws.Name] = ws
		pvcName := ws.Status.PVCName
		if pvcName == "" {
			pvcName = ws.Name + "-pvc"
		}
		snap.wsByPVC[ws.Namespace+"/"+pvcName] = ws
	}

	podList := &corev1.PodList{}
	if err := o.client.List(ctx, podList); err != nil {
		return nil, fmt.Errorf("list cluster pods: %w", err)
	}
	for _, pod := range podList.Items {
		if pod.Namespace == o.cfg.FuseNamespace {
			continue
		}
		if wsName := pod.Labels["workspace"]; wsName != "" {
			key := pod.Namespace + "/" + wsName
			if existing, ok := snap.wsPodByWS[key]; !ok || pod.DeletionTimestamp == nil && existing.DeletionTimestamp != nil {
				snap.wsPodByWS[key] = pod
			}
		}
		if pod.DeletionTimestamp != nil {
			continue
		}
		for _, vol := range pod.Spec.Volumes {
			if vol.PersistentVolumeClaim != nil {
				pvcKey := pod.Namespace + "/" + vol.PersistentVolumeClaim.ClaimName
				if pvName, ok := snap.pvcToPV[pvcKey]; ok {
					snap.activeWSByPV[pvName] = append(snap.activeWSByPV[pvName], pod)
				}
			}
		}
	}

	return snap, nil
}

func (o *Observer) resolveFusePodPV(pod *corev1.Pod, snap *clusterSnapshot) (pvName, volHandle string) {
	candidates := []string{
		pod.Labels["csi.alibabacloud.com/volume-id"],
		pod.Annotations["csi.alibabacloud.com/volume-id"],
		pod.Labels["volume-id"],
		pod.Annotations["volume-id"],
		pod.Labels["csi.alibabacloud.com/volume-handle"],
		pod.Annotations["csi.alibabacloud.com/volume-handle"],
	}
	for _, cand := range candidates {
		cand = strings.TrimSpace(cand)
		if cand == "" {
			continue
		}
		if _, ok := snap.ossPVs[cand]; ok {
			return cand, snap.ossPVs[cand].Spec.CSI.VolumeHandle
		}
		if pv, ok := snap.pvByHandle[cand]; ok {
			return pv, cand
		}
		if volHandle == "" {
			volHandle = cand
		}
	}

	// Fallback: inspect container args/env for known PV names or handles.
	for _, c := range pod.Spec.Containers {
		for _, arg := range c.Args {
			for pv, pvObj := range snap.ossPVs {
				if strings.Contains(arg, pv) {
					return pv, pvObj.Spec.CSI.VolumeHandle
				}
				if h := pvObj.Spec.CSI.VolumeHandle; h != "" && strings.Contains(arg, h) {
					return pv, h
				}
			}
		}
		for _, env := range c.Env {
			if pv, ok := snap.pvByHandle[env.Value]; ok {
				return pv, env.Value
			}
			if _, ok := snap.ossPVs[env.Value]; ok {
				return env.Value, snap.ossPVs[env.Value].Spec.CSI.VolumeHandle
			}
		}
	}
	return "", volHandle
}

func (o *Observer) isCanaryPV(pvName string, snap *clusterSnapshot) bool {
	if pvName == "" {
		return false
	}
	if pvName == o.cfg.CanaryPVName {
		return true
	}
	if pvcKey, ok := snap.pvToPVC[pvName]; ok {
		return pvcKey == o.cfg.CanaryNamespace+"/"+o.cfg.CanaryPVCName
	}
	return false
}

// ReconcileOnce inspects all 4 OSS CSI components, updates metrics, and caches the StatusResponse.
func (o *Observer) ReconcileOnce(ctx context.Context) (*StatusResponse, error) {
	start := o.nowFn()
	snap, err := o.collectSnapshot(ctx)
	if err != nil {
		if o.metrics != nil {
			o.metrics.ReconcileErrorsTotal.Inc()
		}
		return nil, err
	}

	components := make([]ComponentHealth, 0, 2)
	var anomalies []AnomalyItem

	// 1. csi-controller-oss
	ctrlHealth := ComponentHealth{Name: "csi-controller-oss", Namespace: o.cfg.CSINamespace, Status: "down"}
	if snap.csiCtrl == nil {
		ctrlHealth.Issues = append(ctrlHealth.Issues, "Deployment csi-controller-oss 不存在")
		anomalies = append(anomalies, AnomalyItem{
			ID:             "csi-controller-missing",
			Category:       "csi_controller",
			Severity:       "critical",
			Namespace:      o.cfg.CSINamespace,
			Summary:        "csi-controller-oss Deployment 缺失",
			RootCause:      "缺少 OSS CSI 控制面 Deployment，所有新的 OSS 卷将无法创建 FUSE Pod。",
			Recommendation: "检查 default/csi-controller-oss 部署状态并重新应用 deploy/oss/csi-controller.yaml。",
			DetectedAt:     snap.now,
		})
	} else {
		var desired int32 = 1
		if snap.csiCtrl.Spec.Replicas != nil {
			desired = *snap.csiCtrl.Spec.Replicas
		}
		ctrlHealth.Desired = desired
		ctrlHealth.Ready = snap.csiCtrl.Status.ReadyReplicas
		ctrlHealth.Available = snap.csiCtrl.Status.AvailableReplicas
		if ctrlHealth.Ready >= desired && desired > 0 {
			ctrlHealth.Status = "healthy"
		} else if ctrlHealth.Ready > 0 {
			ctrlHealth.Status = "degraded"
			ctrlHealth.Issues = append(ctrlHealth.Issues, fmt.Sprintf("就绪副本不足 (%d/%d)", ctrlHealth.Ready, desired))
			anomalies = append(anomalies, AnomalyItem{
				ID:             "csi-controller-degraded",
				Category:       "csi_controller",
				Severity:       "warning",
				Namespace:      o.cfg.CSINamespace,
				Summary:        fmt.Sprintf("csi-controller-oss 副本降级 (%d/%d)", ctrlHealth.Ready, desired),
				RootCause:      "CSI 控制面部分副本未就绪，高可用冗余降级。",
				Recommendation: "执行 kubectl -n default describe pod -l app=csi-controller-oss 排查重启或探针失败原因。",
				DetectedAt:     snap.now,
			})
		} else {
			ctrlHealth.Status = "down"
			ctrlHealth.Issues = append(ctrlHealth.Issues, fmt.Sprintf("无可用副本 (0/%d)", desired))
			anomalies = append(anomalies, AnomalyItem{
				ID:             "csi-controller-down",
				Category:       "csi_controller",
				Severity:       "critical",
				Namespace:      o.cfg.CSINamespace,
				Summary:        "csi-controller-oss 全部副本不可用",
				RootCause:      "控制面完全不可用，新 Workspace 唤醒和 FUSE Pod 回收均已停滞。",
				Recommendation: "立即检查 csi-controller-oss Pod 事件和日志，确认镜像、RBAC 与 APIServer 连接。",
				DetectedAt:     snap.now,
			})
		}
	}
	components = append(components, ctrlHealth)

	// 2. csi-plugin-oss DaemonSet
	plugHealth := ComponentHealth{Name: "csi-plugin-oss", Namespace: o.cfg.CSINamespace, Status: "down"}
	if snap.csiPlugin == nil {
		plugHealth.Issues = append(plugHealth.Issues, "DaemonSet csi-plugin-oss 不存在")
		anomalies = append(anomalies, AnomalyItem{
			ID:             "csi-plugin-missing",
			Category:       "csi_plugin",
			Severity:       "critical",
			Namespace:      o.cfg.CSINamespace,
			Summary:        "csi-plugin-oss DaemonSet 缺失",
			RootCause:      "节点插件缺失，新 Workspace Pod 将永久卡在 ContainerCreating。",
			Recommendation: "检查并应用 deploy/oss/csi-plugin.yaml。",
			DetectedAt:     snap.now,
		})
	} else {
		plugHealth.Desired = snap.csiPlugin.Status.DesiredNumberScheduled
		plugHealth.Ready = snap.csiPlugin.Status.NumberReady
		plugHealth.Available = snap.csiPlugin.Status.NumberAvailable
		if plugHealth.Ready >= plugHealth.Desired && plugHealth.Desired > 0 {
			plugHealth.Status = "healthy"
		} else if plugHealth.Ready > 0 {
			plugHealth.Status = "degraded"
			plugHealth.Issues = append(plugHealth.Issues, fmt.Sprintf("节点插件未全量就绪 (%d/%d)", plugHealth.Ready, plugHealth.Desired))
			anomalies = append(anomalies, AnomalyItem{
				ID:             "csi-plugin-degraded",
				Category:       "csi_plugin",
				Severity:       "critical",
				Namespace:      o.cfg.CSINamespace,
				Summary:        fmt.Sprintf("csi-plugin-oss 节点插件部分异常 (%d/%d)", plugHealth.Ready, plugHealth.Desired),
				RootCause:      "异常节点上的新 Workspace 挂载（NodePublish）与卸载（NodeUnpublish）会卡死。",
				Recommendation: "定位 NotReady 节点并先执行 kubectl cordon <node> 止损，再排查 csi-plugin-oss 日志与 /run/fuse.ossfs。",
				DetectedAt:     snap.now,
			})
		} else {
			plugHealth.Status = "down"
			plugHealth.Issues = append(plugHealth.Issues, "所有节点插件均未就绪")
			anomalies = append(anomalies, AnomalyItem{
				ID:             "csi-plugin-down",
				Category:       "csi_plugin",
				Severity:       "critical",
				Namespace:      o.cfg.CSINamespace,
				Summary:        "csi-plugin-oss 全部节点不可用",
				RootCause:      "全集群 OSS 卷挂载接线能力中断。",
				Recommendation: "检查节点容器运行时、privileged 权限及 csi-plugin-oss 日志。",
				DetectedAt:     snap.now,
			})
		}
	}
	components = append(components, plugHealth)

	// 3. VolumeAttachments stuck attach/detach
	var stuckAttach, stuckDetach int
	for _, va := range snap.vas {
		pvName := ""
		if va.Spec.Source.PersistentVolumeName != nil {
			pvName = *va.Spec.Source.PersistentVolumeName
		}
		wsLabel := o.workspaceNameForPV(pvName, snap)
		if va.DeletionTimestamp != nil {
			age := snap.now.Sub(va.DeletionTimestamp.Time)
			if age > o.cfg.VAStuckThreshold {
				stuckDetach++
				anomalies = append(anomalies, AnomalyItem{
					ID:               "va-detach-stuck-" + va.Name,
					Category:         "volume_attachment",
					Severity:         "warning",
					Workspace:        wsLabel,
					Node:             va.Spec.NodeName,
					PV:               pvName,
					VolumeAttachment: va.Name,
					Summary:          fmt.Sprintf("VolumeAttachment %s 卸载卡住 %.0fs", va.Name, age.Seconds()),
					RootCause:        "Pod 删除时 NodeUnpublishVolume 或 ControllerUnpublishVolume 未完成，可能阻塞 FUSE Pod 回收。",
					Recommendation:   fmt.Sprintf("排查节点 %s 上 csi-plugin-oss 与 csi-controller-oss 日志，确认是否有残留挂载点。", va.Spec.NodeName),
					DetectedAt:       snap.now,
				})
			}
			continue
		}
		if !va.Status.Attached {
			age := snap.now.Sub(va.CreationTimestamp.Time)
			if age > o.cfg.VAStuckThreshold {
				stuckAttach++
				anomalies = append(anomalies, AnomalyItem{
					ID:               "va-attach-stuck-" + va.Name,
					Category:         "volume_attachment",
					Severity:         "warning",
					Workspace:        wsLabel,
					Node:             va.Spec.NodeName,
					PV:               pvName,
					VolumeAttachment: va.Name,
					Summary:          fmt.Sprintf("VolumeAttachment %s Attach 卡住 %.0fs", va.Name, age.Seconds()),
					RootCause:        "external-oss-attacher 或 csi-controller 未能按时完成 FUSE Pod 创建或 ossfs 挂载。",
					Recommendation:   "检查 csi-controller-oss 日志、ack-csi-fuse 下 FUSE Pod 事件以及内网 OSS 连通性。",
					DetectedAt:       snap.now,
				})
			}
		}
	}

	// 4. FUSE Pods in ack-csi-fuse
	summary := StatusSummary{
		StuckAttachCount: stuckAttach,
		StuckDetachCount: stuckDetach,
	}

	type fuseMapping struct {
		pod      corev1.Pod
		pvName   string
		handle   string
		ws       *aiv1alpha1.Workspace
		healthy  bool
		oom      bool
		restarts int32
		reason   string
	}
	fuseByPV := make(map[string]fuseMapping)
	nodeHealthCounts := make(map[string][2]int) // [healthy, unhealthy]
	activeOrphanUIDs := make(map[string]struct{})
	activeFuseUIDs := make(map[string]struct{})
	var orphans []OrphanFusePod
	var unhealthyForLogs []fuseMapping

	if o.metrics != nil && o.cfg.EmitFusePodInfo {
		o.metrics.FusePodWorkspaceInfo.Reset()
	}

	for _, pod := range snap.fusePods {
		if pod.DeletionTimestamp != nil {
			continue
		}
		uid := string(pod.UID)
		if uid == "" {
			uid = pod.Name
		}
		activeFuseUIDs[uid] = struct{}{}

		pvName, volHandle := o.resolveFusePodPV(&pod, snap)
		var wsPtr *aiv1alpha1.Workspace
		if pvName != "" {
			if pvcKey, ok := snap.pvToPVC[pvName]; ok {
				if ws, found := snap.wsByPVC[pvcKey]; found {
					wsCopy := ws
					wsPtr = &wsCopy
				}
			}
		}

		ready, oom, restarts, lastReason := inspectPodHealth(&pod)
		isHealthy := pod.Status.Phase == corev1.PodRunning && ready && !oom
		summary.FusePodsTotal++
		if isHealthy {
			summary.FusePodsReady++
		} else {
			summary.FusePodsUnhealthy++
		}
		if oom {
			summary.FusePodsOOM++
		}

		nodeName := pod.Spec.NodeName
		if nodeName == "" {
			nodeName = "unscheduled"
		}
		counts := nodeHealthCounts[nodeName]
		if isHealthy {
			counts[0]++
		} else {
			counts[1]++
		}
		nodeHealthCounts[nodeName] = counts

		fm := fuseMapping{
			pod:      pod,
			pvName:   pvName,
			handle:   volHandle,
			ws:       wsPtr,
			healthy:  isHealthy,
			oom:      oom,
			restarts: restarts,
			reason:   lastReason,
		}
		if pvName != "" {
			fuseByPV[pvName] = fm
		}
		if wsPtr != nil && o.metrics != nil && o.cfg.EmitFusePodInfo {
			o.metrics.FusePodWorkspaceInfo.WithLabelValues(pod.Name, wsPtr.Name, wsPtr.Namespace, nodeName).Set(1)
		}

		if !isHealthy || restarts > 0 {
			unhealthyForLogs = append(unhealthyForLogs, fm)
			if oom {
				wsName, wsNS := "", ""
				if wsPtr != nil {
					wsName, wsNS = wsPtr.Name, wsPtr.Namespace
				}
				anomalies = append(anomalies, AnomalyItem{
					ID:             "fuse-oom-" + pod.Name,
					Category:       "fuse_oom",
					Severity:       "critical",
					Workspace:      wsName,
					Namespace:      wsNS,
					FusePod:        pod.Name,
					Node:           nodeName,
					PV:             pvName,
					Summary:        fmt.Sprintf("FUSE Pod %s 发生 OOMKilled", pod.Name),
					RootCause:      "ossfs 元数据缓存（max_stat_cache_size）或大文件预读内存超出限制，触发 OOM。",
					Recommendation: "应用 deploy/oss/csi-plugin-fuse-configmap.yaml 约束新建 FUSE Pod 内存规格，并排查对应 Workspace 是否存在大规模目录遍历/大文件操作。",
					DetectedAt:     snap.now,
				})
			}
		}

		// Orphan detection (exclude canary volume)
		if !o.isCanaryPV(pvName, snap) {
			hasActiveVA := pvName != "" && len(snap.vasByPV[pvName]) > 0
			hasActiveWorkload := pvName != "" && len(snap.activeWSByPV[pvName]) > 0
			wsInactive := wsPtr == nil || wsPtr.Spec.Stopped || wsPtr.Status.Phase == aiv1alpha1.WorkspaceStopped || wsPtr.Status.Phase == aiv1alpha1.WorkspaceSleeping
			if !hasActiveVA && !hasActiveWorkload && wsInactive {
				activeOrphanUIDs[uid] = struct{}{}
				firstSeen := o.recordOrphanFirstSeen(uid, snap.now)
				orphanAge := snap.now.Sub(firstSeen)
				orphan := o.evaluateOrphan(ctx, &pod, pvName, volHandle, wsPtr, orphanAge)
				orphans = append(orphans, orphan)
				summary.OrphanFuseCount++
				if orphan.Cleanable {
					summary.CleanableOrphanCount++
				}
			}
		}
	}

	// Clean stale map entries for deleted pods.
	o.pruneTrackingMaps(activeOrphanUIDs, activeFuseUIDs)

	if summary.OrphanFuseCount > 0 {
		anomalies = append(anomalies, AnomalyItem{
			ID:             "orphan-fuse-pods",
			Category:       "orphan_fuse",
			Severity:       "warning",
			Summary:        fmt.Sprintf("发现 %d 个孤儿 FUSE Pod（其中 %d 个满足安全清理条件）", summary.OrphanFuseCount, summary.CleanableOrphanCount),
			RootCause:      "Workspace 已停止/删除或 VolumeAttachment 已消失，但 ack-csi-fuse 中的 FUSE Pod 尚未被回收。",
			Recommendation: "确认无上传/下载流量后，可通过「OSS 存储」页面或 kubectl 安全清理已满足门禁的孤儿 FUSE Pod。",
			DetectedAt:     snap.now,
		})
	}

	// 5. Workspace "fake Running" check
	for _, ws := range snap.workspaces {
		if ws.DeletionTimestamp != nil || ws.Status.Phase != aiv1alpha1.WorkspaceRunning {
			continue
		}
		summary.RunningWorkspaces++
		pvcName := ws.Status.PVCName
		if pvcName == "" {
			pvcName = ws.Name + "-pvc"
		}
		pvName, ok := snap.pvcToPV[ws.Namespace+"/"+pvcName]
		if !ok || pvName == "" {
			continue
		}
		if _, isOSS := snap.ossPVs[pvName]; !isOSS {
			continue
		}
		fm, hasFuse := fuseByPV[pvName]
		if !hasFuse {
			summary.FakeRunningCount++
			anomalies = append(anomalies, AnomalyItem{
				ID:             "fake-running-" + ws.Namespace + "-" + ws.Name,
				Category:       "fake_running",
				Severity:       "critical",
				Workspace:      ws.Name,
				Namespace:      ws.Namespace,
				PV:             pvName,
				Summary:        fmt.Sprintf("Workspace %s/%s 状态为 Running，但未找到对应的 FUSE Pod", ws.Namespace, ws.Name),
				RootCause:      "底层 ossfs FUSE Pod 缺失或已被意外删除，业务容器内 /workspace 可能已报错 Transport endpoint is not connected。",
				Recommendation: fmt.Sprintf("检查 kubectl -n ack-csi-fuse get pods -l csi.alibabacloud.com/volume-id=%s 与业务容器 /workspace 可读写状态；确认失效后可在平台侧重启该 Workspace 恢复挂载。", pvName),
				DetectedAt:     snap.now,
			})
		} else if !fm.healthy {
			summary.FakeRunningCount++
			anomalies = append(anomalies, AnomalyItem{
				ID:             "fake-running-" + ws.Namespace + "-" + ws.Name,
				Category:       "fake_running",
				Severity:       "critical",
				Workspace:      ws.Name,
				Namespace:      ws.Namespace,
				FusePod:        fm.pod.Name,
				Node:           fm.pod.Spec.NodeName,
				PV:             pvName,
				Summary:        fmt.Sprintf("Workspace %s/%s 处于 Running，但 FUSE Pod %s 异常（%s）", ws.Namespace, ws.Name, fm.pod.Name, fm.reason),
				RootCause:      "FUSE Pod 未就绪或发生重启/OOM，业务容器 /workspace 挂载可能已卡死或断开。",
				Recommendation: fmt.Sprintf("先排查 FUSE Pod %s 日志与节点 %s 状态；若业务容器已出现 ENOTCONN，需重启该 Workspace。", fm.pod.Name, fm.pod.Spec.NodeName),
				DetectedAt:     snap.now,
			})
		}
	}

	// 6. Bounded log fetch ONLY for unhealthy/restarting FUSE Pods
	if o.logReader != nil && len(unhealthyForLogs) > 0 {
		limit := o.cfg.MaxLogFetchPerSync
		if len(unhealthyForLogs) < limit {
			limit = len(unhealthyForLogs)
		}
		for i := 0; i < limit; i++ {
			fm := unhealthyForLogs[i]
			lines, logErr := o.logReader.ReadTailLogs(ctx, o.cfg.FuseNamespace, fm.pod.Name, o.cfg.LogTailLines)
			if logErr != nil || len(lines) == 0 {
				continue
			}
			matches := AnalyzeFuseLogs(lines)
			uid := string(fm.pod.UID)
			if uid == "" {
				uid = fm.pod.Name
			}
			o.recordLogErrors(uid, matches)
			if len(matches) > 0 {
				top := matches[0]
				wsName, wsNS := "", ""
				if fm.ws != nil {
					wsName, wsNS = fm.ws.Name, fm.ws.Namespace
				}
				anomalies = append(anomalies, AnomalyItem{
					ID:             "fuse-log-" + fm.pod.Name + "-" + top.Category,
					Category:       "fuse_log_" + top.Category,
					Severity:       "warning",
					Workspace:      wsName,
					Namespace:      wsNS,
					FusePod:        fm.pod.Name,
					Node:           fm.pod.Spec.NodeName,
					PV:             fm.pvName,
					Summary:        fmt.Sprintf("FUSE Pod %s 日志出现 %s（%d 次）", fm.pod.Name, top.Category, top.Count),
					RootCause:      top.RootCause,
					Recommendation: top.Recommendation,
					DetectedAt:     snap.now,
					Details:        map[string]string{"sample": top.Sample},
				})
			}
		}
	}

	sort.Slice(orphans, func(i, j int) bool {
		return orphans[i].OrphanDurationSeconds > orphans[j].OrphanDurationSeconds
	})
	sort.Slice(anomalies, func(i, j int) bool {
		if anomalies[i].Severity != anomalies[j].Severity {
			return anomalies[i].Severity == "critical"
		}
		return anomalies[i].ID < anomalies[j].ID
	})

	var latestCanary *CanaryResult
	canaryConfigured := false
	if o.canary != nil {
		canaryConfigured = o.canary.Configured()
		latestCanary = o.canary.Latest()
	}

	resp := &StatusResponse{
		GeneratedAt:            snap.now,
		Cluster:                o.cfg.ClusterName,
		Summary:                summary,
		Components:             components,
		Anomalies:              anomalies,
		Orphans:                orphans,
		LatestCanary:           latestCanary,
		PrometheusQueryEnabled: o.trafficChecker != nil && o.trafficChecker.Enabled(),
		CanaryConfigured:       canaryConfigured,
	}

	if o.metrics != nil {
		o.metrics.CSIControllerReady.Set(float64(ctrlHealth.Ready))
		o.metrics.CSIControllerDesired.Set(float64(ctrlHealth.Desired))
		o.metrics.CSIPluginReady.Set(float64(plugHealth.Ready))
		o.metrics.CSIPluginDesired.Set(float64(plugHealth.Desired))

		o.metrics.FusePodsTotal.WithLabelValues("ready").Set(float64(summary.FusePodsReady))
		o.metrics.FusePodsTotal.WithLabelValues("not_ready").Set(float64(summary.FusePodsUnhealthy))
		o.metrics.FusePodsTotal.WithLabelValues("oom_killed").Set(float64(summary.FusePodsOOM))
		var restarting int
		for _, fm := range fuseByPV {
			if fm.restarts > 0 {
				restarting++
			}
		}
		o.metrics.FusePodsTotal.WithLabelValues("restarting").Set(float64(restarting))

		o.metrics.FusePodsByNode.Reset()
		for node, counts := range nodeHealthCounts {
			o.metrics.FusePodsByNode.WithLabelValues(node, "healthy").Set(float64(counts[0]))
			o.metrics.FusePodsByNode.WithLabelValues(node, "unhealthy").Set(float64(counts[1]))
		}
		o.metrics.FakeRunningCount.Set(float64(summary.FakeRunningCount))
		o.metrics.OrphanFusePods.Set(float64(summary.OrphanFuseCount))
		o.metrics.OrphanFuseCleanable.Set(float64(summary.CleanableOrphanCount))
		o.metrics.VolumeAttachStuck.WithLabelValues("attach").Set(float64(stuckAttach))
		o.metrics.VolumeAttachStuck.WithLabelValues("detach").Set(float64(stuckDetach))
		o.metrics.ReconcileDuration.Observe(o.nowFn().Sub(start).Seconds())
	}

	o.mu.Lock()
	o.latestStatus = resp
	o.mu.Unlock()

	return resp, nil
}

func (o *Observer) workspaceNameForPV(pvName string, snap *clusterSnapshot) string {
	if pvName == "" {
		return ""
	}
	if pvcKey, ok := snap.pvToPVC[pvName]; ok {
		if ws, ok := snap.wsByPVC[pvcKey]; ok {
			return ws.Namespace + "/" + ws.Name
		}
		return pvcKey
	}
	return ""
}

func (o *Observer) recordOrphanFirstSeen(uid string, now time.Time) time.Time {
	o.mu.Lock()
	defer o.mu.Unlock()
	if t, ok := o.orphanFirstSeen[uid]; ok {
		return t
	}
	o.orphanFirstSeen[uid] = now
	return now
}

func (o *Observer) pruneTrackingMaps(activeOrphanUIDs, activeFuseUIDs map[string]struct{}) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for uid := range o.orphanFirstSeen {
		if _, ok := activeOrphanUIDs[uid]; !ok {
			delete(o.orphanFirstSeen, uid)
		}
	}
	for uid := range o.lastLogCounted {
		if _, ok := activeFuseUIDs[uid]; !ok {
			delete(o.lastLogCounted, uid)
		}
	}
}

func (o *Observer) recordLogErrors(uid string, matches []LogErrorMatch) {
	if o.metrics == nil || len(matches) == 0 {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	prev := o.lastLogCounted[uid]
	if prev == nil {
		prev = make(map[string]int)
		o.lastLogCounted[uid] = prev
	}
	for _, m := range matches {
		delta := m.Count - prev[m.Category]
		if delta > 0 {
			o.metrics.FuseLogErrorsTotal.WithLabelValues(m.Category).Add(float64(delta))
		}
		prev[m.Category] = m.Count
	}
}

func (o *Observer) evaluateOrphan(
	ctx context.Context,
	pod *corev1.Pod,
	pvName string,
	volHandle string,
	ws *aiv1alpha1.Workspace,
	orphanAge time.Duration,
) OrphanFusePod {
	wsName := ""
	if ws != nil {
		wsName = ws.Namespace + "/" + ws.Name
	}
	item := OrphanFusePod{
		PodName:               pod.Name,
		Namespace:             pod.Namespace,
		Node:                  pod.Spec.NodeName,
		PVName:                pvName,
		VolumeHandle:          volHandle,
		Workspace:             wsName,
		OrphanDurationSeconds: orphanAge.Seconds(),
		TrafficCheckState:     "unknown",
		CreatedAt:             pod.CreationTimestamp.Time,
	}

	if orphanAge < o.cfg.OrphanMinAge {
		item.BlockedReason = fmt.Sprintf("静默观察中（已孤立 %.0fs，需满 %.0fs 才允许清理）", orphanAge.Seconds(), o.cfg.OrphanMinAge.Seconds())
		return item
	}
	if o.trafficChecker == nil {
		item.BlockedReason = "未配置 Prometheus 流量检查器（安全策略 fail-closed，拒绝清理）"
		return item
	}
	tc := o.trafficChecker.CheckPodIdle(ctx, pod.Namespace, pod.Name)
	item.TrafficCheckState = tc.State
	item.RxBytesPerSec = tc.RxBytesPerSec
	item.TxBytesPerSec = tc.TxBytesPerSec
	if !tc.Idle {
		item.BlockedReason = tc.Reason
		return item
	}
	item.Cleanable = true
	return item
}

// DiagnoseWorkspace inspects the full storage chain of one Workspace on demand.
func (o *Observer) DiagnoseWorkspace(ctx context.Context, namespace, name string) (*WorkspaceDiagnosis, error) {
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("workspace name is required")
	}
	if strings.TrimSpace(namespace) == "" {
		namespace = "bocomwork"
	}

	snap, err := o.collectSnapshot(ctx)
	if err != nil {
		return nil, err
	}

	ws, ok := snap.wsByKey[namespace+"/"+name]
	if !ok {
		return nil, fmt.Errorf("workspace %s/%s not found", namespace, name)
	}

	diag := &WorkspaceDiagnosis{
		Workspace: ws.Name,
		Namespace: ws.Namespace,
		Phase:     string(ws.Status.Phase),
		Healthy:   true,
	}

	if wsPod, hasWSPod := snap.wsPodByWS[ws.Namespace+"/"+ws.Name]; hasWSPod {
		diag.WorkspacePod = wsPod.Name
		diag.WorkspaceNode = wsPod.Spec.NodeName
	}

	pvcName := ws.Status.PVCName
	if pvcName == "" {
		pvcName = ws.Name + "-pvc"
	}
	diag.PVCName = pvcName

	pvName := snap.pvcToPV[ws.Namespace+"/"+pvcName]
	if pvName == "" {
		diag.Healthy = false
		diag.Recommendations = append(diag.Recommendations, "未找到已绑定的 OSS PV，请检查 Operator 日志与 StorageClass alicloud-oss。")
		return diag, nil
	}
	diag.PVName = pvName
	if pvObj, exists := snap.ossPVs[pvName]; exists && pvObj.Spec.CSI != nil {
		diag.VolumeHandle = pvObj.Spec.CSI.VolumeHandle
	}

	for _, va := range snap.vasByPV[pvName] {
		diag.VolumeAttachment = va.Name
		diag.Attached = va.Status.Attached
		if !va.Status.Attached {
			diag.Healthy = false
			diag.Recommendations = append(diag.Recommendations, fmt.Sprintf("VolumeAttachment %s 尚未 Attached，请排查 csi-controller-oss。", va.Name))
		}
		break
	}

	var matchedFuse *corev1.Pod
	for i := range snap.fusePods {
		p := &snap.fusePods[i]
		if p.DeletionTimestamp != nil {
			continue
		}
		resolvedPV, _ := o.resolveFusePodPV(p, snap)
		if resolvedPV == pvName {
			matchedFuse = p
			break
		}
	}

	if matchedFuse == nil {
		if ws.Status.Phase == aiv1alpha1.WorkspaceRunning {
			diag.Healthy = false
			diag.Recommendations = append(diag.Recommendations, "Workspace 处于 Running 但缺失 FUSE Pod，疑似 FUSE 崩溃；如业务容器内报错 ENOTCONN，需在业务侧重启该 Workspace。")
		} else {
			diag.Recommendations = append(diag.Recommendations, "Workspace 当前非运行态，无活跃 FUSE Pod 属正常现象。")
		}
		return diag, nil
	}

	ready, oom, restarts, lastReason := inspectPodHealth(matchedFuse)
	diag.FusePod = matchedFuse.Name
	diag.FuseNode = matchedFuse.Spec.NodeName
	diag.FusePhase = string(matchedFuse.Status.Phase)
	diag.FuseReady = ready
	diag.FuseRestarts = restarts
	diag.FuseLastTerminatedReason = lastReason

	if !ready || oom || matchedFuse.Status.Phase != corev1.PodRunning {
		diag.Healthy = false
		diag.Recommendations = append(diag.Recommendations, fmt.Sprintf("FUSE Pod %s 状态异常（ready=%v, oom=%v, reason=%s），请排查节点 %s。", matchedFuse.Name, ready, oom, lastReason, matchedFuse.Spec.NodeName))
	}

	if o.logReader != nil {
		lines, logErr := o.logReader.ReadTailLogs(ctx, o.cfg.FuseNamespace, matchedFuse.Name, o.cfg.LogTailLines)
		if logErr == nil {
			diag.RecentLogs = lines
			diag.MatchedErrors = AnalyzeFuseLogs(lines)
			for _, m := range diag.MatchedErrors {
				diag.Recommendations = append(diag.Recommendations, m.Recommendation)
			}
			if len(diag.MatchedErrors) > 0 {
				diag.Healthy = false
			}
		}
	}

	return diag, nil
}

// CleanupOrphans deletes only those requested FUSE Pods in ack-csi-fuse that pass
// all 4 live fail-closed safety gates. It never deletes Workspace Pods.
func (o *Observer) CleanupOrphans(ctx context.Context, podNames []string) (*OrphanCleanupResponse, error) {
	if len(podNames) == 0 {
		return &OrphanCleanupResponse{Results: []OrphanCleanupItemResult{}}, nil
	}
	snap, err := o.collectSnapshot(ctx)
	if err != nil {
		return nil, err
	}

	fuseByName := make(map[string]corev1.Pod, len(snap.fusePods))
	for _, p := range snap.fusePods {
		fuseByName[p.Name] = p
	}

	results := make([]OrphanCleanupItemResult, 0, len(podNames))
	seen := make(map[string]struct{}, len(podNames))
	for _, name := range podNames {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}

		pod, exists := fuseByName[name]
		if !exists {
			results = append(results, OrphanCleanupItemResult{
				PodName: name,
				Deleted: false,
				Reason:  "Pod not found in namespace " + o.cfg.FuseNamespace,
			})
			if o.metrics != nil {
				o.metrics.OrphanCleanupsTotal.WithLabelValues("rejected").Inc()
			}
			continue
		}
		if pod.DeletionTimestamp != nil {
			results = append(results, OrphanCleanupItemResult{
				PodName: name,
				Deleted: false,
				Reason:  "Pod is already terminating",
			})
			if o.metrics != nil {
				o.metrics.OrphanCleanupsTotal.WithLabelValues("rejected").Inc()
			}
			continue
		}

		pvName, volHandle := o.resolveFusePodPV(&pod, snap)
		if o.isCanaryPV(pvName, snap) {
			results = append(results, OrphanCleanupItemResult{
				PodName: name,
				Deleted: false,
				Reason:  "Canary FUSE Pod cannot be deleted",
			})
			if o.metrics != nil {
				o.metrics.OrphanCleanupsTotal.WithLabelValues("rejected").Inc()
			}
			continue
		}
		if pvName != "" && len(snap.vasByPV[pvName]) > 0 {
			results = append(results, OrphanCleanupItemResult{
				PodName: name,
				Deleted: false,
				Reason:  "VolumeAttachment still exists for PV " + pvName,
			})
			if o.metrics != nil {
				o.metrics.OrphanCleanupsTotal.WithLabelValues("rejected").Inc()
			}
			continue
		}
		if pvName != "" && len(snap.activeWSByPV[pvName]) > 0 {
			results = append(results, OrphanCleanupItemResult{
				PodName: name,
				Deleted: false,
				Reason:  "Active Workspace Pod still mounts PV " + pvName,
			})
			if o.metrics != nil {
				o.metrics.OrphanCleanupsTotal.WithLabelValues("rejected").Inc()
			}
			continue
		}

		var wsPtr *aiv1alpha1.Workspace
		if pvName != "" {
			if pvcKey, ok := snap.pvToPVC[pvName]; ok {
				if ws, found := snap.wsByPVC[pvcKey]; found {
					wsCopy := ws
					wsPtr = &wsCopy
					if !ws.Spec.Stopped && ws.Status.Phase != aiv1alpha1.WorkspaceStopped && ws.Status.Phase != aiv1alpha1.WorkspaceSleeping {
						results = append(results, OrphanCleanupItemResult{
							PodName: name,
							Deleted: false,
							Reason:  fmt.Sprintf("Workspace %s/%s is active (%s)", ws.Namespace, ws.Name, ws.Status.Phase),
						})
						if o.metrics != nil {
							o.metrics.OrphanCleanupsTotal.WithLabelValues("rejected").Inc()
						}
						continue
					}
				}
			}
		}

		uid := string(pod.UID)
		if uid == "" {
			uid = pod.Name
		}
		firstSeen := o.recordOrphanFirstSeen(uid, snap.now)
		orphan := o.evaluateOrphan(ctx, &pod, pvName, volHandle, wsPtr, snap.now.Sub(firstSeen))
		if !orphan.Cleanable {
			results = append(results, OrphanCleanupItemResult{
				PodName: name,
				Deleted: false,
				Reason:  orphan.BlockedReason,
			})
			if o.metrics != nil {
				o.metrics.OrphanCleanupsTotal.WithLabelValues("rejected").Inc()
			}
			continue
		}

		// Strictly delete ONLY inside FuseNamespace (ack-csi-fuse).
		target := pod.DeepCopy()
		target.Namespace = o.cfg.FuseNamespace
		if delErr := o.client.Delete(ctx, target); delErr != nil {
			results = append(results, OrphanCleanupItemResult{
				PodName: name,
				Deleted: false,
				Reason:  "delete failed: " + delErr.Error(),
			})
			if o.metrics != nil {
				o.metrics.OrphanCleanupsTotal.WithLabelValues("error").Inc()
			}
			continue
		}
		results = append(results, OrphanCleanupItemResult{
			PodName: name,
			Deleted: true,
			Reason:  "deleted after passing all 4 safety gates",
		})
		if o.metrics != nil {
			o.metrics.OrphanCleanupsTotal.WithLabelValues("deleted").Inc()
		}
	}

	return &OrphanCleanupResponse{Results: results}, nil
}

func inspectPodHealth(pod *corev1.Pod) (ready bool, oom bool, restarts int32, reason string) {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
			ready = true
			break
		}
	}
	for _, cs := range pod.Status.ContainerStatuses {
		restarts += cs.RestartCount
		if cs.LastTerminationState.Terminated != nil {
			r := cs.LastTerminationState.Terminated.Reason
			if r == "OOMKilled" || cs.LastTerminationState.Terminated.ExitCode == 137 {
				oom = true
			}
			if reason == "" && r != "" {
				reason = r
			}
		}
		if cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
			reason = cs.State.Waiting.Reason
		} else if cs.State.Terminated != nil {
			if cs.State.Terminated.Reason == "OOMKilled" || cs.State.Terminated.ExitCode == 137 {
				oom = true
			}
			if cs.State.Terminated.Reason != "" {
				reason = cs.State.Terminated.Reason
			}
		}
	}
	if reason == "" {
		reason = string(pod.Status.Phase)
	}
	return ready, oom, restarts, reason
}
