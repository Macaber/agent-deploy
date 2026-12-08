package egress

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func TestDeployManifestsDecodeIntoAPITypes(t *testing.T) {
	root := ""
	for _, r := range []string{".", "..", "../.."} {
		if _, err := os.Stat(filepath.Join(r, "go.mod")); err == nil {
			root = r
			break
		}
	}
	if root == "" {
		t.Fatal("repository root not found")
	}
	for _, rel := range []string{
		"deploy/egress-proxy.yaml",
		"deploy/production-egress/egress-install.yaml",
		"deploy/production-egress/egress-boundary.old.yaml",
		"deploy/production-egress/egress-boundary.new.yaml",
		"deploy/api-server-deploy.yaml",
	} {
		t.Run(rel, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(root, rel))
			if err != nil {
				t.Fatal(err)
			}
			dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))), 4096)
			for i := 1; ; i++ {
				var doc map[string]any
				if err := dec.Decode(&doc); err != nil {
					if err == io.EOF {
						break
					}
					t.Fatalf("document %d: %v", i, err)
				}
				if doc == nil {
					continue
				}
				kind, _ := doc["kind"].(string)
				name := ""
				if meta, ok := doc["metadata"].(map[string]any); ok {
					name, _ = meta["name"].(string)
				}
				// egress-install.yaml is cluster-agnostic: per-cluster inventory must stay in egress-boundary.<cluster>.yaml.
				if rel == "deploy/production-egress/egress-install.yaml" && kind == "ConfigMap" {
					t.Fatalf("document %d: ConfigMap %q must live in egress-boundary.<cluster>.yaml, not in egress-install.yaml", i, name)
				}
				if strings.HasPrefix(rel, "deploy/production-egress/egress-boundary.") {
					data, _ := doc["data"].(map[string]any)
					if kind != "ConfigMap" || name != BoundaryConfigMapName || data["EGRESS_DNS_SERVERS"] == nil || data[BoundaryProtectedKey] == nil {
						t.Fatalf("document %d: %s must only contain ConfigMap %s with EGRESS_DNS_SERVERS and %s", i, rel, BoundaryConfigMapName, BoundaryProtectedKey)
					}
				}
				var into any
				switch kind {
				case "Deployment":
					into = &appsv1.Deployment{}
				case "PodDisruptionBudget":
					into = &policyv1.PodDisruptionBudget{}
				case "Role":
					into = &rbacv1.Role{}
				case "RoleBinding":
					into = &rbacv1.RoleBinding{}
				case "ClusterRole":
					into = &rbacv1.ClusterRole{}
				case "ClusterRoleBinding":
					into = &rbacv1.ClusterRoleBinding{}
				case "Service":
					into = &corev1.Service{}
				case "ServiceAccount":
					into = &corev1.ServiceAccount{}
				case "ConfigMap":
					into = &corev1.ConfigMap{}
				case "Ingress":
					into = &networkingv1.Ingress{}
				default:
					t.Fatalf("document %d: kind %q is not covered by this test; add it", i, kind)
				}
				b, err := json.Marshal(doc)
				if err != nil {
					t.Fatal(err)
				}
				jd := json.NewDecoder(bytes.NewReader(b))
				jd.DisallowUnknownFields()
				if err := jd.Decode(into); err != nil {
					t.Fatalf("document %d (%s/%s) is rejected by the Kubernetes API types: %v", i, kind, name, err)
				}
			}
		})
	}
}
