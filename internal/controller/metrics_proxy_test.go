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
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus/testutil"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

const (
	testProxyNamespace   = "agent-deploy-system"
	testProxyLeaseName   = "fcd9fd4d.example.com"
	testStandbyPodName   = "agent-deploy-controller-manager-standby"
	testLeaderPodName    = "agent-deploy-controller-manager-leader"
	testNewLeaderPodName = "agent-deploy-controller-manager-leader2"
	testStandbyPodIP     = "10.244.1.10"
	testLocalMetricsBody = "workspace_total_instances 0\n"
	testLeaderMetricBody = "workspace_total_instances 42\n"
)

func newProxyTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add coordinationv1 scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	return scheme
}

func newLeaderLeaseAndPod(podName, podIP string) []client.Object {
	holder := podName + "_uuid-1234"
	objs := []client.Object{
		&coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: testProxyNamespace,
				Name:      testProxyLeaseName,
			},
			Spec: coordinationv1.LeaseSpec{
				HolderIdentity: &holder,
			},
		},
	}
	if podIP != "" {
		objs = append(objs, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: testProxyNamespace,
				Name:      podName,
			},
			Status: corev1.PodStatus{
				PodIP: podIP,
			},
		})
	}
	return objs
}

func newTestProxyHandler(t *testing.T, proxy *LeaderMetricsProxy, localHandler http.Handler) http.Handler {
	t.Helper()
	filter, err := proxy.FilterProvider(nil)(nil, nil)
	if err != nil {
		t.Fatalf("FilterProvider failed: %v", err)
	}
	h, err := filter(logr.Discard(), localHandler)
	if err != nil {
		t.Fatalf("filter wrap failed: %v", err)
	}
	return h
}

func TestLeaderMetricsProxy_LeaderServesLocalDirectly(t *testing.T) {
	elected := make(chan struct{})
	close(elected)

	// Passing nil reader ensures the leader never queries the API server.
	proxy := NewLeaderMetricsProxy(LeaderMetricsProxyConfig{
		LeaseName:      testProxyLeaseName,
		LeaseNamespace: testProxyNamespace,
		SelfHostname:   testLeaderPodName,
		LocalIPs:       []netip.Addr{netip.MustParseAddr(testStandbyPodIP)},
	})
	proxy.Bind(elected, nil)

	h := newTestProxyHandler(t, proxy, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, testLeaderMetricBody)
	}))

	req := httptest.NewRequest(http.MethodGet, "http://10.0.0.11:30080/metrics", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if got := rec.Header().Get(metricsHeaderRole); got != metricsRoleLeader {
		t.Fatalf("expected %s=%s, got %q", metricsHeaderRole, metricsRoleLeader, got)
	}
	if rec.Body.String() != testLeaderMetricBody {
		t.Fatalf("expected leader body %q, got %q", testLeaderMetricBody, rec.Body.String())
	}
}

