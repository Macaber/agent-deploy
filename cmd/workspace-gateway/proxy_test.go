package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

type backend struct {
	ip   string
	port int32
}

func backendFromServer(t *testing.T, srv *httptest.Server) backend {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse backend url: %v", err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("parse backend port: %v", err)
	}
	return backend{ip: u.Hostname(), port: int32(port)}
}

// newTestProxy wires a proxy against a hand-built route table so the data
// plane can be exercised without an API server.
func newTestProxy(t *testing.T, domain string, entries []*RouteEntry, mutate func(*ProxyConfig)) (*Proxy, *Metrics) {
	t.Helper()
	m := NewMetrics()
	store := newRouteStore(domain, "bocomwork", time.Hour, m)
	store.table.Store(testTable(domain, entries...))
	store.SetSynced(true)
	cfg := ProxyConfig{
		MaxConnsPerWorkspace: 200,
		MaxBodyBytes:         100 << 20,
		DialTimeout:          2 * time.Second,
		Attempts:             3,
		RetryBackoff:         10 * time.Millisecond,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	return NewProxy(store, cfg, m, slog.New(slog.NewTextHandler(io.Discard, nil))), m
}

func testTable(domain string, entries ...*RouteEntry) *RouteTable {
	t := &RouteTable{domain: domain, byHost: map[string]*RouteEntry{}, byKey: map[string]*RouteEntry{}, ambiguousNames: map[string]struct{}{}}
	for _, e := range entries {
		t.byHost[e.WorkspaceName] = e
		t.byKey[e.Key()] = e
	}
	return t
}

func entry(name string, b backend, ready bool) *RouteEntry {
	return &RouteEntry{Namespace: "bocomwork", WorkspaceName: name, Owner: strings.TrimPrefix(name, "ws-"), TargetIP: b.ip, TargetPort: b.port, Ready: ready}
}

func getWithHost(t *testing.T, srv *httptest.Server, host, path string, mutate func(*http.Request)) *http.Response {
	t.Helper()
	resp, err := doGet(srv, host, path, mutate)
	if err != nil {
		t.Fatalf("GET %s%s: %v", host, path, err)
	}
	return resp
}

// doGet is the goroutine-safe variant of getWithHost (no testing.T).
func doGet(srv *httptest.Server, host, path string, mutate func(*http.Request)) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Host = host
	if mutate != nil {
		mutate(req)
	}
	return srv.Client().Do(req)
}

func TestRejectStatusContract(t *testing.T) {
	p, _ := newTestProxy(t, "bocomcode", []*RouteEntry{entry("ws-sleep", backend{}, false)}, nil)
	srv := httptest.NewServer(p)
	defer srv.Close()

	cases := []struct {
		host   string
		code   int
		reason string
		retry  bool
	}{
		{"ws-nope.bocomcode", http.StatusNotFound, reasonRouteNotFound, false},
		{"launcher.workspace.bocomcode", http.StatusNotFound, reasonHostMismatch, false},
		{"ws-sleep.bocomcode", http.StatusServiceUnavailable, reasonBackendNotReady, true},
		{"api.example.com", http.StatusNotFound, reasonHostMismatch, false},
	}
	for _, tc := range cases {
		resp := getWithHost(t, srv, tc.host, "/health", nil)
		resp.Body.Close()
		if resp.StatusCode != tc.code || resp.Header.Get("X-Gateway-Reason") != tc.reason {
			t.Errorf("%s: got %d/%s, want %d/%s", tc.host, resp.StatusCode, resp.Header.Get("X-Gateway-Reason"), tc.code, tc.reason)
		}
		if got := resp.Header.Get("Retry-After") != ""; got != tc.retry {
			t.Errorf("%s: Retry-After present = %v, want %v", tc.host, got, tc.retry)
		}
	}
	// The gateway itself must never answer 401/403 for routing problems:
	// api-server's doSingleProbe treats those as "the Pod is ready".
	for _, reason := range []string{reasonRouteNotFound, reasonBackendNotReady, reasonHostMismatch} {
		if c := testutil.ToFloat64(p.metrics.requests.WithLabelValues("401", reason)) + testutil.ToFloat64(p.metrics.requests.WithLabelValues("403", reason)); c != 0 {
			t.Fatalf("gateway answered 401/403 for %s", reason)
		}
	}
}

