package egress

import (
	"strings"
	"testing"
)

func TestPolicyRejectsProtectedAndPreservesIngress(t *testing.T) {
	c := Config{IPs: []IP{{CIDR: "12.244.167.46/32", Protocol: "TCP", Port: 80}}}
	if _, err := c.WorkspacePolicy("work", "proxy", nil, nil); err == nil {
		t.Fatal("missing protected inventory accepted")
	}
	if _, err := c.WorkspacePolicy("work", "proxy", []string{"12.244.167.0/24"}, nil); err == nil {
		t.Fatal("protected target accepted")
	}
	p, err := c.WorkspacePolicy("work", "proxy", []string{"10.0.0.0/8"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Spec.Ingress) != 0 || len(p.Spec.PolicyTypes) != 1 || p.Spec.PolicyTypes[0] != "Egress" {
		t.Fatal("ingress changed")
	}
	if len(p.Spec.Egress) != 2 {
		t.Fatal("unexpected allowances")
	}
	c.IPs[0].CIDR = "12.244.0.0/16"
	p, err = c.WorkspacePolicy("work", "proxy", []string{"12.244.167.0/24"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Spec.Egress[1].To[0].IPBlock.Except) != 1 {
		t.Fatal("protected subnet not excluded")
	}
}

// The save-time precheck must agree with the policy builder on every direct
// rule, otherwise the API accepts what the Operator then refuses to apply.
func TestCheckProtectedMatchesPolicyBuilder(t *testing.T) {
	protected := []string{"10.244.0.0/16", "10.243.0.0/16", "192.0.2.1/32"}
	for _, c := range []Config{
		{IPs: []IP{{CIDR: "10.243.0.10/32", Protocol: "UDP", Port: 53}}},
		{IPs: []IP{{CIDR: "10.243.0.0/16", Protocol: "TCP", Port: 443}}},
		{IPs: []IP{{CIDR: "0.0.0.0/1", Protocol: "TCP", Port: 443}}},
		{IPs: []IP{{CIDR: "198.51.100.0/24", Protocol: "TCP", Port: 80}}},
	} {
		_, policyErr := c.WorkspacePolicy("work", "proxy", protected, nil)
		checkErr := c.CheckProtected(protected)
		if (policyErr == nil) != (checkErr == nil) {
			t.Fatalf("disagreement for %+v: policy=%v check=%v", c.IPs, policyErr, checkErr)
		}
		if policyErr != nil && !strings.Contains(policyErr.Error(), "targets protected addresses") {
			t.Fatalf("unexpected policy error: %v", policyErr)
		}
	}
	if err := (Config{IPs: []IP{{CIDR: "198.51.100.0/24", Protocol: "TCP", Port: 80}}}).CheckProtected(nil); err == nil {
		t.Fatal("empty inventory accepted")
	}
	if err := (Config{}).CheckProtected(nil); err != nil {
		t.Fatal("config without direct rules must not need an inventory", err)
	}
	if err := (Config{IPs: []IP{{CIDR: "198.51.100.0/24", Protocol: "TCP", Port: 80}}}).CheckProtected([]string{"10.0.0.1"}); err == nil {
		t.Fatal("non-canonical inventory accepted")
	}
	// The DNS rule the production runbook recommends is a service, never a
	// direct ClusterIP rule: the ClusterIP sits inside the protected Service CIDR.
	dns := Config{Services: []Service{
		{Name: "dns-udp", Namespace: "kube-system", PodSelector: map[string]string{"k8s-app": "kube-dns"}, Protocol: "UDP", Port: 53},
		{Name: "dns-tcp", Namespace: "kube-system", PodSelector: map[string]string{"k8s-app": "kube-dns"}, Protocol: "TCP", Port: 53},
	}}
	if err := dns.MigrationCheck(); err != nil {
		t.Fatal(err)
	}
	if err := dns.CheckProtected(protected); err != nil {
		t.Fatal("service DNS rule tripped the direct-rule gate", err)
	}
	if err := (Config{IPs: []IP{{CIDR: "10.243.0.10/32", Protocol: "UDP", Port: 53}, {CIDR: "10.243.0.10/32", Protocol: "TCP", Port: 53}}}).CheckProtected(protected); err == nil {
		t.Fatal("ClusterIP DNS rule accepted")
	}
}

// Controller-wide exceptions from the legacy shared policy (e.g. OTel) must
// survive migration into the strict policy, exactly once, and never widen into
// a Workspace-to-Workspace allowance.
func TestPolicyInheritsBaseServices(t *testing.T) {
	otel := Service{Name: "otel", Namespace: "monitoring", PodSelector: map[string]string{"app.kubernetes.io/name": "otel-collector"}, Protocol: "TCP", Port: 4318}
	c := Config{Services: []Service{
		{Name: "dns-udp", Namespace: "kube-system", PodSelector: map[string]string{"k8s-app": "kube-dns"}, Protocol: "UDP", Port: 53},
		{Name: "dns-tcp", Namespace: "kube-system", PodSelector: map[string]string{"k8s-app": "kube-dns"}, Protocol: "TCP", Port: 53},
	}}
	p, err := c.WorkspacePolicy("work", "proxy", []string{"10.0.0.0/8"}, []Service{otel, otel})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Spec.Egress) != 4 {
		t.Fatalf("expected proxy + 2 DNS + 1 inherited rule, got %d", len(p.Spec.Egress))
	}
	last := p.Spec.Egress[3]
	if last.To[0].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "monitoring" || last.To[0].PodSelector.MatchLabels["app.kubernetes.io/name"] != "otel-collector" {
		t.Fatalf("inherited rule missing: %+v", last)
	}
	excluded := false
	for _, req := range last.To[0].PodSelector.MatchExpressions {
		if req.Key == "app" && req.Operator == "NotIn" && len(req.Values) == 1 && req.Values[0] == "workspace" {
			excluded = true
			break
		}
	}
	if !excluded {
		t.Fatal("inherited rule could select Workspace Pods")
	}
	// An administrator entry identical to the inherited one must not duplicate.
	c.Services = append(c.Services, otel)
	p, err = c.WorkspacePolicy("work", "proxy", []string{"10.0.0.0/8"}, []Service{otel})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Spec.Egress) != 4 {
		t.Fatalf("duplicate inherited rule: %d rules", len(p.Spec.Egress))
	}
}

