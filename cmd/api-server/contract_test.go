package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestAPIServerContractDefaults locks the actual auth scope, poll timeout, cache resync,
// and ingress-probe status semantics so documentation drift cannot misrepresent behavior.
func TestAPIServerContractDefaults(t *testing.T) {
	t.Run("workspace list remains public while egress and batch-restart require auth", func(t *testing.T) {
		origAuthEnabled := authEnabled
		origExpected := expectedToken
		t.Cleanup(func() {
			authEnabled = origAuthEnabled
			expectedToken = origExpected
		})
		authEnabled = true
		expectedToken = "secret-token"

		c := fake.NewClientBuilder().Build()
		wc := newWorkspaceCache()
		mux := buildAPIMux(context.Background(), c, wc)

		for _, tc := range []struct {
			method   string
			path     string
			wantAuth bool
		}{
			{http.MethodGet, "/api/workspaces", false},
			{http.MethodGet, "/api/workspaces/stats", false},
			{http.MethodGet, "/api/egress/config", true},
			{http.MethodGet, "/api/egress/status", true},
			{http.MethodPost, "/api/workspaces/batch-restart", true},
		} {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if tc.wantAuth && rec.Code != http.StatusUnauthorized {
				t.Errorf("%s %s without cookie: status = %d, want 401", tc.method, tc.path, rec.Code)
			}
			if !tc.wantAuth && rec.Code == http.StatusUnauthorized {
				t.Errorf("%s %s without cookie: unexpected 401 on public workspace endpoint", tc.method, tc.path)
			}
		}
	})

	t.Run("pollWorkspaceRunning defaults to 30s timeout and cache resync is 15m", func(t *testing.T) {
		if defaultWorkspacePollTimeout != 30*time.Second {
			t.Fatalf("defaultWorkspacePollTimeout = %v, want 30s", defaultWorkspacePollTimeout)
		}
		if workspaceCacheResyncPeriod != 15*time.Minute {
			t.Fatalf("workspaceCacheResyncPeriod = %v, want 15m", workspaceCacheResyncPeriod)
		}
		t.Setenv("WORKSPACE_POLL_TIMEOUT", "")
		// Verify timeout branch fires within ~100ms when overridden, while default is 30s in pollWorkspaceRunning.
		start := time.Now()
		t.Setenv("WORKSPACE_POLL_TIMEOUT", "20ms")
		c := fake.NewClientBuilder().Build()
		rec := httptest.NewRecorder()
		pollWorkspaceRunning(context.Background(), c, nil, rec, "alice", "ws-alice", "default", "timeout")
		if rec.Code != http.StatusGatewayTimeout {
			t.Fatalf("status = %d, want 504", rec.Code)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("expected short overridden poll timeout to return quickly")
		}
	})

	t.Run("doSingleProbe treats 200/401/403 as ready and 503/404 as not ready", func(t *testing.T) {
		for _, tc := range []struct {
			status int
			ready  bool
		}{
			{http.StatusOK, true},
			{http.StatusFound, true},
			{http.StatusUnauthorized, true},
			{http.StatusForbidden, true},
			{http.StatusNotFound, false},
			{http.StatusServiceUnavailable, false},
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
			}))
			got := doSingleProbe(context.Background(), srv.URL, "", "alice")
			srv.Close()
			if got != tc.ready {
				t.Errorf("doSingleProbe(status=%d) = %v, want %v", tc.status, got, tc.ready)
			}
		}
	})
}
