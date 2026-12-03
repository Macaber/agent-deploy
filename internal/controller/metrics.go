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

package controller

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	aiv1alpha1 "github.com/example/workspace-operator/api/v1alpha1"
)

// phaseLabelUnknown is used for Workspaces whose Phase has not been set yet.
const phaseLabelUnknown = "Unknown"

// Reconcile path labels for workspace_reconcile_by_path_duration_seconds.
const (
	reconcilePathIdleShortCircuit = "idle_short_circuit"
	reconcilePathSteady           = "steady"
	reconcilePathFull             = "full"
	reconcilePathDelete           = "delete"
)

// Reconcile stage labels for workspace_reconcile_stage_duration_seconds and
// workspace_reconcile_errors_total.
const (
	reconcileStageFetch        = "fetch"
	reconcileStageFinalizer    = "finalizer"
	reconcileStageInitStatus   = "init_status"
	reconcileStageOALabel      = "oa_label"
	reconcileStageShortCircuit = "short_circuit"
	reconcileStagePVC          = "pvc"
	reconcileStageDeployment   = "deployment"
	reconcileStageService      = "service"
	reconcileStageIngress      = "ingress"
	reconcileStageNetpol       = "netpol"
	reconcileStageStatus       = "status"
)

// Fast-path counter labels for workspace_reconcile_fastpath_total.
const (
	fastpathIdleShortCircuit = "idle_short_circuit"
	fastpathSpecHashHit      = "spec_hash_hit"
	fastpathSpecHashMiss     = "spec_hash_miss"
	fastpathUnifiedGateway   = "unified_gateway_skip"
	fastpathLegacyIngress    = "legacy_ingress"
)

// Stuck Starting thresholds and migration mode labels.
const (
	stuckThreshold2m = "2m"
	stuckThreshold5m = "5m"

	runAsUserModeRoot    = "root"
	runAsUserModeNonRoot = "nonroot"
	runAsUserModeUnknown = "unknown"

	ingressModeUnified = "unified_gateway"
	ingressModeLegacy  = "legacy"

	proxyResultOK               = "ok"
	proxyResultError            = "error"
	proxyResultSelf             = "self"
	proxyResultMethodNotAllowed = "method_not_allowed"

	broadcastSourceConfigMap = "configmap"
	broadcastSourceNetpol    = "netpol"

	maxTrackedStartupDuration = 30 * time.Minute
)

// defaultActiveInstancesSyncInterval is how often the workspace_active_instances
// gauge is rebuilt from a cluster-wide Workspace list when the reconciler runs
// as a manager Runnable. Per-reconcile updates keep it fresh in between.
const defaultActiveInstancesSyncInterval = 15 * time.Minute

