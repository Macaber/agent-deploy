package main

import (
	"os"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

const deployManifest = "../../deploy/workspace-gateway-deploy.yaml"

// The gateway Pod must never carry the labels that select it into the
// Workspace egress NetworkPolicy (which denies the Pod CIDR range): with them
// the gateway could not reach a single Workspace Pod (verified on UAT).
func TestDeployManifestNeverCarriesWorkspacePolicyLabels(t *testing.T) {
	raw, err := os.ReadFile(deployManifest)
	if err != nil {
		t.Fatalf("read %s: %v", deployManifest, err)
	}
	documents := strings.Split(string(raw), "\n---")
	sawGateway, sawWildcardIngress, sawPDB, sawMetricsPort := false, false, false, false
	for _, doc := range documents {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		if strings.Contains(doc, "managed-by: workspace-operator") || strings.Contains(doc, "workspace.bocom.io/egress-version:") {
			t.Errorf("manifest sets a Workspace policy label:\n%s", doc)
		}
		var obj map[string]any
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			t.Fatalf("parse document: %v", err)
		}
		kind, _ := obj["kind"].(string)
		metadata, _ := obj["metadata"].(map[string]any)
		name, _ := metadata["name"].(string)
		switch {
		case kind == "Deployment" && name == "workspace-gateway":
			sawGateway = true
			spec := obj["spec"].(map[string]any)
			if replicas, _ := spec["replicas"].(float64); replicas != 4 {
				t.Errorf("replicas = %v, want 4", spec["replicas"])
			}
			tmpl := spec["template"].(map[string]any)
			meta := tmpl["metadata"].(map[string]any)
			labels, _ := meta["labels"].(map[string]any)
			for k := range labels {
				if strings.HasPrefix(k, "app.kubernetes.io/managed-by") || strings.HasPrefix(k, "workspace.bocom.io/") {
					t.Errorf("gateway Pod label %q is selected by the Workspace NetworkPolicy", k)
				}
			}
			pod := tmpl["spec"].(map[string]any)
			if grace, _ := pod["terminationGracePeriodSeconds"].(float64); grace != 65 {
				t.Errorf("terminationGracePeriodSeconds = %v, want 65", pod["terminationGracePeriodSeconds"])
			}
			containers := pod["containers"].([]any)
			c := containers[0].(map[string]any)
			env := c["env"].([]any)
			var backendSource string
			for _, e := range env {
				kv := e.(map[string]any)
				if kv["name"] == "BACKEND_SOURCE" {
					backendSource, _ = kv["value"].(string)
				}
			}
			if backendSource != backendEndpointSlice {
				t.Errorf("BACKEND_SOURCE = %q, want %q (Phase 1 must not read Pods)", backendSource, backendEndpointSlice)
			}
			if c["readinessProbe"] == nil || c["livenessProbe"] == nil {
				t.Error("gateway container must define readiness and liveness probes")
			}
			// The image is distroless: a preStop `sleep` can never run there,
			// so the drain delay must live in the binary (--drain-delay), and
			// drain + shutdown grace must fit inside the pod grace period.
			if lifecycle, _ := c["lifecycle"].(map[string]any); lifecycle != nil {
				if _, hasPreStop := lifecycle["preStop"]; hasPreStop {
					t.Error("gateway container must not rely on a preStop hook (distroless has no shell or sleep)")
				}
			}
			flagDuration := func(name string) time.Duration {
				for _, a := range c["args"].([]any) {
					s, _ := a.(string)
					if strings.HasPrefix(s, "--"+name+"=") {
						d, err := time.ParseDuration(strings.TrimPrefix(s, "--"+name+"="))
						if err != nil {
							t.Errorf("invalid --%s value %q: %v", name, s, err)
						}
						return d
					}
				}
				t.Errorf("gateway container must pass --%s explicitly", name)
				return 0
			}
			grace, _ := pod["terminationGracePeriodSeconds"].(float64)
			if total := flagDuration("drain-delay") + flagDuration("shutdown-grace"); total >= time.Duration(grace*float64(time.Second)) {
				t.Errorf("drain-delay + shutdown-grace = %s, must stay below terminationGracePeriodSeconds = %vs", total, grace)
			}
		case kind == "Ingress" && name == "workspace-unified-wildcard-ingress":
			sawWildcardIngress = true
			spec := obj["spec"].(map[string]any)
			rules := spec["rules"].([]any)
			host, _ := rules[0].(map[string]any)["host"].(string)
			if !strings.HasPrefix(host, "*.") {
				t.Errorf("wildcard ingress host = %q", host)
			}
			ann, _ := metadata["annotations"].(map[string]any)
			if v, _ := ann["nginx.ingress.kubernetes.io/proxy-next-upstream"].(string); strings.Contains(v, "http_502") || strings.Contains(v, "http_503") {
				t.Errorf("wildcard ingress must not retry gateway 502/503 responses: %q", v)
			}
			if _, hasLimit := ann["nginx.ingress.kubernetes.io/limit-connections"]; hasLimit {
				t.Error("wildcard ingress must not set per-IP limit-connections (all clients share the outer Nginx IP)")
			}
		case kind == "PodDisruptionBudget" && name == "workspace-gateway":
			sawPDB = true
		case kind == "Service" && name == "workspace-gateway":
			// deploy/prometheus discovers targets by Service port name; the
			// gateway's /metrics lives on the ops port and must be reachable
			// through the Service or it is silently never scraped.
			spec := obj["spec"].(map[string]any)
			for _, raw := range spec["ports"].([]any) {
				port := raw.(map[string]any)
				if port["name"] == "metrics" && port["targetPort"] == "ops" && port["port"] == float64(9090) {
					sawMetricsPort = true
				}
			}
		}
	}
	if !sawGateway || !sawWildcardIngress || !sawPDB || !sawMetricsPort {
		t.Errorf("manifest must contain the gateway Deployment, wildcard Ingress, PDB and Service metrics port (got %v/%v/%v/%v)", sawGateway, sawWildcardIngress, sawPDB, sawMetricsPort)
	}
}
