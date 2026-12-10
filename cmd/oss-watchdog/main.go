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
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aiv1alpha1 "github.com/example/workspace-operator/api/v1alpha1"
	"github.com/example/workspace-operator/internal/osswatchdog"
)

type kubeLogReader struct {
	cs kubernetes.Interface
}

func (k *kubeLogReader) ReadTailLogs(ctx context.Context, namespace, podName string, tailLines int64) ([]string, error) {
	req := k.cs.CoreV1().Pods(namespace).GetLogs(podName, &corev1.PodLogOptions{
		TailLines: &tailLines,
	})
	rc, err := req.Stream(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	raw, err := io.ReadAll(io.LimitReader(rc, 512*1024))
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return nil, nil
	}
	return lines, nil
}

func main() {
	var (
		apiAddr            string
		metricsAddr        string
		clusterName        string
		csiNamespace       string
		fuseNamespace      string
		storageClassName   string
		canaryPVName       string
		canaryPVCName      string
		canaryNamespace    string
		canaryMountDir     string
		canaryPrefix       string
		canaryInterval     time.Duration
		canaryVerifyWindow time.Duration
		canaryTTL          time.Duration
		reconcileInterval  time.Duration
		orphanMinAge       time.Duration
		vaStuckThreshold   time.Duration
		promURL            string
		emitFusePodInfo    bool
	)

	flag.StringVar(&apiAddr, "api-bind-address", envString("API_BIND_ADDRESS", ":8080"), "HTTP API bind address")
	flag.StringVar(&metricsAddr, "metrics-bind-address", envString("METRICS_BIND_ADDRESS", ":9090"), "Prometheus metrics/probe bind address")
	flag.StringVar(&clusterName, "cluster-name", envString("CLUSTER_NAME", "default"), "Cluster label reported in status responses")
	flag.StringVar(&csiNamespace, "csi-namespace", envString("CSI_NAMESPACE", "default"), "Namespace of csi-controller-oss and csi-plugin-oss")
	flag.StringVar(&fuseNamespace, "fuse-namespace", envString("FUSE_NAMESPACE", "ack-csi-fuse"), "Namespace where ossfs FUSE Pods run")
	flag.StringVar(&storageClassName, "storage-class", envString("OSS_STORAGE_CLASS", "alicloud-oss"), "StorageClass name holding OSS bucket/endpoint parameters")
	flag.StringVar(&canaryPVName, "canary-pv-name", envString("CANARY_PV_NAME", "oss-watchdog-canary-pv"), "Dedicated PV name used by the sync canary")
	flag.StringVar(&canaryPVCName, "canary-pvc-name", envString("CANARY_PVC_NAME", "oss-watchdog-canary-pvc"), "Dedicated PVC name used by the sync canary")
	flag.StringVar(&canaryNamespace, "canary-namespace", envString("CANARY_NAMESPACE", "agent-deploy-system"), "Namespace of oss-watchdog and its canary PVC")
	flag.StringVar(&canaryMountDir, "canary-mount-dir", envString("CANARY_MOUNT_DIR", "/canary-mount"), "Mounted directory backed by the canary OSS volume")
	flag.StringVar(&canaryPrefix, "canary-prefix", envString("CANARY_PREFIX", ".oss-canary"), "OSS key prefix for canary objects")
	flag.DurationVar(&canaryInterval, "canary-interval", envDuration("CANARY_INTERVAL", 2*time.Minute), "Interval between scheduled sync canary runs (0 disables)")
	flag.DurationVar(&canaryVerifyWindow, "canary-verify-timeout", envDuration("CANARY_VERIFY_TIMEOUT", 15*time.Second), "Maximum wait for ossfs upload to become visible in OSS")
	flag.DurationVar(&canaryTTL, "canary-ttl", envDuration("CANARY_TTL", 10*time.Minute), "TTL for garbage-collecting stale canary test files")
	flag.DurationVar(&reconcileInterval, "reconcile-interval", envDuration("RECONCILE_INTERVAL", 30*time.Second), "Interval between 4-component state reconciliations")
	flag.DurationVar(&orphanMinAge, "orphan-min-age", envDuration("ORPHAN_MIN_AGE", 5*time.Minute), "Minimum orphan duration before cleanup is allowed")
	flag.DurationVar(&vaStuckThreshold, "va-stuck-threshold", envDuration("VA_STUCK_THRESHOLD", 60*time.Second), "Age threshold to classify VolumeAttachment attach/detach as stuck")
	flag.StringVar(&promURL, "prometheus-url", envString("PROMETHEUS_URL", ""), "Prometheus HTTP URL for fail-closed orphan FUSE traffic verification")
	flag.BoolVar(&emitFusePodInfo, "emit-fuse-pod-info", envBool("EMIT_FUSE_POD_INFO", true), "Emit oss_fuse_pod_workspace_info gauge for active FUSE Pods")
	flag.Parse()

	ctx := ctrl.SetupSignalHandler()
	restCfg, err := ctrl.GetConfig()
	if err != nil {
		log.Fatalf("Failed to load kubeconfig: %v", err)
	}
	restCfg.QPS = 100
	restCfg.Burst = 200

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(appsv1.AddToScheme(scheme))
	utilruntime.Must(storagev1.AddToScheme(scheme))
	utilruntime.Must(aiv1alpha1.AddToScheme(scheme))

	k8sClient, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		log.Fatalf("Failed to build K8s client: %v", err)
	}
	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		log.Fatalf("Failed to build Kubernetes clientset: %v", err)
	}

	metrics := osswatchdog.NewMetrics()
	trafficChecker := osswatchdog.NewPromTrafficChecker(promURL, 0, nil)
	if !trafficChecker.Enabled() {
		log.Println("PROMETHEUS_URL is unset: orphan FUSE Pod cleanup will fail-closed and reject deletions")
	}

	var ossClient osswatchdog.OSSClient
	ossCfg, cfgErr := loadOSSConfig(ctx, k8sClient, storageClassName, canaryPVName, csiNamespace, canaryPrefix)
	if cfgErr != nil {
		log.Printf("OSS direct verification config unavailable (%v); sync canary will report unconfigured until fixed", cfgErr)
	} else {
		ossClient, err = osswatchdog.NewHTTPOSSClient(ossCfg, nil)
		if err != nil {
			log.Printf("Failed to initialize OSS HTTP client (%v); sync canary disabled", err)
		} else {
			log.Printf("OSS canary direct verifier initialized (bucket=%s, sig=%s, prefix=%s)", ossCfg.Bucket, ossCfg.SigVersion, ossCfg.Prefix)
		}
	}

	canaryRunner := osswatchdog.NewCanaryRunner(osswatchdog.CanaryConfig{
		MountDir:           canaryMountDir,
		Prefix:             canaryPrefix,
		VerifyTimeout:      canaryVerifyWindow,
		TTL:                canaryTTL,
		Interval:           canaryInterval,
		SmallFileBytes:     4096,
		MultipartFileBytes: 4 * 1024 * 1024,
	}, ossClient, metrics)

	observer := osswatchdog.NewObserver(osswatchdog.ObserverConfig{
		ClusterName:      clusterName,
		CSINamespace:     csiNamespace,
		FuseNamespace:    fuseNamespace,
		CanaryPVName:     canaryPVName,
		CanaryPVCName:    canaryPVCName,
		CanaryNamespace:  canaryNamespace,
		OrphanMinAge:     orphanMinAge,
		VAStuckThreshold: vaStuckThreshold,
		EmitFusePodInfo:  emitFusePodInfo,
	}, k8sClient, &kubeLogReader{cs: clientset}, trafficChecker, canaryRunner, metrics)

	// Perform initial reconcile before serving readiness.
	if _, err := observer.ReconcileOnce(ctx); err != nil {
		log.Printf("Initial OSS CSI reconcile failed: %v", err)
	}

	go runPeriodicLoop(ctx, reconcileInterval, func(runCtx context.Context) {
		if _, err := observer.ReconcileOnce(runCtx); err != nil {
			log.Printf("OSS CSI reconcile error: %v", err)
		}
	})

	if canaryRunner.Configured() && canaryInterval > 0 {
		go func() {
			if _, err := canaryRunner.Run(ctx, "scheduled"); err != nil {
				log.Printf("Initial OSS canary probe error: %v", err)
			}
			runPeriodicLoop(ctx, canaryInterval, func(runCtx context.Context) {
				if _, err := canaryRunner.Run(runCtx, "scheduled"); err != nil {
					log.Printf("Scheduled OSS canary probe error: %v", err)
				}
			})
		}()
	}

	srvCfg := osswatchdog.ServerConfig{
		Observer: observer,
		Canary:   canaryRunner,
		Metrics:  metrics,
	}
	apiSrv := &http.Server{
		Addr:              apiAddr,
		Handler:           osswatchdog.BuildAPIMux(srvCfg),
		ReadHeaderTimeout: 10 * time.Second,
	}
	opsSrv := &http.Server{
		Addr:              metricsAddr,
		Handler:           osswatchdog.BuildOpsMux(srvCfg),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("oss-watchdog API listening on %s", apiAddr)
		if err := apiSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("API server exited: %v", err)
		}
	}()
	go func() {
		log.Printf("oss-watchdog metrics/health listening on %s", metricsAddr)
		if err := opsSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Ops server exited: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("Shutting down oss-watchdog...")
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = apiSrv.Shutdown(shutCtx)
	_ = opsSrv.Shutdown(shutCtx)
}