var (
	// workspaceReconcileDuration observes the wall time of each full Workspace
	// reconciliation, including all child resources (PVC, Deployment, Service,
	// Ingress, NetworkPolicy) and the status update.
	workspaceReconcileDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name: "workspace_reconcile_duration_seconds",
		Help: "Wall time in seconds of a full Workspace reconciliation (all child resources plus status update).",
		Buckets: []float64{
			0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60,
		},
	})

	// workspaceReconcileByPathDuration breaks down reconciliation duration by
	// execution path so fast idle short-circuits do not mask slow full reconciles.
	workspaceReconcileByPathDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "workspace_reconcile_by_path_duration_seconds",
		Help: "Wall time in seconds of a Workspace reconciliation partitioned by execution path.",
		Buckets: []float64{
			0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60,
		},
	}, []string{"path"})

	// workspaceReconcileStageDuration breaks down reconciliation wall time by
	// child resource stage to pinpoint latency bottlenecks.
	workspaceReconcileStageDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "workspace_reconcile_stage_duration_seconds",
		Help: "Wall time in seconds spent in each reconciliation stage.",
		Buckets: []float64{
			0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30,
		},
	}, []string{"stage"})

	// workspaceReconcileErrorsTotal counts reconciliation errors by stage.
	workspaceReconcileErrorsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "workspace_reconcile_errors_total",
		Help: "Total number of Workspace reconciliation errors partitioned by stage.",
	}, []string{"stage"})

	// workspaceReconcileFastpathTotal tracks hits/misses on scale optimizations.
	workspaceReconcileFastpathTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "workspace_reconcile_fastpath_total",
		Help: "Total number of Workspace reconciliation fast-path hits and misses.",
	}, []string{"kind"})

	// workspaceStartupDuration observes end-to-end startup latency when a
	// Workspace transitions from a non-Running phase into Running.
	workspaceStartupDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name: "workspace_startup_duration_seconds",
		Help: "Observed time in seconds for a Workspace to reach Phase Running.",
		Buckets: []float64{
			1, 2, 5, 10, 20, 30, 60, 120, 180, 300, 600,
		},
	})

	// workspaceStuckStartingInstances counts Workspaces stuck in Pending or
	// Starting beyond SLO thresholds (2m, 5m).
	workspaceStuckStartingInstances = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "workspace_stuck_starting_instances",
		Help: "Number of Workspaces currently stuck in Pending or Starting longer than the threshold.",
	}, []string{"threshold"})

	// workspaceActiveInstances tracks how many Workspaces the controller manages
	// in each status Phase so dashboards can show the fleet water level.
	workspaceActiveInstances = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "workspace_active_instances",
		Help: "Number of Workspace instances managed by the controller, grouped by status Phase.",
	}, []string{"phase"})

	// workspaceInstancesByNamespace tracks Workspace counts by namespace and Phase
	// so dashboards can match single-namespace portal views.
	workspaceInstancesByNamespace = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "workspace_instances_by_namespace",
		Help: "Number of Workspace instances managed by the controller, grouped by namespace and status Phase.",
	}, []string{"namespace", "phase"})

	// workspaceRunAsUserInstances tracks non-root migration progress across the fleet.
	workspaceRunAsUserInstances = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "workspace_runasuser_instances",
		Help: "Number of Workspace instances grouped by observed RunAsUser mode (root, nonroot, unknown).",
	}, []string{"mode"})

	// workspaceIngressModeInstances tracks unified-gateway vs legacy Ingress adoption.
	workspaceIngressModeInstances = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "workspace_ingress_mode_instances",
		Help: "Number of Workspace instances grouped by Ingress routing mode (unified_gateway, legacy).",
	}, []string{"mode"})

	// workspaceEgressBroadcastEnqueuedTotal counts Workspaces enqueued by shared
	// egress ConfigMap or NetworkPolicy watch broadcasts.
	workspaceEgressBroadcastEnqueuedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "workspace_egress_broadcast_enqueued_total",
		Help: "Total number of Workspace reconcile requests enqueued by egress watch broadcasts.",
	}, []string{"source"})

	// workspaceEgressProxyCheckErrorsTotal counts failed requireLoadedProxy checks.
	workspaceEgressProxyCheckErrorsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "workspace_egress_proxy_check_errors_total",
		Help: "Total number of failed egress proxy readiness/revision checks.",
	})

	// workspaceMetricsSyncLastSuccess records the Unix timestamp of the last
	// successful cluster-wide active instances sync.
	workspaceMetricsSyncLastSuccess = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "workspace_metrics_sync_last_success_timestamp_seconds",
		Help: "Unix timestamp in seconds of the last successful workspace active instances sync.",
	})

	// workspaceMetricsSyncDuration observes the duration of syncActiveInstances.
	workspaceMetricsSyncDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name: "workspace_metrics_sync_duration_seconds",
		Help: "Wall time in seconds of the periodic cluster-wide Workspace metrics sync.",
		Buckets: []float64{
			0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30,
		},
	})

	// workspaceMetricsSyncErrorsTotal counts failed syncActiveInstances list calls.
	workspaceMetricsSyncErrorsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "workspace_metrics_sync_errors_total",
		Help: "Total number of failed periodic cluster-wide Workspace metrics syncs.",
	})

	// workspaceCacheSynced indicates whether the manager's informer caches have synced.
	workspaceCacheSynced = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "workspace_cache_synced",
		Help: "Whether the controller manager informer caches have finished initial sync (1 = synced, 0 = syncing).",
	})

	// workspaceMetricsProxyRequestsTotal counts standby-to-leader /metrics proxy outcomes.
	workspaceMetricsProxyRequestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "workspace_metrics_proxy_requests_total",
		Help: "Total number of standby-to-leader /metrics proxy requests handled, by result.",
	}, []string{"result"})

	// workspaceMetricsProxyDuration observes latency of standby-to-leader /metrics proxying.
	workspaceMetricsProxyDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name: "workspace_metrics_proxy_duration_seconds",
		Help: "Latency in seconds of standby-to-leader /metrics proxy handling.",
		Buckets: []float64{
			0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5,
		},
	})

	// The gauges below are unlabelled convenience series derived from the same
	// tracker as workspace_active_instances. They exist so "how many workspaces
	// are there in total / currently Running / at peak, and when" can be read
	// (and alerted on) without aggregation or `phase` selector typos. They are
	// updated from the exact same code path as the labelled gauge, so they can
	// never disagree with it.

	// workspaceTotalInstances is the number of Workspaces the controller tracks
	// right now, across every Phase. It always equals
	// sum(workspace_active_instances).
	workspaceTotalInstances = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "workspace_total_instances",
		Help: "Number of Workspace instances currently managed by the controller (all Phases).",
	})

	// workspaceRunningInstances is the number of Workspaces in Phase Running
	// right now. It always equals workspace_active_instances{phase="Running"}.
	workspaceRunningInstances = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "workspace_running_instances",
		Help: "Number of Workspace instances currently in status Phase Running.",
	})

	// workspaceRunningPeakInstances is the high-water mark of concurrent
	// Running Workspaces observed by THIS manager process. It is monotonic until
	// the process restarts (leader failover included), which is what makes it
	// more accurate than max_over_time(): every phase change is observed, not
	// just the values sampled at scrape time. For a peak limited to a query
	// window use max_over_time(workspace_running_instances[$__range]) instead.
	workspaceRunningPeakInstances = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "workspace_running_peak_instances",
		Help: "High-water mark of concurrently Running Workspaces since this manager process started.",
	})

	// workspaceRunningPeakTimestamp records when the current peak was first
	// reached, so "when did we peak?" does not need a second data source.
	// Prometheus cannot recover the time of a max from max_over_time().
	workspaceRunningPeakTimestamp = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "workspace_running_peak_timestamp_seconds",
		Help: "Unix timestamp at which workspace_running_peak_instances was first reached.",
	})
)

