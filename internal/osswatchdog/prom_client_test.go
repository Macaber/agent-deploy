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
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPromTrafficChecker_FailClosedAndIdleActive(t *testing.T) {
	// 1. Unset URL -> unknown, not idle
	unset := NewPromTrafficChecker("", 0, nil)
	res := unset.CheckPodIdle(context.Background(), "ack-csi-fuse", "csi-fuse-1")
	if res.State != "unknown" || res.Idle {
		t.Fatalf("expected unknown/false when unset, got %+v", res)
	}

	// 2. Active / Idle / Empty / Error responses
	mode := "idle"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		switch mode {
		case "error":
			w.WriteHeader(http.StatusInternalServerError)
		case "empty":
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
		case "active":
			val := "0"
			if strings.Contains(q, "transmit") {
				val = "1024.5"
			}
			_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"value":[1700000000,%q]}]}}`, val)
		default:
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"value":[1700000000,"0"]}]}}`))
		}
	}))
	defer srv.Close()

	checker := NewPromTrafficChecker(srv.URL, 0, srv.Client())

	res = checker.CheckPodIdle(context.Background(), "ack-csi-fuse", "csi-fuse-1")
	if res.State != "idle" || !res.Idle {
		t.Fatalf("expected idle, got %+v", res)
	}

	mode = "active"
	res = checker.CheckPodIdle(context.Background(), "ack-csi-fuse", "csi-fuse-1")
	if res.State != "active" || res.Idle || res.TxBytesPerSec != 1024.5 {
		t.Fatalf("expected active with tx=1024.5, got %+v", res)
	}

	mode = "empty"
	res = checker.CheckPodIdle(context.Background(), "ack-csi-fuse", "csi-fuse-1")
	if res.State != "unknown" || res.Idle {
		t.Fatalf("expected unknown on empty result, got %+v", res)
	}

	mode = "error"
	res = checker.CheckPodIdle(context.Background(), "ack-csi-fuse", "csi-fuse-1")
	if res.State != "unknown" || res.Idle {
		t.Fatalf("expected unknown on HTTP 500, got %+v", res)
	}
}
