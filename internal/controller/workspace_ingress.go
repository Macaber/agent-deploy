package controller

import (
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	aiv1alpha1 "github.com/example/workspace-operator/api/v1alpha1"
)

const (
	// UnifiedGatewayAnnotation opts a single Workspace into the unified gateway
	// before --disable-per-workspace-ingress is enabled cluster-wide.
	UnifiedGatewayAnnotation = "ai.example.com/unified-gateway"
	// UnifiedWildcardIngressName is the static Ingress in front of
	// workspace-gateway. Cleanup tools must never delete it.
	UnifiedWildcardIngressName = "workspace-unified-wildcard-ingress"
)

// workspaceIngressAnnotations returns a fresh copy so callers cannot mutate a
// shared map.
func workspaceIngressAnnotations() map[string]string {
	return map[string]string{
		"nginx.ingress.kubernetes.io/ssl-redirect":              "false",
		"nginx.ingress.kubernetes.io/proxy-connect-timeout":     "10",
		"nginx.ingress.kubernetes.io/proxy-body-size":           "100m",
		"nginx.ingress.kubernetes.io/proxy-read-timeout":        "86400",
		"nginx.ingress.kubernetes.io/proxy-send-timeout":        "86400",
		"nginx.ingress.kubernetes.io/proxy-buffering":           "off",
		"nginx.ingress.kubernetes.io/proxy-http-version":        "1.1",
		"nginx.ingress.kubernetes.io/limit-connections":         "200",
		"nginx.ingress.kubernetes.io/proxy-next-upstream":       "error timeout invalid_header http_502 http_503",
		"nginx.ingress.kubernetes.io/proxy-next-upstream-tries": "3",
	}
}

// BuildWorkspaceIngress returns the desired per-Workspace Ingress. It is the
// single source of truth shared by the reconciler and the cleanup/rebuild
// tool, so a rollback recreates exactly the same object the operator would.
func BuildWorkspaceIngress(ws *aiv1alpha1.Workspace, svcName string) *networkingv1.Ingress {
	return BuildWorkspaceIngressForDomain(ws, svcName, workspaceDomain())
}

// BuildWorkspaceIngressForDomain is BuildWorkspaceIngress with an explicit
// domain, for one-shot tools that must not depend on their own environment.
func BuildWorkspaceIngressForDomain(ws *aiv1alpha1.Workspace, svcName, domain string) *networkingv1.Ingress {
	pathType := networkingv1.PathTypePrefix
	ingressClassName := "nginx"
	return &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name:        ws.Name + "-ingress",
			Namespace:   ws.Namespace,
			Labels:      buildWorkspaceLabels(ws),
			Annotations: workspaceIngressAnnotations(),
		},
		Spec: networkingv1.IngressSpec{
			IngressClassName: &ingressClassName,
			Rules: []networkingv1.IngressRule{
				{
					Host: workspaceHost(ws.Name, domain),
					IngressRuleValue: networkingv1.IngressRuleValue{
						HTTP: &networkingv1.HTTPIngressRuleValue{
							Paths: []networkingv1.HTTPIngressPath{
								{
									Path:     "/",
									PathType: &pathType,
									Backend: networkingv1.IngressBackend{
										Service: &networkingv1.IngressServiceBackend{
											Name: svcName,
											Port: networkingv1.ServiceBackendPort{
												Number: 80,
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

// useUnifiedGateway reports whether the operator must skip creating the
// per-Workspace Ingress. The annotation is an independent per-instance grey
// switch; the cluster-wide switch can additionally be scoped to namespaces.
func (r *WorkspaceReconciler) useUnifiedGateway(ws *aiv1alpha1.Workspace) bool {
	if ws.Annotations[UnifiedGatewayAnnotation] == "true" {
		return true
	}
	if !r.DisablePerWorkspaceIngress {
		return false
	}
	if len(r.UnifiedGatewayNamespaces) == 0 {
		return true
	}
	_, ok := r.UnifiedGatewayNamespaces[ws.Namespace]
	return ok
}