// allWorkspaceMetricPhases lists every WorkspacePhase that always has a time
// series, even at zero, so Grafana stacked panels never leave gaps. Failed is
// deliberately absent: nothing in this controller assigns it (reconcile errors
// are surfaced by controller_runtime_reconcile_errors_total instead), so a
// series here would render a permanently-zero line.
var allWorkspaceMetricPhases = []aiv1alpha1.WorkspacePhase{
	aiv1alpha1.WorkspacePending,
	aiv1alpha1.WorkspaceStarting,
	aiv1alpha1.WorkspaceRunning,
	aiv1alpha1.WorkspaceSleeping,
	aiv1alpha1.WorkspaceStopped,
}

var registerWorkspaceMetricsOnce sync.Once

// registerWorkspaceMetrics registers the Workspace observability metrics with the
// controller-runtime metrics registry (exposed on the manager metrics endpoint).
// Safe to call multiple times; registration happens exactly once per process.
// Reconcile errors are also surfaced by controller_runtime_reconcile_errors_total{controller="workspace"}.
func registerWorkspaceMetrics() {
	registerWorkspaceMetricsOnce.Do(func() {
		metrics.Registry.MustRegister(
			workspaceReconcileDuration,
			workspaceReconcileByPathDuration,
			workspaceReconcileStageDuration,
			workspaceReconcileErrorsTotal,
			workspaceReconcileFastpathTotal,
			workspaceStartupDuration,
			workspaceStuckStartingInstances,
			workspaceActiveInstances,
			workspaceInstancesByNamespace,
			workspaceRunAsUserInstances,
			workspaceIngressModeInstances,
			workspaceEgressBroadcastEnqueuedTotal,
			workspaceEgressProxyCheckErrorsTotal,
			workspaceMetricsSyncLastSuccess,
			workspaceMetricsSyncDuration,
			workspaceMetricsSyncErrorsTotal,
			workspaceCacheSynced,
			workspaceMetricsProxyRequestsTotal,
			workspaceMetricsProxyDuration,
			workspaceTotalInstances,
			workspaceRunningInstances,
			workspaceRunningPeakInstances,
			workspaceRunningPeakTimestamp,
		)
		// Publish zero-valued series for every phase so dashboards render
		// before the first reconcile produces data.
		zeroWorkspacePhaseSeries()
	})
}

