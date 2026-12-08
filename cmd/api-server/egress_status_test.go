package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ai "github.com/example/workspace-operator/api/v1alpha1"
	"github.com/example/workspace-operator/internal/egress"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func statusScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{ai.AddToScheme, apps.AddToScheme, core.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return scheme
}

func newFleetCache() *egressFleetCache { return &egressFleetCache{ttl: time.Second} }

func TestMigrationObservationIncludesTerminatingOldPods(t *testing.T) {
	now := meta.Now()
	pod := &core.Pod{ObjectMeta: meta.ObjectMeta{Name: "old", Namespace: "work", Labels: map[string]string{"app": "workspace", egress.MigrationLabel: "unrestricted-v1"}, DeletionTimestamp: &now, Finalizers: []string{"test/hold"}}}
	k := fake.NewClientBuilder().WithScheme(statusScheme(t)).WithObjects(pod).Build()
	state, pending, err := observeEgressMigration(context.Background(), k, newWorkspaceCache(), newFleetCache(), egress.ModeAllowlist)
	if err != nil || state != "pending" || pending.Count != 1 {
		t.Fatalf("%s %+v %v", state, pending, err)
	}
	// Even an old terminating Pod with the target mode is not complete.
	state, _, err = observeEgressMigration(context.Background(), k, newWorkspaceCache(), newFleetCache(), egress.ModeUnrestricted)
	if err != nil || state != "pending" {
		t.Fatalf("terminating Pod marked complete: %s %v", state, err)
	}
}

// The migration view must come from the informer cache and a map lookup: at
// fleet scale the old (Running x all Deployments) scan was the dominant cost.
func TestMigrationObservationUsesWorkspaceCacheAndMapLookup(t *testing.T) {
	one := int32(1)
	selector := &meta.LabelSelector{MatchLabels: map[string]string{"app": "workspace"}}
	converged := apps.DeploymentStatus{ObservedGeneration: 1, UpdatedReplicas: 1, ReadyReplicas: 1}
	running := &apps.Deployment{ObjectMeta: meta.ObjectMeta{Name: "running-deploy", Namespace: "work", Labels: map[string]string{"app": "workspace"}}, Spec: apps.DeploymentSpec{Replicas: &one, Selector: selector, Template: core.PodTemplateSpec{ObjectMeta: meta.ObjectMeta{Labels: map[string]string{"app": "workspace", egress.MigrationLabel: egress.MigrationVersion}}}}, Status: converged}
	// Converged but still on the legacy template: pending under allowlist.
	idle := &apps.Deployment{ObjectMeta: meta.ObjectMeta{Name: "idle-deploy", Namespace: "work", Labels: map[string]string{"app": "workspace"}}, Spec: apps.DeploymentSpec{Replicas: &one, Selector: selector}, Status: converged}
	k := fake.NewClientBuilder().WithScheme(statusScheme(t)).WithObjects(running, idle).WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, isWorkspace := list.(*ai.WorkspaceList); isWorkspace {
			t.Fatal("Workspace List issued against the API server instead of the informer cache")
		}
		return c.List(ctx, list, opts...)
	}}).Build()
	wc := newWorkspaceCache()
	wc.snap.Store(buildSnapshot([]workspaceItem{
		{Name: "running", Namespace: "work", Phase: string(ai.WorkspaceRunning)},
		{Name: "idle", Namespace: "work", Phase: string(ai.WorkspaceSleeping), Stopped: true},
		{Name: "stopping", Namespace: "work", Phase: string(ai.WorkspaceRunning), Stopped: true},
		{Name: "going", Namespace: "work", Phase: string(ai.WorkspaceRunning), Deleting: true},
		{Name: "missing", Namespace: "work", Phase: string(ai.WorkspaceRunning)},
	}))
	state, pending, err := observeEgressMigration(context.Background(), k, wc, newFleetCache(), egress.ModeAllowlist)
	if err != nil || state != "pending" || pending.Count != 2 {
		t.Fatalf("%s %+v %v", state, pending, err)
	}
	if pending.Sample[0] != "work/missing (Deployment missing)" || pending.Sample[1] != "work/idle-deploy" {
		t.Fatalf("unexpected pending entries: %v", pending.Sample)
	}
}

