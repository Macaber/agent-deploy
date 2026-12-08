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
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	aiv1alpha1 "github.com/example/workspace-operator/api/v1alpha1"
)

func TestC1DeleteDeploymentOnSleepLifecycleAndRunAsUserPreserved(t *testing.T) {
	resetPhaseTracker(t)
	resetDerivedGauges(t)
	t.Setenv("USE_HOSTPATH", "true")
	t.Setenv("WORKSPACE_DATA_DIR", t.TempDir())
	t.Setenv("EGRESS_ENABLED", "false")

	cases := []struct {
		name      string
		sleepMode string // "stopped" or "idle"
		wantPhase aiv1alpha1.WorkspacePhase
	}{
		{name: "stopped", sleepMode: "stopped", wantPhase: aiv1alpha1.WorkspaceStopped},
		{name: "idle-timeout", sleepMode: "idle", wantPhase: aiv1alpha1.WorkspaceSleeping},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetPhaseTracker(t)
			resetDerivedGauges(t)

			scheme := newScaleTestScheme(t)
			uid := int64(10001)
			now := metav1.Now()
			ws := &aiv1alpha1.Workspace{
				ObjectMeta: metav1.ObjectMeta{Name: "ws-c1", Namespace: "work"},
				Spec: aiv1alpha1.WorkspaceSpec{
					Owner:       "alice",
					IdleTimeout: "30m",
					Runtime:     aiv1alpha1.RuntimeSpec{Image: "nginx:alpine"},
					Storage:     aiv1alpha1.StorageSpec{Size: "1Gi"},
				},
				Status: aiv1alpha1.WorkspaceStatus{
					Phase:          aiv1alpha1.WorkspaceRunning,
					PodName:        "ws-c1-pod-0",
					PVCName:        "ws-c1-pvc",
					Endpoint:       "ws-c1.localhost",
					LastActiveTime: &now,
					RunAsUser:      &uid,
				},
			}
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "ws-c1-pvc", Namespace: "work"},
				Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "ws-c1-pv"},
			}
			pv := ossPV("ws-c1-pv", "-o uid=10001,gid=10001,umask=022")

			base := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(ws, pvc, pv).
				WithStatusSubresource(&aiv1alpha1.Workspace{}).
				Build()
			cacheClient := newRecordingClient(base)
			cacheClient.stripDeployGet = true
			apiReader := newRecordingClient(base)
			r := &WorkspaceReconciler{
				Client:                     cacheClient,
				APIReader:                  apiReader,
				Scheme:                     scheme,
				DefaultRunAsUser:           uid,
				DisablePerWorkspaceIngress: true,
				DeleteDeploymentOnSleep:    true,
			}

			ctx := context.Background()
			key := types.NamespacedName{Namespace: "work", Name: "ws-c1"}
			deployKey := types.NamespacedName{Namespace: "work", Name: "ws-c1-deploy"}

			// Initial reconcile creates Deployment with non-root UID 10001.
			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatalf("initial Reconcile failed: %v", err)
			}
			deploy := &appsv1.Deployment{}
			if err := base.Get(ctx, deployKey, deploy); err != nil {
				t.Fatalf("expected Deployment created: %v", err)
			}
			// Simulate Deployment becoming Ready and Running.
			deploy.Status.ReadyReplicas = 1
			if err := base.Status().Update(ctx, deploy); err != nil {
				t.Fatalf("update deploy status: %v", err)
			}
			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatalf("running Reconcile failed: %v", err)
			}

			// Trigger sleep or stop.
			if err := base.Get(ctx, key, ws); err != nil {
				t.Fatalf("get ws: %v", err)
			}
			if tc.sleepMode == "stopped" {
				ws.Spec.Stopped = true
				if err := base.Update(ctx, ws); err != nil {
					t.Fatalf("stop ws: %v", err)
				}
			} else {
				expired := metav1.NewTime(time.Now().Add(-2 * time.Hour))
				ws.Status.LastActiveTime = &expired
				if err := base.Status().Update(ctx, ws); err != nil {
					t.Fatalf("expire LastActiveTime: %v", err)
				}
			}

			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatalf("sleep Reconcile failed: %v", err)
			}

			// Deployment must be deleted (NotFound) and phase/PodName/RunAsUser converged.
			err := base.Get(ctx, deployKey, &appsv1.Deployment{})
			if !apierrors.IsNotFound(err) {
				t.Fatalf("expected Deployment to be deleted on %s, got err=%v", tc.sleepMode, err)
			}
			if err := base.Get(ctx, key, ws); err != nil {
				t.Fatalf("get ws after sleep: %v", err)
			}
			if ws.Status.Phase != tc.wantPhase {
				t.Fatalf("expected phase %s, got %s", tc.wantPhase, ws.Status.Phase)
			}
			if ws.Status.PodName != "" {
				t.Fatalf("expected PodName cleared on sleep, got %q", ws.Status.PodName)
			}
			if ws.Status.RunAsUser == nil || *ws.Status.RunAsUser != uid {
				t.Fatalf("expected RunAsUser=%d preserved after Deployment deletion, got %v", uid, ws.Status.RunAsUser)
			}

			// Steady-state sleeping reconcile must short-circuit with zero APIReader reads and zero writes.
			apiReader.resetCounts()
			cacheClient.resetCounts()
			res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			if err != nil {
				t.Fatalf("steady sleep Reconcile failed: %v", err)
			}
			if res.RequeueAfter != 0 {
				t.Fatalf("expected RequeueAfter=0 on steady sleep, got %v", res.RequeueAfter)
			}
			if apiReader.totalReads() != 0 {
				t.Fatalf("expected 0 APIReader reads on steady sleep, got gets=%v lists=%v", apiReader.gets, apiReader.lists)
			}
			if cacheClient.totalWrites() != 0 {
				t.Fatalf("expected 0 writes on steady sleep, got %d", cacheClient.totalWrites())
			}

			// Wakeup must recreate the Deployment cleanly with spec-hash and revisionHistoryLimit=0.
			if tc.sleepMode == "stopped" {
				ws.Spec.Stopped = false
				if err := base.Update(ctx, ws); err != nil {
					t.Fatalf("wake stopped ws: %v", err)
				}
			} else {
				refreshed := metav1.Now()
				ws.Status.LastActiveTime = &refreshed
				if err := base.Status().Update(ctx, ws); err != nil {
					t.Fatalf("wake sleeping ws: %v", err)
				}
			}

			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatalf("wakeup Reconcile failed: %v", err)
			}
			recreated := &appsv1.Deployment{}
			if err := base.Get(ctx, deployKey, recreated); err != nil {
				t.Fatalf("expected Deployment recreated on wakeup: %v", err)
			}
			if recreated.Annotations[DeploymentSpecHashAnnotation] == "" {
				t.Fatalf("expected recreated Deployment to carry %s", DeploymentSpecHashAnnotation)
			}
			if recreated.Spec.RevisionHistoryLimit == nil || *recreated.Spec.RevisionHistoryLimit != workspaceRevisionHistoryLimit {
				t.Fatalf("expected RevisionHistoryLimit=%d, got %v", workspaceRevisionHistoryLimit, recreated.Spec.RevisionHistoryLimit)
			}
			if err := base.Get(ctx, key, ws); err != nil {
				t.Fatalf("get ws after wakeup: %v", err)
			}
			if ws.Status.Phase != aiv1alpha1.WorkspaceStarting {
				t.Fatalf("expected phase Starting on wakeup before ready, got %s", ws.Status.Phase)
			}
		})
	}
}

