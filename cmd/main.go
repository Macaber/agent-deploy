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
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	aiv1alpha1 "github.com/example/workspace-operator/api/v1alpha1"
	"github.com/example/workspace-operator/internal/controller"
	"github.com/example/workspace-operator/internal/egress"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(aiv1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var probeAddr string
	var pprofAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.StringVar(&pprofAddr, "pprof-bind-address", "", "The address the pprof debug endpoint binds to (disabled when empty).")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	var kubeAPIQPS float64
	var kubeAPIBurst int
	var maxConcurrentReconciles int
	flag.Float64Var(&kubeAPIQPS, "kube-api-qps", 300, "Maximum QPS to the API server from this controller.")
	flag.IntVar(&kubeAPIBurst, "kube-api-burst", 600, "Maximum burst for throttle to the API server.")
	flag.IntVar(&maxConcurrentReconciles, "max-concurrent-reconciles", 30, "Maximum number of concurrent reconciles for the controller.")
	var defaultRunAsUser int64
	flag.Int64Var(&defaultRunAsUser, "default-run-as-user", 0,
		"Non-root UID/GID every workspace runs as once its OSS volume carries matching uid/gid mount options "+
			"(0 disables the default; the ai.example.com/run-as-user annotation still works). "+
			"Workspaces whose PV has not been recreated keep running as the image user.")
	var activeInstancesSyncInterval time.Duration
	flag.DurationVar(&activeInstancesSyncInterval, "active-instances-sync-interval", 0,
		"How often to rebuild the workspace_active_instances gauge from a cluster-wide Workspace list; "+
			"0 uses the built-in default of 15m.")
	var reconcileTimeout time.Duration
	flag.DurationVar(&reconcileTimeout, "reconcile-timeout", 2*time.Minute,
		"Maximum duration for a single Workspace reconciliation before its context is cancelled (0 disables).")
	var netpolAllowedNamespaces string
	flag.StringVar(&netpolAllowedNamespaces, "netpol-allowed-namespaces", os.Getenv("NETPOL_ALLOWED_NAMESPACES"),
		"Controller-wide NetworkPolicy egress exceptions applied to EVERY Workspace, as a JSON array of "+
			"{namespace, podSelector, ports} rules (same schema as spec.networkPolicy.allowedNamespaces). "+
			"Defaults to the NETPOL_ALLOWED_NAMESPACES environment variable. Example: "+
			`[{"namespace":"monitoring","podSelector":{"app.kubernetes.io/name":"otel-collector"},"ports":[4318]}]`)
	var disablePerWorkspaceIngress bool
	flag.BoolVar(&disablePerWorkspaceIngress, "disable-per-workspace-ingress", envBool("DISABLE_PER_WORKSPACE_INGRESS"),
		"Stop creating <ws>-ingress objects because workspace-gateway serves the wildcard host. "+
			"Defaults to the DISABLE_PER_WORKSPACE_INGRESS environment variable.")
	var unifiedGatewayNamespaces string
	flag.StringVar(&unifiedGatewayNamespaces, "unified-gateway-namespaces", os.Getenv("UNIFIED_GATEWAY_NAMESPACES"),
		"Comma-separated namespaces the ingress switch applies to. Empty means every namespace. "+
			"Workspaces annotated with ai.example.com/unified-gateway=true are always skipped.")
	var deleteDeploymentOnSleep bool
	flag.BoolVar(&deleteDeploymentOnSleep, "delete-deployment-on-sleep", envBool("DELETE_DEPLOYMENT_ON_SLEEP"),
		"Delete <ws>-deploy when a Workspace is Sleeping or Stopped (recreates on wakeup) to avoid retaining "+
			"0-replica Deployments/ReplicaSets. Defaults to the DELETE_DEPLOYMENT_ON_SLEEP environment variable.")
	var workspaceTerminationGracePeriodSeconds int64
	flag.Int64Var(&workspaceTerminationGracePeriodSeconds, "workspace-termination-grace-period-seconds",
		controller.DefaultWorkspaceTerminationGracePeriodSeconds,
		"Graceful termination period in seconds for Workspace Pods before SIGKILL (must be > 0). "+
			"Defaults to 10; can be temporarily pinned to 2 during rollout to avoid recreating running Pods.")
	opts := zap.Options{
		Development: false,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	controller.RegisterClientGoMetrics()
	controller.SetCacheSynced(false)

	if err := validateTerminationGracePeriodSeconds(workspaceTerminationGracePeriodSeconds); err != nil {
		setupLog.Error(err, "Invalid --workspace-termination-grace-period-seconds", "value", workspaceTerminationGracePeriodSeconds)
		os.Exit(1)
	}

	globalAllowedNamespaces, err := parseNamespaceRuleJSON(netpolAllowedNamespaces)
	if err != nil {
		setupLog.Error(err, "Invalid --netpol-allowed-namespaces (or NETPOL_ALLOWED_NAMESPACES environment variable)")
		os.Exit(1)
	}
	unifiedGatewayNS := parseNamespaceSet(unifiedGatewayNamespaces)
	if len(globalAllowedNamespaces) > 0 {
		setupLog.Info("Controller-wide NetworkPolicy egress exceptions enabled", "rules", len(globalAllowedNamespaces))
	}
	if disablePerWorkspaceIngress {
		scope := "all namespaces"
		if len(unifiedGatewayNS) > 0 {
			scope = strings.Join(slices.Sorted(maps.Keys(unifiedGatewayNS)), ",")
		}
		setupLog.Info("Per-Workspace Ingress disabled: workspace-gateway serves these Workspaces", "namespaces", scope)
	}
	if deleteDeploymentOnSleep {
		setupLog.Info("Delete-deployment-on-sleep enabled: sleeping/stopped Workspaces will recycle their Deployments")
	}

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("Disabling HTTP/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.24.1/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.24.1/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	const leaderElectionID = "fcd9fd4d.example.com"
	leaderElectionNamespace := controller.ResolveLeaderElectionNamespace()

	var metricsProxy *controller.LeaderMetricsProxy
	if enableLeaderElection && metricsAddr != "0" {
		metricsProxy = controller.NewLeaderMetricsProxy(controller.LeaderMetricsProxyConfig{
			LeaseName:      leaderElectionID,
			LeaseNamespace: leaderElectionNamespace,
			MetricsPort:    controller.ParseMetricsPort(metricsAddr),
			Secure:         secureMetrics,
		})
		metricsServerOptions.FilterProvider = metricsProxy.FilterProvider(metricsServerOptions.FilterProvider)
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	restConfig := ctrl.GetConfigOrDie()
	restConfig.QPS = float32(kubeAPIQPS)
	restConfig.Burst = kubeAPIBurst

	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme:                  scheme,
		Metrics:                 metricsServerOptions,
		WebhookServer:           webhookServer,
		HealthProbeBindAddress:  probeAddr,
		PprofBindAddress:        pprofAddr,
		Cache:                   newCacheOptions(),
		Client:                  newClientOptions(),
		LeaderElection:          enableLeaderElection,
		LeaderElectionID:        leaderElectionID,
		LeaderElectionNamespace: leaderElectionNamespace,
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	if metricsProxy != nil {
		metricsProxy.Bind(mgr.Elected(), mgr.GetAPIReader())
	}

	if err := (&controller.WorkspaceReconciler{
		Client:                                 mgr.GetClient(),
		Scheme:                                 mgr.GetScheme(),
		APIReader:                              mgr.GetAPIReader(),
		Recorder:                               mgr.GetEventRecorderFor("workspace-controller"),
		GlobalAllowedNamespaces:                globalAllowedNamespaces,
		MaxConcurrentReconciles:                maxConcurrentReconciles,
		DefaultRunAsUser:                       defaultRunAsUser,
		ActiveInstancesSyncInterval:            activeInstancesSyncInterval,
		ReconciliationTimeout:                  reconcileTimeout,
		DisablePerWorkspaceIngress:             disablePerWorkspaceIngress,
		UnifiedGatewayNamespaces:               unifiedGatewayNS,
		DeleteDeploymentOnSleep:                deleteDeploymentOnSleep,
		WorkspaceTerminationGracePeriodSeconds: workspaceTerminationGracePeriodSeconds,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "workspace")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	cacheSynced := &atomic.Bool{}
	if err := mgr.Add(&cacheSyncNotifier{
		cache:  mgr.GetCache(),
		synced: cacheSynced,
	}); err != nil {
		setupLog.Error(err, "Failed to register cache sync notifier")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("cache-sync", newCacheSyncCheck(cacheSynced)); err != nil {
		setupLog.Error(err, "Failed to set up cache-sync ready check")
		os.Exit(1)
	}

	setupLog.Info("Starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}

// parseNamespaceRuleJSON parses the controller-wide NetworkPolicy egress exceptions
// (--netpol-allowed-namespaces / NETPOL_ALLOWED_NAMESPACES).
// An empty value means "no controller-wide exceptions".
func parseNamespaceRuleJSON(raw string) ([]aiv1alpha1.WorkspaceNetworkPolicyNamespaceRule, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var rules []aiv1alpha1.WorkspaceNetworkPolicyNamespaceRule
	if err := json.Unmarshal([]byte(raw), &rules); err != nil {
		return nil, fmt.Errorf("must be a JSON array of {namespace, podSelector, ports} rules: %w", err)
	}
	for i, rule := range rules {
		if strings.TrimSpace(rule.Namespace) == "" {
			return nil, fmt.Errorf("rules[%d].namespace must not be empty", i)
		}
	}
	return rules, nil
}

// parseNamespaceSet parses the comma-separated --unified-gateway-namespaces
// value. nil means "all namespaces".
func parseNamespaceSet(raw string) map[string]struct{} {
	var out map[string]struct{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if out == nil {
			out = make(map[string]struct{})
		}
		out[part] = struct{}{}
	}
	return out
}

// envBool reads a boolean environment variable. Invalid or empty values are
// false, matching the flag default.
func envBool(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func validateTerminationGracePeriodSeconds(sec int64) error {
	if sec <= 0 {
		return fmt.Errorf("must be > 0, got %d", sec)
	}
	return nil
}

// stripCachedObject drops fields the controller never reads before an object
// is stored in the informer cache. managedFields is typically 30-50% of an
// object's size.
func stripCachedObject(obj interface{}) (interface{}, error) {
	if m, ok := obj.(metav1.Object); ok {
		m.SetManagedFields(nil)
	}
	return obj, nil
}

// newClientOptions disables informer caches for cluster-growing PV/PVC objects
// while keeping StorageClass cached (cluster-scoped and tiny) to avoid direct
// StorageClass lookups on every reconcile.
func newClientOptions() client.Options {
	return client.Options{
		Cache: &client.CacheOptions{DisableFor: []client.Object{
			&corev1.PersistentVolume{},
			// Read (and occasionally mutated) once per reconcile; the full
			// object is needed, so skip the informer.
			&corev1.PersistentVolumeClaim{},
		}},
	}
}

// newCacheOptions bounds informer memory: only objects created by this
// operator (label app=workspace) are cached for Pod/Deployment, and ConfigMaps
// are limited to the egress namespace. Reads of the egress proxy objects (which
// lack the label) must go through APIReader.
func newCacheOptions() cache.Options {
	wsOnly := cache.ByObject{Label: labels.SelectorFromSet(labels.Set{"app": "workspace"})}
	return cache.Options{
		DefaultTransform: stripCachedObject,
		ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}: {
				Label:     wsOnly.Label,
				Transform: stripPodForCache,
			},
			// Deployment keeps status (drives Workspace phase and self-healing),
			// template labels (egress migration checks) and spec-hash annotation,
			// but strips the pod template spec.
			&appsv1.Deployment{}: {
				Label:     wsOnly.Label,
				Transform: stripDeploymentForCache,
			},
			&corev1.ConfigMap{}: {
				Namespaces: map[string]cache.Config{egress.Namespace(): {}},
			},
		},
	}
}

// stripPodForCache removes the Pod spec and bulky status fields from the cached
// copy, retaining ObjectMeta (without managedFields or annotations), labels,
// DeletionTimestamp, and the minimal Status fields read by the controller.
func stripPodForCache(obj any) (any, error) {
	if p, ok := obj.(*corev1.Pod); ok {
		p.SetManagedFields(nil)
		p.Annotations = nil
		p.Spec = corev1.PodSpec{}
		p.Status = corev1.PodStatus{
			Phase:     p.Status.Phase,
			PodIP:     p.Status.PodIP,
			StartTime: p.Status.StartTime,
		}
	}
	return obj, nil
}

// stripDeploymentForCache removes the pod template spec (the bulk of a
// Deployment) from the cached copy, keeping what cache readers use: status,
// replicas, template labels, SecurityContext, and the spec-hash annotation.
// Anything that mutates a Deployment must read it through APIReader.
func stripDeploymentForCache(obj any) (any, error) {
	if d, ok := obj.(*appsv1.Deployment); ok {
		d.SetManagedFields(nil)
		if specHash := d.Annotations[controller.DeploymentSpecHashAnnotation]; specHash != "" {
			d.Annotations = map[string]string{
				controller.DeploymentSpecHashAnnotation: specHash,
			}
		} else {
			d.Annotations = nil
		}
		// Keep the Pod-level SecurityContext: Workspace status reports the observed
		// runAsUser (migration progress) from it.
		d.Spec.Template.Spec = corev1.PodSpec{SecurityContext: d.Spec.Template.Spec.SecurityContext}
	}
	return obj, nil
}

type cacheSyncNotifier struct {
	cache  cache.Cache
	synced *atomic.Bool
}

func (n *cacheSyncNotifier) NeedLeaderElection() bool {
	return false
}

func (n *cacheSyncNotifier) Start(ctx context.Context) error {
	if n.cache.WaitForCacheSync(ctx) {
		n.synced.Store(true)
		controller.SetCacheSynced(true)
	}
	return nil
}

func newCacheSyncCheck(synced *atomic.Bool) healthz.Checker {
	return func(_ *http.Request) error {
		if !synced.Load() {
			return errors.New("informer cache not synced yet")
		}
		return nil
	}
}