// An unsynced cache must yield 503 for everything, never 404.
func TestUnsyncedCacheIsServiceUnavailable(t *testing.T) {
	p, _ := newTestProxy(t, "bocomcode", []*RouteEntry{entry("ws-u1", backend{ip: "127.0.0.1", port: 1}, true)}, nil)
	p.store.SetSynced(false)
	srv := httptest.NewServer(p)
	defer srv.Close()
	for _, host := range []string{"ws-u1.bocomcode", "ws-missing.bocomcode", "api.example.com"} {
		resp := getWithHost(t, srv, host, "/", nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("X-Gateway-Reason") != reasonBackendNotReady {
			t.Errorf("unsynced: %s got %d/%s, want 503/backend-not-ready", host, resp.StatusCode, resp.Header.Get("X-Gateway-Reason"))
		}
	}
}

// A chunked upload that exceeds MaxBodyBytes must map to 413, not 502.
func TestBodyTooLargeMapsTo413(t *testing.T) {
	p, _ := newTestProxy(t, "bocomcode", nil, nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://ws-u1.bocomcode/upload", nil)

	p.errorHandler(newStatusWriter(rec), req, &http.MaxBytesError{Limit: 10})

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %d, want %d", rec.Code, http.StatusRequestEntityTooLarge)
	}
	if got := rec.Header().Get("X-Gateway-Reason"); got != reasonBodyTooLarge {
		t.Fatalf("reason = %q, want %q", got, reasonBodyTooLarge)
	}
}

func TestPassthroughPreservesHostPathAndHeaders(t *testing.T) {
	var got *http.Request
	backendSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(r.Context())
		w.Header().Set("X-Backend", "yes")
		fmt.Fprintf(w, "host=%s path=%s", r.Host, r.URL.RequestURI())
	}))
	defer backendSrv.Close()

	p, _ := newTestProxy(t, "bocomcode", []*RouteEntry{entry("ws-u1", backendFromServer(t, backendSrv), true)}, nil)
	srv := httptest.NewServer(p)
	defer srv.Close()

	resp := getWithHost(t, srv, "ws-u1.bocomcode", "/ws/u1/dir/page?a=1&b=2", func(req *http.Request) {
		req.Header.Set("Cookie", "oa=u1; WorkspaceUser=u1")
		req.Header.Set("OA", "u1")
		req.Header.Set("X-Canary", "new")
		req.Header.Set("X-Gateway-Reason", "spoofed")
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-For", "203.0.113.7")
	})
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	if resp.Header.Get("X-Backend") != "yes" {
		t.Fatal("backend headers were not passed through")
	}
	if got == nil {
		t.Fatal("backend never received the request")
	}
	if got.Host != "ws-u1.bocomcode" {
		t.Errorf("Host sent to backend = %q, want the original host", got.Host)
	}
	if got.URL.RequestURI() != "/ws/u1/dir/page?a=1&b=2" {
		t.Errorf("URI sent to backend = %q", got.URL.RequestURI())
	}
	if got.Header.Get("Cookie") != "oa=u1; WorkspaceUser=u1" || got.Header.Get("OA") != "u1" || got.Header.Get("X-Canary") != "new" {
		t.Errorf("headers not forwarded verbatim: %v", got.Header)
	}
	if !strings.Contains(got.Header.Get("X-Forwarded-For"), "127.0.0.1") {
		t.Errorf("X-Forwarded-For missing: %v", got.Header)
	}
	// The client's scheme and the chain reported by the outer proxy survive.
	if got.Header.Get("X-Forwarded-Proto") != "https" {
		t.Errorf("X-Forwarded-Proto = %q, want the scheme reported by the outer proxy", got.Header.Get("X-Forwarded-Proto"))
	}
	if !strings.HasPrefix(got.Header.Get("X-Forwarded-For"), "203.0.113.7, ") {
		t.Errorf("X-Forwarded-For chain lost the outer proxy's entry: %q", got.Header.Get("X-Forwarded-For"))
	}
	if got.Header.Get("X-Gateway-Reason") != "" {
		t.Error("X-Gateway-Reason must not leak to the backend")
	}
	if resp.Header.Get("X-Gateway-Reason") != "" {
		t.Error("X-Gateway-Reason leaked to the client on a successful response")
	}
}