func TestC1SleepDeletionNotBlockedByEgressError(t *testing.T) {
	resetPhaseTracker(t)
	resetDerivedGauges(t)
	t.Setenv("USE_HOSTPATH", "true")
	t.Setenv("WORKSPACE_DATA_DIR", t.TempDir())
	t.Setenv("EGRESS_ENABLED", "true")
	t.Setenv("EGRESS_CONFIG_NAMESPACE", "system")

	scheme := newScaleTestScheme(t)
	one := int32(1)
	now := metav1.Now()
	// Migrated Deployment exists, but egress ConfigMap is missing -> readOrInitializeEgress
	// would fail with "egress configuration missing" if reached.
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "ws-egress-deploy", Namespace: "work"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"workspace.bocom.io/egress-mode": "v1"},
				},
			},
		},
	}
	ws := &aiv1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: "ws-egress", Namespace: "work"},
		Spec: aiv1alpha1.WorkspaceSpec{
			Owner:   "alice",
			Stopped: true,
			Runtime: aiv1alpha1.RuntimeSpec{Image: "nginx:alpine"},
			Storage: aiv1alpha1.StorageSpec{Size: "1Gi"},
		},
		Status: aiv1alpha1.WorkspaceStatus{
			Phase:          aiv1alpha1.WorkspaceRunning,
			PVCName:        "ws-egress-pvc",
			Endpoint:       "ws-egress.localhost",
			LastActiveTime: &now,
		},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "ws-egress-pvc", Namespace: "work"},
	}

	base := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(ws, deploy, pvc).
		WithStatusSubresource(&aiv1alpha1.Workspace{}).
		Build()
	r := &WorkspaceReconciler{
		Client:                     base,
		APIReader:                  base,
		Scheme:                     scheme,
		DisablePerWorkspaceIngress: true,
		DeleteDeploymentOnSleep:    true,
	}

	ctx := context.Background()
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "work", Name: "ws-egress"}}); err != nil {
		t.Fatalf("expected sleep deletion to succeed even when egress config is broken, got: %v", err)
	}
	if err := base.Get(ctx, client.ObjectKeyFromObject(deploy), &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected Deployment deleted despite egress error, got err=%v", err)
	}
	if err := base.Get(ctx, client.ObjectKeyFromObject(ws), ws); err != nil {
		t.Fatalf("get ws: %v", err)
	}
	if ws.Status.Phase != aiv1alpha1.WorkspaceStopped {
		t.Fatalf("expected phase Stopped, got %s", ws.Status.Phase)
	}
}

