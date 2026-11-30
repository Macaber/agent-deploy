package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ProxyConfig carries the data-plane knobs.
type ProxyConfig struct {
	MaxConnsPerWorkspace int // per gateway replica
	MaxBodyBytes         int64
	EnforceOwner         bool // false: log + metric only; true: answer 403
	AllowedPodCIDRs      []netip.Prefix
	DialTimeout          time.Duration
	Attempts             int
	RetryBackoff         time.Duration
}

type attemptKey struct{}
type routeKey struct{}

// Proxy is the HTTP handler that routes requests to Workspace Pods.
type Proxy struct {
	cfg     ProxyConfig
	store   *routeStore
	metrics *Metrics
	log     *slog.Logger
	limiter *connLimiter
	rp      *httputil.ReverseProxy
}

// NewProxy builds the reverse proxy. The upstream transport only ever speaks
// HTTP/1.1 to Pod IPs (one "host" per Workspace), never uses a proxy, and has
// no response-header timeout so long-polling and streaming responses survive.
func NewProxy(store *routeStore, cfg ProxyConfig, m *Metrics, log *slog.Logger) *Proxy {
	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: cfg.DialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          0,
		MaxIdleConnsPerHost:   100,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
		ForceAttemptHTTP2:     false,
	}
	p := &Proxy{
		cfg:     cfg,
		store:   store,
		metrics: m,
		log:     log,
		limiter: &connLimiter{max: cfg.MaxConnsPerWorkspace, counts: map[string]int{}, metrics: m},
	}
	p.rp = &httputil.ReverseProxy{
		Rewrite:       p.rewrite,
		Transport:     transport,
		FlushInterval: -1, // flush immediately: SSE and streaming output must not be buffered
		ErrorHandler:  p.errorHandler,
	}
	return p
}

// ActiveConnections reports in-flight proxied requests/connections.
func (p *Proxy) ActiveConnections() int64 { return p.limiter.active.Load() }

// ServeHTTP implements the routing order fixed by the design document §2.3.
// The status-code contract is load-bearing: api-server's doSingleProbe treats
// 2xx-3xx AND 401/403 as "Pod is ready", so "unknown" must be 404 and
// "not ready" must be 503 — never 401/403 unless the identity check failed.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	entry, reason := p.store.Table().LookupHost(r.Host)
	p.metrics.lookupSeconds.Observe(time.Since(start).Seconds())

	if entry == nil || !p.store.Synced() {
		// An unsynced cache must never be mistaken for "not found".
		if !p.store.Synced() {
			reason = reasonBackendNotReady
		}
		p.recordReject(w, reason)
		return
	}
	if reason != reasonOK {
		p.recordReject(w, reason)
		return
	}
	if !p.ownerAllowed(entry, r) {
		p.metrics.ownerMismatch.Inc()
		p.log.Warn("identity does not match workspace owner", "workspace", entry.Key(), "host", r.Host, "path", r.URL.Path)
		if p.cfg.EnforceOwner {
			p.recordReject(w, reasonOwnerMismatch)
			return
		}
	}
	if !p.targetAllowed(entry) {
		p.log.Error("backend outside allowed pod CIDRs", "workspace", entry.Key(), "ip", entry.TargetIP)
		p.recordReject(w, reasonTargetBlocked)
		return
	}
	if r.ContentLength > p.cfg.MaxBodyBytes {
		p.recordReject(w, reasonBodyTooLarge)
		return
	}
	if r.Body != nil && r.Body != http.NoBody {
		r.Body = http.MaxBytesReader(w, r.Body, p.cfg.MaxBodyBytes)
	}
	release, ok := p.limiter.acquire(entry.Key())
	if !ok {
		p.metrics.connLimitRejected.Inc()
		p.recordReject(w, reasonConnLimit)
		return
	}
	defer release()

	rw := newStatusWriter(w)
	ctx := context.WithValue(r.Context(), attemptKey{}, 1)
	ctx = context.WithValue(ctx, routeKey{}, entry)
	p.rp.ServeHTTP(rw, r.WithContext(ctx))
	if rw.hijacked {
		// WebSocket: the connection now belongs to the client/upstream pair.
		p.metrics.ObserveRequest(http.StatusSwitchingProtocols, reasonOK)
		return
	}
	reason = rw.reason
	if reason == "" {
		reason = reasonOK
	}
	p.metrics.ObserveRequest(rw.status, reason)
}

