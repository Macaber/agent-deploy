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
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// ServerConfig holds HTTP server wiring for oss-watchdog.
type ServerConfig struct {
	Observer *Observer
	Canary   *CanaryRunner
	Metrics  *Metrics
}

// BuildAPIMux creates the :8080 HTTP handler for status, active canary probing,
// single-Workspace diagnostics, and fail-closed orphan FUSE Pod cleanup.
func BuildAPIMux(cfg ServerConfig) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if cfg.Observer == nil || cfg.Observer.LatestStatus() == nil {
			http.Error(w, "initial reconcile not completed", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	mux.HandleFunc("/api/v1/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if cfg.Observer == nil {
			http.Error(w, "observer unavailable", http.StatusServiceUnavailable)
			return
		}
		var resp *StatusResponse
		var err error
		if r.URL.Query().Get("refresh") == "true" || cfg.Observer.LatestStatus() == nil {
			resp, err = cfg.Observer.ReconcileOnce(r.Context())
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		} else {
			resp = cfg.Observer.LatestStatus()
		}
		writeJSON(w, http.StatusOK, resp)
	})

	mux.HandleFunc("/api/v1/probe", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if cfg.Canary == nil || !cfg.Canary.Configured() {
			http.Error(w, "OSS sync canary is not configured", http.StatusServiceUnavailable)
			return
		}
		res, err := cfg.Canary.Run(r.Context(), "manual")
		if err != nil {
			if errors.Is(err, ErrProbeInProgress) {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	mux.HandleFunc("/api/v1/workspaces/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if cfg.Observer == nil {
			http.Error(w, "observer unavailable", http.StatusServiceUnavailable)
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, "/api/v1/workspaces/")
		wsName := ""
		if rest == "diagnose" {
			wsName = strings.TrimSpace(r.URL.Query().Get("name"))
		} else if strings.HasSuffix(rest, "/diagnose") {
			wsName = strings.TrimSpace(strings.TrimSuffix(rest, "/diagnose"))
		} else {
			http.NotFound(w, r)
			return
		}
		if wsName == "" || strings.Contains(wsName, "/") {
			http.Error(w, "workspace name is required", http.StatusBadRequest)
			return
		}
		ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
		if ns == "" {
			ns = "bocomwork"
		}
		diag, err := cfg.Observer.DiagnoseWorkspace(r.Context(), ns, wsName)
		if err != nil {
			if strings.Contains(err.Error(), "not found") {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, diag)
	})

	mux.HandleFunc("/api/v1/orphans/cleanup", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if cfg.Observer == nil {
			http.Error(w, "observer unavailable", http.StatusServiceUnavailable)
			return
		}
		var req OrphanCleanupRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, "invalid JSON body: "+err.Error(), http.StatusBadRequest)
			return
		}
		res, err := cfg.Observer.CleanupOrphans(r.Context(), req.PodNames)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	return mux
}

// BuildOpsMux creates the :9090 HTTP handler serving /metrics, /healthz, and /readyz.
func BuildOpsMux(cfg ServerConfig) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if cfg.Observer == nil || cfg.Observer.LatestStatus() == nil {
			http.Error(w, "initial reconcile not completed", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	var gatherer prometheus.Gatherer = prometheus.DefaultGatherer
	if cfg.Metrics != nil && cfg.Metrics.Registry != nil {
		gatherer = cfg.Metrics.Registry
	}
	mux.Handle("/metrics", promhttp.HandlerFor(gatherer, promhttp.HandlerOpts{}))
	return mux
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
