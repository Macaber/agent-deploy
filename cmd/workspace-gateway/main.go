// workspace-gateway is the unified entry gateway for Workspace HTTP traffic
// (docs/workspace_gateway_design.md, Task Package B). It replaces the
// per-Workspace Ingress objects with one wildcard Ingress in front of this
// proxy: routes are resolved from an informer-backed in-memory table and
// requests are forwarded straight to the Workspace Pod IP.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// options is the resolved configuration of the gateway process.
type options struct {
	listenAddr, opsAddr, domain, backendSource, defaultNamespace string
	namespaces                                                   []string
	allowedPodCIDRs                                              []netip.Prefix
	maxConns, attempts                                           int
	maxBodyBytes                                                 int64
	enforceOwner                                                 bool
	dialTimeout, readHeaderTimeout, idleTimeout                  time.Duration
	rebuildDelay, resync, drainDelay, shutdownGrace              time.Duration
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func main() {
	var (
		opts                                  options
		namespaces, allowedPodCIDRs, logLevel string
		maxBodyMB                             int64
		kubeQPS                               float64
		kubeBurst                             int
	)
	flag.StringVar(&opts.listenAddr, "listen-addr", ":8080", "HTTP listen address for proxied traffic.")
	flag.StringVar(&opts.opsAddr, "ops-addr", ":9090", "Operations port serving /metrics, /readyz and /healthz.")
	flag.StringVar(&opts.domain, "workspace-domain", envOr("WORKSPACE_DOMAIN", "localhost"),
		"Domain suffix of Workspace hosts (<wsName>.<domain>). Defaults to WORKSPACE_DOMAIN.")
	flag.StringVar(&opts.backendSource, "backend-source", envOr("BACKEND_SOURCE", backendEndpointSlice),
		"Backend source: \"endpointslice\" (Phase 1, reuse existing Services) or \"pod\" (Phase 2, no Services).")
	flag.StringVar(&opts.defaultNamespace, "default-namespace", envOr("DEFAULT_NAMESPACE", "bocomwork"),
		"Namespace that wins when the same wsName exists in several namespaces.")
	flag.StringVar(&namespaces, "namespaces", "", "Comma-separated namespaces to watch. Empty means all namespaces.")
	flag.StringVar(&allowedPodCIDRs, "allowed-pod-cidrs", "", "Comma-separated Pod CIDRs the gateway may dial. Empty disables the check.")
	flag.IntVar(&opts.maxConns, "max-conns-per-workspace", 200, "Concurrent connections allowed per Workspace (per replica). 0 disables.")
	flag.Int64Var(&maxBodyMB, "max-body-mb", 100, "Maximum request body size in MiB.")
	flag.BoolVar(&opts.enforceOwner, "enforce-owner-cookie", false, "Reject (403) requests whose identity does not match the Workspace owner. Default only logs.")
	flag.IntVar(&opts.attempts, "upstream-attempts", 3, "Total attempts per idempotent request when the upstream cannot be dialled.")
	flag.DurationVar(&opts.dialTimeout, "upstream-dial-timeout", 10*time.Second, "Connect timeout to the Workspace Pod.")
	flag.DurationVar(&opts.readHeaderTimeout, "read-header-timeout", 15*time.Second, "HTTP server ReadHeaderTimeout.")
	flag.DurationVar(&opts.idleTimeout, "idle-timeout", 24*time.Hour, "HTTP server IdleTimeout (keep-alive).")
	flag.DurationVar(&opts.rebuildDelay, "rebuild-delay", 50*time.Millisecond, "Debounce window that coalesces informer events into one route table rebuild.")
	flag.DurationVar(&opts.resync, "resync-period", 15*time.Minute, "Informer resync period.")
	flag.DurationVar(&opts.drainDelay, "drain-delay", 5*time.Second,
		"How long to keep serving after SIGTERM before the listener closes, so the load balancer can drop this replica first. "+
			"The image is distroless (no sleep binary), so the delay lives here instead of a preStop hook.")
	flag.DurationVar(&opts.shutdownGrace, "shutdown-grace", 50*time.Second, "How long to wait for in-flight and hijacked connections on shutdown.")
	flag.Float64Var(&kubeQPS, "kube-api-qps", 50, "Maximum QPS to the API server from this gateway.")
	flag.IntVar(&kubeBurst, "kube-api-burst", 100, "Maximum burst for throttle to the API server.")
	flag.StringVar(&logLevel, "log-level", "info", "Log level: debug, info, warn or error.")
	flag.Parse()

	slog.SetDefault(newLogger(logLevel))

	var err error
	if opts.maxBodyBytes, err = bodyLimit(maxBodyMB); err != nil {
		slog.Error("invalid --max-body-mb", "error", err.Error())
		os.Exit(1)
	}
	if opts.allowedPodCIDRs, err = parseCIDRs(allowedPodCIDRs); err != nil {
		slog.Error("invalid --allowed-pod-cidrs", "error", err.Error())
		os.Exit(1)
	}
	opts.namespaces = parseNamespaces(namespaces)
	if opts.backendSource != backendEndpointSlice && opts.backendSource != backendPod {
		slog.Error("invalid --backend-source", "value", opts.backendSource, "want", backendEndpointSlice+"|"+backendPod)
		os.Exit(1)
	}

	cfg, err := kubeConfig()
	if err != nil {
		slog.Error("failed to load kubeconfig", "error", err.Error())
		os.Exit(1)
	}
	cfg.QPS = float32(kubeQPS)
	cfg.Burst = kubeBurst

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := serve(ctx, cfg, &opts); err != nil {
		slog.Error("workspace-gateway exited with error", "error", err.Error())
		os.Exit(1)
	}
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(level) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
}

// kubeConfig prefers the in-cluster config and falls back to KUBECONFIG /
// ~/.kube/config so the binary also runs from a developer workstation.
func kubeConfig() (*rest.Config, error) {
	if cfg, err := rest.InClusterConfig(); err == nil {
		return cfg, nil
	}
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	overrides := &clientcmd.ConfigOverrides{}
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, overrides).ClientConfig()
}

