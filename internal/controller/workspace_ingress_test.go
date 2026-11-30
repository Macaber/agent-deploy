package controller

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	aiv1alpha1 "github.com/example/workspace-operator/api/v1alpha1"
)

var _ = Describe("Unified gateway ingress switch", func() {
	ws := func(namespace string, annotations map[string]string) *aiv1alpha1.Workspace {
		return &aiv1alpha1.Workspace{
			ObjectMeta: metav1.ObjectMeta{Name: "ws-demo", Namespace: namespace, Annotations: annotations},
		}
	}

	It("always honours the per-Workspace annotation", func() {
		r := &WorkspaceReconciler{}
		Expect(r.useUnifiedGateway(ws("bocomwork", map[string]string{UnifiedGatewayAnnotation: "true"}))).To(BeTrue())
		Expect(r.useUnifiedGateway(ws("bocomwork", map[string]string{UnifiedGatewayAnnotation: "false"}))).To(BeFalse())
	})

	It("applies the cluster-wide switch to every namespace when no scope is set", func() {
		r := &WorkspaceReconciler{DisablePerWorkspaceIngress: true}
		Expect(r.useUnifiedGateway(ws("bocomwork", nil))).To(BeTrue())
		Expect(r.useUnifiedGateway(ws("other", nil))).To(BeTrue())
	})

	It("limits the cluster-wide switch to the configured namespaces", func() {
		r := &WorkspaceReconciler{
			DisablePerWorkspaceIngress: true,
			UnifiedGatewayNamespaces:   map[string]struct{}{"bocomwork": {}},
		}
		Expect(r.useUnifiedGateway(ws("bocomwork", nil))).To(BeTrue())
		Expect(r.useUnifiedGateway(ws("other", nil))).To(BeFalse())
	})

	It("does nothing while the switch is off and there is no annotation", func() {
		r := &WorkspaceReconciler{}
		Expect(r.useUnifiedGateway(ws("bocomwork", nil))).To(BeFalse())
	})
})

var _ = Describe("BuildWorkspaceIngress", func() {
	It("builds the exact object the operator used to create", func() {
		ws := &aiv1alpha1.Workspace{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "ws-demo",
				Namespace: "bocomwork",
				Labels:    map[string]string{"custom": "value"},
			},
		}

		ing := BuildWorkspaceIngressForDomain(ws, "ws-demo-svc", "bocomcode")

		Expect(ing.Name).To(Equal("ws-demo-ingress"))
		Expect(ing.Namespace).To(Equal("bocomwork"))
		Expect(ing.Labels).To(HaveKeyWithValue("app", "workspace"))
		Expect(ing.Labels).To(HaveKeyWithValue("workspace", "ws-demo"))
		Expect(ing.Labels).To(HaveKeyWithValue("custom", "value"))
		Expect(ing.Annotations).To(HaveKeyWithValue("nginx.ingress.kubernetes.io/proxy-read-timeout", "86400"))
		Expect(ing.Annotations).To(HaveKeyWithValue("nginx.ingress.kubernetes.io/limit-connections", "200"))
		Expect(ing.Annotations).To(HaveKeyWithValue("nginx.ingress.kubernetes.io/proxy-next-upstream", "error timeout invalid_header http_502 http_503"))

		Expect(ing.Spec.IngressClassName).NotTo(BeNil())
		Expect(*ing.Spec.IngressClassName).To(Equal("nginx"))
		Expect(ing.Spec.Rules).To(HaveLen(1))
		Expect(ing.Spec.Rules[0].Host).To(Equal("ws-demo.bocomcode"))
		path := ing.Spec.Rules[0].HTTP.Paths
		Expect(path).To(HaveLen(1))
		Expect(path[0].Path).To(Equal("/"))
		Expect(*path[0].PathType).To(Equal(networkingv1.PathTypePrefix))
		Expect(path[0].Backend.Service).NotTo(BeNil())
		Expect(path[0].Backend.Service.Name).To(Equal("ws-demo-svc"))
		Expect(path[0].Backend.Service.Port.Number).To(Equal(int32(80)))
	})
})
