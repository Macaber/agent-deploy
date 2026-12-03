/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

const (
	metricsPath = "/metrics"

	metricsHeaderForwarded = "X-Metrics-Forwarded"
	metricsHeaderLocal     = "X-Metrics-Local"
	metricsHeaderRole      = "X-Metrics-Role"
	metricsHeaderProxiedTo = "X-Metrics-Proxied-To"

	metricsRoleLeader  = "leader"
	metricsRoleStandby = "standby"

	defaultMetricsPort          = "8080"
	defaultLeaseCacheTTL        = 5 * time.Second
	defaultPodIPRefreshInterval = 60 * time.Second
	defaultMetricsProxyTimeout  = 5 * time.Second
	defaultMetricsDialTimeout   = 2 * time.Second
	defaultLeaderLookupTimeout  = 3 * time.Second

	inClusterNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
)

// LeaderMetricsProxyConfig configures standby-to-leader metrics proxying.
type LeaderMetricsProxyConfig struct {
	LeaseName            string
	LeaseNamespace       string
	MetricsPort          string
	Secure               bool
	CacheTTL             time.Duration
	PodIPRefreshInterval time.Duration
	ProxyTimeout         time.Duration
	DialTimeout          time.Duration
	LookupTimeout        time.Duration
	SelfHostname         string
	LocalIPs             []netip.Addr
}

type leaderEndpoint struct {
	podName string
	podIP   string
	isSelf  bool
}

type cachedLeader struct {
	podName        string
	podIP          string
	checkedAt      time.Time
	podIPFetchedAt time.Time
}

type leaderLookupCall struct {
	done  chan struct{}
	force bool
	ep    leaderEndpoint
	err   error
}

// LeaderMetricsProxy is a controller-runtime metrics server filter that ensures
// Service-level /metrics scrapes always return the active leader's metrics even
// when a load balancer or kube-proxy routes the request to a standby replica.
// Direct Pod-IP scrapes (e.g. ServiceMonitor / role: pod) continue to return
// each Pod's local metrics so cluster-wide multi-pod aggregations do not double-count.
type LeaderMetricsProxy struct {
	cfg          LeaderMetricsProxyConfig
	selfHostname string
	localIPs     []netip.Addr
	httpClient   *http.Client

	bindMu  sync.RWMutex
	elected <-chan struct{}
	reader  client.Reader

	cacheMu sync.Mutex
	cached  cachedLeader

	lookupMu   sync.Mutex
	lookupCall *leaderLookupCall

	now                 func() time.Time
	targetAddressForPod func(podName, podIP string) string
}

// NewLeaderMetricsProxy creates a LeaderMetricsProxy with defaults applied.
func NewLeaderMetricsProxy(cfg LeaderMetricsProxyConfig) *LeaderMetricsProxy {
	registerWorkspaceMetrics()

	if cfg.MetricsPort == "" {
		cfg.MetricsPort = defaultMetricsPort
	}
	if cfg.CacheTTL <= 0 {
		cfg.CacheTTL = defaultLeaseCacheTTL
	}
	if cfg.PodIPRefreshInterval <= 0 {
		cfg.PodIPRefreshInterval = defaultPodIPRefreshInterval
	}
	if cfg.ProxyTimeout <= 0 {
		cfg.ProxyTimeout = defaultMetricsProxyTimeout
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = defaultMetricsDialTimeout
	}
	if cfg.LookupTimeout <= 0 {
		cfg.LookupTimeout = defaultLeaderLookupTimeout
	}

	selfHostname := cfg.SelfHostname
	if selfHostname == "" {
		selfHostname, _ = os.Hostname()
	}

	localIPs := cfg.LocalIPs
	if localIPs == nil {
		localIPs = discoverLocalIPs()
	}

	transport := &http.Transport{
		DisableCompression: true,
		DialContext: (&net.Dialer{
			Timeout:   cfg.DialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     60 * time.Second,
	}
	if cfg.Secure {
		// InsecureSkipVerify is intentional: the leader's metrics server uses either a
		// self-signed cert or a cert issued for the Service DNS name, while the proxy
		// dials the leader Pod IP directly. Access is still gated by the outer auth filter.
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec
	}

	return &LeaderMetricsProxy{
		cfg:          cfg,
		selfHostname: selfHostname,
		localIPs:     localIPs,
		httpClient: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		now: time.Now,
	}
}

// Bind wires the manager's election signal and uncached API reader after manager creation.
func (p *LeaderMetricsProxy) Bind(elected <-chan struct{}, reader client.Reader) {
	p.bindMu.Lock()
	defer p.bindMu.Unlock()
	p.elected = elected
	p.reader = reader
}

// FilterProvider returns a metricsserver.Filter factory wrapping an optional inner filter
// (such as authentication/authorization) around the leader metrics proxy handler.
func (p *LeaderMetricsProxy) FilterProvider(
	inner func(*rest.Config, *http.Client) (metricsserver.Filter, error),
) func(*rest.Config, *http.Client) (metricsserver.Filter, error) {
	return func(c *rest.Config, httpClient *http.Client) (metricsserver.Filter, error) {
		var innerFilter metricsserver.Filter
		if inner != nil {
			var err error
			innerFilter, err = inner(c, httpClient)
			if err != nil {
				return nil, err
			}
		}
		return func(log logr.Logger, handler http.Handler) (http.Handler, error) {
			proxyHandler := p.wrap(log, handler)
			if innerFilter != nil {
				return innerFilter(log, proxyHandler)
			}
			return proxyHandler, nil
		}, nil
	}
}

func (p *LeaderMetricsProxy) wrap(log logr.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != metricsPath {
			next.ServeHTTP(w, r)
			return
		}
		if p.isLeader() {
			w.Header().Set(metricsHeaderRole, metricsRoleLeader)
			next.ServeHTTP(w, r)
			return
		}
		if p.shouldServeLocal(r) {
			w.Header().Set(metricsHeaderRole, metricsRoleStandby)
			next.ServeHTTP(w, r)
			return
		}
		p.proxyToLeader(w, r, next, log)
	})
}

