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

package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOSSWatchdogProxyHandlers(t *testing.T) {
	origAuthEnabled := authEnabled
	origToken := expectedToken
	t.Cleanup(func() {
		authEnabled = origAuthEnabled
		expectedToken = origToken
	})
	authEnabled = false

	var lastPath, lastMethod, lastQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastPath = r.URL.Path
		lastMethod = r.Method
		lastQuery = r.URL.RawQuery
		if r.URL.Path == "/api/v1/probe" {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte("sync probe is already running"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	t.Setenv("OSS_WATCHDOG_URL", upstream.URL)

	// 1. Status GET
	req := httptest.NewRequest(http.MethodGet, "/api/oss/status?refresh=true", nil)
	rec := httptest.NewRecorder()
	ossStatusHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || lastPath != "/api/v1/status" || lastQuery != "refresh=true" {
		t.Fatalf("status proxy = (%d, %s, %s)", rec.Code, lastPath, lastQuery)
	}

	// 2. Probe POST pass-through 409
	req = httptest.NewRequest(http.MethodPost, "/api/oss/probe", nil)
	rec = httptest.NewRecorder()
	ossProbeHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict || lastMethod != http.MethodPost || lastPath != "/api/v1/probe" {
		t.Fatalf("probe proxy = (%d, %s, %s)", rec.Code, lastMethod, lastPath)
	}

	// 3. Diagnose GET
	req = httptest.NewRequest(http.MethodGet, "/api/oss/workspaces/diagnose?name=ws-demo&namespace=bocomwork", nil)
	rec = httptest.NewRecorder()
	ossDiagnoseHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || lastPath != "/api/v1/workspaces/ws-demo/diagnose" || lastQuery != "namespace=bocomwork" {
		t.Fatalf("diagnose proxy = (%d, %s, %s)", rec.Code, lastPath, lastQuery)
	}

	// 4. Cleanup POST
	req = httptest.NewRequest(http.MethodPost, "/api/oss/orphans/cleanup", bytes.NewBufferString(`{"podNames":["fuse-1"]}`))
	rec = httptest.NewRecorder()
	ossOrphanCleanupHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || lastPath != "/api/v1/orphans/cleanup" {
		t.Fatalf("cleanup proxy = (%d, %s)", rec.Code, lastPath)
	}

	// 5. Auth check when enabled
	authEnabled = true
	expectedToken = "test-token"
	req = httptest.NewRequest(http.MethodGet, "/api/oss/status", nil)
	rec = httptest.NewRecorder()
	ossStatusHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when unauthenticated, got %d", rec.Code)
	}

	// 6. Unreachable upstream -> 503 JSON
	authEnabled = false
	upstream.Close()
	req = httptest.NewRequest(http.MethodGet, "/api/oss/status", nil)
	rec = httptest.NewRecorder()
	ossStatusHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "oss-watchdog unavailable") {
		t.Fatalf("expected 503 fallback, got %d (%s)", rec.Code, rec.Body.String())
	}
}