func TestLeaderMetricsProxy_StandbyProxiesToLeader(t *testing.T) {
	var seenForwarded, seenAccept, seenAuth string
	leaderSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenForwarded = r.Header.Get(metricsHeaderForwarded)
		seenAccept = r.Header.Get("Accept")
		seenAuth = r.Header.Get("Authorization")

		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			_, _ = io.WriteString(gz, testLeaderMetricBody)
			_ = gz.Close()
			return
		}
		_, _ = io.WriteString(w, testLeaderMetricBody)
	}))
	defer leaderSrv.Close()

	host, port, err := net.SplitHostPort(leaderSrv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("split leader addr: %v", err)
	}

	scheme := newProxyTestScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(newLeaderLeaseAndPod(testLeaderPodName, host)...).Build()

	elected := make(chan struct{})
	proxy := NewLeaderMetricsProxy(LeaderMetricsProxyConfig{
		LeaseName:      testProxyLeaseName,
		LeaseNamespace: testProxyNamespace,
		MetricsPort:    port,
		SelfHostname:   testStandbyPodName,
		LocalIPs:       []netip.Addr{netip.MustParseAddr(testStandbyPodIP)},
	})
	proxy.Bind(elected, cl)

	var localCalls atomic.Int32
	h := newTestProxyHandler(t, proxy, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		localCalls.Add(1)
		_, _ = io.WriteString(w, testLocalMetricsBody)
	}))

	// Request arriving via NodePort / SLB / ClusterIP / port-forward
	for _, hostHeader := range []string{"10.0.0.11:30080", "127.0.0.1:8080", "agent-deploy-controller-manager-metrics-service:8080"} {
		req := httptest.NewRequest(http.MethodGet, "http://"+hostHeader+"/metrics", nil)
		req.Header.Set("Accept", "application/openmetrics-text;version=1.0.0")
		req.Header.Set("Accept-Encoding", "gzip")
		req.Header.Set("Authorization", "Bearer secret-token")
		rec := httptest.NewRecorder()

		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("host=%s expected 200, got %d (%s)", hostHeader, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get(metricsHeaderRole); got != metricsRoleStandby {
			t.Fatalf("host=%s expected %s=%s, got %q", hostHeader, metricsHeaderRole, metricsRoleStandby, got)
		}
		if got := rec.Header().Get(metricsHeaderProxiedTo); got != testLeaderPodName {
			t.Fatalf("host=%s expected %s=%s, got %q", hostHeader, metricsHeaderProxiedTo, testLeaderPodName, got)
		}
		if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("host=%s expected gzip Content-Encoding preserved, got %q", hostHeader, got)
		}
		gz, err := gzip.NewReader(rec.Body)
		if err != nil {
			t.Fatalf("host=%s open gzip body: %v", hostHeader, err)
		}
		bodyBytes, err := io.ReadAll(gz)
		_ = gz.Close()
		if err != nil {
			t.Fatalf("host=%s read gzip body: %v", hostHeader, err)
		}
		if string(bodyBytes) != testLeaderMetricBody {
			t.Fatalf("host=%s expected %q, got %q", hostHeader, testLeaderMetricBody, string(bodyBytes))
		}
		if seenForwarded != "1" || seenAccept == "" || seenAuth != "Bearer secret-token" {
			t.Fatalf("host=%s forwarded headers mismatch: fwd=%q accept=%q auth=%q",
				hostHeader, seenForwarded, seenAccept, seenAuth)
		}
	}
	if localCalls.Load() != 0 {
		t.Fatalf("expected 0 local handler calls, got %d", localCalls.Load())
	}
}

func TestLeaderMetricsProxy_StandbyServesLocalOnDirectPodOrOptOut(t *testing.T) {
	elected := make(chan struct{})
	proxy := NewLeaderMetricsProxy(LeaderMetricsProxyConfig{
		LeaseName:      testProxyLeaseName,
		LeaseNamespace: testProxyNamespace,
		SelfHostname:   testStandbyPodName,
		LocalIPs:       []netip.Addr{netip.MustParseAddr(testStandbyPodIP), netip.MustParseAddr("fd00::10")},
	})
	// Nil reader proves no leader lookup happens for direct Pod / opt-out requests.
	proxy.Bind(elected, nil)

	h := newTestProxyHandler(t, proxy, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, testLocalMetricsBody)
	}))

	cases := []struct {
		name    string
		target  string
		headers map[string]string
	}{
		{
			name:   "direct IPv4 pod scrape",
			target: "http://" + testStandbyPodIP + ":8080/metrics",
		},
		{
			name:   "direct IPv6 pod scrape",
			target: "http://[fd00::10]:8080/metrics",
		},
		{
			name:    "loop guard header",
			target:  "http://10.0.0.11:30080/metrics",
			headers: map[string]string{metricsHeaderForwarded: "1"},
		},
		{
			name:    "local header opt-out",
			target:  "http://10.0.0.11:30080/metrics",
			headers: map[string]string{metricsHeaderLocal: "1"},
		},
		{
			name:   "local=1 query opt-out",
			target: "http://10.0.0.11:30080/metrics?local=1",
		},
		{
			name:   "local=true query opt-out",
			target: "http://10.0.0.11:30080/metrics?local=true",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d", rec.Code)
			}
			if got := rec.Header().Get(metricsHeaderRole); got != metricsRoleStandby {
				t.Fatalf("expected %s=%s, got %q", metricsHeaderRole, metricsRoleStandby, got)
			}
			if rec.Body.String() != testLocalMetricsBody {
				t.Fatalf("expected local metrics %q, got %q", testLocalMetricsBody, rec.Body.String())
			}
		})
	}
}

