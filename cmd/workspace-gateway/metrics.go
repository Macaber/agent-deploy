package main

import (
	"net/http"
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const metricPrefix = "workspace_gateway_"

// Metrics holds the gateway's Prometheus collectors. A private registry is used
// so the binary never depends on the process-wide default registerer.
type Metrics struct {
	registry          *prometheus.Registry
	requests          *prometheus.CounterVec
	activeConnections prometheus.Gauge
	routeEntries      *prometheus.GaugeVec
	lookupSeconds     prometheus.Histogram
	upstreamErrors    prometheus.Counter
	connLimitRejected prometheus.Counter
	ownerMismatch     prometheus.Counter
	rebuilds          prometheus.Counter
	cacheSynced       prometheus.Gauge
	ambiguousHosts    prometheus.Gauge
}

// NewMetrics builds the registry with Go runtime and process collectors.
func NewMetrics() *Metrics {
	m := &Metrics{registry: prometheus.NewRegistry()}
	m.requests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricPrefix + "requests_total",
		Help: "Requests handled by the gateway, by response code and decision reason.",
	}, []string{"code", "reason"})
	m.activeConnections = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: metricPrefix + "active_connections",
		Help: "In-flight proxied requests and long-lived connections.",
	})
	m.routeEntries = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricPrefix + "route_entries",
		Help: "Workspace entries in the current route table.",
	}, []string{"ready"})
	m.lookupSeconds = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    metricPrefix + "route_lookup_seconds",
		Help:    "Time spent resolving the route for a request.",
		Buckets: []float64{0.00005, 0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01},
	})
	m.upstreamErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Name: metricPrefix + "upstream_dial_errors_total",
		Help: "Upstream connection failures after all retry attempts.",
	})
	m.connLimitRejected = prometheus.NewCounter(prometheus.CounterOpts{
		Name: metricPrefix + "conn_limit_rejected_total",
		Help: "Requests rejected because the per-Workspace connection limit was reached.",
	})
	m.ownerMismatch = prometheus.NewCounter(prometheus.CounterOpts{
		Name: metricPrefix + "owner_mismatch_total",
		Help: "Requests whose identity cookie/header did not match the Workspace owner.",
	})
	m.rebuilds = prometheus.NewCounter(prometheus.CounterOpts{
		Name: metricPrefix + "route_table_rebuilds_total",
		Help: "Route table snapshots published.",
	})
	m.cacheSynced = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: metricPrefix + "cache_synced",
		Help: "1 once the informers finished their initial list.",
	})
	m.ambiguousHosts = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: metricPrefix + "ambiguous_host_names",
		Help: "Workspace names that exist in several non-default namespaces and cannot be routed by host.",
	})
	m.registry.MustRegister(
		m.requests, m.activeConnections, m.routeEntries, m.lookupSeconds, m.upstreamErrors,
		m.connLimitRejected, m.ownerMismatch, m.rebuilds, m.cacheSynced, m.ambiguousHosts,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return m
}

// Handler serves the registry on the operations port.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// ObserveRequest records one completed request.
func (m *Metrics) ObserveRequest(code int, reason string) {
	m.requests.WithLabelValues(strconv.Itoa(code), reason).Inc()
}
