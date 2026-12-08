package egress

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRejectInvalidRules(t *testing.T) {
	cases := []Config{
		{IPs: []IP{{CIDR: "0.0.0.0/0", Protocol: "TCP", Port: 80}}},
		{IPs: []IP{{CIDR: "12.244.167.46/24", Protocol: "TCP", Port: 80}}},
		{IPs: []IP{{CIDR: "12.244.167.46/32", Protocol: "ICMP", Port: 80}}},
		{Domains: []Domain{{Host: "*.example.com", Port: 443}}},
		{Domains: []Domain{{Host: "example.com/path", Port: 443}}},
		{Domains: []Domain{{Host: "127.0.0.1", Port: 443}}},
		{Domains: []Domain{{Host: "example.com", Port: 0}}},
		{Domains: []Domain{{Host: "example.com", Port: 443}, {Host: "example.com", Port: 443}}},
		{Services: []Service{{Name: "dns", Namespace: "kube-system", Port: 53, Protocol: "UDP"}}},
		{Services: []Service{{Name: "dns", Namespace: "kube-system", Protocol: "TCP", Port: 53, PodSelector: map[string]string{"k8s app": "kube-dns"}}}},
		{Services: []Service{{Name: "dns", Namespace: "kube-system", Protocol: "TCP", Port: 53, PodSelector: map[string]string{"k8s-app": "kube dns"}}}},
		{Services: []Service{{Name: "dns", Namespace: "kube-system", Protocol: "TCP", Port: 53, PodSelector: map[string]string{"": "kube-dns"}}}},
	}
	for i, c := range cases {
		if c.Validate() == nil {
			t.Errorf("case %d accepted", i)
		}
	}
}
func TestAcceptExplicitRules(t *testing.T) {
	c := Config{IPs: []IP{{CIDR: "12.244.167.46/32", Protocol: "TCP", Port: 80}}, Domains: []Domain{{Host: "gateway.example.com", Port: 443}}, Services: []Service{{Name: "dns", Namespace: "kube-system", PodSelector: map[string]string{"k8s-app": "kube-dns"}, Protocol: "UDP", Port: 53}}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	first := c.Revision()
	c.Domains[0].Port = 8443
	if first == c.Revision() {
		t.Fatal("revision did not change")
	}
	if err := (Config{}).Validate(); err != nil {
		t.Fatal("empty deny-all must be valid", err)
	}
}

func TestAcceptHTTPURLRules(t *testing.T) {
	c := Config{Services: []Service{{Name: "dns", Namespace: "kube-system", PodSelector: map[string]string{"k8s-app": "kube-dns"}, Protocol: "UDP", Port: 53}}, HTTPURLs: []HTTPURL{
		{Host: "12.244.130.39", Port: 80, Path: "/v1/chat/completions", MatchType: "exact", Methods: []string{"POST"}},
		{Host: "12.244.130.39", Port: 80, Path: "/v1/models", MatchType: "prefix", Methods: []string{"GET"}},
		{Host: "model.internal.bocom.com", Port: 8080, Path: "/", MatchType: "prefix"},
		{Host: "model.internal.bocom.com", Port: 443, Path: "/api", MatchType: "exact", Methods: []string{"GET", "HEAD"}},
	}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	first := c.Revision()
	c.HTTPURLs[0].Methods = []string{"GET"}
	if first == c.Revision() {
		t.Fatal("revision did not change with httpURLs")
	}
	historical := Config{IPs: []IP{{CIDR: "12.244.167.46/32", Protocol: "TCP", Port: 80}}, Domains: []Domain{{Host: "gateway.example.com", Port: 443}}}
	if historical.Revision() != (Config{Mode: ModeAllowlist, IPs: historical.IPs, Domains: historical.Domains, HTTPURLs: []HTTPURL{}}).Revision() {
		t.Fatal("empty httpURLs must not change the historical revision")
	}
	b, _ := json.Marshal(Config{})
	if strings.Contains(string(b), "httpURLs") {
		t.Fatalf("empty httpURLs must be omitted from JSON: %s", b)
	}
}

func TestRejectInvalidHTTPURLRules(t *testing.T) {
	base := HTTPURL{Host: "12.244.130.39", Port: 80, Path: "/v1/models", MatchType: "prefix", Methods: []string{"GET"}}
	cases := []HTTPURL{
		{Host: "012.244.130.39", Port: 80, Path: "/v1", MatchType: "prefix"},
		{Host: "12.244.130.039", Port: 80, Path: "/v1", MatchType: "prefix"},
		{Host: "12.244.130.39/32", Port: 80, Path: "/v1", MatchType: "prefix"},
		{Host: "::1", Port: 80, Path: "/v1", MatchType: "prefix"},
		{Host: "Model.Internal.Bocom.com", Port: 80, Path: "/v1", MatchType: "prefix"},
		{Host: "model", Port: 80, Path: "/v1", MatchType: "prefix"},
		{Host: "model_internal.bocom.com", Port: 80, Path: "/v1", MatchType: "prefix"},
		{Host: "12.244.130.39", Port: 0, Path: "/v1", MatchType: "prefix"},
		{Host: "12.244.130.39", Port: 65536, Path: "/v1", MatchType: "prefix"},
		{Host: "12.244.130.39", Port: 80, Path: "/v1", MatchType: "regex"},
		{Host: "12.244.130.39", Port: 80, Path: "/v1", MatchType: ""},
		{Host: "12.244.130.39", Port: 80, Path: "v1", MatchType: "prefix"},
		{Host: "12.244.130.39", Port: 80, Path: "", MatchType: "prefix"},
		{Host: "12.244.130.39", Port: 80, Path: "/v1/../admin", MatchType: "prefix"},
		{Host: "12.244.130.39", Port: 80, Path: "/v1/./admin", MatchType: "prefix"},
		{Host: "12.244.130.39", Port: 80, Path: "/v1//models", MatchType: "prefix"},
		{Host: "12.244.130.39", Port: 80, Path: "/v1/models?x=1", MatchType: "prefix"},
		{Host: "12.244.130.39", Port: 80, Path: "/v1/models#f", MatchType: "prefix"},
		{Host: "12.244.130.39", Port: 80, Path: "/v1/models%2f", MatchType: "prefix"},
		{Host: "12.244.130.39", Port: 80, Path: "/v1\\models", MatchType: "prefix"},
		{Host: "12.244.130.39", Port: 80, Path: "/v1 models", MatchType: "prefix"},
		{Host: "12.244.130.39", Port: 80, Path: "/v1/\xc3\xa9", MatchType: "prefix"},
		{Host: "12.244.130.39", Port: 80, Path: "/v1/", MatchType: "exact"},
		{Host: "12.244.130.39", Port: 80, Path: "/" + strings.Repeat("a", 512), MatchType: "prefix"},
		{Host: "12.244.130.39", Port: 80, Path: "/v1", MatchType: "prefix", Methods: []string{"CONNECT"}},
		{Host: "12.244.130.39", Port: 80, Path: "/v1", MatchType: "prefix", Methods: []string{"get"}},
		{Host: "12.244.130.39", Port: 80, Path: "/v1", MatchType: "prefix", Methods: []string{"TRACE"}},
		{Host: "12.244.130.39", Port: 80, Path: "/v1", MatchType: "prefix", Methods: []string{"GET", "GET"}},
	}
	for i, r := range cases {
		c := Config{HTTPURLs: []HTTPURL{r}}
		if c.Validate() == nil {
			t.Errorf("case %d accepted: %+v", i, r)
		}
	}
	dup := Config{HTTPURLs: []HTTPURL{base, {Host: "12.244.130.39", Port: 80, Path: "/v1/models", MatchType: "prefix", Methods: []string{"GET"}}}}
	if dup.Validate() == nil {
		t.Error("duplicate httpURL rule accepted")
	}
	methodOrder := Config{HTTPURLs: []HTTPURL{
		{Host: "12.244.130.39", Port: 80, Path: "/v1", MatchType: "prefix", Methods: []string{"GET", "POST"}},
		{Host: "12.244.130.39", Port: 80, Path: "/v1", MatchType: "prefix", Methods: []string{"POST", "GET"}},
	}}
	if methodOrder.Validate() == nil {
		t.Error("same rule with reordered methods accepted")
	}
	conflicts := []Config{
		{Domains: []Domain{{Host: "model.internal.bocom.com", Port: 8080}}, HTTPURLs: []HTTPURL{{Host: "model.internal.bocom.com", Port: 8080, Path: "/", MatchType: "prefix"}}},
		{IPs: []IP{{CIDR: "12.244.130.39/32", Protocol: "TCP", Port: 80}}, HTTPURLs: []HTTPURL{base}},
		{IPs: []IP{{CIDR: "12.244.130.0/24", Protocol: "TCP", Port: 80}}, HTTPURLs: []HTTPURL{base}},
	}
	for i, c := range conflicts {
		if c.Validate() == nil {
			t.Errorf("conflict case %d accepted", i)
		}
	}
	allowed := []Config{
		{IPs: []IP{{CIDR: "12.244.130.39/32", Protocol: "TCP", Port: 443}}, HTTPURLs: []HTTPURL{base}},
		{IPs: []IP{{CIDR: "12.244.130.39/32", Protocol: "UDP", Port: 80}}, HTTPURLs: []HTTPURL{base}},
		{Domains: []Domain{{Host: "model.internal.bocom.com", Port: 443}}, HTTPURLs: []HTTPURL{{Host: "model.internal.bocom.com", Port: 80, Path: "/", MatchType: "prefix"}}},
	}
	for i, c := range allowed {
		if err := c.Validate(); err != nil {
			t.Errorf("non-conflicting case %d rejected: %v", i, err)
		}
	}
}