func (p *LeaderMetricsProxy) isLeader() bool {
	p.bindMu.RLock()
	elected := p.elected
	p.bindMu.RUnlock()
	if elected == nil {
		return false
	}
	select {
	case <-elected:
		return true
	default:
		return false
	}
}

func (p *LeaderMetricsProxy) shouldServeLocal(r *http.Request) bool {
	if r.Header.Get(metricsHeaderForwarded) == "1" {
		return true
	}
	if r.Header.Get(metricsHeaderLocal) == "1" {
		return true
	}
	if q := r.URL.Query().Get("local"); q == "1" || strings.EqualFold(q, "true") {
		return true
	}
	return p.isDirectPodRequest(r.Host)
}

func (p *LeaderMetricsProxy) isDirectPodRequest(hostHeader string) bool {
	hostHeader = strings.TrimSpace(hostHeader)
	if hostHeader == "" {
		return false
	}
	host := hostHeader
	if parsedHost, _, err := net.SplitHostPort(hostHeader); err == nil {
		host = parsedHost
	} else {
		host = strings.TrimPrefix(host, "[")
		host = strings.TrimSuffix(host, "]")
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsUnspecified() {
		return false
	}
	for _, local := range p.localIPs {
		if addr == local {
			return true
		}
	}
	return false
}

func (p *LeaderMetricsProxy) proxyToLeader(w http.ResponseWriter, r *http.Request, next http.Handler, log logr.Logger) {
	registerWorkspaceMetrics()
	start := time.Now()
	result := proxyResultError
	defer func() {
		workspaceMetricsProxyRequestsTotal.WithLabelValues(result).Inc()
		workspaceMetricsProxyDuration.Observe(time.Since(start).Seconds())
	}()

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		result = proxyResultMethodNotAllowed
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	target, err := p.resolveLeader(r.Context(), false)
	if err != nil {
		log.Error(err, "Could not resolve leader Pod for metrics proxy")
		http.Error(w, "leader metrics unavailable", http.StatusServiceUnavailable)
		return
	}
	if target.isSelf {
		result = proxyResultSelf
		w.Header().Set(metricsHeaderRole, metricsRoleLeader)
		next.ServeHTTP(w, r)
		return
	}

	err = p.doUpstreamRequest(w, r, target)
	if err == nil {
		result = proxyResultOK
		return
	}

	p.invalidateCache(target.podIP)
	refreshed, refreshErr := p.resolveLeader(r.Context(), true)
	if refreshErr == nil {
		if refreshed.isSelf {
			result = proxyResultSelf
			w.Header().Set(metricsHeaderRole, metricsRoleLeader)
			next.ServeHTTP(w, r)
			return
		}
		if refreshed.podIP != target.podIP {
			target = refreshed
			err = p.doUpstreamRequest(w, r, target)
			if err == nil {
				result = proxyResultOK
				return
			}
		}
	}

	log.Error(err, "Could not proxy metrics request to leader Pod",
		"leaderPod", target.podName, "leaderIP", target.podIP)
	http.Error(w, "leader metrics unavailable", http.StatusServiceUnavailable)
}

func (p *LeaderMetricsProxy) resolveLeader(ctx context.Context, forceRefresh bool) (leaderEndpoint, error) {
	now := p.now()

	p.cacheMu.Lock()
	cached := p.cached
	if !forceRefresh && cached.podIP != "" && now.Sub(cached.checkedAt) < p.cfg.CacheTTL {
		p.cacheMu.Unlock()
		return leaderEndpoint{podName: cached.podName, podIP: cached.podIP}, nil
	}
	p.cacheMu.Unlock()

	p.lookupMu.Lock()
	call := p.lookupCall
	if call != nil && (!forceRefresh || call.force) {
		p.lookupMu.Unlock()
		select {
		case <-call.done:
			return call.ep, call.err
		case <-ctx.Done():
			return leaderEndpoint{}, ctx.Err()
		}
	}

	call = &leaderLookupCall{
		done:  make(chan struct{}),
		force: forceRefresh,
	}
	p.lookupCall = call
	p.lookupMu.Unlock()

	go func() {
		lookupBase := context.WithoutCancel(ctx)
		call.ep, call.err = p.doResolveLeader(lookupBase, forceRefresh)
		p.lookupMu.Lock()
		if p.lookupCall == call {
			p.lookupCall = nil
		}
		p.lookupMu.Unlock()
		close(call.done)
	}()

	select {
	case <-call.done:
		return call.ep, call.err
	case <-ctx.Done():
		return leaderEndpoint{}, ctx.Err()
	}
}

func (p *LeaderMetricsProxy) doResolveLeader(ctx context.Context, forceRefresh bool) (leaderEndpoint, error) {
	now := p.now()

	p.bindMu.RLock()
	reader := p.reader
	p.bindMu.RUnlock()
	if reader == nil {
		return leaderEndpoint{}, errors.New("leader metrics proxy reader is not initialized")
	}

	lookupCtx, cancel := context.WithTimeout(ctx, p.cfg.LookupTimeout)
	defer cancel()

	lease := &coordinationv1.Lease{}
	leaseKey := types.NamespacedName{Namespace: p.cfg.LeaseNamespace, Name: p.cfg.LeaseName}
	if err := reader.Get(lookupCtx, leaseKey, lease); err != nil {
		p.clearCache()
		return leaderEndpoint{}, fmt.Errorf("get leader lease %s: %w", leaseKey, err)
	}

	var holder string
	if lease.Spec.HolderIdentity != nil {
		holder = *lease.Spec.HolderIdentity
	}
	podName := parseLeaderPodName(holder)
	if podName == "" {
		p.clearCache()
		return leaderEndpoint{}, fmt.Errorf("leader lease %s has empty holder identity %q", leaseKey, holder)
	}

	if p.selfHostname != "" && podName == p.selfHostname {
		return leaderEndpoint{podName: podName, isSelf: true}, nil
	}

	p.cacheMu.Lock()
	cached := p.cached
	if !forceRefresh &&
		cached.podName == podName &&
		cached.podIP != "" &&
		now.Sub(cached.podIPFetchedAt) < p.cfg.PodIPRefreshInterval {
		p.cached.checkedAt = now
		podIP := cached.podIP
		p.cacheMu.Unlock()
		return leaderEndpoint{podName: podName, podIP: podIP}, nil
	}
	p.cacheMu.Unlock()

	pod := &corev1.Pod{}
	podKey := types.NamespacedName{Namespace: p.cfg.LeaseNamespace, Name: podName}
	if err := reader.Get(lookupCtx, podKey, pod); err != nil {
		p.clearCache()
		return leaderEndpoint{}, fmt.Errorf("get leader pod %s: %w", podKey, err)
	}
	if pod.Status.PodIP == "" {
		p.clearCache()
		return leaderEndpoint{}, fmt.Errorf("leader pod %s has no PodIP yet", podKey)
	}

	p.cacheMu.Lock()
	p.cached = cachedLeader{
		podName:        podName,
		podIP:          pod.Status.PodIP,
		checkedAt:      now,
		podIPFetchedAt: now,
	}
	p.cacheMu.Unlock()

	return leaderEndpoint{podName: podName, podIP: pod.Status.PodIP}, nil
}

func (p *LeaderMetricsProxy) invalidateCache(expectedIP string) {
	p.cacheMu.Lock()
	defer p.cacheMu.Unlock()
	if p.cached.podIP == expectedIP {
		p.cached = cachedLeader{}
	}
}

func (p *LeaderMetricsProxy) clearCache() {
	p.cacheMu.Lock()
	defer p.cacheMu.Unlock()
	p.cached = cachedLeader{}
}

func (p *LeaderMetricsProxy) doUpstreamRequest(w http.ResponseWriter, r *http.Request, target leaderEndpoint) error {
	scheme := "http"
	if p.cfg.Secure {
		scheme = "https"
	}
	hostPort := net.JoinHostPort(target.podIP, p.cfg.MetricsPort)
	if p.targetAddressForPod != nil {
		hostPort = p.targetAddressForPod(target.podName, target.podIP)
	}
	upstreamURL := fmt.Sprintf("%s://%s%s", scheme, hostPort, metricsPath)

	reqCtx, cancel := context.WithTimeout(r.Context(), p.cfg.ProxyTimeout)
	defer cancel()

	upstreamReq, err := http.NewRequestWithContext(reqCtx, r.Method, upstreamURL, nil)
	if err != nil {
		return err
	}
	upstreamReq.Header.Set(metricsHeaderForwarded, "1")
	for _, headerName := range []string{"Accept", "Accept-Encoding", "Authorization"} {
		if val := r.Header.Get(headerName); val != "" {
			upstreamReq.Header.Set(headerName, val)
		}
	}

	resp, err := p.httpClient.Do(upstreamReq)
	if err != nil {
		return err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	for _, headerName := range []string{"Content-Type", "Content-Encoding", "Content-Length"} {
		if val := resp.Header.Get(headerName); val != "" {
			w.Header().Set(headerName, val)
		}
	}
	w.Header().Set(metricsHeaderRole, metricsRoleStandby)
	w.Header().Set(metricsHeaderProxiedTo, target.podName)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
	return nil
}

// parseLeaderPodName extracts the Pod name from controller-runtime's holder identity
// format (<hostname>_<uuid>).
func parseLeaderPodName(holder string) string {
	holder = strings.TrimSpace(holder)
	if holder == "" {
		return ""
	}
	idx := strings.LastIndex(holder, "_")
	if idx <= 0 {
		return holder
	}
	return holder[:idx]
}

// ResolveLeaderElectionNamespace returns the namespace used for leader election.
// In-cluster it reads the Pod's ServiceAccount namespace file, falling back to POD_NAMESPACE.
func ResolveLeaderElectionNamespace() string {
	if data, err := os.ReadFile(inClusterNamespaceFile); err == nil {
		if ns := strings.TrimSpace(string(data)); ns != "" {
			return ns
		}
	}
	return strings.TrimSpace(os.Getenv("POD_NAMESPACE"))
}

// ParseMetricsPort extracts the TCP port string from a metrics bind address flag
// (e.g. ":8080", "0.0.0.0:8443", "[::]:8080"), falling back to "8080".
func ParseMetricsPort(bindAddr string) string {
	bindAddr = strings.TrimSpace(bindAddr)
	if bindAddr == "" || bindAddr == "0" {
		return defaultMetricsPort
	}
	if _, port, err := net.SplitHostPort(bindAddr); err == nil && isValidPort(port) {
		return port
	}
	if isValidPort(bindAddr) {
		return bindAddr
	}
	return defaultMetricsPort
}

func isValidPort(raw string) bool {
	port, err := strconv.Atoi(raw)
	return err == nil && port > 0 && port <= 65535
}

func discoverLocalIPs() []netip.Addr {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var ips []netip.Addr
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip == nil {
			continue
		}
		addr, ok := netip.AddrFromSlice(ip)
		if !ok {
			continue
		}
		addr = addr.Unmap()
		if !addr.IsValid() || addr.IsLoopback() || addr.IsUnspecified() ||
			addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
			continue
		}
		ips = append(ips, addr)
	}
	return ips
}
