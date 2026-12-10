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
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const defaultOSSWatchdogURL = "http://oss-watchdog.agent-deploy-system.svc.cluster.local:8080"

func ossWatchdogBaseURL() string {
	if raw := strings.TrimSpace(os.Getenv("OSS_WATCHDOG_URL")); raw != "" {
		return strings.TrimRight(raw, "/")
	}
	return defaultOSSWatchdogURL
}

func proxyOSSWatchdog(method, targetPath string, timeout time.Duration, r *http.Request, w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != method {
		w.Header().Set("Allow", method)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var body io.Reader
	if method == http.MethodPost {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "Failed to read request body: "+err.Error(), http.StatusBadRequest)
			return
		}
		body = bytes.NewReader(raw)
	}

	targetURL := ossWatchdogBaseURL() + targetPath
	req, err := http.NewRequestWithContext(r.Context(), method, targetURL, body)
	if err != nil {
		http.Error(w, "Invalid oss-watchdog URL: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	hc := &http.Client{Timeout: timeout}
	resp, err := hc.Do(req)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error": "oss-watchdog unavailable: " + err.Error(),
		})
		return
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	if err != nil {
		http.Error(w, "Failed to read oss-watchdog response: "+err.Error(), http.StatusBadGateway)
		return
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)
}

func ossStatusHandler() http.HandlerFunc {
	return requireAuth(func(w http.ResponseWriter, r *http.Request) {
		target := "/api/v1/status"
		if r.URL.Query().Get("refresh") == "true" {
			target += "?refresh=true"
		}
		proxyOSSWatchdog(http.MethodGet, target, 15*time.Second, r, w)
	})
}

func ossProbeHandler() http.HandlerFunc {
	return requireAuth(func(w http.ResponseWriter, r *http.Request) {
		proxyOSSWatchdog(http.MethodPost, "/api/v1/probe", 60*time.Second, r, w)
	})
}

func ossDiagnoseHandler() http.HandlerFunc {
	return requireAuth(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimSpace(r.URL.Query().Get("name"))
		if name == "" {
			http.Error(w, "workspace name is required", http.StatusBadRequest)
			return
		}
		ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
		if ns == "" {
			ns = "bocomwork"
		}
		target := "/api/v1/workspaces/" + url.PathEscape(name) + "/diagnose?namespace=" + url.QueryEscape(ns)
		proxyOSSWatchdog(http.MethodGet, target, 15*time.Second, r, w)
	})
}

func ossOrphanCleanupHandler() http.HandlerFunc {
	return requireAuth(func(w http.ResponseWriter, r *http.Request) {
		proxyOSSWatchdog(http.MethodPost, "/api/v1/orphans/cleanup", 20*time.Second, r, w)
	})
}
