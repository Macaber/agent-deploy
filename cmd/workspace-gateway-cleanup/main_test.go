package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	aiv1alpha1 "github.com/example/workspace-operator/api/v1alpha1"
	"github.com/example/workspace-operator/internal/controller"
)

func TestManagedWorkspaceIngress(t *testing.T) {
	tests := []struct {
		name string
		ing  networkingv1.Ingress
		want bool
	}{
		{
			name: "operator managed",
			ing: networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{
				Name:   "ws-1-ingress",
				Labels: map[string]string{"app": "workspace", "workspace": "ws-1"},
			}},
			want: true,
		},
		{
			name: "wildcard ingress is never touched",
			ing: networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{
				Name:   controller.UnifiedWildcardIngressName,
				Labels: map[string]string{"app": "workspace", "workspace": "anything"},
			}},
			want: false,
		},
		{
			name: "unlabelled ingress",
			ing: networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{
				Name:   "ws-2-ingress",
				Labels: map[string]string{"workspace": "ws-2"},
			}},
			want: false,
		},
		{
			name: "not an ingress suffix",
			ing: networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{
				Name:   "ws-3",
				Labels: map[string]string{"app": "workspace", "workspace": "ws-3"},
			}},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := managedWorkspaceIngress(&tt.ing); got != tt.want {
				t.Fatalf("managedWorkspaceIngress() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestWorkspaceNameFromIngress(t *testing.T) {
	ing := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{
		Name:   "ws-label-ingress",
		Labels: map[string]string{"workspace": "ws-label"},
	}}
	if got := workspaceNameFromIngress(ing); got != "ws-label" {
		t.Fatalf("workspaceNameFromIngress() = %q, want %q", got, "ws-label")
	}

	legacy := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: "ws-legacy-ingress"}}
	if got := workspaceNameFromIngress(legacy); got != "ws-legacy" {
		t.Fatalf("workspaceNameFromIngress() = %q, want %q", got, "ws-legacy")
	}
}

func TestDeleteOrderDeletesSleepingFirst(t *testing.T) {
	order := []aiv1alpha1.WorkspacePhase{
		aiv1alpha1.WorkspaceSleeping,
		aiv1alpha1.WorkspaceStopped,
		aiv1alpha1.WorkspaceFailed,
		aiv1alpha1.WorkspacePending,
		aiv1alpha1.WorkspaceStarting,
		aiv1alpha1.WorkspaceRunning,
	}
	for i := 1; i < len(order); i++ {
		if deleteRank(order[i-1]) >= deleteRank(order[i]) {
			t.Fatalf("deleteRank(%s) must be lower than deleteRank(%s)", order[i-1], order[i])
		}
	}
}

func TestRebuildOrderRestoresOnlineFirst(t *testing.T) {
	if rebuildRank(aiv1alpha1.WorkspaceRunning) >= rebuildRank(aiv1alpha1.WorkspaceSleeping) {
		t.Fatal("Running Workspaces must be rebuilt before Sleeping ones")
	}
	if rebuildRank(aiv1alpha1.WorkspaceStarting) >= rebuildRank(aiv1alpha1.WorkspaceStopped) {
		t.Fatal("Starting Workspaces must be rebuilt before Stopped ones")
	}
}

func TestPhaseAllowed(t *testing.T) {
	filter := stringSet("Sleeping, Stopped,")
	if !phaseAllowed(filter, aiv1alpha1.WorkspaceSleeping) {
		t.Fatal("expected Sleeping to pass the filter")
	}
	if phaseAllowed(filter, aiv1alpha1.WorkspaceRunning) {
		t.Fatal("expected Running to be filtered out")
	}
	if !phaseAllowed(nil, aiv1alpha1.WorkspaceRunning) {
		t.Fatal("an empty filter must allow every phase")
	}
}

func TestMergeIngressKeepsUnrelatedAnnotationsAndReportsChanges(t *testing.T) {
	desired := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{
		Labels:      map[string]string{"app": "workspace", "workspace": "ws-1"},
		Annotations: map[string]string{"nginx.ingress.kubernetes.io/ssl-redirect": "false"},
	}}

	// Existing Ingress with an unrelated annotation and nil expected keys.
	current := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{
		Labels:      map[string]string{"app": "workspace", "workspace": "ws-1"},
		Annotations: map[string]string{"cert-manager.io/cluster-issuer": "ops-ca"},
	}}
	if !mergeIngress(current, desired) {
		t.Fatal("expected the missing operator annotation to be merged")
	}
	if current.Annotations["cert-manager.io/cluster-issuer"] != "ops-ca" {
		t.Fatal("unrelated annotations must survive a rebuild")
	}
	if current.Annotations["nginx.ingress.kubernetes.io/ssl-redirect"] != "false" {
		t.Fatal("expected annotation was not merged")
	}

	// Converged object: no update.
	if mergeIngress(current, desired) {
		t.Fatal("converged Ingress must not be reported as changed")
	}

	// A stale label is replaced because labels derive from the Workspace.
	current.Labels["custom"] = "stale"
	if !mergeIngress(current, desired) {
		t.Fatal("stale labels must trigger an update")
	}
	if _, ok := current.Labels["custom"]; ok {
		t.Fatal("stale label must be removed")
	}

	// A nil annotation map is initialized.
	current = &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Labels: desired.Labels}}
	if !mergeIngress(current, desired) || current.Annotations == nil {
		t.Fatal("nil annotations must be initialized")
	}
}

