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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	aiv1alpha1 "github.com/example/workspace-operator/api/v1alpha1"
	"github.com/example/workspace-operator/internal/egress"
)

func TestWorkspaceTerminationGracePeriodDefaultsAndOverrides(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("add client-go scheme: %v", err)
	}
	if err := aiv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add api scheme: %v", err)
	}

	ws := &aiv1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ws-grace-test",
			Namespace: "default",
		},
		Spec: aiv1alpha1.WorkspaceSpec{
			Owner: "alice",
			Runtime: aiv1alpha1.RuntimeSpec{
				Image: "nginx:alpine",
			},
			Storage: aiv1alpha1.StorageSpec{
				Size: "1Gi",
			},
		},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ws-grace-test-pvc",
			Namespace: "default",
		},
	}

	ctx := context.Background()
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	defaultRec := &WorkspaceReconciler{Client: fakeClient, Scheme: scheme}
	defaultParts, err := defaultRec.buildDesiredDeploymentSpec(ctx, ws, pvc.Name, pvc, false, egress.Config{})
	if err != nil {
		t.Fatalf("buildDesiredDeploymentSpec default failed: %v", err)
	}
	gotGrace := defaultParts.template.Spec.TerminationGracePeriodSeconds
	if gotGrace == nil || *gotGrace != DefaultWorkspaceTerminationGracePeriodSeconds {
		t.Fatalf("default TerminationGracePeriodSeconds = %v, want %d", gotGrace, DefaultWorkspaceTerminationGracePeriodSeconds)
	}
	if lc := defaultParts.template.Spec.Containers[0].Lifecycle; lc != nil && lc.PreStop != nil {
		t.Fatalf("expected no PreStop lifecycle hook, got %+v", lc.PreStop)
	}

	// Changing WorkspaceTerminationGracePeriodSeconds must update the template and specHash.
	customRec := &WorkspaceReconciler{
		Client:                                 fakeClient,
		Scheme:                                 scheme,
		WorkspaceTerminationGracePeriodSeconds: 25,
	}
	customParts, err := customRec.buildDesiredDeploymentSpec(ctx, ws, pvc.Name, pvc, false, egress.Config{})
	if err != nil {
		t.Fatalf("buildDesiredDeploymentSpec custom failed: %v", err)
	}
	if customParts.template.Spec.TerminationGracePeriodSeconds == nil || *customParts.template.Spec.TerminationGracePeriodSeconds != 25 {
		t.Fatalf("custom TerminationGracePeriodSeconds = %v, want 25", customParts.template.Spec.TerminationGracePeriodSeconds)
	}
	if customParts.specHash == defaultParts.specHash {
		t.Fatal("expected specHash to change when WorkspaceTerminationGracePeriodSeconds changes")
	}

	// Pinning to 2 (e.g. rollout flag) must also work and differ from default 10.
	pinnedRec := &WorkspaceReconciler{
		Client:                                 fakeClient,
		Scheme:                                 scheme,
		WorkspaceTerminationGracePeriodSeconds: 2,
	}
	pinnedParts, err := pinnedRec.buildDesiredDeploymentSpec(ctx, ws, pvc.Name, pvc, false, egress.Config{})
	if err != nil {
		t.Fatalf("buildDesiredDeploymentSpec pinned failed: %v", err)
	}
	if pinnedParts.template.Spec.TerminationGracePeriodSeconds == nil || *pinnedParts.template.Spec.TerminationGracePeriodSeconds != 2 {
		t.Fatalf("pinned TerminationGracePeriodSeconds = %v, want 2", pinnedParts.template.Spec.TerminationGracePeriodSeconds)
	}
	if pinnedParts.specHash == defaultParts.specHash {
		t.Fatal("expected specHash to differ between 2s and 10s")
	}
}

func TestSyncDeploymentSpecConvergesTerminationGracePeriodSeconds(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("add client-go scheme: %v", err)
	}
	if err := aiv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add api scheme: %v", err)
	}

	ws := &aiv1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ws-sync-grace",
			Namespace: "default",
		},
		Spec: aiv1alpha1.WorkspaceSpec{
			Owner: "alice",
			Runtime: aiv1alpha1.RuntimeSpec{
				Image: "nginx:alpine",
			},
			Storage: aiv1alpha1.StorageSpec{
				Size: "1Gi",
			},
		},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ws-sync-grace-pvc",
			Namespace: "default",
		},
	}

	rec := &WorkspaceReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).Build(),
		Scheme: scheme,
	}
	parts, err := rec.buildDesiredDeploymentSpec(context.Background(), ws, pvc.Name, pvc, false, egress.Config{})
	if err != nil {
		t.Fatalf("buildDesiredDeploymentSpec failed: %v", err)
	}

	// Build a converged Deployment first, then regress only TerminationGracePeriodSeconds to 2.
	one := int32(1)
	revLimit := workspaceRevisionHistoryLimit
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        ws.Name + "-deploy",
			Namespace:   ws.Namespace,
			Labels:      parts.labels,
			Annotations: map[string]string{DeploymentSpecHashAnnotation: parts.specHash},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas:             &one,
			RevisionHistoryLimit: &revLimit,
			Strategy:             appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Template:             *parts.template.DeepCopy(),
		},
	}

	needsUpdate, err := syncDeploymentSpec(deploy, one, parts)
	if err != nil {
		t.Fatalf("syncDeploymentSpec converged failed: %v", err)
	}
	if needsUpdate {
		t.Fatal("expected needsUpdate=false for already converged Deployment")
	}

	// Regress to legacy 2s grace period.
	deploy.Spec.Template.Spec.TerminationGracePeriodSeconds = int64Ptr(2)
	needsUpdate, err = syncDeploymentSpec(deploy, one, parts)
	if err != nil {
		t.Fatalf("syncDeploymentSpec from 2s failed: %v", err)
	}
	if !needsUpdate {
		t.Fatal("expected needsUpdate=true when TerminationGracePeriodSeconds differs from desired 10s")
	}
	if deploy.Spec.Template.Spec.TerminationGracePeriodSeconds == nil ||
		*deploy.Spec.Template.Spec.TerminationGracePeriodSeconds != DefaultWorkspaceTerminationGracePeriodSeconds {
		t.Fatalf("TerminationGracePeriodSeconds after sync = %v, want %d",
			deploy.Spec.Template.Spec.TerminationGracePeriodSeconds, DefaultWorkspaceTerminationGracePeriodSeconds)
	}

	// Regress to nil grace period.
	deploy.Spec.Template.Spec.TerminationGracePeriodSeconds = nil
	needsUpdate, err = syncDeploymentSpec(deploy, one, parts)
	if err != nil {
		t.Fatalf("syncDeploymentSpec from nil failed: %v", err)
	}
	if !needsUpdate {
		t.Fatal("expected needsUpdate=true when TerminationGracePeriodSeconds is nil")
	}
	if deploy.Spec.Template.Spec.TerminationGracePeriodSeconds == nil ||
		*deploy.Spec.Template.Spec.TerminationGracePeriodSeconds != DefaultWorkspaceTerminationGracePeriodSeconds {
		t.Fatalf("TerminationGracePeriodSeconds after sync from nil = %v, want %d",
			deploy.Spec.Template.Spec.TerminationGracePeriodSeconds, DefaultWorkspaceTerminationGracePeriodSeconds)
	}
}