func TestHTTPURLRulesNeverYieldNetworkPolicyRules(t *testing.T) {
	c := Config{Services: []Service{{Name: "dns", Namespace: "kube-system", PodSelector: map[string]string{"k8s-app": "kube-dns"}, Protocol: "UDP", Port: 53}}, HTTPURLs: []HTTPURL{
		{Host: "12.244.130.39", Port: 80, Path: "/v1/chat/completions", MatchType: "exact", Methods: []string{"POST"}},
		{Host: "model.internal.bocom.com", Port: 8080, Path: "/api", MatchType: "prefix"},
	}}
	p, err := c.WorkspacePolicy("work", "proxy", []string{"10.0.0.0/8"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Spec.Egress) != 2 {
		t.Fatalf("httpURLs must only leave the proxy + DNS rules, got %d", len(p.Spec.Egress))
	}
	for _, rule := range p.Spec.Egress {
		for _, to := range rule.To {
			if to.IPBlock != nil {
				t.Fatalf("httpURLs produced a direct IPBlock rule: %+v", to.IPBlock)
			}
		}
	}
	if _, err := c.WorkspacePolicy("work", "proxy", []string{"12.244.130.0/24"}, nil); err == nil || !strings.Contains(err.Error(), "httpURL rule 12.244.130.39 targets protected addresses") {
		t.Fatalf("protected httpURL host accepted by the policy builder: %v", err)
	}
	if err := c.CheckProtected([]string{"10.0.0.0/8"}); err != nil {
		t.Fatal("unprotected httpURL host rejected", err)
	}
	if err := c.CheckProtected(nil); err == nil {
		t.Fatal("IPv4 httpURL host without inventory accepted")
	}
	if err := c.CheckProtected([]string{"12.244.130.0/24"}); err == nil || !strings.Contains(err.Error(), "httpURL rule 12.244.130.39 targets protected addresses") {
		t.Fatalf("protected httpURL host accepted by the precheck: %v", err)
	}
	nameOnly := Config{HTTPURLs: []HTTPURL{{Host: "model.internal.bocom.com", Port: 8080, Path: "/api", MatchType: "prefix"}}}
	if err := nameOnly.CheckProtected(nil); err != nil {
		t.Fatalf("domain-only httpURLs must not require the inventory: %v", err)
	}
}