func TestBatchHelpers(t *testing.T) {
	opts := &options{batchLimit: 2000}
	if !reachedBatchBoundary(opts, 2000, 5000) {
		t.Fatal("a completed batch with remaining items must pause")
	}
	if reachedBatchBoundary(opts, 2000, 2000) {
		t.Fatal("the final batch must not pause")
	}
	if reachedBatchBoundary(&options{batchLimit: 0}, 2000, 5000) {
		t.Fatal("batching disabled must never pause")
	}

	// A dry run must not sleep between waves.
	dry := &options{dryRun: true, batchInterval: time.Hour}
	start := time.Now()
	if !pauseBetweenBatches(context.Background(), dry) || time.Since(start) > time.Second {
		t.Fatal("dry-run pause must return immediately")
	}

	if got := namespaceListOptions(map[string]struct{}{"bocomwork": {}}); len(got) != 1 {
		t.Fatalf("single namespace must scope the list, got %d options", len(got))
	}
	if got := namespaceListOptions(map[string]struct{}{"a": {}, "b": {}}); len(got) != 0 {
		t.Fatalf("several namespaces must list cluster-wide, got %d options", len(got))
	}
	if got := namespaceListOptions(nil); len(got) != 0 {
		t.Fatalf("no namespace filter must list cluster-wide, got %d options", len(got))
	}
}

func TestConfigureClientRateLimits(t *testing.T) {
	cfg := &rest.Config{}
	configureClientRateLimits(cfg, 30)
	if cfg.QPS < 120 || cfg.Burst < 240 {
		t.Fatalf("qps=30: got QPS=%v Burst=%d, want >=120 / >=240", cfg.QPS, cfg.Burst)
	}
	cfgLow := &rest.Config{}
	configureClientRateLimits(cfgLow, 5)
	if cfgLow.QPS < 100 || cfgLow.Burst < 200 {
		t.Fatalf("qps=5: got QPS=%v Burst=%d, want floor >=100 / >=200", cfgLow.QPS, cfgLow.Burst)
	}
}

func TestRebuildIngressesPreListsWithoutPerItemGets(t *testing.T) {
	scheme, err := newScheme()
	if err != nil {
		t.Fatalf("newScheme: %v", err)
	}
	wsCreate := &aiv1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: "ws-create", Namespace: "bocomwork"},
		Spec:       aiv1alpha1.WorkspaceSpec{Owner: "u1"},
		Status:     aiv1alpha1.WorkspaceStatus{Phase: aiv1alpha1.WorkspaceRunning},
	}
	wsUpdate := &aiv1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: "ws-update", Namespace: "bocomwork"},
		Spec:       aiv1alpha1.WorkspaceSpec{Owner: "u2"},
		Status:     aiv1alpha1.WorkspaceStatus{Phase: aiv1alpha1.WorkspaceRunning},
	}
	wsNoSvc := &aiv1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: "ws-nosvc", Namespace: "bocomwork"},
		Spec:       aiv1alpha1.WorkspaceSpec{Owner: "u3"},
		Status:     aiv1alpha1.WorkspaceStatus{Phase: aiv1alpha1.WorkspaceSleeping},
	}
	svcCreate := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "ws-create-svc", Namespace: "bocomwork"}}
	svcUpdate := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "ws-update-svc", Namespace: "bocomwork"}}
	staleIng := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "ws-update-ingress",
			Namespace:   "bocomwork",
			Labels:      map[string]string{"app": "workspace"},
			Annotations: map[string]string{"custom": "keep"},
		},
	}

	var getCalls atomic.Int32
	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(wsCreate, wsUpdate, wsNoSvc, svcCreate, svcUpdate, staleIng).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				getCalls.Add(1)
				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	opts := &options{doRebuild: true, workspaceDomain: "bocomcode", qps: 100}
	summary, err := rebuildIngresses(
		context.Background(),
		cli,
		scheme,
		opts,
		map[string]struct{}{"bocomwork": {}},
		nil,
		rate.NewLimiter(rate.Inf, 1),
	)
	if err != nil {
		t.Fatalf("rebuildIngresses: %v", err)
	}
	if summary.changed != 2 || summary.skipped != 1 || summary.failed != 0 {
		t.Fatalf("summary = %+v, want changed=2 skipped=1 failed=0", summary)
	}
	if n := getCalls.Load(); n != 0 {
		t.Fatalf("rebuildIngresses issued %d per-item Get calls, want 0", n)
	}
}