func TestMigrationObservationTruncatesPendingSample(t *testing.T) {
	one := int32(1)
	var objects []client.Object
	for i := 0; i < pendingSampleLimit+50; i++ {
		objects = append(objects, &apps.Deployment{ObjectMeta: meta.ObjectMeta{Name: "ws-" + strings.Repeat("x", i%7) + "-" + time.Duration(i).String() + "-deploy", Namespace: "work", Labels: map[string]string{"app": "workspace"}}, Spec: apps.DeploymentSpec{Replicas: &one, Selector: &meta.LabelSelector{MatchLabels: map[string]string{"app": "workspace"}}}})
	}
	k := fake.NewClientBuilder().WithScheme(statusScheme(t)).WithObjects(objects...).Build()
	_, pending, err := observeEgressMigration(context.Background(), k, newWorkspaceCache(), newFleetCache(), egress.ModeLegacy)
	if err != nil || pending.Count != pendingSampleLimit+50 || len(pending.Sample) != pendingSampleLimit || !pending.Truncated {
		t.Fatalf("count=%d sample=%d truncated=%v err=%v", pending.Count, len(pending.Sample), pending.Truncated, err)
	}
}

func TestFleetCacheCoalescesLists(t *testing.T) {
	lists := 0
	k := fake.NewClientBuilder().WithScheme(statusScheme(t)).WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		lists++
		return c.List(ctx, list, opts...)
	}}).Build()
	fleet := &egressFleetCache{ttl: time.Minute}
	for i := 0; i < 3; i++ {
		if _, _, _, err := fleet.load(context.Background(), k); err != nil {
			t.Fatal(err)
		}
	}
	if lists != 2 {
		t.Fatalf("expected one Deployment List and one Pod List, got %d", lists)
	}
	fleet.fetchedAt = time.Now().Add(-2 * time.Minute)
	if _, _, _, err := fleet.load(context.Background(), k); err != nil {
		t.Fatal(err)
	}
	if lists != 4 {
		t.Fatalf("expired cache was not refreshed: %d", lists)
	}
}

func TestEgressStatusReportsPendingCountAndSample(t *testing.T) {
	previous := authEnabled
	authEnabled = false
	t.Cleanup(func() { authEnabled = previous })
	t.Setenv("EGRESS_CONFIG_NAMESPACE", "system")
	one := int32(1)
	k := fake.NewClientBuilder().WithScheme(statusScheme(t)).WithObjects(
		&core.ConfigMap{ObjectMeta: meta.ObjectMeta{Name: egress.ConfigMapName, Namespace: "system"}, Data: map[string]string{egress.ConfigKey: `{"mode":"legacy","ips":[],"domains":[],"services":[]}`}},
		&apps.Deployment{ObjectMeta: meta.ObjectMeta{Name: "a-deploy", Namespace: "work", Labels: map[string]string{"app": "workspace"}}, Spec: apps.DeploymentSpec{Replicas: &one, Selector: &meta.LabelSelector{MatchLabels: map[string]string{"app": "workspace"}}}},
	).Build()
	rec := httptest.NewRecorder()
	egressStatusHandler(k, newWorkspaceCache(), newFleetCache())(rec, httptest.NewRequest(http.MethodGet, "/api/egress/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["migrationState"] != "pending" || body["pendingCount"] != float64(1) || body["pendingTruncated"] != false || body["proxyState"] != "not_required" {
		t.Fatalf("unexpected status payload: %s", rec.Body.String())
	}
	if sample, ok := body["pendingWorkspaces"].([]any); !ok || len(sample) != 1 || sample[0] != "work/a-deploy" {
		t.Fatalf("unexpected pending sample: %s", rec.Body.String())
	}
}
