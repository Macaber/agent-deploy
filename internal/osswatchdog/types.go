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

import "time"

// ComponentHealth summarizes the availability of a CSI control-plane or node-plane workload.
type ComponentHealth struct {
	Name      string   `json:"name"`
	Namespace string   `json:"namespace"`
	Desired   int32    `json:"desired"`
	Ready     int32    `json:"ready"`
	Available int32    `json:"available"`
	Status    string   `json:"status"` // healthy | degraded | down
	Issues    []string `json:"issues,omitempty"`
}

// AnomalyItem represents a diagnosed anomaly across the 4 OSS CSI components.
type AnomalyItem struct {
	ID               string            `json:"id"`
	Category         string            `json:"category"`
	Severity         string            `json:"severity"` // critical | warning
	Workspace        string            `json:"workspace,omitempty"`
	Namespace        string            `json:"namespace,omitempty"`
	FusePod          string            `json:"fusePod,omitempty"`
	Node             string            `json:"node,omitempty"`
	PV               string            `json:"pv,omitempty"`
	VolumeAttachment string            `json:"volumeAttachment,omitempty"`
	Summary          string            `json:"summary"`
	RootCause        string            `json:"rootCause"`
	Recommendation   string            `json:"recommendation"`
	DetectedAt       time.Time         `json:"detectedAt"`
	Details          map[string]string `json:"details,omitempty"`
}

// OrphanFusePod describes a FUSE Pod in ack-csi-fuse whose VolumeAttachment/Workspace
// is gone, along with fail-closed cleanup eligibility.
type OrphanFusePod struct {
	PodName               string    `json:"podName"`
	Namespace             string    `json:"namespace"`
	Node                  string    `json:"node,omitempty"`
	PVName                string    `json:"pvName,omitempty"`
	VolumeHandle          string    `json:"volumeHandle,omitempty"`
	Workspace             string    `json:"workspace,omitempty"`
	OrphanDurationSeconds float64   `json:"orphanDurationSeconds"`
	TrafficCheckState     string    `json:"trafficCheckState"` // idle | active | unknown
	RxBytesPerSec         float64   `json:"rxBytesPerSec"`
	TxBytesPerSec         float64   `json:"txBytesPerSec"`
	Cleanable             bool      `json:"cleanable"`
	BlockedReason         string    `json:"blockedReason,omitempty"`
	CreatedAt             time.Time `json:"createdAt"`
}

// CanaryStepResult captures one step (e.g., 4KB small file or 4MiB multipart file)
// of an end-to-end FUSE -> OSS sync verification run.
type CanaryStepResult struct {
	Name              string `json:"name"`
	SizeBytes         int64  `json:"sizeBytes"`
	ObjectKey         string `json:"objectKey"`
	WriteDurationMs   int64  `json:"writeDurationMs"`
	VerifyDurationMs  int64  `json:"verifyDurationMs"`
	CleanupDurationMs int64  `json:"cleanupDurationMs"`
	Checksum          string `json:"checksum,omitempty"`
	Verified          bool   `json:"verified"`
	CleanedUp         bool   `json:"cleanedUp"`
	Error             string `json:"error,omitempty"`
}

// CanaryResult summarizes an entire end-to-end OSS sync canary run.
type CanaryResult struct {
	RunID           string             `json:"runId"`
	Trigger         string             `json:"trigger"` // scheduled | manual
	Success         bool               `json:"success"`
	StartedAt       time.Time          `json:"startedAt"`
	FinishedAt      time.Time          `json:"finishedAt"`
	TotalDurationMs int64              `json:"totalDurationMs"`
	Steps           []CanaryStepResult `json:"steps"`
	Error           string             `json:"error,omitempty"`
}

// StatusSummary provides top-level fleet counters across all 4 OSS CSI components.
type StatusSummary struct {
	RunningWorkspaces    int `json:"runningWorkspaces"`
	FusePodsTotal        int `json:"fusePodsTotal"`
	FusePodsReady        int `json:"fusePodsReady"`
	FusePodsUnhealthy    int `json:"fusePodsUnhealthy"`
	FusePodsOOM          int `json:"fusePodsOOM"`
	FakeRunningCount     int `json:"fakeRunningCount"`
	OrphanFuseCount      int `json:"orphanFuseCount"`
	CleanableOrphanCount int `json:"cleanableOrphanCount"`
	StuckAttachCount     int `json:"stuckAttachCount"`
	StuckDetachCount     int `json:"stuckDetachCount"`
}

// StatusResponse is returned by GET /api/v1/status.
type StatusResponse struct {
	GeneratedAt            time.Time         `json:"generatedAt"`
	Cluster                string            `json:"cluster"`
	Summary                StatusSummary     `json:"summary"`
	Components             []ComponentHealth `json:"components"`
	Anomalies              []AnomalyItem     `json:"anomalies"`
	Orphans                []OrphanFusePod   `json:"orphans"`
	LatestCanary           *CanaryResult     `json:"latestCanary,omitempty"`
	PrometheusQueryEnabled bool              `json:"prometheusQueryEnabled"`
	CanaryConfigured       bool              `json:"canaryConfigured"`
}

// LogErrorMatch classifies ossfs/CSI error patterns found in FUSE Pod logs.
type LogErrorMatch struct {
	Category       string `json:"category"`
	Count          int    `json:"count"`
	Sample         string `json:"sample"`
	RootCause      string `json:"rootCause"`
	Recommendation string `json:"recommendation"`
}

// WorkspaceDiagnosis provides on-demand per-Workspace storage health and FUSE logs.
type WorkspaceDiagnosis struct {
	Workspace                string          `json:"workspace"`
	Namespace                string          `json:"namespace"`
	Phase                    string          `json:"phase"`
	WorkspacePod             string          `json:"workspacePod,omitempty"`
	WorkspaceNode            string          `json:"workspaceNode,omitempty"`
	PVCName                  string          `json:"pvcName,omitempty"`
	PVName                   string          `json:"pvName,omitempty"`
	VolumeHandle             string          `json:"volumeHandle,omitempty"`
	VolumeAttachment         string          `json:"volumeAttachment,omitempty"`
	Attached                 bool            `json:"attached"`
	FusePod                  string          `json:"fusePod,omitempty"`
	FuseNode                 string          `json:"fuseNode,omitempty"`
	FusePhase                string          `json:"fusePhase,omitempty"`
	FuseReady                bool            `json:"fuseReady"`
	FuseRestarts             int32           `json:"fuseRestarts"`
	FuseLastTerminatedReason string          `json:"fuseLastTerminatedReason,omitempty"`
	RecentLogs               []string        `json:"recentLogs,omitempty"`
	MatchedErrors            []LogErrorMatch `json:"matchedErrors,omitempty"`
	Healthy                  bool            `json:"healthy"`
	Anomalies                []AnomalyItem   `json:"anomalies,omitempty"`
	Recommendations          []string        `json:"recommendations,omitempty"`
}

// OrphanCleanupRequest specifies orphan FUSE Pods requested for deletion.
type OrphanCleanupRequest struct {
	PodNames []string `json:"podNames"`
}

// OrphanCleanupItemResult reports per-Pod outcome of an orphan cleanup request.
type OrphanCleanupItemResult struct {
	PodName string `json:"podName"`
	Deleted bool   `json:"deleted"`
	Reason  string `json:"reason"`
}

// OrphanCleanupResponse is returned by POST /api/v1/orphans/cleanup.
type OrphanCleanupResponse struct {
	Results []OrphanCleanupItemResult `json:"results"`
}