func TestC1WakeupWaitsWhileDeploymentTerminating(t *testing.T) {
	resetPhaseTracker(t)
	resetDerivedGauges(t)
	t.Setenv("USE_HOSTPATH", "true")
	t.Setenv("WORKSPACE_DATA_DIR", t.TempDir())
	t.Setenv("EGRESS_ENABLED", "false")

	scheme := newScaleTestScheme(t)
	one := int32(1)
	now := metav1.Now()
	// Simulate an old Deployment still holding foregroundDeletion finalizer and even
	// reporting ReadyReplicas=1 during termination.
	terminatingDeploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "ws-race-deploy",
			Namespace:         "work",
			DeletionTimestamp: &now,
			Finalizers:        []string{metav1.FinalizerDeleteDependents},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
		},
		Status: appsv1.DeploymentStatus{
			ReadyReplicas: 1,
		},
	}
	ws := &aiv1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: "ws-race", Namespace: "work"},
		Spec: aiv1alpha1.WorkspaceSpec{
			Owner:   "alice",
			Stopped: false,
			Runtime: aiv1alpha1.RuntimeSpec{Image: "nginx:alpine"},
			Storage: aiv1alpha1.StorageSpec{Size: "1Gi"},
		},
		Status: aiv1alpha1.WorkspaceStatus{
			Phase:          aiv1alpha1.WorkspaceStopped,
			PVCName:        "ws-race-pvc",
			Endpoint:       "ws-race.localhost",
			LastActiveTime: &now,
		},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "ws-race-pvc", Namespace: "work"},
	}

	base := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(ws, terminatingDeploy, pvc).
		WithStatusSubresource(&aiv1alpha1.Workspace{}).
		Build()
	beforeRV := terminatingDeploy.ResourceVersion
	beforeUID := terminatingDeploy.UID
	r := &WorkspaceReconciler{
		Client:                     base,
		APIReader:                  base,
		Scheme:                     scheme,
		DisablePerWorkspaceIngress: true,
		DeleteDeploymentOnSleep:    true,
	}

	ctx := context.Background()
	key := types.NamespacedName{Namespace: "work", Name: "ws-race"}
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	if err != nil {
		t.Fatalf("wakeup Reconcile while terminating failed: %v", err)
	}
	if res.RequeueAfter != terminatingDeployRequeueDelay {
		t.Fatalf("expected RequeueAfter=%v while Deployment is terminating, got %v", terminatingDeployRequeueDelay, res.RequeueAfter)
	}
	currentDeploy := &appsv1.Deployment{}
	if err := base.Get(ctx, client.ObjectKeyFromObject(terminatingDeploy), currentDeploy); err != nil {
		t.Fatalf("expected terminating Deployment to remain untouched: %v", err)
	}
	if currentDeploy.UID != beforeUID || currentDeploy.ResourceVersion != beforeRV {
		t.Fatalf("expected terminating Deployment not to be updated or recreated (uid %s->%s, rv %s->%s)",
			beforeUID, currentDeploy.UID, beforeRV, currentDeploy.ResourceVersion)
	}
	if err := base.Get(ctx, key, ws); err != nil {
		t.Fatalf("get ws: %v", err)
	}
	if ws.Status.Phase != aiv1alpha1.WorkspaceStarting {
		t.Fatalf("expected phase Starting while waiting for terminating Deployment, got %s", ws.Status.Phase)
	}
	if ws.Status.PodName != "" {
		t.Fatalf("expected empty PodName while terminating, got %q", ws.Status.PodName)
	}

	// Simulate GC finishing the foreground deletion by removing the finalizer and
	// letting the object disappear; next reconcile must create the new Deployment.
	if err := base.Get(ctx, client.ObjectKeyFromObject(terminatingDeploy), terminatingDeploy); err != nil {
		t.Fatalf("get terminating deploy: %v", err)
	}
	terminatingDeploy.Finalizers = nil
	if err := base.Update(ctx, terminatingDeploy); err != nil {
		t.Fatalf("clear finalizer: %v", err)
	}

	res, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	if err != nil {
		t.Fatalf("post-termination Reconcile failed: %v", err)
	}
	if res.RequeueAfter != 0 {
		t.Fatalf("expected RequeueAfter=0 after recreation, got %v", res.RequeueAfter)
	}
	recreated := &appsv1.Deployment{}
	if err := base.Get(ctx, types.NamespacedName{Namespace: "work", Name: "ws-race-deploy"}, recreated); err != nil {
		t.Fatalf("expected Deployment recreated after termination finished: %v", err)
	}
	if recreated.Annotations[DeploymentSpecHashAnnotation] == "" {
		t.Fatalf("expected recreated Deployment to carry %s", DeploymentSpecHashAnnotation)
	}
}