// Without an outer proxy the gateway reports its own scheme (http).
func TestForwardedProtoDefaultsToHTTP(t *testing.T) {
	var got *http.Request
	backendSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(r.Context())
		_, _ = w.Write([]byte("ok"))
	}))
	defer backendSrv.Close()
	p, _ := newTestProxy(t, "bocomcode", []*RouteEntry{entry("ws-u1", backendFromServer(t, backendSrv), true)}, nil)
	srv := httptest.NewServer(p)
	defer srv.Close()

	resp := getWithHost(t, srv, "ws-u1.bocomcode", "/", nil)
	resp.Body.Close()
	if got == nil || got.Header.Get("X-Forwarded-Proto") != "http" {
		t.Fatalf("X-Forwarded-Proto = %q, want http", got.Header.Get("X-Forwarded-Proto"))
	}
}

func TestOwnerCheck(t *testing.T) {
	backendSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer backendSrv.Close()
	b := backendFromServer(t, backendSrv)
	mk := func(enforce bool) *httptest.Server {
		p, _ := newTestProxy(t, "bocomcode", []*RouteEntry{entry("ws-u1", b, true)}, func(c *ProxyConfig) { c.EnforceOwner = enforce })
		return httptest.NewServer(p)
	}
	do := func(srv *httptest.Server, cookie string) *http.Response {
		return getWithHost(t, srv, "ws-u1.bocomcode", "/", func(req *http.Request) {
			if cookie != "" {
				req.Header.Set("Cookie", cookie)
			}
		})
	}
	observe := mk(false)
	defer observe.Close()
	enforce := mk(true)
	defer enforce.Close()

	for _, c := range []string{"oa=u1", "oa=U1", "WorkspaceUser=u1", ""} {
		if resp := do(enforce, c); func() bool { resp.Body.Close(); return resp.StatusCode != http.StatusOK }() {
			t.Errorf("cookie %q rejected in enforce mode", c)
		}
	}
	if resp := do(enforce, "oa=someone-else"); func() bool {
		resp.Body.Close()
		return resp.StatusCode != http.StatusForbidden || resp.Header.Get("X-Gateway-Reason") != reasonOwnerMismatch
	}() {
		t.Error("mismatched identity must be rejected with 403 in enforce mode")
	}
	if resp := do(observe, "oa=someone-else"); func() bool { resp.Body.Close(); return resp.StatusCode != http.StatusOK }() {
		t.Error("observe mode must not reject")
	}
}

func TestConnectionLimitPerWorkspace(t *testing.T) {
	release := make(chan struct{})
	backendSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		_, _ = w.Write([]byte("ok"))
	}))
	defer backendSrv.Close()
	b := backendFromServer(t, backendSrv)
	p, m := newTestProxy(t, "bocomcode", []*RouteEntry{entry("ws-u1", b, true), entry("ws-u2", b, true)}, func(c *ProxyConfig) { c.MaxConnsPerWorkspace = 1 })
	srv := httptest.NewServer(p)
	defer srv.Close()

	var firstStatus atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, err := doGet(srv, "ws-u1.bocomcode", "/", nil)
		if err != nil {
			return
		}
		firstStatus.Store(int32(resp.StatusCode))
		resp.Body.Close()
	}()
	deadline := time.Now().Add(2 * time.Second)
	for p.ActiveConnections() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if p.ActiveConnections() == 0 {
		t.Fatal("first request never reached the backend")
	}

	resp := getWithHost(t, srv, "ws-u1.bocomcode", "/", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("X-Gateway-Reason") != reasonConnLimit {
		t.Errorf("second connection: got %d/%s, want 503/ws-conn-limit", resp.StatusCode, resp.Header.Get("X-Gateway-Reason"))
	}
	// Another Workspace is not affected by ws-u1's limit.
	go func() {
		r2, err := doGet(srv, "ws-u2.bocomcode", "/", nil)
		if err != nil {
			return
		}
		r2.Body.Close()
	}()
	deadline = time.Now().Add(2 * time.Second)
	for p.ActiveConnections() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := testutil.ToFloat64(m.connLimitRejected); got != 1 {
		t.Errorf("conn_limit_rejected = %v, want 1", got)
	}
	close(release)
	<-done
	deadline = time.Now().Add(2 * time.Second)
	for p.ActiveConnections() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if p.ActiveConnections() != 0 {
		t.Errorf("active connections leaked: %d", p.ActiveConnections())
	}
	if firstStatus.Load() != http.StatusOK {
		t.Errorf("first request status = %d, want 200", firstStatus.Load())
	}
}

func TestUpstreamRetryThenBadGateway(t *testing.T) {
	// A closed port: every dial is refused.
	lst, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lst.Addr().(*net.TCPAddr)
	lst.Close()
	p, m := newTestProxy(t, "bocomcode", []*RouteEntry{entry("ws-u1", backend{ip: "127.0.0.1", port: int32(addr.Port)}, true)}, func(c *ProxyConfig) {
		c.Attempts = 3
		c.RetryBackoff = 20 * time.Millisecond
	})
	srv := httptest.NewServer(p)
	defer srv.Close()

	start := time.Now()
	resp := getWithHost(t, srv, "ws-u1.bocomcode", "/", nil)
	resp.Body.Close()
	elapsed := time.Since(start)
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get("X-Gateway-Reason") != reasonUpstreamError {
		t.Errorf("got %d/%s, want 502/upstream-error", resp.StatusCode, resp.Header.Get("X-Gateway-Reason"))
	}
	// Attempts 1 and 2 sleep 1x and 2x backoff before retrying.
	if elapsed < 60*time.Millisecond {
		t.Errorf("retries did not happen: elapsed %v", elapsed)
	}
	if got := testutil.ToFloat64(m.upstreamErrors); got != 1 {
		t.Errorf("upstream_dial_errors = %v, want 1", got)
	}
}

func TestNoRetryForNonIdempotentRequests(t *testing.T) {
	// A listener that accepts and immediately closes: dials succeed, the
	// response never arrives, and every attempt is counted.
	var dials atomic.Int32
	lst, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lst.Close()
	go func() {
		for {
			c, err := lst.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			c.Close()
		}
	}()
	addr := lst.Addr().(*net.TCPAddr)
	p, _ := newTestProxy(t, "bocomcode", []*RouteEntry{entry("ws-u1", backend{ip: "127.0.0.1", port: int32(addr.Port)}, true)}, func(c *ProxyConfig) { c.Attempts = 3 })
	srv := httptest.NewServer(p)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api", strings.NewReader("payload"))
	req.Host = "ws-u1.bocomcode"
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", resp.StatusCode)
	}
	if n := dials.Load(); n != 1 {
		t.Errorf("POST was dialled %d times, want exactly 1 (no retry)", n)
	}
	// The same failure with GET is retried up to Attempts times.
	resp2 := getWithHost(t, srv, "ws-u1.bocomcode", "/api", nil)
	resp2.Body.Close()
	if n := dials.Load(); n != 4 {
		t.Errorf("total dials = %d, want 4 (1 POST + 3 GET attempts)", n)
	}
}

func TestAllowedPodCIDRBlocksUnexpectedTarget(t *testing.T) {
	backendSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer backendSrv.Close()
	b := backendFromServer(t, backendSrv)
	mk := func(cidr string) *httptest.Server {
		prefixes, err := parseCIDRs(cidr)
		if err != nil {
			t.Fatal(err)
		}
		p, _ := newTestProxy(t, "bocomcode", []*RouteEntry{entry("ws-u1", b, true)}, func(c *ProxyConfig) { c.AllowedPodCIDRs = prefixes })
		return httptest.NewServer(p)
	}
	allow := mk("127.0.0.0/8")
	defer allow.Close()
	block := mk("10.244.0.0/16")
	defer block.Close()
	if resp := getWithHost(t, allow, "ws-u1.bocomcode", "/", nil); func() bool { resp.Body.Close(); return resp.StatusCode != http.StatusOK }() {
		t.Error("target inside the allow-list must pass")
	}
	resp := getWithHost(t, block, "ws-u1.bocomcode", "/", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("X-Gateway-Reason") != reasonTargetBlocked {
		t.Errorf("target outside the allow-list: got %d/%s", resp.StatusCode, resp.Header.Get("X-Gateway-Reason"))
	}
}

func TestWebSocketUpgradeIsProxied(t *testing.T) {
	backendSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "expected upgrade", http.StatusBadRequest)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("backend hijack: %v", err)
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = rw.Flush()
		line, err := rw.ReadString('\n')
		if err != nil {
			return
		}
		_, _ = rw.WriteString("echo:" + line)
		_ = rw.Flush()
	}))
	defer backendSrv.Close()

	p, m := newTestProxy(t, "bocomcode", []*RouteEntry{entry("ws-u1", backendFromServer(t, backendSrv), true)}, nil)
	srv := httptest.NewServer(p)
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET /terminal HTTP/1.1\r\nHost: ws-u1.bocomcode\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\n\r\n")
	br := bufio.NewReader(conn)
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status line: %v", err)
	}
	if !strings.Contains(statusLine, "101") {
		t.Fatalf("upgrade not proxied, status line = %q", statusLine)
	}
	// Drain the remaining response headers.
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read headers: %v", err)
		}
		if line == "\r\n" {
			break
		}
	}
	if _, err := conn.Write([]byte("ping\n")); err != nil {
		t.Fatal(err)
	}
	echo, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if echo != "echo:ping\n" {
		t.Fatalf("echo = %q, want %q", echo, "echo:ping\n")
	}
	// While the tunnel is open the request is still in flight (and counted
	// against the Workspace connection limit); it completes when either side
	// closes the connection.
	if p.ActiveConnections() != 1 {
		t.Errorf("active connections during websocket = %d, want 1", p.ActiveConnections())
	}
	_ = conn.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && testutil.ToFloat64(m.requests.WithLabelValues("101", reasonOK)) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if got := testutil.ToFloat64(m.requests.WithLabelValues("101", reasonOK)); got != 1 {
		t.Errorf("101 requests recorded = %v, want 1", got)
	}
	for time.Now().Before(deadline) && p.ActiveConnections() != 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if p.ActiveConnections() != 0 {
		t.Errorf("websocket connection was not released: %d", p.ActiveConnections())
	}
}

func TestServerSentEventsAreFlushedImmediately(t *testing.T) {
	second := make(chan struct{})
	backendSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		_, _ = w.Write([]byte("data: 1\n\n"))
		f.Flush()
		<-second
		_, _ = w.Write([]byte("data: 2\n\n"))
		f.Flush()
	}))
	defer backendSrv.Close()

	p, _ := newTestProxy(t, "bocomcode", []*RouteEntry{entry("ws-u1", backendFromServer(t, backendSrv), true)}, nil)
	srv := httptest.NewServer(p)
	defer srv.Close()

	// Make sure a buffered gateway cannot hang the test forever.
	go func() {
		time.Sleep(3 * time.Second)
		select {
		case <-second:
		default:
			close(second)
		}
	}()
	resp := getWithHost(t, srv, "ws-u1.bocomcode", "/events", nil)
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q", ct)
	}
	br := bufio.NewReader(resp.Body)
	first, err := br.ReadString('\n')
	if err != nil || first != "data: 1\n" {
		t.Fatalf("first event = %q, err = %v (response was buffered)", first, err)
	}
	close(second)
	next, err := br.ReadString('\n')
	if err != nil || next != "\n" {
		t.Fatalf("event separator = %q, err = %v", next, err)
	}
}

func TestOwnerCheckRejectsSpoofedMixedIdentityAndLongUserID(t *testing.T) {
	backendSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer backendSrv.Close()
	b := backendFromServer(t, backendSrv)

	longUser := strings.Repeat("a", 62) // "ws-" + 62 chars -> truncated to 63 chars by sanitizeK8sName
	longWS := k8sName("ws-" + longUser)
	eU1 := entry("ws-u1", b, true)
	eU1.OA = "oa-u1"
	eLong := &RouteEntry{Namespace: "bocomwork", WorkspaceName: longWS, Owner: "other-field", TargetIP: b.ip, TargetPort: b.port, Ready: true}

	p, _ := newTestProxy(t, "bocomcode", []*RouteEntry{eU1, eLong}, func(c *ProxyConfig) { c.EnforceOwner = true })
	srv := httptest.NewServer(p)
	defer srv.Close()

	// Legitimate pair: oa cookie matches entry.OA and WorkspaceUser matches entry.Owner.
	resp := getWithHost(t, srv, "ws-u1.bocomcode", "/", func(req *http.Request) {
		req.Header.Set("Cookie", "oa=oa-u1; WorkspaceUser=u1")
		req.Header.Set("OA", "oa-u1")
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("matching oa + WorkspaceUser got %d, want 200", resp.StatusCode)
	}

	// Spoofed mixed identity: mismatched cookie paired with matching header must be rejected.
	resp = getWithHost(t, srv, "ws-u1.bocomcode", "/", func(req *http.Request) {
		req.Header.Set("Cookie", "oa=attacker")
		req.Header.Set("WorkspaceUser", "u1")
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || resp.Header.Get("X-Gateway-Reason") != reasonOwnerMismatch {
		t.Fatalf("spoofed mixed identity got %d/%s, want 403/owner-mismatch", resp.StatusCode, resp.Header.Get("X-Gateway-Reason"))
	}

	// 62-char userID must match the 63-char truncated Workspace name just like api-server.
	resp = getWithHost(t, srv, longWS+".bocomcode", "/", func(req *http.Request) {
		req.Header.Set("Cookie", "oa="+longUser)
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("long userID got %d, want 200 (ws=%s)", resp.StatusCode, longWS)
	}
}

func TestUpstreamRetrySwitchesToReplacementBackend(t *testing.T) {
	// Dead port simulates the old Pod disappearing mid-request.
	deadLst, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadPort := int32(deadLst.Addr().(*net.TCPAddr).Port)
	deadLst.Close()

	liveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("new-pod"))
	}))
	defer liveSrv.Close()
	liveBackend := backendFromServer(t, liveSrv)

	deadEntry := entry("ws-u1", backend{ip: "127.0.0.1", port: deadPort}, true)
	p, _ := newTestProxy(t, "bocomcode", []*RouteEntry{deadEntry}, func(c *ProxyConfig) {
		c.Attempts = 3
		c.RetryBackoff = 10 * time.Millisecond
	})
	// Simulate the route table converging to the replacement Pod before attempt 1's dial error returns.
	newEntry := entry("ws-u1", liveBackend, true)
	p.store.table.Store(testTable("bocomcode", newEntry))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://ws-u1.bocomcode/health", nil)
	ctx := context.WithValue(req.Context(), attemptKey{}, 1)
	ctx = context.WithValue(ctx, routeKey{}, deadEntry)
	p.errorHandler(newStatusWriter(rec), req.WithContext(ctx), io.ErrUnexpectedEOF)

	if rec.Code != http.StatusOK || rec.Body.String() != "new-pod" {
		t.Fatalf("retry onto replacement pod got %d/%q, want 200/new-pod", rec.Code, rec.Body.String())
	}
}