func runPeriodicLoop(ctx context.Context, interval time.Duration, fn func(context.Context)) {
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			fn(ctx)
		}
	}
}

func loadOSSConfig(ctx context.Context, c client.Client, scName, canaryPVName, defaultSecretNS, canaryPrefix string) (osswatchdog.OSSConfig, error) {
	cfg := osswatchdog.OSSConfig{
		Endpoint:        strings.TrimSpace(os.Getenv("OSS_ENDPOINT")),
		Bucket:          strings.TrimSpace(os.Getenv("OSS_BUCKET")),
		AccessKeyID:     strings.TrimSpace(os.Getenv("OSS_ACCESS_KEY_ID")),
		AccessKeySecret: strings.TrimSpace(os.Getenv("OSS_ACCESS_KEY_SECRET")),
		SigVersion:      strings.TrimSpace(os.Getenv("OSS_SIG_VERSION")),
		Region:          strings.TrimSpace(os.Getenv("OSS_REGION")),
		Prefix:          canaryPrefix,
		ForcePathStyle:  envBool("OSS_FORCE_PATH_STYLE", false),
	}

	secretName := strings.TrimSpace(os.Getenv("OSS_SECRET_NAME"))
	if secretName == "" {
		secretName = "oss-secret"
	}
	secretNS := strings.TrimSpace(os.Getenv("OSS_SECRET_NAMESPACE"))
	if secretNS == "" {
		secretNS = defaultSecretNS
	}

	if pvName := strings.TrimSpace(canaryPVName); pvName != "" {
		pv := &corev1.PersistentVolume{}
		if err := c.Get(ctx, client.ObjectKey{Name: pvName}, pv); err == nil && pv.Spec.CSI != nil {
			attrs := pv.Spec.CSI.VolumeAttributes
			if cfg.Bucket == "" {
				cfg.Bucket = attrs["bucket"]
			}
			if cfg.Endpoint == "" {
				cfg.Endpoint = attrs["url"]
			}
			if cfg.SigVersion == "" {
				cfg.SigVersion = attrs["sigVersion"]
			}
			if cfg.Region == "" {
				cfg.Region = attrs["region"]
			}
			if pv.Spec.CSI.NodePublishSecretRef != nil && pv.Spec.CSI.NodePublishSecretRef.Name != "" {
				secretName = pv.Spec.CSI.NodePublishSecretRef.Name
				if pv.Spec.CSI.NodePublishSecretRef.Namespace != "" {
					secretNS = pv.Spec.CSI.NodePublishSecretRef.Namespace
				}
			}
		}
	}

	if scName != "" && (cfg.Bucket == "" || cfg.Endpoint == "") {
		sc := &storagev1.StorageClass{}
		if err := c.Get(ctx, client.ObjectKey{Name: scName}, sc); err == nil {
			if cfg.Bucket == "" {
				cfg.Bucket = sc.Parameters["bucket"]
			}
			if cfg.Endpoint == "" {
				cfg.Endpoint = sc.Parameters["url"]
			}
			if cfg.SigVersion == "" {
				cfg.SigVersion = sc.Parameters["sigVersion"]
			}
			if cfg.Region == "" {
				cfg.Region = sc.Parameters["region"]
			}
			if s := sc.Parameters["csi.storage.k8s.io/provisioner-secret-name"]; s != "" {
				secretName = s
			}
			if ns := sc.Parameters["csi.storage.k8s.io/provisioner-secret-namespace"]; ns != "" {
				secretNS = ns
			}
		}
	}

	if cfg.AccessKeyID == "" || cfg.AccessKeySecret == "" {
		sec := &corev1.Secret{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: secretNS, Name: secretName}, sec); err != nil {
			return cfg, fmt.Errorf("read OSS secret %s/%s: %w", secretNS, secretName, err)
		}
		if cfg.AccessKeyID == "" {
			cfg.AccessKeyID = strings.TrimSpace(string(sec.Data["akId"]))
		}
		if cfg.AccessKeySecret == "" {
			cfg.AccessKeySecret = strings.TrimSpace(string(sec.Data["akSecret"]))
		}
	}

	if cfg.SigVersion == "" {
		cfg.SigVersion = "v1"
	}
	return cfg, nil
}

func envString(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

func envBool(key string, def bool) bool {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}