// SetCacheSynced updates the workspace_cache_synced gauge.
func SetCacheSynced(synced bool) {
	registerWorkspaceMetrics()
	if synced {
		workspaceCacheSynced.Set(1)
		return
	}
	workspaceCacheSynced.Set(0)
}

// workspacePhases is the process-wide tracker backing workspace_active_instances.
// Reconciles update it on completion; the periodic sync runnable rebuilds it from
// the cluster to correct drift (missed deletes, error paths, HA failover).
var workspacePhases = newWorkspacePhaseTracker()

// workspacePhaseTracker maintains the per-Workspace phase map and keeps the
// workspace_active_instances gauge in sync incrementally (O(1) per reconcile).
// It also maintains the derived unlabelled gauges (total / running / running
// peak), per-namespace phase counts, and Pending/Starting dwell tracking.
type workspacePhaseTracker struct {
	mu     sync.Mutex
	phases map[types.NamespacedName]aiv1alpha1.WorkspacePhase
	// byNamespace tracks how many Workspaces are known in each namespace so
	// maybeDeleteSharedNetworkPolicy can short-circuit in O(1) during bulk deletes.
	byNamespace map[string]int
	// knownNamespaces tracks namespaces that currently have series published in
	// workspace_instances_by_namespace so empty namespaces can be cleaned up.
	knownNamespaces map[string]struct{}
	// startingSince records when a Workspace entered Pending/Starting so startup
	// latency and stuck-starting counts can be computed without APIServer reads.
	startingSince map[types.NamespacedName]time.Time
	// running is the number of entries currently in Phase Running. Kept as a
	// counter so per-reconcile updates stay O(1) instead of recounting the map.
	running int
	// peakRunning is the highest `running` value seen by this process, and
	// peakAt is when it was first reached (zero until the first peak).
	peakRunning int
	peakAt      time.Time
	// now is the clock used to stamp peakAt; nil means time.Now (set by the
	// constructor, overridable in tests).
	now func() time.Time
}

func newWorkspacePhaseTracker() *workspacePhaseTracker {
	return &workspacePhaseTracker{
		phases:          make(map[types.NamespacedName]aiv1alpha1.WorkspacePhase),
		byNamespace:     make(map[string]int),
		knownNamespaces: make(map[string]struct{}),
		startingSince:   make(map[types.NamespacedName]time.Time),
		now:             time.Now,
	}
}

// clock returns the tracker clock, tolerating a zero-value tracker in tests.
func (t *workspacePhaseTracker) clock() time.Time {
	if t.now == nil {
		return time.Now()
	}
	return t.now()
}

