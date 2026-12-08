package egress

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"strings"
)

type object = map[string]any

// maxProxyConnections sizes the forward cluster per replica. Tune with a load
// test before raising further; the proxy memory limit must grow with it.
const maxProxyConnections = 16384

// Routes emits a single filesystem RDS snapshot. Only authorized authorities
// have forwarding routes; the catch-all is a local denial. Ports are never
// stripped from authority matching. CONNECT has no path and needs its own match.
func (c Config) Routes() ([]byte, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	hosts := []any{}
	// Virtual-host domain matching is case-insensitive; the per-route authority
	// match must be too, or a mixed-case CONNECT (Go and Python clients keep the
	// caller's spelling) falls through every route to a 404 instead of being
	// forwarded or counted as a denial.
	authorityHeader := func(authority string) any {
		return object{"name": ":authority", "string_match": object{"exact": authority, "ignore_case": true}}
	}
	connectRoute := func(authority string) object {
		return object{"match": object{"connect_matcher": object{}, "headers": []any{authorityHeader(authority)}}, "route": object{"cluster": "forward", "timeout": "0s", "idle_timeout": "0s", "upgrade_configs": []any{object{"upgrade_type": "CONNECT", "connect_config": object{}}}}}
	}
	for i, r := range c.Domains {
		authority := fmt.Sprintf("%s:%d", r.Host, r.Port)
		domains := []string{authority}
		if r.Port == 80 {
			domains = append(domains, r.Host)
		}
		plain := object{"match": object{"prefix": "/", "headers": []any{object{"name": ":method", "string_match": object{"exact": "CONNECT"}, "invert_match": true}}}, "route": object{"cluster": "forward", "timeout": "0s", "idle_timeout": "0s"}}
		hosts = append(hosts, object{"name": fmt.Sprintf("allow_%d", i), "domains": domains, "routes": []any{connectRoute(authority), plain}})
	}
	// httpURL rules share one virtual host per (host, port): Envoy refuses a
	// route table whose virtual hosts declare the same domain twice. Only the
	// listed paths and methods forward; everything else, CONNECT included, is
	// rejected locally so it counts as a denial instead of a 404.
	hosts = append(hosts, c.httpURLHosts()...)
	// IPv4 TCP rules authorize literal destinations only. Never resolve a
	// domain here: an unlisted domain must not inherit permission from its IP.
	ipRoutes := []any{}
	for _, r := range c.IPs {
		prefix := netip.MustParsePrefix(r.CIDR)
		if r.Protocol != "TCP" || !prefix.Addr().Is4() {
			continue
		}
		authority := ipv4AuthorityPattern(prefix, r.Port, false)
		header := func(pattern string) any {
			return object{"name": ":authority", "string_match": object{"safe_regex": object{"google_re2": object{}, "regex": pattern}}}
		}
		ipRoutes = append(ipRoutes,
			object{"match": object{"connect_matcher": object{}, "headers": []any{header(authority)}}, "route": object{"cluster": "forward", "timeout": "0s", "idle_timeout": "0s", "upgrade_configs": []any{object{"upgrade_type": "CONNECT", "connect_config": object{}}}}},
			object{"match": object{"prefix": "/", "headers": []any{header(ipv4AuthorityPattern(prefix, r.Port, true)), object{"name": ":method", "string_match": object{"exact": "CONNECT"}, "invert_match": true}}}, "route": object{"cluster": "forward", "timeout": "0s", "idle_timeout": "0s"}},
		)
	}
	// Include both CONNECT and ordinary requests in the explicit local rejection.
	hosts = append(hosts, object{"name": "deny", "domains": []string{"*"}, "routes": append(ipRoutes, []any{
		object{"match": object{"connect_matcher": object{}}, "direct_response": object{"status": 403}},
		object{"match": object{"prefix": "/"}, "direct_response": object{"status": 403}},
	}...)})
	return json.MarshalIndent(object{"version_info": c.Revision(), "resources": []any{object{"@type": "type.googleapis.com/envoy.config.route.v3.RouteConfiguration", "name": "egress", "metadata": object{"filter_metadata": object{"workspace.egress": object{"revision": c.Revision()}}}, "virtual_hosts": hosts}}}, "", "  ")
}

