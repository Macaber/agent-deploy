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
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// TrafficCheckResult captures live Prometheus cAdvisor traffic check for a FUSE Pod.
type TrafficCheckResult struct {
	State         string // idle | active | unknown
	Idle          bool
	RxBytesPerSec float64
	TxBytesPerSec float64
	Reason        string
}

// TrafficChecker verifies whether a FUSE Pod currently has active upload/download traffic.
type TrafficChecker interface {
	Enabled() bool
	CheckPodIdle(ctx context.Context, namespace, podName string) TrafficCheckResult
}

// PromTrafficChecker queries Prometheus instant query API for cAdvisor pod network rates.
// It is strictly fail-closed: any missing config, query failure, or missing sample returns
// State="unknown", Idle=false so orphan cleanup never proceeds blindly.
type PromTrafficChecker struct {
	baseURL       string
	httpClient    *http.Client
	idleThreshold float64
}

// NewPromTrafficChecker constructs a fail-closed Prometheus traffic checker.
func NewPromTrafficChecker(promURL string, idleThreshold float64, httpClient *http.Client) *PromTrafficChecker {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 5 * time.Second}
	}
	if idleThreshold < 0 {
		idleThreshold = 0
	}
	return &PromTrafficChecker{
		baseURL:       strings.TrimRight(strings.TrimSpace(promURL), "/"),
		httpClient:    httpClient,
		idleThreshold: idleThreshold,
	}
}

// Enabled reports whether a Prometheus query URL is configured.
func (p *PromTrafficChecker) Enabled() bool {
	return p != nil && p.baseURL != ""
}

// CheckPodIdle checks 2m receive and transmit rates for namespace/podName.
func (p *PromTrafficChecker) CheckPodIdle(ctx context.Context, namespace, podName string) TrafficCheckResult {
	if !p.Enabled() {
		return TrafficCheckResult{
			State:  "unknown",
			Idle:   false,
			Reason: "Prometheus URL not configured (fail-closed)",
		}
	}

	rxQuery := fmt.Sprintf(`sum(rate(container_network_receive_bytes_total{namespace=%q,pod=%q}[2m]))`, namespace, podName)
	txQuery := fmt.Sprintf(`sum(rate(container_network_transmit_bytes_total{namespace=%q,pod=%q}[2m]))`, namespace, podName)

	rx, okRx, errRx := p.instantScalar(ctx, rxQuery)
	if errRx != nil {
		return TrafficCheckResult{
			State:  "unknown",
			Idle:   false,
			Reason: fmt.Sprintf("Prometheus rx query failed: %v", errRx),
		}
	}
	tx, okTx, errTx := p.instantScalar(ctx, txQuery)
	if errTx != nil {
		return TrafficCheckResult{
			State:  "unknown",
			Idle:   false,
			Reason: fmt.Sprintf("Prometheus tx query failed: %v", errTx),
		}
	}
	if !okRx || !okTx {
		return TrafficCheckResult{
			State:  "unknown",
			Idle:   false,
			Reason: "cAdvisor network metrics missing for FUSE Pod (fail-closed)",
		}
	}

	if rx > p.idleThreshold || tx > p.idleThreshold {
		return TrafficCheckResult{
			State:         "active",
			Idle:          false,
			RxBytesPerSec: rx,
			TxBytesPerSec: tx,
			Reason:        fmt.Sprintf("active OSS traffic detected (rx=%.2f B/s, tx=%.2f B/s)", rx, tx),
		}
	}
	return TrafficCheckResult{
		State:         "idle",
		Idle:          true,
		RxBytesPerSec: rx,
		TxBytesPerSec: tx,
	}
}

type promQueryResponse struct {
	Status string `json:"status"`
	Error  string `json:"error"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Value [2]any `json:"value"`
		} `json:"result"`
	} `json:"data"`
}

func (p *PromTrafficChecker) instantScalar(ctx context.Context, promQL string) (float64, bool, error) {
	u := p.baseURL + "/api/v1/query?query=" + url.QueryEscape(promQL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, false, err
	}
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, false, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var parsed promQueryResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return 0, false, err
	}
	if parsed.Status != "success" {
		return 0, false, fmt.Errorf("prometheus status=%s err=%s", parsed.Status, parsed.Error)
	}
	if len(parsed.Data.Result) == 0 {
		return 0, false, nil
	}
	valStr, ok := parsed.Data.Result[0].Value[1].(string)
	if !ok {
		return 0, false, fmt.Errorf("unexpected value type %T", parsed.Data.Result[0].Value[1])
	}
	val, err := strconv.ParseFloat(valStr, 64)
	if err != nil {
		return 0, false, err
	}
	return val, true, nil
}
