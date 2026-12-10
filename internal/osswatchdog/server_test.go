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

package osswatchdog

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	aiv1alpha1 "github.com/example/workspace-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestHTTPMuxes(t *testing.T) {
	s := newTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(&aiv1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: "ws-1", Namespace: "bocomwork"},
		Status:     aiv1alpha1.WorkspaceStatus{Phase: aiv1alpha1.WorkspaceStopped},
	}).Build()

	metrics := NewMetrics()
	mountDir := t.TempDir()
	canary := NewCanaryRunner(CanaryConfig{
		MountDir:           mountDir,
		SmallFileBytes:     128,
		MultipartFileBytes: 256,
		VerifyTimeout:      time.Second,
		VerifyPollInterval: 10 * time.Millisecond,
	}, &fakeOSSStore{mountDir: mountDir, prefix: ".oss-canary"}, metrics)

	obs := NewObserver(ObserverConfig{ClusterName: "test"}, c, nil, NewPromTrafficChecker("", 0, nil), canary, metrics)
	if _, err := obs.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("initial ReconcileOnce: %v", err)
	}

	apiMux := BuildAPIMux(ServerConfig{Observer: obs, Canary: canary, Metrics: metrics})
	opsMux := BuildOpsMux(ServerConfig{Observer: obs, Canary: canary, Metrics: metrics})

	// 1. /api/v1/status
	req := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
	rec := httptest.NewRecorder()
	apiMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/status = %d, want 200", rec.Code)
	}
	var st StatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil || st.Cluster != "test" {
		t.Fatalf("unexpected status payload: %s (%v)", rec.Body.String(), err)
	}

	// 2. POST /api/v1/probe
	req = httptest.NewRequest(http.MethodPost, "/api/v1/probe", nil)
	rec = httptest.NewRecorder()
	apiMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/probe = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}

	// 3. 409 when probe already running
	canary.running.Store(true)
	req = httptest.NewRequest(http.MethodPost, "/api/v1/probe", nil)
	rec = httptest.NewRecorder()
	apiMux.ServeHTTP(rec, req)
	canary.running.Store(false)
	if rec.Code != http.StatusConflict {
		t.Fatalf("concurrent POST /api/v1/probe = %d, want 409", rec.Code)
	}

	// 4. GET /api/v1/workspaces/ws-1/diagnose
	req = httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/ws-1/diagnose?namespace=bocomwork", nil)
	rec = httptest.NewRecorder()
	apiMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET diagnose = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}

	// 5. POST /api/v1/orphans/cleanup
	req = httptest.NewRequest(http.MethodPost, "/api/v1/orphans/cleanup", bytes.NewBufferString(`{"podNames":["nonexistent"]}`))
	rec = httptest.NewRecorder()
	apiMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST cleanup = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}

	// 6. Ops /metrics exposes oss_canary_success
	req = httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec = httptest.NewRecorder()
	opsMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "oss_canary_success") {
		t.Fatalf("GET /metrics = %d, missing oss_canary_success", rec.Code)
	}
}
