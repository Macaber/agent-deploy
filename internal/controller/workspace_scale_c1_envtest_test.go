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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	aiv1alpha1 "github.com/example/workspace-operator/api/v1alpha1"
)

var _ = Describe("Workspace C1 delete-deployment-on-sleep (envtest)", func() {
	const (
		name      = "c1-envtest-ws"
		namespace = "default"
	)

	ctx := context.Background()
	wsKey := types.NamespacedName{Name: name, Namespace: namespace}
	deployKey := types.NamespacedName{Name: name + "-deploy", Namespace: namespace}

	reconciler := func() *WorkspaceReconciler {
		return &WorkspaceReconciler{
			Client:                     k8sClient,
			APIReader:                  k8sClient,
			Scheme:                     k8sClient.Scheme(),
			DisablePerWorkspaceIngress: true,
			DeleteDeploymentOnSleep:    true,
		}
	}

	reconcileOnce := func() (reconcile.Result, error) {
		return reconciler().Reconcile(ctx, reconcile.Request{NamespacedName: wsKey})
	}

	cleanup := func() {
		ws := &aiv1alpha1.Workspace{}
		if err := k8sClient.Get(ctx, wsKey, ws); err == nil {
			_ = k8sClient.Delete(ctx, ws)
		}
		deploy := &appsv1.Deployment{}
		if err := k8sClient.Get(ctx, deployKey, deploy); err == nil {
			if len(deploy.Finalizers) > 0 {
				deploy.Finalizers = nil
				_ = k8sClient.Update(ctx, deploy)
			}
			_ = k8sClient.Delete(ctx, deploy)
		}
		_ = k8sClient.Delete(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name + "-svc", Namespace: namespace}})
		_ = k8sClient.Delete(ctx, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name + "-pvc", Namespace: namespace}})
		_ = k8sClient.Delete(ctx, &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: sharedNetpolName, Namespace: namespace}})
	}

	BeforeEach(func() {
		cleanup()
		Expect(k8sClient.Create(ctx, &aiv1alpha1.Workspace{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: aiv1alpha1.WorkspaceSpec{
				Owner:   "c1-owner",
				Runtime: aiv1alpha1.RuntimeSpec{Image: "nginx:alpine"},
				Storage: aiv1alpha1.StorageSpec{Size: "1Gi"},
			},
		})).To(Succeed())
		// First reconcile initializes status; second creates child resources.
		_, err := reconcileOnce()
		Expect(err).NotTo(HaveOccurred())
		_, err = reconcileOnce()
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		cleanup()
	})

	It("uses foreground deletion on sleep, waits on immediate wakeup, and recreates once gone", func() {
		deploy := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, deployKey, deploy)).To(Succeed())

		By("stopping the workspace so C1 deletes the Deployment with foreground propagation")
		ws := &aiv1alpha1.Workspace{}
		Expect(k8sClient.Get(ctx, wsKey, ws)).To(Succeed())
		ws.Spec.Stopped = true
		Expect(k8sClient.Update(ctx, ws)).To(Succeed())

		_, err := reconcileOnce()
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, deployKey, deploy)).To(Succeed())
		Expect(deploy.DeletionTimestamp.IsZero()).To(BeFalse(),
			"real kube-apiserver must keep the Deployment terminating until foregroundDeletion finishes")
		Expect(deploy.Finalizers).To(ContainElement(metav1.FinalizerDeleteDependents))

		Expect(k8sClient.Get(ctx, wsKey, ws)).To(Succeed())
		Expect(ws.Status.Phase).To(Equal(aiv1alpha1.WorkspaceStopped))

		By("waking up while the Deployment is still terminating")
		ws.Spec.Stopped = false
		Expect(k8sClient.Update(ctx, ws)).To(Succeed())

		res, err := reconcileOnce()
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(terminatingDeployRequeueDelay))

		Expect(k8sClient.Get(ctx, wsKey, ws)).To(Succeed())
		Expect(ws.Status.Phase).To(Equal(aiv1alpha1.WorkspaceStarting))

		By("clearing foregroundDeletion finalizer to simulate kube-controller-manager GC completion")
		Expect(k8sClient.Get(ctx, deployKey, deploy)).To(Succeed())
		deploy.Finalizers = nil
		Expect(k8sClient.Update(ctx, deploy)).To(Succeed())

		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, deployKey, &appsv1.Deployment{}))
		}).Should(BeTrue())

		res, err = reconcileOnce()
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero())

		recreated := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, deployKey, recreated)).To(Succeed())
		Expect(recreated.DeletionTimestamp.IsZero()).To(BeTrue())
		Expect(recreated.Annotations).To(HaveKey(DeploymentSpecHashAnnotation))
	})
})