func (t *workspacePhaseTracker) ensureMapsLocked() {
	if t.phases == nil {
		t.phases = make(map[types.NamespacedName]aiv1alpha1.WorkspacePhase)
	}
	if t.byNamespace == nil {
		t.byNamespace = make(map[string]int)
	}
	if t.knownNamespaces == nil {
		t.knownNamespaces = make(map[string]struct{})
	}
	if t.startingSince == nil {
		t.startingSince = make(map[types.NamespacedName]time.Time)
	}
}

func isStartingPhase(phase aiv1alpha1.WorkspacePhase) bool {
	return phase == aiv1alpha1.WorkspacePending || phase == aiv1alpha1.WorkspaceStarting
}

// set records the phase for one Workspace and refreshes only the affected gauge
// series. This runs at the tail of every reconcile, so it must stay O(1): a full
// recompute here would turn a fleet-wide sweep into O(N^2).
func (t *workspacePhaseTracker) set(key types.NamespacedName, phase aiv1alpha1.WorkspacePhase) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ensureMapsLocked()

	now := t.clock()
	newLabel := phaseMetricLabel(phase)
	if previous, ok := t.phases[key]; ok {
		if previous == phase {
			return
		}
		prevLabel := phaseMetricLabel(previous)
		workspaceActiveInstances.WithLabelValues(prevLabel).Dec()
		workspaceInstancesByNamespace.WithLabelValues(key.Namespace, prevLabel).Dec()
		if previous == aiv1alpha1.WorkspaceRunning {
			t.running--
		}
	} else {
		workspaceTotalInstances.Inc()
		t.byNamespace[key.Namespace]++
		if _, seenNS := t.knownNamespaces[key.Namespace]; !seenNS {
			t.knownNamespaces[key.Namespace] = struct{}{}
			zeroNamespacePhaseSeries(key.Namespace)
		}
	}
	t.phases[key] = phase
	workspaceActiveInstances.WithLabelValues(newLabel).Inc()
	workspaceInstancesByNamespace.WithLabelValues(key.Namespace, newLabel).Inc()
	if phase == aiv1alpha1.WorkspaceRunning {
		t.running++
	}
	if isStartingPhase(phase) {
		if _, exists := t.startingSince[key]; !exists {
			t.startingSince[key] = now
		}
	} else {
		delete(t.startingSince, key)
	}
	t.publishDerivedLocked()
}

// observeRunningTransition measures startup duration when a Workspace moves into
// Running from a non-Running phase. Must be called before set(..., Running) so
// any in-memory startingSince timestamp is still present.
func (t *workspacePhaseTracker) observeRunningTransition(
	key types.NamespacedName,
	lastActiveTime *metav1.Time,
	creationTime time.Time,
) {
	t.mu.Lock()
	now := t.clock()
	since, ok := t.startingSince[key]
	if ok {
		delete(t.startingSince, key)
	}
	t.mu.Unlock()

	if !ok {
		switch {
		case lastActiveTime != nil && !lastActiveTime.IsZero():
			since = lastActiveTime.Time
		case !creationTime.IsZero():
			since = creationTime
		default:
			return
		}
	}
	elapsed := now.Sub(since)
	if elapsed > 0 && elapsed <= maxTrackedStartupDuration {
		workspaceStartupDuration.Observe(elapsed.Seconds())
	}
}

// unset removes one Workspace and decrements only its phase series.
func (t *workspacePhaseTracker) unset(key types.NamespacedName) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ensureMapsLocked()
	previous, ok := t.phases[key]
	if !ok {
		return
	}
	delete(t.phases, key)
	delete(t.startingSince, key)
	prevLabel := phaseMetricLabel(previous)
	if remaining := t.byNamespace[key.Namespace] - 1; remaining <= 0 {
		delete(t.byNamespace, key.Namespace)
		delete(t.knownNamespaces, key.Namespace)
		workspaceInstancesByNamespace.DeletePartialMatch(prometheus.Labels{"namespace": key.Namespace})
	} else {
		t.byNamespace[key.Namespace] = remaining
		workspaceInstancesByNamespace.WithLabelValues(key.Namespace, prevLabel).Dec()
	}
	workspaceTotalInstances.Dec()
	workspaceActiveInstances.WithLabelValues(prevLabel).Dec()
	if previous == aiv1alpha1.WorkspaceRunning {
		t.running--
	}
	t.publishDerivedLocked()
}

