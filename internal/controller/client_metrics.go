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
	"context"
	"net/url"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	clientmetrics "k8s.io/client-go/tools/metrics"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	restClientRequestDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "rest_client_request_duration_seconds",
		Help: "Request latency in seconds for Kubernetes API client requests, partitioned by verb and host.",
		Buckets: []float64{
			0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30,
		},
	}, []string{"verb", "host"})

	restClientRateLimiterDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "rest_client_rate_limiter_duration_seconds",
		Help: "Client-side rate limiter wait latency in seconds for Kubernetes API requests, partitioned by verb and host.",
		Buckets: []float64{
			0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10,
		},
	}, []string{"verb", "host"})

	restClientRetriesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rest_client_retries_total",
		Help: "Total number of Kubernetes API client retries, partitioned by status code, method, and host.",
	}, []string{"code", "method", "host"})
)

var registerClientGoMetricsOnce sync.Once

// RegisterClientGoMetrics registers request latency, rate-limiter latency, and
// retry metrics onto controller-runtime's Prometheus registry and wires them
// into client-go. Direct field assignment is used because controller-runtime's
// init() already consumed clientmetrics.Register's internal sync.Once to wire
// RequestResult; we deliberately preserve RequestResult untouched.
func RegisterClientGoMetrics() {
	registerClientGoMetricsOnce.Do(func() {
		metrics.Registry.MustRegister(
			restClientRequestDuration,
			restClientRateLimiterDuration,
			restClientRetriesTotal,
		)
		clientmetrics.RequestLatency = &clientLatencyAdapter{metric: restClientRequestDuration}
		clientmetrics.RateLimiterLatency = &clientLatencyAdapter{metric: restClientRateLimiterDuration}
		clientmetrics.RequestRetry = &clientRetryAdapter{metric: restClientRetriesTotal}
	})
}

type clientLatencyAdapter struct {
	metric *prometheus.HistogramVec
}

func (a *clientLatencyAdapter) Observe(_ context.Context, verb string, u url.URL, latency time.Duration) {
	// Deliberately omit u.Path so per-Workspace object URLs never cause
	// unbounded Prometheus label cardinality.
	a.metric.WithLabelValues(verb, u.Host).Observe(latency.Seconds())
}

type clientRetryAdapter struct {
	metric *prometheus.CounterVec
}

func (a *clientRetryAdapter) IncrementRetry(_ context.Context, code, method, host string) {
	a.metric.WithLabelValues(code, method, host).Inc()
}