func TestC1DisabledKeepsZeroReplicaDeployment(t *testing.T) {
	resetPhaseTracker(t)
	resetDerivedGauges(t)
	t.Setenv("USE_HOSTPATH", "true")
	t.Setenv("WORKSPACE_DATA_DIR", t.TempDir())
	t.Setenv("EGRESS_ENABLED", "false")

	scheme := newScaleTestScheme(t)
	one := int32(1)
	now := metav1.Now()
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "ws-keep-deploy", Namespace: "work"},
		Spec:       appsv1.DeploymentSpec{Replicas: &one},
	}
	ws := &aiv1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: "ws-keep", Namespace: "work"},
		Spec: aiv1alpha1.WorkspaceSpec{
			Owner:   "alice",
			Stopped: true,
			Runtime: aiv1alpha1.RuntimeSpec{Image: "nginx:alpine"},
			Storage: aiv1alpha1.StorageSpec{Size: "1Gi"},
		},
		Status: aiv1alpha1.WorkspaceStatus{
			Phase:          aiv1alpha1.WorkspaceRunning,
			PVCName:        "ws-keep-pvc",
			Endpoint:       "ws-keep.localhost",
			LastActiveTime: &now,
		},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "ws-keep-pvc", Namespace: "work"},
	}

	base := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(ws, deploy, pvc).
		WithStatusSubresource(&aiv1alpha1.Workspace{}).
		Build()
	r := &WorkspaceReconciler{
		Client:                     base,
		APIReader:                  base,
		Scheme:                     scheme,
		DisablePerWorkspaceIngress: true,
		DeleteDeploymentOnSleep:    false,
	}

	ctx := context.Background()
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "work", Name: "ws-keep"}}); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	got := &appsv1.Deployment{}
	if err := base.Get(ctx, client.ObjectKeyFromObject(deploy), got); err != nil {
		t.Fatalf("expected Deployment retained when DeleteDeploymentOnSleep=false: %v", err)
	}
	if got.Spec.Replicas == nil || *got.Spec.Replicas != 0 {
		t.Fatalf("expected Deployment scaled to 0, got %v", got.Spec.Replicas)
	}
	if err := base.Get(ctx, client.ObjectKeyFromObject(ws), ws); err != nil {
		t.Fatalf("get ws: %v", err)
	}
	if ws.Status.Phase != aiv1alpha1.WorkspaceStopped {
		t.Fatalf("expected phase Stopped, got %s", ws.Status.Phase)
	}
	_ = networkingv1.NetworkPolicy{}
}