func (p *Proxy) recordReject(w http.ResponseWriter, reason string) {
	code := p.reject(w, reason)
	p.metrics.ObserveRequest(code, reason)
}

// reject writes the gateway's own response. It does not record metrics so
// errorHandler can reuse it without double counting.
func (p *Proxy) reject(w http.ResponseWriter, reason string) int {
	code := http.StatusServiceUnavailable
	switch reason {
	case reasonHostMismatch, reasonRouteNotFound, reasonHostAmbiguous:
		// Same as today: an unknown host lands on ingress-nginx's default
		// backend and gets a 404. No Retry-After: a deleted Workspace is not
		// coming back and callers must not loop on it.
		code = http.StatusNotFound
	case reasonOwnerMismatch:
		code = http.StatusForbidden
	case reasonBodyTooLarge:
		code = http.StatusRequestEntityTooLarge
	case reasonUpstreamError:
		code = http.StatusBadGateway
	}
	h := w.Header()
	h.Set("X-Gateway-Reason", reason)
	h.Set("Cache-Control", "no-store")
	if code == http.StatusServiceUnavailable {
		h.Set("Retry-After", "3")
	}
	w.WriteHeader(code)
	_, _ = fmt.Fprintln(w, reason)
	return code
}

// rewrite points the outbound request at the Pod while keeping the original
// Host header (the application relies on it) and the standard forwarding headers.
func (p *Proxy) rewrite(pr *httputil.ProxyRequest) {
	entry, _ := pr.In.Context().Value(routeKey{}).(*RouteEntry)
	if entry == nil {
		return
	}
	pr.SetURL(&url.URL{Scheme: "http", Host: net.JoinHostPort(entry.TargetIP, strconv.Itoa(int(entry.TargetPort)))})
	pr.Out.Host = pr.In.Host
	pr.SetXForwarded()
	pr.Out.Header.Del("X-Gateway-Reason")
}

// errorHandler is invoked by ReverseProxy when the upstream could not be
// reached before any response byte was written. Idempotent, body-less requests
// are retried a bounded number of times (mirrors nginx proxy-next-upstream on
// error/timeout) while the backend is still the current one.
func (p *Proxy) errorHandler(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		// Client went away; nothing to retry and nobody to answer.
		return
	}
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		// The client streamed a body past MaxBodyBytes (Content-Length was
		// unknown, e.g. chunked upload). Report the real contract instead of
		// turning it into a 502.
		if rw, ok := w.(*statusWriter); ok {
			rw.reason = reasonBodyTooLarge
		}
		p.reject(w, reasonBodyTooLarge)
		return
	}
	attempt, _ := r.Context().Value(attemptKey{}).(int)
	entry, _ := r.Context().Value(routeKey{}).(*RouteEntry)
	if attempt < p.cfg.Attempts && entry != nil && retryable(r) && p.backendStillCurrent(entry) {
		p.log.Info("upstream dial failed, retrying", "workspace", entry.Key(), "attempt", attempt, "error", err.Error())
		time.Sleep(time.Duration(attempt) * p.cfg.RetryBackoff)
		ctx := context.WithValue(r.Context(), attemptKey{}, attempt+1)
		p.rp.ServeHTTP(w, r.WithContext(ctx))
		return
	}
	p.metrics.upstreamErrors.Inc()
	if rw, ok := w.(*statusWriter); ok {
		rw.reason = reasonUpstreamError
	}
	key := ""
	if entry != nil {
		key = entry.Key()
	}
	p.log.Warn("upstream unavailable", "workspace", key, "attempts", attempt, "error", err.Error())
	p.reject(w, reasonUpstreamError)
}

func retryable(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
	default:
		return false
	}
	return r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0
}

