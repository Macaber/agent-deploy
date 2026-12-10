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
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	aiv1alpha1 "github.com/example/workspace-operator/api/v1alpha1"
)

type fakeLogReader struct {
	logs map[string][]string
}

func (f *fakeLogReader) ReadTailLogs(_ context.Context, _, podName string, _ int64) ([]string, error) {
	return f.logs[podName], nil
}

type fakeTrafficChecker struct {
	enabled bool
	byPod   map[string]TrafficCheckResult
}

func (f *fakeTrafficChecker) Enabled() bool { return f.enabled }

func (f *fakeTrafficChecker) CheckPodIdle(_ context.Context, _, podName string) TrafficCheckResult {
	if res, ok := f.byPod[podName]; ok {
		return res
	}
	return TrafficCheckResult{State: "unknown", Idle: false, Reason: "no metric"}
}

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("clientgoscheme: %v", err)
	}
	if err := aiv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("api scheme: %v", err)
	}
	return s
}

func int32Ptr(v int32) *int32 { return &v }
func strPtr(v string) *string { return &v }

func TestObserver_ReconcileFakeRunningOrphanStuckAndDiagnose(t *testing.T) {
	s := newTestScheme(t)
	now := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)

	objs := []client.Object{
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "csi-controller-oss", Namespace: "default"},
			Spec:       appsv1.DeploymentSpec{Replicas: int32Ptr(2)},
			Status:     appsv1.DeploymentStatus{ReadyReplicas: 2, AvailableReplicas: 2},
		},
		&appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Name: "csi-plugin-oss", Namespace: "default"},
			Status:     appsv1.DaemonSetStatus{DesiredNumberScheduled: 3, NumberReady: 3, NumberAvailable: 3},
		},
		// Running workspace with OOMKilled FUSE Pod -> fake Running
		&aiv1alpha1.Workspace{
			ObjectMeta: metav1.ObjectMeta{Name: "ws-oom", Namespace: "bocomwork"},
			Status:     aiv1alpha1.WorkspaceStatus{Phase: aiv1alpha1.WorkspaceRunning, PVCName: "ws-oom-pvc"},
		},
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "ws-oom-pv"},
			Spec: corev1.PersistentVolumeSpec{
				ClaimRef: &corev1.ObjectReference{Namespace: "bocomwork", Name: "ws-oom-pvc"},
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{Driver: ossCSIDriverName, VolumeHandle: "ws-oom-pv-handle"},
				},
			},
		},
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "ws-oom-pvc", Namespace: "bocomwork"},
			Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "ws-oom-pv"},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "ws-oom-pod",
				Namespace: "bocomwork",
				Labels:    map[string]string{"app": "workspace", "workspace": "ws-oom"},
			},
			Spec: corev1.PodSpec{
				NodeName: "node-1",
				Volumes: []corev1.Volume{{
					Name:         "workspace-data",
					VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "ws-oom-pvc"}},
				}},
			},
		},
		&storagev1.VolumeAttachment{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "va-oom",
				CreationTimestamp: metav1.NewTime(now.Add(-2 * time.Minute)),
			},
			Spec: storagev1.VolumeAttachmentSpec{
				Attacher: ossCSIDriverName,
				NodeName: "node-1",
				Source:   storagev1.VolumeAttachmentSource{PersistentVolumeName: strPtr("ws-oom-pv")},
			},
			Status: storagev1.VolumeAttachmentStatus{Attached: false}, // stuck > 60s
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "csi-fuse-ossfs-oom",
				Namespace: "ack-csi-fuse",
				UID:       types.UID("uid-oom"),
				Labels:    map[string]string{"csi.alibabacloud.com/volume-id": "ws-oom-pv"},
			},
			Spec: corev1.PodSpec{NodeName: "node-1"},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:         "fuse",
					RestartCount: 2,
					LastTerminationState: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137},
					},
				}},
			},
		},
		// Stopped workspace with orphan FUSE Pod (idle)
		&aiv1alpha1.Workspace{
			ObjectMeta: metav1.ObjectMeta{Name: "ws-orphan", Namespace: "bocomwork"},
			Spec:       aiv1alpha1.WorkspaceSpec{Stopped: true},
			Status:     aiv1alpha1.WorkspaceStatus{Phase: aiv1alpha1.WorkspaceStopped, PVCName: "ws-orphan-pvc"},
		},
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "ws-orphan-pv"},
			Spec: corev1.PersistentVolumeSpec{
				ClaimRef: &corev1.ObjectReference{Namespace: "bocomwork", Name: "ws-orphan-pvc"},
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{Driver: ossCSIDriverName, VolumeHandle: "ws-orphan-pv-handle"},
				},
			},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "csi-fuse-ossfs-orphan-idle",
				Namespace: "ack-csi-fuse",
				UID:       types.UID("uid-orphan-idle"),
				Labels:    map[string]string{"csi.alibabacloud.com/volume-id": "ws-orphan-pv"},
			},
			Spec:   corev1.PodSpec{NodeName: "node-2"},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		},
		// Canary FUSE Pod (must never be treated as orphan)
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "oss-watchdog-canary-pv"},
			Spec: corev1.PersistentVolumeSpec{
				ClaimRef: &corev1.ObjectReference{Namespace: "agent-deploy-system", Name: "oss-watchdog-canary-pvc"},
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{Driver: ossCSIDriverName, VolumeHandle: "oss-watchdog-canary-pv-handle"},
				},
			},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "csi-fuse-ossfs-canary",
				Namespace: "ack-csi-fuse",
				UID:       types.UID("uid-canary"),
				Labels:    map[string]string{"csi.alibabacloud.com/volume-id": "oss-watchdog-canary-pv"},
			},
			Spec:   corev1.PodSpec{NodeName: "node-1"},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		},
	}

	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
	logs := &fakeLogReader{
		logs: map[string][]string{
			"csi-fuse-ossfs-oom": {"ERR HTTP 503 SlowDown: reduce request rate"},
		},
	}
	traffic := &fakeTrafficChecker{
		enabled: true,
		byPod: map[string]TrafficCheckResult{
			"csi-fuse-ossfs-orphan-idle": {State: "idle", Idle: true},
		},
	}
	metrics := NewMetrics()
	obs := NewObserver(ObserverConfig{
		ClusterName:  "prod",
		OrphanMinAge: 5 * time.Minute,
	}, c, logs, traffic, nil, metrics)
	obs.nowFn = func() time.Time { return now }

	// First reconcile registers orphanFirstSeen at `now` (< 5m -> blocked from cleanup).
	status, err := obs.ReconcileOnce(context.Background())
	if err != nil {
		t.Fatalf("ReconcileOnce 1: %v", err)
	}
	if status.Summary.FakeRunningCount != 1 {
		t.Errorf("FakeRunningCount = %d, want 1", status.Summary.FakeRunningCount)
	}
	if status.Summary.StuckAttachCount != 1 {
		t.Errorf("StuckAttachCount = %d, want 1", status.Summary.StuckAttachCount)
	}
	if status.Summary.OrphanFuseCount != 1 || status.Summary.CleanableOrphanCount != 0 {
		t.Errorf("Orphan counts = (%d, %d), want (1, 0) before 5m", status.Summary.OrphanFuseCount, status.Summary.CleanableOrphanCount)
	}

	// Single Workspace diagnosis check
	diag, err := obs.DiagnoseWorkspace(context.Background(), "bocomwork", "ws-oom")
	if err != nil {
		t.Fatalf("DiagnoseWorkspace: %v", err)
	}
	if diag.Healthy || diag.FusePod != "csi-fuse-ossfs-oom" || len(diag.MatchedErrors) != 1 {
		t.Fatalf("unexpected diagnosis: %+v", diag)
	}

	// Attempting cleanup before 5m must be rejected.
	respEarly, err := obs.CleanupOrphans(context.Background(), []string{"csi-fuse-ossfs-orphan-idle", "csi-fuse-ossfs-canary", "csi-fuse-ossfs-oom"})
	if err != nil {
		t.Fatalf("CleanupOrphans early: %v", err)
	}
	for _, r := range respEarly.Results {
		if r.Deleted {
			t.Fatalf("expected all pods rejected early, but %s was deleted", r.PodName)
		}
	}

	// Advance clock by 6 minutes -> orphan becomes cleanable, canary & active remain blocked.
	now = now.Add(6 * time.Minute)
	status2, err := obs.ReconcileOnce(context.Background())
	if err != nil {
		t.Fatalf("ReconcileOnce 2: %v", err)
	}
	if status2.Summary.CleanableOrphanCount != 1 {
		t.Fatalf("CleanableOrphanCount = %d, want 1 after 6m", status2.Summary.CleanableOrphanCount)
	}

	// If traffic becomes active or unknown, fail-closed blocks deletion.
	traffic.byPod["csi-fuse-ossfs-orphan-idle"] = TrafficCheckResult{State: "active", Idle: false, TxBytesPerSec: 512, Reason: "active traffic"}
	respActive, err := obs.CleanupOrphans(context.Background(), []string{"csi-fuse-ossfs-orphan-idle"})
	if err != nil || respActive.Results[0].Deleted {
		t.Fatalf("expected active traffic orphan blocked, got %+v err=%v", respActive, err)
	}

	// Set traffic back to idle -> deletion succeeds strictly for the orphan FUSE Pod.
	traffic.byPod["csi-fuse-ossfs-orphan-idle"] = TrafficCheckResult{State: "idle", Idle: true}
	respClean, err := obs.CleanupOrphans(context.Background(), []string{"csi-fuse-ossfs-orphan-idle"})
	if err != nil || !respClean.Results[0].Deleted {
		t.Fatalf("expected idle orphan deleted, got %+v err=%v", respClean, err)
	}

	// Verify orphan FUSE Pod is deleted, while ws-oom-pod (Workspace Pod) and canary remain untouched.
	checkOrphan := &corev1.Pod{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "ack-csi-fuse", Name: "csi-fuse-ossfs-orphan-idle"}, checkOrphan); !apierrors.IsNotFound(err) {
		t.Fatalf("expected orphan FUSE Pod deleted, got err=%v", err)
	}
	checkWSPod := &corev1.Pod{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "bocomwork", Name: "ws-oom-pod"}, checkWSPod); err != nil {
		t.Fatalf("Workspace Pod must never be deleted: %v", err)
	}
}