// countInNamespaceExcluding returns the number of tracked Workspaces in namespace
// excluding the given key (even if it has not been removed yet).
func (t *workspacePhaseTracker) countInNamespaceExcluding(namespace string, exclude types.NamespacedName) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := t.byNamespace[namespace]
	if exclude.Namespace == namespace {
		if _, ok := t.phases[exclude]; ok && n > 0 {
			n--
		}
	}
	return n
}

// len returns the number of tracked Workspaces (used by tests).
func (t *workspacePhaseTracker) len() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.phases)
}

// resetAll replaces the tracked Workspaces with the given snapshot and rebuilds
// every series from it. This is the low-frequency path (periodic resync, tests);
// per-reconcile changes go through set/unset and stay O(1).
func (t *workspacePhaseTracker) resetAll(phases map[types.NamespacedName]aiv1alpha1.WorkspacePhase) {
	t.resetAllWithStartHints(phases, nil)
}

// resetAllWithStartHints replaces the tracked Workspaces with the given snapshot,
// preserves or seeds Pending/Starting start timestamps from startHints, and
// refreshes stuck-starting gauges.
func (t *workspacePhaseTracker) resetAllWithStartHints(
	phases map[types.NamespacedName]aiv1alpha1.WorkspacePhase,
	startHints map[types.NamespacedName]time.Time,
) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ensureMapsLocked()

	now := t.clock()
	oldNamespaces := t.knownNamespaces
	oldStarting := t.startingSince

	t.phases = phases
	byNS := make(map[string]int)
	counts := make(map[string]int, len(phases))
	nsPhaseCounts := make(map[string]map[string]int)
	newNamespaces := make(map[string]struct{})
	newStarting := make(map[types.NamespacedName]time.Time)

	for key, phase := range phases {
		label := phaseMetricLabel(phase)
		counts[label]++
		byNS[key.Namespace]++
		newNamespaces[key.Namespace] = struct{}{}
		nsMap := nsPhaseCounts[key.Namespace]
		if nsMap == nil {
			nsMap = make(map[string]int, len(allWorkspaceMetricPhases)+1)
			nsPhaseCounts[key.Namespace] = nsMap
		}
		nsMap[label]++

		if isStartingPhase(phase) {
			if prevSince, ok := oldStarting[key]; ok {
				newStarting[key] = prevSince
			} else if hint, ok := startHints[key]; ok && !hint.IsZero() {
				newStarting[key] = hint
			} else {
				newStarting[key] = now
			}
		}
	}

	for ns := range oldNamespaces {
		if _, exists := newNamespaces[ns]; !exists {
			workspaceInstancesByNamespace.DeletePartialMatch(prometheus.Labels{"namespace": ns})
		}
	}

	t.byNamespace = byNS
	t.knownNamespaces = newNamespaces
	t.startingSince = newStarting

	for _, phase := range allWorkspaceMetricPhases {
		workspaceActiveInstances.WithLabelValues(string(phase)).Set(float64(counts[string(phase)]))
	}
	workspaceActiveInstances.WithLabelValues(phaseLabelUnknown).Set(float64(counts[phaseLabelUnknown]))

	for ns, nsMap := range nsPhaseCounts {
		for _, phase := range allWorkspaceMetricPhases {
			workspaceInstancesByNamespace.WithLabelValues(ns, string(phase)).Set(float64(nsMap[string(phase)]))
		}
		workspaceInstancesByNamespace.WithLabelValues(ns, phaseLabelUnknown).Set(float64(nsMap[phaseLabelUnknown]))
	}

	workspaceTotalInstances.Set(float64(len(phases)))
	t.running = counts[string(aiv1alpha1.WorkspaceRunning)]
	t.publishDerivedLocked()
	t.refreshStuckStartingLocked(now)
}