// Bootstrap is fixed for the deployment lifetime; only routes.json changes.
// The admin endpoint is loopback-only and must never be exposed by the Service.
// Path normalization runs before routing so a prefix rule cannot be dodged with
// dot segments, doubled slashes or escaped slashes (those are rejected outright,
// which also keeps the upstream from seeing a different path than the proxy).
func Bootstrap(nodeID, dynamicPath string) ([]byte, error) {
	cache := object{"name": "egress_dns", "dns_lookup_family": "V4_ONLY", "dns_refresh_rate": "30s", "dns_min_refresh_rate": "5s", "dns_failure_refresh_rate": object{"base_interval": "2s", "max_interval": "10s"}, "host_ttl": "300s", "max_hosts": 1024}
	hcm := object{
		"@type":       "type.googleapis.com/envoy.extensions.filters.network.http_connection_manager.v3.HttpConnectionManager",
		"stat_prefix": "egress", "codec_type": "AUTO", "stream_idle_timeout": "300s",
		"http_protocol_options":            object{"allow_absolute_url": true},
		"normalize_path":                   true,
		"merge_slashes":                    true,
		"path_with_escaped_slashes_action": "REJECT_REQUEST",
		"request_headers_timeout":          "10s",
		"upgrade_configs":                  []any{object{"upgrade_type": "CONNECT"}},
		"rds":                              object{"route_config_name": "egress", "config_source": object{"path_config_source": object{"path": dynamicPath}, "resource_api_version": "V3"}},
		"http_filters": []any{
			object{"name": "envoy.filters.http.dynamic_forward_proxy", "typed_config": object{"@type": "type.googleapis.com/envoy.extensions.filters.http.dynamic_forward_proxy.v3.FilterConfig", "dns_cache_config": cache}},
			object{"name": "envoy.filters.http.router", "typed_config": object{"@type": "type.googleapis.com/envoy.extensions.filters.http.router.v3.Router"}},
		},
	}
	return json.MarshalIndent(object{
		"layered_runtime": object{"layers": []any{object{"name": "regex_limits", "static_layer": object{"re2.max_program_size.error_level": 2048}}}},
		"node":            object{"id": nodeID, "cluster": "workspace-egress"},
		"admin":           object{"address": object{"socket_address": object{"address": "127.0.0.1", "port_value": 9901}}},
		"static_resources": object{
			"listeners": []any{object{"name": "proxy", "address": object{"socket_address": object{"address": "0.0.0.0", "port_value": 3128}}, "filter_chains": []any{object{"filters": []any{object{"name": "envoy.filters.network.http_connection_manager", "typed_config": hcm}}}}}},
			"clusters": []any{object{"name": "forward", "connect_timeout": "10s", "lb_policy": "CLUSTER_PROVIDED",
				// Envoy defaults cap one replica at 1024 upstream connections and
				// every CONNECT tunnel holds one for its whole life, which is a
				// 503 cliff far below the Running-Workspace target.
				"circuit_breakers": object{"thresholds": []any{object{"max_connections": maxProxyConnections, "max_pending_requests": maxProxyConnections, "max_requests": maxProxyConnections}}},
				// Reap tunnels whose peer vanished without FIN/RST. Route timeouts
				// stay at 0s so legitimately idle streams are never cut.
				"upstream_connection_options": object{"tcp_keepalive": object{"keepalive_time": 300, "keepalive_interval": 60, "keepalive_probes": 4}},
				"cluster_type":                object{"name": "envoy.clusters.dynamic_forward_proxy", "typed_config": object{"@type": "type.googleapis.com/envoy.extensions.clusters.dynamic_forward_proxy.v3.ClusterConfig", "dns_cache_config": cache}}}},
		},
	}, "", "  ")
}