func TestLeaderMetricsProxy_Returns503WhenLeaderUnavailable(t *testing.T) {
	scheme := newProxyTestScheme(t)
	emptyHolder := ""

	cases := []struct {
		name    string
		objects []client.Object
	}{
		{
			name:    "missing lease",
			objects: nil,
		},
		{
			name: "empty holder identity",
			objects: []client.Object{
				&coordinationv1.Lease{
					ObjectMeta: metav1.ObjectMeta{Namespace: testProxyNamespace, Name: testProxyLeaseName},
					Spec:       coordinationv1.LeaseSpec{HolderIdentity: &emptyHolder},
				},
			},
		},
		{
			name:    "leader pod missing PodIP",
			objects: newLeaderLeaseAndPod(testLeaderPodName, ""),
		},
		{
			name:    "leader endpoint unreachable",
			objects: newLeaderLeaseAndPod(testLeaderPodName, "127.0.0.1"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Bind and immediately close a listener to get a guaranteed-closed port for unreachable test.
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			_, closedPort, _ := net.SplitHostPort(ln.Addr().String())
			_ = ln.Close()

			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tc.objects...).Build()
			elected := make(chan struct{})
			proxy := NewLeaderMetricsProxy(LeaderMetricsProxyConfig{
				LeaseName:      testProxyLeaseName,
				LeaseNamespace: testProxyNamespace,
				MetricsPort:    closedPort,
				SelfHostname:   testStandbyPodName,
				LocalIPs:       []netip.Addr{netip.MustParseAddr(testStandbyPodIP)},
				DialTimeout:    300 * time.Millisecond,
				ProxyTimeout:   500 * time.Millisecond,
			})
			proxy.Bind(elected, cl)

			h := newTestProxyHandler(t, proxy, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				t.Fatal("standby must not fall back to local zero metrics when leader is unavailable")
			}))

			req := httptest.NewRequest(http.MethodGet, "http://10.0.0.11:30080/metrics", nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("expected 503, got %d (%s)", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestLeaderMetricsProxy_FailoverInvalidatesCacheAndTransitionsToLeader(t *testing.T) {
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "workspace_total_instances 10\n")
	}))
	srv1Addr := srv1.Listener.Addr().String()

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "workspace_total_instances 20\n")
	}))
	defer srv2.Close()
	srv2Addr := srv2.Listener.Addr().String()

	scheme := newProxyTestScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(newLeaderLeaseAndPod(testLeaderPodName, "10.0.0.1")...).Build()

	now := time.Unix(1000, 0)
	elected := make(chan struct{})
	proxy := NewLeaderMetricsProxy(LeaderMetricsProxyConfig{
		LeaseName:      testProxyLeaseName,
		LeaseNamespace: testProxyNamespace,
		SelfHostname:   testStandbyPodName,
		LocalIPs:       []netip.Addr{netip.MustParseAddr(testStandbyPodIP)},
		CacheTTL:       30 * time.Second,
	})
	proxy.now = func() time.Time { return now }
	proxy.targetAddressForPod = func(_ string, podIP string) string {
		if podIP == "10.0.0.1" {
			return srv1Addr
		}
		return srv2Addr
	}
	proxy.Bind(elected, cl)

	h := newTestProxyHandler(t, proxy, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "workspace_total_instances 99\n")
	}))

	// 1. Prime cache from leader 1.
	req := httptest.NewRequest(http.MethodGet, "http://10.0.0.11:30080/metrics", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "workspace_total_instances 10\n" {
		t.Fatalf("step 1 unexpected response: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// 2. Leader 1 dies and Lease flips to leader 2 while CacheTTL has NOT elapsed.
	srv1.Close()
	ctx := t.Context()
	lease := &coordinationv1.Lease{}
	if err := cl.Get(ctx, client.ObjectKey{Namespace: testProxyNamespace, Name: testProxyLeaseName}, lease); err != nil {
		t.Fatalf("get lease: %v", err)
	}
	newHolder := testNewLeaderPodName + "_uuid-5678"
	lease.Spec.HolderIdentity = &newHolder
	if err := cl.Update(ctx, lease); err != nil {
		t.Fatalf("update lease: %v", err)
	}
	if err := cl.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: testProxyNamespace, Name: testNewLeaderPodName},
		Status:     corev1.PodStatus{PodIP: "10.0.0.2"},
	}); err != nil {
		t.Fatalf("create leader2 pod: %v", err)
	}

	// Next request hits dead cached leader 1, invalidates cache, refreshes Lease, and retries leader 2.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://10.0.0.11:30080/metrics", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "workspace_total_instances 20\n" {
		t.Fatalf("step 2 unexpected response: code=%d body=%q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get(metricsHeaderProxiedTo); got != testNewLeaderPodName {
		t.Fatalf("expected proxied-to %s, got %q", testNewLeaderPodName, got)
	}

	// 3. This replica wins election: elected channel closes -> serves local as leader immediately.
	close(elected)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://10.0.0.11:30080/metrics", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "workspace_total_instances 99\n" {
		t.Fatalf("step 3 unexpected response: code=%d body=%q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get(metricsHeaderRole); got != metricsRoleLeader {
		t.Fatalf("expected role %s, got %q", metricsRoleLeader, got)
	}
}

