package egress

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// WorkspacePolicy selects only migrated Pods and never changes ingress.
// protected is an inventory of forbidden infrastructure/Pod networks, not an
// authorization list. A deployment must provide and maintain that inventory.
// inherited carries controller-wide base-service exceptions (for example the
// shared OTel collector) that the legacy shared policy granted, so migrating
// to allowlist does not silently drop them.
func (c Config) WorkspacePolicy(namespace, proxyNamespace string, protected []string, inherited []Service) (*networkingv1.NetworkPolicy, error) {
	if err := c.RequireAllowlist(); err != nil {
		return nil, err
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	excluded, err := parseProtected(protected)
	if err != nil {
		return nil, err
	}
	port := func(protocol string, n int32) []networkingv1.NetworkPolicyPort {
		p := corev1.Protocol(protocol)
		v := intstr.FromInt32(n)
		return []networkingv1.NetworkPolicyPort{{Protocol: &p, Port: &v}}
	}
	rules := []networkingv1.NetworkPolicyEgressRule{{To: []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": proxyNamespace}}, PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "workspace-egress"}}}}, Ports: port("TCP", 3128)}}
	for _, r := range c.IPs {
		allowed, _ := netip.ParsePrefix(r.CIDR)
		block, err := directBlock(allowed, excluded, r.CIDR)
		if err != nil {
			return nil, err
		}
		rules = append(rules, networkingv1.NetworkPolicyEgressRule{To: []networkingv1.NetworkPolicyPeer{{IPBlock: block}}, Ports: port(r.Protocol, r.Port)})
	}
	if err := httpURLHostsProtected(c.HTTPURLs, excluded); err != nil {
		return nil, err
	}
	services := append(c.Services[:len(c.Services):len(c.Services)], inherited...)
	seenServices := map[string]bool{}
	for _, r := range services {
		b, _ := json.Marshal(r.PodSelector)
		key := r.Namespace + ":" + string(b) + ":" + r.Protocol + ":" + strconv.Itoa(int(r.Port))
		if seenServices[key] {
			continue
		}
		seenServices[key] = true
		// Never turn a base-service selector into a Workspace-to-Workspace exception.
		selector := &metav1.LabelSelector{MatchLabels: r.PodSelector, MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app", Operator: metav1.LabelSelectorOpNotIn, Values: []string{"workspace"}}}}
		rules = append(rules, networkingv1.NetworkPolicyEgressRule{To: []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": r.Namespace}}, PodSelector: selector}}, Ports: port(r.Protocol, r.Port)})
	}
	return &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "workspace-egress-v1", Namespace: namespace, Annotations: map[string]string{"workspace.bocom.io/egress-revision": c.Revision()}}, Spec: networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{MigrationLabel: MigrationVersion}}, PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}, Egress: rules}}, nil
}

// CheckProtected is the save-time twin of the policy builder's direct-rule
// gate: the API rejects what the Operator would refuse to apply. A config
// without direct rules or IPv4 httpURL hosts needs no inventory; one with
// either and an empty inventory is an error because allowlist must never run
// without it.
func (c Config) CheckProtected(protected []string) error {
	if len(c.IPs) == 0 && !hasIPv4HTTPURL(c.HTTPURLs) {
		return nil
	}
	excluded, err := parseProtected(protected)
	if err != nil {
		return err
	}
	for _, r := range c.IPs {
		allowed, _ := netip.ParsePrefix(r.CIDR)
		if _, err := directBlock(allowed, excluded, r.CIDR); err != nil {
			return err
		}
	}
	return httpURLHostsProtected(c.HTTPURLs, excluded)
}

// hasIPv4HTTPURL reports whether any httpURL rule targets an IPv4 literal, the
// only kind of httpURL host the protected inventory can apply to.
func hasIPv4HTTPURL(urls []HTTPURL) bool {
	for _, r := range urls {
		if addr, err := netip.ParseAddr(r.Host); err == nil && addr.Is4() {
			return true
		}
	}
	return false
}

// httpURLHostsProtected applies the direct-rule gate to the IPv4 hosts of
// httpURL rules. The proxy would drop such traffic in the data plane anyway
// (egress-guard), so refusing at save time avoids an unexplained 503. It never
// yields a NetworkPolicy rule: the traffic has to traverse the proxy.
func httpURLHostsProtected(urls []HTTPURL, excluded []netip.Prefix) error {
	for _, r := range urls {
		addr, err := netip.ParseAddr(r.Host)
		if err != nil || !addr.Is4() {
			continue
		}
		if _, err := directBlock(netip.PrefixFrom(addr, 32), excluded, r.Host); err != nil {
			return fmt.Errorf("httpURL rule %s targets protected addresses", r.Host)
		}
	}
	return nil
}

func parseProtected(protected []string) ([]netip.Prefix, error) {
	if len(protected) == 0 {
		return nil, fmt.Errorf("protected network inventory is required")
	}
	excluded := []netip.Prefix{}
	for _, raw := range protected {
		p, err := netip.ParsePrefix(raw)
		if err != nil || p != p.Masked() {
			return nil, fmt.Errorf("invalid protected network %q", raw)
		}
		excluded = append(excluded, p)
	}
	return excluded, nil
}

// directBlock narrows an allowed prefix around the protected inventory. A rule
// that is fully inside a protected network is refused rather than emptied.
func directBlock(allowed netip.Prefix, excluded []netip.Prefix, cidr string) (*networkingv1.IPBlock, error) {
	block := &networkingv1.IPBlock{CIDR: cidr}
	for _, p := range excluded {
		if !allowed.Overlaps(p) {
			continue
		}
		if p.Bits() <= allowed.Bits() {
			return nil, fmt.Errorf("direct rule %s targets protected addresses", cidr)
		}
		block.Except = append(block.Except, p.String())
	}
	return block, nil
}