func bodyLimit(mib int64) (int64, error) {
	if mib <= 0 {
		return 0, fmt.Errorf("must be a positive number of MiB, got %d", mib)
	}
	return mib << 20, nil
}

func parseCIDRs(raw string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		p, err := netip.ParsePrefix(part)
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q: %w", part, err)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

func parseNamespaces(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// serve runs the proxy and operations servers until ctx is cancelled, then
// drains. Readiness only turns healthy after the informers synced.
func serve(ctx context.Context, cfg *rest.Config, opts *options) error {
	metrics := NewMetrics()
	store := newRouteStore(opts.domain, opts.defaultNamespace, opts.rebuildDelay, metrics)
	synced, stopped, err := startInformers(ctx, cfg, opts.backendSource, opts.namespaces, opts.resync, store)
	if err != nil {
		return err
	}

	proxy := NewProxy(store, ProxyConfig{
		MaxConnsPerWorkspace: opts.maxConns,
		MaxBodyBytes:         opts.maxBodyBytes,
		EnforceOwner:         opts.enforceOwner,
		AllowedPodCIDRs:      opts.allowedPodCIDRs,
		DialTimeout:          opts.dialTimeout,
		Attempts:             opts.attempts,
		RetryBackoff:         50 * time.Millisecond,
	}, metrics, slog.Default())

	var draining atomic.Bool
	ops := http.NewServeMux()
	ops.Handle("/metrics", metrics.Handler())
	ops.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if draining.Load() || !store.Synced() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ready\n"))
	})
	ops.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})

	mainSrv := &http.Server{
		Addr:              opts.listenAddr,
		Handler:           proxy,
		ReadHeaderTimeout: opts.readHeaderTimeout,
		IdleTimeout:       opts.idleTimeout,
		// No ReadTimeout/WriteTimeout on purpose: WebSocket and SSE
		// connections stay open for the life of the Workspace session.
	}
	opsSrv := &http.Server{Addr: opts.opsAddr, Handler: ops, ReadHeaderTimeout: 5 * time.Second}

	serveErr := make(chan error, 2)
	go func() {
		if err := mainSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- fmt.Errorf("proxy server: %w", err)
		}
	}()
	go func() {
		if err := opsSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- fmt.Errorf("operations server: %w", err)
		}
	}()
	slog.Info("workspace-gateway listening", "listen", opts.listenAddr, "ops", opts.opsAddr, "backend-source", opts.backendSource, "domain", opts.domain)

	waitShutdown := func() error { return shutdown(&draining, mainSrv, opsSrv, proxy, opts.drainDelay, opts.shutdownGrace) }
	select {
	case ok := <-synced:
		if !ok {
			return errors.New("informer cache failed to sync")
		}
	case err := <-stopped:
		return err
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		return waitShutdown()
	}
	// Publish the first snapshot before turning ready: an empty table would
	// answer 404 for perfectly valid Workspaces, and /readyz must not be
	// green until the table is populated.
	store.rebuild()
	store.SetSynced(true)
	go store.Run(ctx)
	slog.Info("route table ready", "entries", store.Table().Len(), "ready", store.Table().ReadyEntries())

	select {
	case err := <-stopped:
		return err
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		return waitShutdown()
	}
}

// shutdown flips readiness first and keeps serving for drainDelay so the
// load balancer can drop this replica, then closes the listener and drains.
// http.Server.Shutdown never waits for hijacked (WebSocket) connections, so
// the remaining grace period is spent waiting for them explicitly. The ops
// server stays up during the drain so /readyz answers 503 instead of
// connection refused, and is the last thing to go.
func shutdown(draining *atomic.Bool, mainSrv, opsSrv *http.Server, proxy *Proxy, drainDelay, grace time.Duration) error {
	draining.Store(true)
	slog.Info("draining", "delay", drainDelay.String(), "grace", grace.String())
	time.Sleep(drainDelay)
	// One deadline for the listener drain and the hijacked-connection wait, so
	// the total stays within terminationGracePeriodSeconds.
	deadline := time.Now().Add(grace)
	shutdownCtx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	if err := mainSrv.Shutdown(shutdownCtx); err != nil {
		slog.Warn("proxy server shutdown", "error", err.Error())
	}
	for proxy.ActiveConnections() > 0 && time.Now().Before(deadline) {
		time.Sleep(500 * time.Millisecond)
	}
	if err := opsSrv.Shutdown(context.Background()); err != nil {
		slog.Warn("operations server shutdown", "error", err.Error())
	}
	slog.Info("shutdown complete", "active_connections", proxy.ActiveConnections())
	return nil
}