func TestLeaderMetricsProxy_IsSelfRaceServesLocalWithoutProxying(t *testing.T) {
	scheme := newProxyTestScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		newLeaderLeaseAndPod(testStandbyPodName, testStandbyPodIP)...,
	).Build()

	elected := make(chan struct{}) // still open when Lease already holds our hostname
	proxy := NewLeaderMetricsProxy(LeaderMetricsProxyConfig{
		LeaseName:      testProxyLeaseName,
		LeaseNamespace: testProxyNamespace,
		SelfHostname:   testStandbyPodName,
		LocalIPs:       []netip.Addr{netip.MustParseAddr(testStandbyPodIP)},
	})
	proxy.Bind(elected, cl)

	h := newTestProxyHandler(t, proxy, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, testLeaderMetricBody)
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://10.0.0.11:30080/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if got := rec.Header().Get(metricsHeaderRole); got != metricsRoleLeader {
		t.Fatalf("expected %s=%s, got %q", metricsHeaderRole, metricsRoleLeader, got)
	}
	if rec.Body.String() != testLeaderMetricBody {
		t.Fatalf("expected local leader body, got %q", rec.Body.String())
	}
}

func TestLeaderMetricsProxy_SecureHTTPSAndInnerFilterComposition(t *testing.T) {
	leaderSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, testLeaderMetricBody)
	}))
	defer leaderSrv.Close()

	host, port, err := net.SplitHostPort(leaderSrv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("split tls addr: %v", err)
	}

	scheme := newProxyTestScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(newLeaderLeaseAndPod(testLeaderPodName, host)...).Build()

	elected := make(chan struct{})
	proxy := NewLeaderMetricsProxy(LeaderMetricsProxyConfig{
		LeaseName:      testProxyLeaseName,
		LeaseNamespace: testProxyNamespace,
		MetricsPort:    port,
		Secure:         true,
		SelfHostname:   testStandbyPodName,
		LocalIPs:       []netip.Addr{netip.MustParseAddr(testStandbyPodIP)},
	})
	proxy.Bind(elected, cl)

	// Inner auth filter rejects unauthorized requests before the proxy runs.
	innerAuth := func(_ *rest.Config, _ *http.Client) (metricsserver.Filter, error) {
		return func(_ logr.Logger, next http.Handler) (http.Handler, error) {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer valid" {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, r)
			}), nil
		}, nil
	}

	filter, err := proxy.FilterProvider(innerAuth)(nil, nil)
	if err != nil {
		t.Fatalf("FilterProvider failed: %v", err)
	}
	h, err := filter(logr.Discard(), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, testLocalMetricsBody)
	}))
	if err != nil {
		t.Fatalf("filter wrap failed: %v", err)
	}

	unauthRec := httptest.NewRecorder()
	h.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "https://10.0.0.11:8443/metrics", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 from inner filter, got %d", unauthRec.Code)
	}

	authReq := httptest.NewRequest(http.MethodGet, "https://10.0.0.11:8443/metrics", nil)
	authReq.Header.Set("Authorization", "Bearer valid")
	authRec := httptest.NewRecorder()
	h.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK || authRec.Body.String() != testLeaderMetricBody {
		t.Fatalf("expected 200 with leader metrics, got code=%d body=%q", authRec.Code, authRec.Body.String())
	}

	// Propagate inner factory errors cleanly.
	errFactory := func(*rest.Config, *http.Client) (metricsserver.Filter, error) {
		return nil, errors.New("boom")
	}
	if _, err := proxy.FilterProvider(errFactory)(nil, nil); err == nil {
		t.Fatal("expected inner factory error to propagate")
	}
}