// backendStillCurrent makes sure a retry does not follow a stale backend after
// the route table already moved on (e.g. Pod replaced between attempts).
func (p *Proxy) backendStillCurrent(entry *RouteEntry) bool {
	cur, ok := p.store.Table().LookupKey(entry.Key())
	return ok && cur.Ready && cur.TargetIP == entry.TargetIP && cur.TargetPort == entry.TargetPort
}

// ownerAllowed checks the identity presented by cookies/headers against the
// Workspace owner. Requests without any identity are allowed (the outer Nginx
// adds them for every real user and for api-server probes).
func (p *Proxy) ownerAllowed(entry *RouteEntry, r *http.Request) bool {
	ids := identityValues(r)
	if len(ids) == 0 {
		return true
	}
	for _, id := range ids {
		if id == "" {
			continue
		}
		if id == entry.Owner || (entry.OA != "" && id == entry.OA) || "ws-"+k8sName(id) == entry.WorkspaceName {
			return true
		}
	}
	return false
}

func identityValues(r *http.Request) []string {
	var ids []string
	for _, name := range []string{"oa", "WorkspaceUser"} {
		if c, err := r.Cookie(name); err == nil && c.Value != "" {
			ids = append(ids, c.Value)
		}
	}
	for _, name := range []string{"OA", "WorkspaceUser"} {
		if v := r.Header.Get(name); v != "" {
			ids = append(ids, v)
		}
	}
	return ids
}

var invalidK8sChars = regexp.MustCompile(`[^a-z0-9-]+`)

// k8sName mirrors api-server's sanitizeK8sName so "ws-<owner>" can be compared
// with the Workspace name.
func k8sName(name string) string {
	name = strings.ToLower(name)
	name = strings.ReplaceAll(name, "_", "-")
	name = invalidK8sChars.ReplaceAllString(name, "-")
	name = strings.Trim(name, "-")
	if len(name) > 63 {
		name = strings.TrimRight(name[:63], "-")
	}
	return name
}

// targetAllowed enforces the optional Pod CIDR allow-list (defence in depth
// against a corrupted route table).
func (p *Proxy) targetAllowed(entry *RouteEntry) bool {
	if len(p.cfg.AllowedPodCIDRs) == 0 {
		return true
	}
	ip, err := netip.ParseAddr(entry.TargetIP)
	if err != nil {
		return false
	}
	for _, prefix := range p.cfg.AllowedPodCIDRs {
		if prefix.Contains(ip.Unmap()) {
			return true
		}
	}
	return false
}

// connLimiter caps concurrent connections per Workspace.
type connLimiter struct {
	max     int
	active  atomic.Int64
	mu      sync.Mutex
	counts  map[string]int
	metrics *Metrics
}

func (l *connLimiter) acquire(key string) (func(), bool) {
	l.mu.Lock()
	if l.max > 0 && l.counts[key] >= l.max {
		l.mu.Unlock()
		return nil, false
	}
	l.counts[key]++
	n := l.active.Add(1)
	l.mu.Unlock()
	if l.metrics != nil {
		l.metrics.activeConnections.Set(float64(n))
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			if l.counts[key] <= 1 {
				delete(l.counts, key)
			} else {
				l.counts[key]--
			}
			n := l.active.Add(-1)
			l.mu.Unlock()
			if l.metrics != nil {
				l.metrics.activeConnections.Set(float64(n))
			}
		})
	}, true
}

// statusWriter records the status code and decision reason while preserving
// Flusher (SSE) and Hijacker (WebSocket) for httputil.ReverseProxy.
type statusWriter struct {
	http.ResponseWriter
	status   int
	reason   string
	hijacked bool
}

func newStatusWriter(w http.ResponseWriter) *statusWriter {
	return &statusWriter{ResponseWriter: w}
}

func (s *statusWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusWriter) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := s.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("response writer does not support hijacking")
	}
	conn, rw, err := h.Hijack()
	if err == nil {
		s.hijacked = true
		s.status = http.StatusSwitchingProtocols
	}
	return conn, rw, err
}

func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }
