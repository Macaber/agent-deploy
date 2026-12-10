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
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// Metrics owns all low-cardinality Prometheus collectors exported by oss-watchdog.
type Metrics struct {
	Registry *prometheus.Registry

	CSIControllerReady   prometheus.Gauge
	CSIControllerDesired prometheus.Gauge
	CSIPluginReady       prometheus.Gauge
	CSIPluginDesired     prometheus.Gauge

	FusePodsTotal        *prometheus.GaugeVec
	FusePodsByNode       *prometheus.GaugeVec
	FakeRunningCount     prometheus.Gauge
	OrphanFusePods       prometheus.Gauge
	OrphanFuseCleanable  prometheus.Gauge
	VolumeAttachStuck    *prometheus.GaugeVec
	FuseLogErrorsTotal   *prometheus.CounterVec
	ReconcileDuration    prometheus.Histogram
	ReconcileErrorsTotal prometheus.Counter
	OrphanCleanupsTotal  *prometheus.CounterVec
	FusePodWorkspaceInfo *prometheus.GaugeVec

	CanarySuccess              prometheus.Gauge
	CanaryConsecutiveFailures  prometheus.Gauge
	CanaryLastSuccessTimestamp prometheus.Gauge
	CanaryRunsTotal            *prometheus.CounterVec
	CanaryStepDuration         *prometheus.HistogramVec

	mu          sync.Mutex
	consecFails float64
}

// NewMetrics creates and registers all oss-watchdog metrics on an isolated Prometheus registry.
func NewMetrics() *Metrics {
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	m := &Metrics{
		Registry: reg,
		CSIControllerReady: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "oss_watchdog_csi_controller_ready_replicas",
			Help: "Number of Ready replicas observed on csi-controller-oss Deployment.",
		}),
		CSIControllerDesired: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "oss_watchdog_csi_controller_desired_replicas",
			Help: "Number of desired replicas on csi-controller-oss Deployment.",
		}),
		CSIPluginReady: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "oss_watchdog_csi_plugin_ready_nodes",
			Help: "Number of Ready node pods observed on csi-plugin-oss DaemonSet.",
		}),
		CSIPluginDesired: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "oss_watchdog_csi_plugin_desired_nodes",
			Help: "Number of desired node pods on csi-plugin-oss DaemonSet.",
		}),
		FusePodsTotal: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "oss_watchdog_fuse_pods_total",
			Help: "Current count of ossfs FUSE Pods in ack-csi-fuse partitioned by health phase.",
		}, []string{"phase"}),
		FusePodsByNode: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "oss_watchdog_fuse_pods_by_node",
			Help: "Current count of ossfs FUSE Pods per node partitioned by health state (healthy/unhealthy).",
		}, []string{"node", "state"}),
		FakeRunningCount: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "oss_watchdog_fake_running_workspaces",
			Help: "Number of Running Workspaces whose mapped ossfs FUSE Pod is missing, NotReady, or OOMKilled.",
		}),
		OrphanFusePods: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "oss_watchdog_orphan_fuse_pods",
			Help: "Number of orphan FUSE Pods in ack-csi-fuse with no active VolumeAttachment or Workspace Pod.",
		}),
		OrphanFuseCleanable: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "oss_watchdog_orphan_fuse_pods_cleanable",
			Help: "Number of orphan FUSE Pods passing all fail-closed cleanup gates (including idle Prometheus traffic).",
		}),
		VolumeAttachStuck: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "oss_watchdog_volume_attachments_stuck",
			Help: "Number of OSS VolumeAttachments stuck attaching or detaching past threshold.",
		}, []string{"direction"}),
		FuseLogErrorsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "oss_watchdog_fuse_log_errors_total",
			Help: "Classified ossfs/CSI error occurrences observed in unhealthy FUSE Pod logs.",
		}, []string{"category"}),
		ReconcileDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "oss_watchdog_reconcile_duration_seconds",
			Help:    "Wall time of a single oss-watchdog state reconciliation cycle.",
			Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
		}),
		ReconcileErrorsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "oss_watchdog_reconcile_errors_total",
			Help: "Total number of failed oss-watchdog state reconciliation cycles.",
		}),
		OrphanCleanupsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "oss_watchdog_orphan_cleanups_total",
			Help: "Total orphan FUSE Pod cleanup attempts by outcome (deleted, rejected, error).",
		}, []string{"result"}),
		FusePodWorkspaceInfo: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "oss_fuse_pod_workspace_info",
			Help: "Active FUSE Pod to Workspace mapping (1 while alive) for joining cAdvisor Top-K noisy-neighbor queries.",
		}, []string{"pod", "workspace", "workspace_namespace", "node"}),
		CanarySuccess: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "oss_canary_success",
			Help: "Result of the latest end-to-end FUSE -> OSS sync canary probe (1 = success, 0 = failure).",
		}),
		CanaryConsecutiveFailures: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "oss_canary_consecutive_failures",
			Help: "Number of consecutive failed end-to-end OSS sync canary probes.",
		}),
		CanaryLastSuccessTimestamp: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "oss_canary_last_success_timestamp_seconds",
			Help: "Unix timestamp (seconds) of the last successful end-to-end OSS sync canary probe.",
		}),
		CanaryRunsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "oss_canary_runs_total",
			Help: "Total end-to-end OSS sync canary runs by trigger and result.",
		}, []string{"trigger", "result"}),
		CanaryStepDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "oss_canary_step_duration_seconds",
			Help:    "Duration in seconds of each OSS sync canary step phase (write/verify/cleanup).",
			Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30},
		}, []string{"step", "phase"}),
	}

	reg.MustRegister(
		m.CSIControllerReady,
		m.CSIControllerDesired,
		m.CSIPluginReady,
		m.CSIPluginDesired,
		m.FusePodsTotal,
		m.FusePodsByNode,
		m.FakeRunningCount,
		m.OrphanFusePods,
		m.OrphanFuseCleanable,
		m.VolumeAttachStuck,
		m.FuseLogErrorsTotal,
		m.ReconcileDuration,
		m.ReconcileErrorsTotal,
		m.OrphanCleanupsTotal,
		m.FusePodWorkspaceInfo,
		m.CanarySuccess,
		m.CanaryConsecutiveFailures,
		m.CanaryLastSuccessTimestamp,
		m.CanaryRunsTotal,
		m.CanaryStepDuration,
	)
	return m
}

// ObserveCanary updates canary success/failure metrics after a probe run.
func (m *Metrics) ObserveCanary(res *CanaryResult) {
	if m == nil || res == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if res.Success {
		m.CanarySuccess.Set(1)
		m.consecFails = 0
		m.CanaryConsecutiveFailures.Set(0)
		m.CanaryLastSuccessTimestamp.Set(float64(res.FinishedAt.Unix()))
		m.CanaryRunsTotal.WithLabelValues(res.Trigger, "success").Inc()
	} else {
		m.CanarySuccess.Set(0)
		m.consecFails++
		m.CanaryConsecutiveFailures.Set(m.consecFails)
		m.CanaryRunsTotal.WithLabelValues(res.Trigger, "failure").Inc()
	}
}