func TestParseMetricsPort(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{input: ":8080", want: "8080"},
		{input: "0.0.0.0:8443", want: "8443"},
		{input: "[::]:9090", want: "9090"},
		{input: "8080", want: "8080"},
		{input: "0", want: "8080"},
		{input: "", want: "8080"},
		{input: "invalid", want: "8080"},
	}
	for _, tc := range cases {
		if got := ParseMetricsPort(tc.input); got != tc.want {
			t.Errorf("ParseMetricsPort(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestParseLeaderPodName(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{input: "agent-deploy-controller-manager-abc_1234-5678", want: "agent-deploy-controller-manager-abc"},
		{input: "my_pod_name_uuid-1", want: "my_pod_name"},
		{input: "no-uuid-pod", want: "no-uuid-pod"},
		{input: "", want: ""},
		{input: "   ", want: ""},
	}
	for _, tc := range cases {
		if got := parseLeaderPodName(tc.input); got != tc.want {
			t.Errorf("parseLeaderPodName(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestLeaderMetricsProxy_SingleflightAndProxyMetrics(t *testing.T) {
	registerWorkspaceMetrics()
	var leaseReads atomic.Int32
	gate := make(chan struct{})

	scheme := newProxyTestScheme(t)
	baseClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		newLeaderLeaseAndPod(testLeaderPodName, "10.0.0.1")...,
	).Build()
	cl := interceptor.NewClient(baseClient, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, isLease := obj.(*coordinationv1.Lease); isLease {
				leaseReads.Add(1)
				<-gate
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	leaderSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, testLeaderMetricBody)
	}))
	defer leaderSrv.Close()

	elected := make(chan struct{})
	proxy := NewLeaderMetricsProxy(LeaderMetricsProxyConfig{
		LeaseName:      testProxyLeaseName,
		LeaseNamespace: testProxyNamespace,
		SelfHostname:   testStandbyPodName,
		LocalIPs:       []netip.Addr{netip.MustParseAddr(testStandbyPodIP)},
	})
	proxy.targetAddressForPod = func(_, _ string) string {
		return leaderSrv.Listener.Addr().String()
	}
	proxy.Bind(elected, cl)

	h := newTestProxyHandler(t, proxy, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, testLocalMetricsBody)
	}))

	beforeOK := testutil.ToFloat64(workspaceMetricsProxyRequestsTotal.WithLabelValues(proxyResultOK))
	beforeErr := testutil.ToFloat64(workspaceMetricsProxyRequestsTotal.WithLabelValues(proxyResultError))
	beforeMethod := testutil.ToFloat64(workspaceMetricsProxyRequestsTotal.WithLabelValues(proxyResultMethodNotAllowed))

	const callers = 8
	var wg sync.WaitGroup
	wg.Add(callers)
	for range callers {
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://10.0.0.11:30080/metrics", nil))
			if rec.Code != http.StatusOK {
				t.Errorf("expected 200, got %d", rec.Code)
			}
		}()
	}

	// Wait until the single in-flight Lease lookup is reached, then release it.
	deadline := time.Now().Add(2 * time.Second)
	for leaseReads.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	close(gate)
	wg.Wait()

	if got := leaseReads.Load(); got != 1 {
		t.Fatalf("expected concurrent resolveLeader calls to coalesce into 1 Lease lookup, got %d", got)
	}
	if got := testutil.ToFloat64(workspaceMetricsProxyRequestsTotal.WithLabelValues(proxyResultOK)); got != beforeOK+callers {
		t.Errorf("expected proxy ok counter %v, got %v", beforeOK+callers, got)
	}

	// Non-GET/HEAD should increment method_not_allowed.
	recMethod := httptest.NewRecorder()
	h.ServeHTTP(recMethod, httptest.NewRequest(http.MethodPost, "http://10.0.0.11:30080/metrics", nil))
	if recMethod.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", recMethod.Code)
	}
	if got := testutil.ToFloat64(workspaceMetricsProxyRequestsTotal.WithLabelValues(proxyResultMethodNotAllowed)); got != beforeMethod+1 {
		t.Errorf("expected proxy method_not_allowed counter %v, got %v", beforeMethod+1, got)
	}

	// Proxy error increments error counter.
	errProxy := NewLeaderMetricsProxy(LeaderMetricsProxyConfig{
		LeaseName:      testProxyLeaseName,
		LeaseNamespace: testProxyNamespace,
		SelfHostname:   testStandbyPodName,
		LocalIPs:       []netip.Addr{netip.MustParseAddr(testStandbyPodIP)},
	})
	errProxy.Bind(elected, nil)
	errHandler := newTestProxyHandler(t, errProxy, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	recErr := httptest.NewRecorder()
	errHandler.ServeHTTP(recErr, httptest.NewRequest(http.MethodGet, "http://10.0.0.11:30080/metrics", nil))
	if recErr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", recErr.Code)
	}
	if got := testutil.ToFloat64(workspaceMetricsProxyRequestsTotal.WithLabelValues(proxyResultError)); got != beforeErr+1 {
		t.Errorf("expected proxy error counter %v, got %v", beforeErr+1, got)
	}
}