// httpURLHosts renders the httpURL virtual hosts in a deterministic order.
// Matching uses Envoy's structural path matchers only: a regex per rule would
// burn the RE2 program budget of the route configuration.
func (c Config) httpURLHosts() []any {
	type hostPortKey struct {
		host string
		port int32
	}
	groups := map[hostPortKey][]HTTPURL{}
	keys := []hostPortKey{}
	for _, r := range c.HTTPURLs {
		k := hostPortKey{r.Host, r.Port}
		if _, ok := groups[k]; !ok {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], r)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].host != keys[j].host {
			return keys[i].host < keys[j].host
		}
		return keys[i].port < keys[j].port
	})
	pathMatch := func(r HTTPURL) object {
		switch {
		case r.MatchType == "exact":
			return object{"path": r.Path}
		case r.Path == "/":
			return object{"prefix": "/"}
		default:
			return object{"path_separated_prefix": r.Path}
		}
	}
	methodHeader := func(method string, invert bool) object {
		return object{"name": ":method", "string_match": object{"exact": method}, "invert_match": invert}
	}
	hosts := []any{}
	for idx, k := range keys {
		rules := groups[k]
		sort.SliceStable(rules, func(i, j int) bool {
			a, b := rules[i], rules[j]
			if (a.MatchType == "exact") != (b.MatchType == "exact") {
				return a.MatchType == "exact"
			}
			if a.MatchType == "prefix" && len(a.Path) != len(b.Path) {
				return len(a.Path) > len(b.Path)
			}
			if a.Path != b.Path {
				return a.Path < b.Path
			}
			return strings.Join(a.Methods, ",") < strings.Join(b.Methods, ",")
		})
		authority := fmt.Sprintf("%s:%d", k.host, k.port)
		domains := []string{authority}
		if k.port == 80 {
			domains = append(domains, k.host)
		}
		routes := []any{}
		for _, r := range rules {
			forward := object{"cluster": "forward", "timeout": "0s", "idle_timeout": "0s"}
			if len(r.Methods) == 0 {
				match := pathMatch(r)
				match["headers"] = []any{methodHeader("CONNECT", true)}
				routes = append(routes, object{"match": match, "route": forward})
				continue
			}
			methods := append([]string(nil), r.Methods...)
			sort.Strings(methods)
			for _, m := range methods {
				match := pathMatch(r)
				match["headers"] = []any{methodHeader(m, false)}
				routes = append(routes, object{"match": match, "route": forward})
			}
		}
		routes = append(routes,
			object{"match": object{"connect_matcher": object{}}, "direct_response": object{"status": 403}},
			object{"match": object{"prefix": "/"}, "direct_response": object{"status": 403}},
		)
		hosts = append(hosts, object{"name": fmt.Sprintf("http_url_%d", idx), "domains": domains, "routes": routes})
	}
	return hosts
}

// ipv4AuthorityPattern matches canonical dotted-decimal literals in a prefix,
// with an exact port. No shorthand, leading zeroes, suffixes or DNS names match.
// Enumerating at most one partial octet keeps generation bounded for any CIDR.
func ipv4AuthorityPattern(prefix netip.Prefix, port int32, plain bool) string {
	octets := prefix.Addr().As4()
	parts := make([]string, 4)
	bits := prefix.Bits()
	for i, octet := range octets {
		switch {
		case bits >= 8:
			parts[i] = strconv.Itoa(int(octet))
		case bits <= 0:
			parts[i] = `(?:25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])`
		default:
			values := []string{}
			for n := int(octet); n < int(octet)+(1<<(8-bits)); n++ {
				values = append(values, strconv.Itoa(n))
			}
			parts[i] = "(?:" + strings.Join(values, "|") + ")"
		}
		bits -= 8
	}
	suffix := ":" + strconv.Itoa(int(port))
	if plain && port == 80 {
		suffix = "(?::80)?"
	}
	return "^" + strings.Join(parts, `\.`) + suffix + "$"
}
