package egress

import (
	"encoding/json"
	"net/netip"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func TestRoutesUseExactAuthorityAndLocalDenial(t *testing.T) {
	c := Config{Domains: []Domain{{Host: "model.example.com", Port: 443}}}
	b, err := c.Routes()
	if err != nil {
		t.Fatal(err)
	}
	var snapshot struct {
		Version   string `json:"version_info"`
		Resources []struct {
			Hosts []struct {
				Domains []string         `json:"domains"`
				Routes  []map[string]any `json:"routes"`
			} `json:"virtual_hosts"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(b, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Version != c.Revision() {
		t.Fatal("missing revision")
	}
	hosts := snapshot.Resources[0].Hosts
	if len(hosts) != 2 || len(hosts[0].Domains) != 1 || hosts[0].Domains[0] != "model.example.com:443" {
		t.Fatalf("unexpected authority matching: %s", b)
	}
	for _, r := range hosts[1].Routes {
		if _, ok := r["route"]; ok {
			t.Fatal("default route forwards")
		}
		if r["direct_response"].(map[string]any)["status"] != float64(403) {
			t.Fatal("default route does not deny")
		}
	}
	empty, err := (Config{}).Routes()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(empty), `"cluster": "forward"`) {
		t.Fatal("empty policy forwards traffic")
	}
}

func TestStreamingRoutesDisableIdleCutoff(t *testing.T) {
	c := Config{Domains: []Domain{{Host: "model.example.com", Port: 443}}}
	b, err := c.Routes()
	if err != nil {
		t.Fatal(err)
	}
	var snapshot map[string]any
	if err = json.Unmarshal(b, &snapshot); err != nil {
		t.Fatal(err)
	}
	resource := snapshot["resources"].([]any)[0].(map[string]any)
	hosts := resource["virtual_hosts"].([]any)
	routes := hosts[0].(map[string]any)["routes"].([]any)
	for _, raw := range routes {
		route := raw.(map[string]any)["route"].(map[string]any)
		if route["timeout"] != "0s" || route["idle_timeout"] != "0s" {
			t.Fatal("authorized stream can time out", route)
		}
	}
}

// CONNECT authority matching must follow virtual-host semantics
// (case-insensitive) so mixed-case clients are forwarded, not 404'd. A port-less
// CONNECT is rejected by Envoy's HCM (400) before routing, so no route is
// emitted for it even for port-80 rules.
func TestConnectAuthorityMatchIsCaseInsensitive(t *testing.T) {
	c := Config{Domains: []Domain{{Host: "model.example.com", Port: 443}, {Host: "plain.example.com", Port: 80}}}
	b, err := c.Routes()
	if err != nil {
		t.Fatal(err)
	}
	var snapshot struct {
		Resources []struct {
			Hosts []struct {
				Domains []string `json:"domains"`
				Routes  []struct {
					Match struct {
						Connect *struct{} `json:"connect_matcher"`
						Headers []struct {
							Name   string `json:"name"`
							String struct {
								Exact      string `json:"exact"`
								IgnoreCase *bool  `json:"ignore_case"`
							} `json:"string_match"`
						} `json:"headers"`
					} `json:"match"`
					Route map[string]any `json:"route"`
				} `json:"routes"`
			} `json:"virtual_hosts"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(b, &snapshot); err != nil {
		t.Fatal(err)
	}
	hosts := snapshot.Resources[0].Hosts
	connectAuthorities := func(host int) []string {
		var out []string
		for _, r := range hosts[host].Routes {
			if r.Match.Connect == nil || r.Route == nil {
				continue
			}
			h := r.Match.Headers[0]
			if h.Name != ":authority" || h.String.IgnoreCase == nil || !*h.String.IgnoreCase {
				t.Fatalf("authority match for %v is case-sensitive: %+v", hosts[host].Domains, h)
			}
			out = append(out, h.String.Exact)
		}
		return out
	}
	if got := connectAuthorities(0); len(got) != 1 || got[0] != "model.example.com:443" {
		t.Fatalf("443 rule CONNECT routes: %v", got)
	}
	if got := connectAuthorities(1); len(got) != 1 || got[0] != "plain.example.com:80" {
		t.Fatalf("80 rule CONNECT routes: %v", got)
	}
}

// Envoy's per-cluster defaults (1024 connections) are a 503 cliff for
// long-lived CONNECT tunnels, and without keepalive a peer that vanishes
// without FIN/RST pins an upstream connection forever.
func TestBootstrapClusterHasCircuitBreakersAndKeepalive(t *testing.T) {
	b, err := Bootstrap("node", "/var/lib/envoy/routes.json")
	if err != nil {
		t.Fatal(err)
	}
	var bootstrap struct {
		Static struct {
			Clusters []struct {
				Name            string `json:"name"`
				CircuitBreakers struct {
					Thresholds []struct {
						MaxConnections     int `json:"max_connections"`
						MaxPendingRequests int `json:"max_pending_requests"`
						MaxRequests        int `json:"max_requests"`
					} `json:"thresholds"`
				} `json:"circuit_breakers"`
				Upstream struct {
					TCPKeepalive struct {
						KeepaliveTime     int `json:"keepalive_time"`
						KeepaliveInterval int `json:"keepalive_interval"`
					} `json:"tcp_keepalive"`
				} `json:"upstream_connection_options"`
			} `json:"clusters"`
		} `json:"static_resources"`
	}
	if err := json.Unmarshal(b, &bootstrap); err != nil {
		t.Fatal(err)
	}
	if len(bootstrap.Static.Clusters) != 1 || bootstrap.Static.Clusters[0].Name != "forward" {
		t.Fatal("unexpected clusters")
	}
	c := bootstrap.Static.Clusters[0]
	if len(c.CircuitBreakers.Thresholds) != 1 || c.CircuitBreakers.Thresholds[0].MaxConnections != maxProxyConnections || c.CircuitBreakers.Thresholds[0].MaxRequests != maxProxyConnections {
		t.Fatalf("circuit breakers not raised: %+v", c.CircuitBreakers)
	}
	if c.Upstream.TCPKeepalive.KeepaliveTime == 0 || c.Upstream.TCPKeepalive.KeepaliveInterval == 0 {
		t.Fatal("tcp keepalive not configured")
	}
}

// Envoy deduplicates identical RouteConfiguration resources even when the RDS
// envelope version changes. Non-domain edits must change the resource as well.
func TestRoutesRevisionChangesResourceForDirectRuleEdits(t *testing.T) {
	configs := []Config{
		{},
		{IPs: []IP{{CIDR: "192.0.2.1/32", Protocol: "TCP", Port: 80}}},
		{Services: []Service{{Name: "dns", Namespace: "kube-system", PodSelector: map[string]string{"k8s-app": "kube-dns"}, Protocol: "UDP", Port: 53}}},
	}
	for _, c := range configs {
		b, err := c.Routes()
		if err != nil {
			t.Fatal(err)
		}
		var snapshot struct {
			Resources []struct {
				Metadata struct {
					Filters map[string]struct {
						Revision string `json:"revision"`
					} `json:"filter_metadata"`
				} `json:"metadata"`
			} `json:"resources"`
		}
		if err := json.Unmarshal(b, &snapshot); err != nil {
			t.Fatal(err)
		}
		if len(snapshot.Resources) != 1 || snapshot.Resources[0].Metadata.Filters["workspace.egress"].Revision != c.Revision() {
			t.Fatalf("resource lacks current revision: %s", b)
		}
		if len(c.IPs) == 0 && strings.Contains(string(b), `"cluster": "forward"`) {
			t.Fatal("direct-only policy introduced forwarding")
		}
	}
}

func TestIPv4AuthorityPatterns(t *testing.T) {
	for bits := 1; bits <= 32; bits++ {
		p := netip.PrefixFrom(netip.MustParseAddr("12.244.130.39"), bits).Masked()
		re := regexp.MustCompile(ipv4AuthorityPattern(p, 80, true))
		for _, addr := range []string{"0.0.0.0", "12.244.130.39", "12.244.130.38", "12.244.130.40", "12.244.129.255", "12.244.131.0", "127.0.0.1", "255.255.255.255"} {
			for _, suffix := range []string{"", ":80"} {
				if re.MatchString(addr+suffix) != p.Contains(netip.MustParseAddr(addr)) {
					t.Fatalf("%s mismatched %s", p, addr+suffix)
				}
			}
		}
		for _, bad := range []string{"12.244.130.39:81", "12.244.130.39:080", "012.244.130.39", "12.244.130.39.evil", "user@12.244.130.39", "12.244.130.256", "12.244.130.39:80.evil", "[::ffff:12.244.130.39]:80"} {
			if re.MatchString(bad) {
				t.Fatalf("%s accepted %s", p, bad)
			}
		}
	}
	re := regexp.MustCompile(ipv4AuthorityPattern(netip.MustParsePrefix("12.244.130.39/32"), 443, false))
	if !re.MatchString("12.244.130.39:443") || re.MatchString("12.244.130.39") || re.MatchString("12.244.130.39:80") {
		t.Fatal("CONNECT port matching")
	}
}

func TestIPRoutesExcludeUDPAndIPv6(t *testing.T) {
	for _, rule := range []IP{{CIDR: "192.0.2.0/24", Protocol: "UDP", Port: 80}, {CIDR: "2001:db8::/32", Protocol: "TCP", Port: 443}} {
		b, err := (Config{IPs: []IP{rule}}).Routes()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), `"cluster": "forward"`) {
			t.Fatal("unsupported rule forwards")
		}
	}
	c := Config{IPs: []IP{{CIDR: "192.0.2.0/24", Protocol: "TCP", Port: 80}}}
	b, err := c.Routes()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"safe_regex"`) || !strings.Contains(string(b), `"cluster": "forward"`) {
		t.Fatal("missing IP forwarding")
	}
}

// Exercise the emitted catch-all routes in order, including method and port
// constraints. This checks the generated RDS policy, not just the regex helper.
func TestIPRouteAuthorizationAndRemoval(t *testing.T) {
	c := Config{IPs: []IP{{CIDR: "12.244.130.0/24", Protocol: "TCP", Port: 80}, {CIDR: "12.244.130.39/32", Protocol: "TCP", Port: 443}, {CIDR: "12.244.130.0/24", Protocol: "UDP", Port: 53}}}
	allowed := func(c Config, method, authority string) bool {
		t.Helper()
		b, err := c.Routes()
		if err != nil {
			t.Fatal(err)
		}
		var snapshot struct {
			Resources []struct {
				Hosts []struct {
					Routes []struct {
						Match struct {
							Connect *struct{} `json:"connect_matcher"`
							Headers []struct {
								Name   string `json:"name"`
								Invert bool   `json:"invert_match"`
								String struct {
									Exact string `json:"exact"`
									Regex *struct {
										Pattern string `json:"regex"`
									} `json:"safe_regex"`
								} `json:"string_match"`
							} `json:"headers"`
						} `json:"match"`
						Route map[string]any `json:"route"`
					} `json:"routes"`
				} `json:"virtual_hosts"`
			} `json:"resources"`
		}
		if err := json.Unmarshal(b, &snapshot); err != nil {
			t.Fatal(err)
		}
		for _, route := range snapshot.Resources[0].Hosts[0].Routes {
			if (route.Match.Connect != nil) != (method == "CONNECT") {
				continue
			}
			match := true
			for _, h := range route.Match.Headers {
				value := authority
				if h.Name == ":method" {
					value = method
				}
				ok := value == h.String.Exact
				if h.String.Regex != nil {
					ok = regexp.MustCompile(h.String.Regex.Pattern).MatchString(value)
				}
				if h.Invert {
					ok = !ok
				}
				match = match && ok
			}
			if match {
				return route.Route != nil
			}
		}
		return false
	}
	for _, tc := range []struct {
		method, authority string
		want              bool
	}{
		{"GET", "12.244.130.39", true}, {"GET", "12.244.130.255:80", true},
		{"CONNECT", "12.244.130.39:443", true}, {"CONNECT", "12.244.130.39:80", true},
		{"CONNECT", "12.244.130.39", false}, {"GET", "12.244.131.0:80", false},
		{"CONNECT", "12.244.130.40:443", false}, {"GET", "12.244.130.39:53", false},
		{"GET", "unlisted.example:80", false}, {"GET", "12.244.130.39.evil:80", false},
	} {
		if got := allowed(c, tc.method, tc.authority); got != tc.want {
			t.Errorf("%s %s: got %v", tc.method, tc.authority, got)
		}
		if allowed(Config{}, tc.method, tc.authority) {
			t.Fatal("removed rule still authorized")
		}
	}
}

type routeSnapshot struct {
	Resources []struct {
		Hosts []struct {
			Name    string           `json:"name"`
			Domains []string         `json:"domains"`
			Routes  []map[string]any `json:"routes"`
		} `json:"virtual_hosts"`
	} `json:"resources"`
}

func snapshotRoutes(t *testing.T, c Config) (routeSnapshot, []byte) {
	t.Helper()
	b, err := c.Routes()
	if err != nil {
		t.Fatal(err)
	}
	var s routeSnapshot
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	return s, b
}

func TestHTTPURLHostsAreGroupedSortedAndLocallyDenied(t *testing.T) {
	c := Config{Domains: []Domain{{Host: "model.example.com", Port: 443}}, HTTPURLs: []HTTPURL{
		{Host: "12.244.130.39", Port: 80, Path: "/v1/models", MatchType: "prefix", Methods: []string{"GET"}},
		{Host: "b.internal.bocom.com", Port: 8080, Path: "/", MatchType: "prefix"},
		{Host: "12.244.130.39", Port: 80, Path: "/v1/chat/completions", MatchType: "exact", Methods: []string{"POST"}},
		{Host: "a.internal.bocom.com", Port: 8080, Path: "/v1/x/y", MatchType: "prefix", Methods: []string{"POST", "GET"}},
		{Host: "a.internal.bocom.com", Port: 8080, Path: "/v1/x", MatchType: "prefix"},
	}}
	s, first := snapshotRoutes(t, c)
	hosts := s.Resources[0].Hosts
	if len(hosts) != 5 {
		t.Fatalf("expected allow + 3 http_url hosts + deny, got %d", len(hosts))
	}
	if hosts[0].Name != "allow_0" || hosts[4].Name != "deny" {
		t.Fatalf("unexpected host order: %s", first)
	}
	if n := strings.Count(string(first), "http_url_"); n != 3 {
		t.Fatalf("httpURL rules were not merged per (host, port): %d hosts", n)
	}
	ip := hosts[1]
	if ip.Name != "http_url_0" || strings.Join(ip.Domains, ",") != "12.244.130.39:80,12.244.130.39" {
		t.Fatalf("port-80 host must also match the bare name: %+v", ip)
	}
	if len(ip.Routes) != 4 {
		t.Fatalf("expected exact + prefix + 2 denials, got %d", len(ip.Routes))
	}
	m := ip.Routes[0]["match"].(map[string]any)
	if m["path"] != "/v1/chat/completions" || ip.Routes[0]["route"].(map[string]any)["cluster"] != "forward" {
		t.Fatalf("exact rule must sort first: %v", ip.Routes[0])
	}
	if h := m["headers"].([]any)[0].(map[string]any); h["name"] != ":method" || h["string_match"].(map[string]any)["exact"] != "POST" {
		t.Fatalf("method match missing: %v", m)
	}
	if m := ip.Routes[1]["match"].(map[string]any); m["path_separated_prefix"] != "/v1/models" {
		t.Fatalf("prefix rule must use path_separated_prefix: %v", m)
	}
	for i, key := range []string{"connect_matcher", "prefix"} {
		last := ip.Routes[2+i]
		if last["route"] != nil || last["match"].(map[string]any)[key] == nil || last["direct_response"].(map[string]any)["status"] != float64(403) {
			t.Fatalf("trailing %s denial missing: %v", key, last)
		}
	}
	a := hosts[2]
	if a.Name != "http_url_1" || strings.Join(a.Domains, ",") != "a.internal.bocom.com:8080" {
		t.Fatalf("non-80 host must not match the bare name: %+v", a)
	}
	if len(a.Routes) != 5 {
		t.Fatalf("expected 2 method routes + 1 any-method route + 2 denials, got %d", len(a.Routes))
	}
	if a.Routes[0]["match"].(map[string]any)["path_separated_prefix"] != "/v1/x/y" || a.Routes[1]["match"].(map[string]any)["path_separated_prefix"] != "/v1/x/y" || a.Routes[2]["match"].(map[string]any)["path_separated_prefix"] != "/v1/x" {
		t.Fatal("longer prefixes must sort first")
	}
	for i, method := range []string{"GET", "POST"} {
		if h := a.Routes[i]["match"].(map[string]any)["headers"].([]any)[0].(map[string]any); h["string_match"].(map[string]any)["exact"] != method {
			t.Fatalf("methods must expand to one route each, in sorted order: %v", a.Routes[i])
		}
	}
	if h := a.Routes[2]["match"].(map[string]any)["headers"].([]any)[0].(map[string]any); h["string_match"].(map[string]any)["exact"] != "CONNECT" || h["invert_match"] != true {
		t.Fatalf("empty methods must allow everything except CONNECT: %v", h)
	}
	if h := hosts[3]; h.Name != "http_url_2" || h.Routes[0]["match"].(map[string]any)["prefix"] != "/" {
		t.Fatalf("prefix / must use a plain prefix match: %+v", h)
	}
	if i, j := strings.Index(string(first), `"http_url_0"`), strings.Index(string(first), `"deny"`); i < 0 || j < i || strings.Contains(string(first)[i:j], "safe_regex") {
		t.Fatal("httpURL hosts must not use regex matching")
	}
	for i, j := range []int{4, 3, 2, 1, 0} {
		c.HTTPURLs[i] = []HTTPURL{
			{Host: "12.244.130.39", Port: 80, Path: "/v1/models", MatchType: "prefix", Methods: []string{"GET"}},
			{Host: "b.internal.bocom.com", Port: 8080, Path: "/", MatchType: "prefix"},
			{Host: "12.244.130.39", Port: 80, Path: "/v1/chat/completions", MatchType: "exact", Methods: []string{"POST"}},
			{Host: "a.internal.bocom.com", Port: 8080, Path: "/v1/x/y", MatchType: "prefix", Methods: []string{"POST", "GET"}},
			{Host: "a.internal.bocom.com", Port: 8080, Path: "/v1/x", MatchType: "prefix"},
		}[j]
	}
	s2, _ := snapshotRoutes(t, c)
	if !reflect.DeepEqual(s.Resources[0].Hosts, s2.Resources[0].Hosts) {
		t.Fatal("virtual host order depends on input order")
	}
}

func TestBootstrapNormalizesAndRejectsEscapedSlashes(t *testing.T) {
	b, err := Bootstrap("node", "/var/lib/envoy/routes.json")
	if err != nil {
		t.Fatal(err)
	}
	var boot struct {
		Static struct {
			Listeners []struct {
				FilterChains []struct {
					Filters []struct {
						Typed map[string]any `json:"typed_config"`
					} `json:"filters"`
				} `json:"filter_chains"`
			} `json:"listeners"`
		} `json:"static_resources"`
	}
	if err := json.Unmarshal(b, &boot); err != nil {
		t.Fatal(err)
	}
	hcm := boot.Static.Listeners[0].FilterChains[0].Filters[0].Typed
	if hcm["normalize_path"] != true || hcm["merge_slashes"] != true || hcm["path_with_escaped_slashes_action"] != "REJECT_REQUEST" {
		t.Fatalf("path hardening missing from the connection manager: %v", hcm)
	}
	if hcm["http_protocol_options"].(map[string]any)["allow_absolute_url"] != true {
		t.Fatal("absolute-form proxy requests must stay allowed")
	}
}