func TestRetryBackoffStopsImmediatelyOnClientCancel(t *testing.T) {
	deadLst, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadPort := int32(deadLst.Addr().(*net.TCPAddr).Port)
	deadLst.Close()

	deadEntry := entry("ws-u1", backend{ip: "127.0.0.1", port: deadPort}, true)
	p, _ := newTestProxy(t, "bocomcode", []*RouteEntry{deadEntry}, func(c *ProxyConfig) {
		c.Attempts = 3
		c.RetryBackoff = 5 * time.Second
	})

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://ws-u1.bocomcode/health", nil)
	rctx := context.WithValue(ctx, attemptKey{}, 1)
	rctx = context.WithValue(rctx, routeKey{}, deadEntry)
	rw := newStatusWriter(rec)

	start := time.Now()
	p.errorHandler(rw, req.WithContext(rctx), io.ErrUnexpectedEOF)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("errorHandler did not abort on client cancel, took %v", elapsed)
	}
	if rw.reason != reasonClientClosed {
		t.Fatalf("reason = %q, want %q", rw.reason, reasonClientClosed)
	}
}

func TestStatusWriterTracksFinalStatusAfter1xx(t *testing.T) {
	rec := httptest.NewRecorder()
	rw := newStatusWriter(rec)
	rw.WriteHeader(http.StatusEarlyHints)
	rw.WriteHeader(http.StatusOK)
	if rw.status != http.StatusOK {
		t.Fatalf("status = %d, want 200 after 103", rw.status)
	}
}

func TestShardedConnLimiterConcurrencyAndCleanup(t *testing.T) {
	m := NewMetrics()
	l := newConnLimiter(4, m)

	var wg sync.WaitGroup
	var rejected atomic.Int64
	for w := 0; w < 32; w++ {
		key := fmt.Sprintf("bocomwork/ws-%d", w%8)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				rel, ok := l.acquire(key)
				if !ok {
					rejected.Add(1)
					continue
				}
				// Idempotent double release must not double-decrement.
				rel()
				rel()
			}
		}()
	}
	wg.Wait()

	if got := l.active.Load(); got != 0 {
		t.Fatalf("active = %d, want 0", got)
	}
	if got := testutil.ToFloat64(m.activeConnections); got != 0 {
		t.Fatalf("activeConnections gauge = %v, want 0", got)
	}
	for i := range l.shards {
		if n := len(l.shards[i].counts); n != 0 {
			t.Fatalf("shard %d retained %d keys after all releases", i, n)
		}
	}
}

func TestCopyBufferPoolReuses32KiBSlicesAndDropsUndersized(t *testing.T) {
	pool := newCopyBufferPool()
	buf := pool.Get()
	if len(buf) != proxyCopyBufSize {
		t.Fatalf("len(buf) = %d, want %d", len(buf), proxyCopyBufSize)
	}
	// Passing a short slice with full capacity restores full length before pooling.
	pool.Put(buf[:16])
	// Undersized buffers must be ignored safely rather than poisoning the pool.
	pool.Put(make([]byte, 128))
	next := pool.Get()
	if len(next) != proxyCopyBufSize {
		t.Fatalf("len(next) = %d, want %d", len(next), proxyCopyBufSize)
	}
}