// refreshStuckStarting updates workspace_stuck_starting_instances from the
// in-memory startingSince map (O(currently starting instances), 0 API calls).
func (t *workspacePhaseTracker) refreshStuckStarting() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.refreshStuckStartingLocked(t.clock())
}

func (t *workspacePhaseTracker) refreshStuckStartingLocked(now time.Time) {
	var stuck2m, stuck5m int
	for _, since := range t.startingSince {
		age := now.Sub(since)
		if age >= 2*time.Minute {
			stuck2m++
		}
		if age >= 5*time.Minute {
			stuck5m++
		}
	}
	workspaceStuckStartingInstances.WithLabelValues(stuckThreshold2m).Set(float64(stuck2m))
	workspaceStuckStartingInstances.WithLabelValues(stuckThreshold5m).Set(float64(stuck5m))
}

// publishDerivedLocked publishes the unlabelled total/running gauges and folds
// the current Running count into the high-water mark. Callers must hold t.mu.
func (t *workspacePhaseTracker) publishDerivedLocked() {
	workspaceRunningInstances.Set(float64(t.running))
	// The peak is deliberately NOT reset by resetAll(): a resync (or an HA
	// failover replay) must not erase the water mark already observed.
	if t.running > t.peakRunning {
		t.peakRunning = t.running
		t.peakAt = t.clock()
		workspaceRunningPeakInstances.Set(float64(t.peakRunning))
		workspaceRunningPeakTimestamp.Set(float64(t.peakAt.Unix()))
	}
}

func setMigrationModeMetrics(runAsRoot, runAsNonRoot, runAsUnknown, unifiedGW, legacyIngress int) {
	workspaceRunAsUserInstances.WithLabelValues(runAsUserModeRoot).Set(float64(runAsRoot))
	workspaceRunAsUserInstances.WithLabelValues(runAsUserModeNonRoot).Set(float64(runAsNonRoot))
	workspaceRunAsUserInstances.WithLabelValues(runAsUserModeUnknown).Set(float64(runAsUnknown))
	workspaceIngressModeInstances.WithLabelValues(ingressModeUnified).Set(float64(unifiedGW))
	workspaceIngressModeInstances.WithLabelValues(ingressModeLegacy).Set(float64(legacyIngress))
}

func zeroNamespacePhaseSeries(namespace string) {
	for _, phase := range allWorkspaceMetricPhases {
		workspaceInstancesByNamespace.WithLabelValues(namespace, string(phase)).Set(0)
	}
	workspaceInstancesByNamespace.WithLabelValues(namespace, phaseLabelUnknown).Set(0)
}

// zeroWorkspacePhaseSeries publishes zero-valued series for every phase so
// dashboards render zeros instead of gaps before the first reconcile.
func zeroWorkspacePhaseSeries() {
	for _, phase := range allWorkspaceMetricPhases {
		workspaceActiveInstances.WithLabelValues(string(phase)).Set(0)
	}
	workspaceActiveInstances.WithLabelValues(phaseLabelUnknown).Set(0)
	workspaceStuckStartingInstances.WithLabelValues(stuckThreshold2m).Set(0)
	workspaceStuckStartingInstances.WithLabelValues(stuckThreshold5m).Set(0)
	setMigrationModeMetrics(0, 0, 0, 0, 0)
	workspaceTotalInstances.Set(0)
	workspaceRunningInstances.Set(0)
	workspaceRunningPeakInstances.Set(0)
	workspaceRunningPeakTimestamp.Set(0)
}

// phaseMetricLabel maps a WorkspacePhase to its gauge label value.
func phaseMetricLabel(phase aiv1alpha1.WorkspacePhase) string {
	if phase == "" {
		return phaseLabelUnknown
	}
	return string(phase)
}
