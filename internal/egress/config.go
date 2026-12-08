// Package egress defines the unified outbound allowlist shared by the API,
// controller and Envoy configuration synchronizer.
package egress

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

const ConfigMapName = "workspace-egress-config"
const ConfigKey = "policy.json"
const MigrationLabel = "workspace.bocom.io/egress-version"
const MigrationVersion = "envoy-v1"

// BoundaryConfigMapName holds the proxy/Operator infrastructure inventory;
// BoundaryProtectedKey is the comma-separated protected CIDR list inside it.
const BoundaryConfigMapName = "workspace-egress-boundary"
const BoundaryProtectedKey = "EGRESS_PROTECTED_CIDRS"

// ParseProtectedCIDRs splits the boundary inventory (ConfigMap value or
// Operator env) into trimmed, non-empty entries.
func ParseProtectedCIDRs(raw string) []string {
	out := []string{}
	for _, s := range strings.Split(raw, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

type IP struct {
	CIDR     string `json:"cidr"`
	Protocol string `json:"protocol"`
	Port     int32  `json:"port"`
}
type Domain struct {
	Host string `json:"host"`
	Port int32  `json:"port"`
}
type Service struct {
	Name        string            `json:"name"`
	Namespace   string            `json:"namespace"`
	PodSelector map[string]string `json:"podSelector"`
	Protocol    string            `json:"protocol"`
	Port        int32             `json:"port"`
}

// HTTPURL allows plain HTTP requests to one host:port by path (and method).
// It never yields a NetworkPolicy rule, so the traffic has to traverse the
// proxy where the path is enforced; CONNECT is always denied for these hosts.
type HTTPURL struct {
	Host      string   `json:"host"`
	Port      int32    `json:"port"`
	Path      string   `json:"path"`
	MatchType string   `json:"matchType"`
	Methods   []string `json:"methods,omitempty"`
}

// Mode is the global desired outbound behavior. An omitted mode is the
// historical allowlist, never an implicit permission to bypass enforcement.
type Mode string

const (
	ModeLegacy       Mode = "legacy"
	ModeAllowlist    Mode = "allowlist"
	ModeUnrestricted Mode = "unrestricted"
)

type Config struct {
	Mode     Mode      `json:"mode,omitempty"`
	IPs      []IP      `json:"ips"`
	Domains  []Domain  `json:"domains"`
	Services []Service `json:"services"`
	HTTPURLs []HTTPURL `json:"httpURLs,omitempty"`
}

// EffectiveMode preserves compatibility with configurations saved before modes.
func (c Config) EffectiveMode() Mode {
	if c.Mode == "" {
		return ModeAllowlist
	}
	return c.Mode
}

// RequireAllowlist prevents using the strict policy builder for a non-allowlist mode.
func (c Config) RequireAllowlist() error {
	if c.EffectiveMode() != ModeAllowlist {
		return fmt.Errorf("mode %q cannot use the allowlist policy builder", c.EffectiveMode())
	}
	return nil
}

var dnsLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// Validate does not resolve domains. DNS changes are handled by Envoy.
func (c Config) Validate() error {
	switch c.EffectiveMode() {
	case ModeLegacy, ModeAllowlist, ModeUnrestricted:
	default:
		return fmt.Errorf("invalid egress mode %q", c.Mode)
	}
	if len(c.IPs)+len(c.Domains)+len(c.Services)+len(c.HTTPURLs) > 1000 {
		return fmt.Errorf("at most 1000 rules are allowed")
	}
	seen := map[string]bool{}
	domainSet := map[string]bool{}
	directTCP := []struct {
		prefix netip.Prefix
		port   int32
	}{}
	check := func(key string, port int32, protocol string) error {
		if port < 1 || port > 65535 {
			return fmt.Errorf("port must be between 1 and 65535")
		}
		if protocol != "TCP" && protocol != "UDP" {
			return fmt.Errorf("protocol must be TCP or UDP")
		}
		if seen[key] {
			return fmt.Errorf("duplicate rule: %s", key)
		}
		seen[key] = true
		return nil
	}
	for _, r := range c.IPs {
		p, err := netip.ParsePrefix(r.CIDR)
		if err != nil || p != p.Masked() || p.Bits() == 0 || p.Addr().Is4In6() {
			return fmt.Errorf("invalid canonical CIDR: %s", r.CIDR)
		}
		if r.Protocol == "TCP" {
			directTCP = append(directTCP, struct {
				prefix netip.Prefix
				port   int32
			}{p, r.Port})
		}
		if err := check(fmt.Sprintf("ip:%s:%s:%d", r.CIDR, r.Protocol, r.Port), r.Port, r.Protocol); err != nil {
			return err
		}
	}
	for _, r := range c.Domains {
		if len(r.Host) > 253 || r.Host != strings.ToLower(r.Host) || !strings.Contains(r.Host, ".") {
			return fmt.Errorf("domain must be a lowercase full DNS name: %s", r.Host)
		}
		if _, err := netip.ParseAddr(r.Host); err == nil {
			return fmt.Errorf("IP literals belong in direct rules")
		}
		for _, label := range strings.Split(r.Host, ".") {
			if !dnsLabel.MatchString(label) {
				return fmt.Errorf("invalid domain: %s", r.Host)
			}
		}
		if err := check(fmt.Sprintf("domain:%s:%d", r.Host, r.Port), r.Port, "TCP"); err != nil {
			return err
		}
		domainSet[fmt.Sprintf("%s:%d", r.Host, r.Port)] = true
	}
	for _, r := range c.Services {
		if r.Name == "" || !dnsLabel.MatchString(r.Namespace) || len(r.PodSelector) == 0 {
			return fmt.Errorf("base service requires name, namespace and nonempty pod selector")
		}
		// Reject selectors Kubernetes itself would refuse, so a typo fails at
		// save time instead of breaking every NetworkPolicy upsert later.
		for k, v := range r.PodSelector {
			if errs := validation.IsQualifiedName(k); len(errs) > 0 {
				return fmt.Errorf("base service %s: invalid pod selector key %q: %s", r.Name, k, errs[0])
			}
			if errs := validation.IsValidLabelValue(v); len(errs) > 0 {
				return fmt.Errorf("base service %s: invalid pod selector value %q: %s", r.Name, v, errs[0])
			}
		}
		b, _ := json.Marshal(r.PodSelector)
		if err := check(fmt.Sprintf("service:%s:%s:%s:%d", r.Namespace, b, r.Protocol, r.Port), r.Port, r.Protocol); err != nil {
			return err
		}
	}
	for _, r := range c.HTTPURLs {
		if err := validateHTTPURL(r, check, domainSet, directTCP); err != nil {
			return err
		}
	}
	return nil
}

// validateHTTPURL is deliberately strict: the path and method set are the
// only things standing between a Workspace and the whole host, and a host that
// merely looks like a name but parses as an address elsewhere (leading zeros)
// would dodge the direct-rule conflict check.
func validateHTTPURL(r HTTPURL, check func(string, int32, string) error, domainSet map[string]bool, directTCP []struct {
	prefix netip.Prefix
	port   int32
}) error {
	addr, addrErr := netip.ParseAddr(r.Host)
	isAddr := addrErr == nil
	numeric := len(strings.Split(r.Host, ".")) > 1
	for _, label := range strings.Split(r.Host, ".") {
		if label == "" {
			numeric = false
			break
		}
		for _, c := range label {
			if c < '0' || c > '9' {
				numeric = false
			}
		}
	}
	switch {
	case isAddr || numeric:
		if !isAddr || !addr.Is4() || addr.Is4In6() || addr.String() != r.Host {
			return fmt.Errorf("httpURL host must be a canonical IPv4 or a lowercase full DNS name: %s", r.Host)
		}
	case len(r.Host) > 253 || r.Host != strings.ToLower(r.Host) || !strings.Contains(r.Host, "."):
		return fmt.Errorf("httpURL host must be a canonical IPv4 or a lowercase full DNS name: %s", r.Host)
	default:
		for _, label := range strings.Split(r.Host, ".") {
			if !dnsLabel.MatchString(label) {
				return fmt.Errorf("invalid httpURL host: %s", r.Host)
			}
		}
	}
	if r.Port < 1 || r.Port > 65535 {
		return fmt.Errorf("port must be between 1 and 65535")
	}
	if r.MatchType != "exact" && r.MatchType != "prefix" {
		return fmt.Errorf("matchType must be exact or prefix")
	}
	if !strings.HasPrefix(r.Path, "/") || len(r.Path) > 512 {
		return fmt.Errorf("path must start with / and be at most 512 bytes")
	}
	for i := 0; i < len(r.Path); i++ {
		if b := r.Path[i]; b < 0x21 || b > 0x7e || b == '?' || b == '#' || b == '%' || b == '\\' {
			return fmt.Errorf("path contains forbidden character %q", r.Path[i])
		}
	}
	if strings.Contains(r.Path, "//") {
		return fmt.Errorf("path must not contain //")
	}
	for _, segment := range strings.Split(r.Path, "/") {
		if segment == "." || segment == ".." {
			return fmt.Errorf("path must not contain . or .. segments")
		}
	}
	if r.Path != "/" && strings.HasSuffix(r.Path, "/") {
		return fmt.Errorf("path must not end with / unless it is /")
	}
	for _, m := range r.Methods {
		switch m {
		case "GET", "POST", "PUT", "DELETE", "PATCH", "HEAD", "OPTIONS":
		default:
			return fmt.Errorf("method %q is not allowed for httpURL rules; CONNECT is never allowed", m)
		}
	}
	methods := append([]string(nil), r.Methods...)
	sort.Strings(methods)
	for i := 1; i < len(methods); i++ {
		if methods[i] == methods[i-1] {
			return fmt.Errorf("duplicate method %s in httpURL rule %s:%d%s", methods[i], r.Host, r.Port, r.Path)
		}
	}
	if err := check(fmt.Sprintf("httpurl:%s:%d:%s:%s:%s", r.Host, r.Port, r.MatchType, r.Path, strings.Join(methods, ",")), r.Port, "TCP"); err != nil {
		return err
	}
	if domainSet[fmt.Sprintf("%s:%d", r.Host, r.Port)] {
		return fmt.Errorf("httpURL rule %s:%d conflicts with domain rule; remove the domain rule to enforce URL filtering", r.Host, r.Port)
	}
	if isAddr {
		for _, d := range directTCP {
			if d.port == r.Port && d.prefix.Contains(addr) {
				return fmt.Errorf("httpURL rule %s:%d conflicts with direct IP rule %s; remove the direct IP rule to prevent bypassing URL filtering", r.Host, r.Port, d.prefix.String())
			}
		}
	}
	return nil
}

func (c Config) Revision() string {
	// Preserve the exact historical revision for omitted/explicit allowlist.
	if c.EffectiveMode() == ModeAllowlist {
		c.Mode = ""
	}
	b, _ := json.Marshal(c)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
