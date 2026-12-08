package controller

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	ai "github.com/example/workspace-operator/api/v1alpha1"
	"github.com/example/workspace-operator/internal/egress"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	net "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestEgressProxyEnvStableAndNoUserOverride(t *testing.T) {
	env := proxyEnvironment([]core.EnvVar{{Name: "HTTPS_PROXY", Value: "http://bypass"}, {Name: "ALL_PROXY", Value: "socks://bypass"}, {Name: "TOKEN", Value: "preserved"}})
	count := 0
	for _, v := range env {
		if v.Name == "ALL_PROXY" {
			t.Fatal("ALL_PROXY survived")
		}
		if v.Name == "HTTPS_PROXY" {
			count++
			if v.Value == "http://bypass" {
				t.Fatal("proxy override survived")
			}
		}
	}
	if count != 1 || env[0].Name != "TOKEN" {
		t.Fatal("unexpected env", env)
	}
}
func TestEgressMigrationBlocksAdditivePolicyWithoutDeletingIt(t *testing.T) {
	t.Setenv("EGRESS_ENABLED", "true")
	t.Setenv("EGRESS_CONFIG_NAMESPACE", "system")
	t.Setenv("EGRESS_PROTECTED_CIDRS", "10.0.0.0/8")
	scheme := runtime.NewScheme()
	_ = apps.AddToScheme(scheme)
	_ = core.AddToScheme(scheme)
	_ = net.AddToScheme(scheme)
	_ = ai.AddToScheme(scheme)
	cm := &core.ConfigMap{ObjectMeta: meta.ObjectMeta{Name: egress.ConfigMapName, Namespace: "system"}, Data: map[string]string{egress.ConfigKey: `{"ips":[],"domains":[],"services":[{"name":"dns","namespace":"kube-system","podSelector":{"k8s-app":"kube-dns"},"protocol":"TCP","port":53},{"name":"dns","namespace":"kube-system","podSelector":{"k8s-app":"kube-dns"},"protocol":"UDP","port":53}]}`}}
	legacy := &net.NetworkPolicy{ObjectMeta: meta.ObjectMeta{Name: "workspace-test-whitelist", Namespace: "work"}, Spec: net.NetworkPolicySpec{PodSelector: meta.LabelSelector{MatchLabels: map[string]string{"app": "workspace"}}, Egress: []net.NetworkPolicyEgressRule{{}}}}
	k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm, legacy).Build()
	r := &WorkspaceReconciler{Client: k}
	ws := &ai.Workspace{ObjectMeta: meta.ObjectMeta{Name: "example", Namespace: "work"}}
	if _, err := r.prepareUnifiedEgress(context.Background(), ws, &apps.Deployment{}); err == nil {
		t.Fatal("additive policy accepted")
	}
	found := &net.NetworkPolicyList{}
	if err := k.List(context.Background(), found); err != nil {
		t.Fatal(err)
	}
	if len(found.Items) != 1 || found.Items[0].Name != legacy.Name {
		t.Fatal("test policy modified")
	}
}

func TestEgressConfigFailureDoesNotBlockStop(t *testing.T) {
	t.Setenv("EGRESS_ENABLED", "true")
	t.Setenv("EGRESS_CONFIG_NAMESPACE", "missing")
	t.Setenv("EGRESS_PROTECTED_CIDRS", "")
	scheme := runtime.NewScheme()
	_ = apps.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = core.AddToScheme(scheme)
	one := int32(1)
	d := &apps.Deployment{ObjectMeta: meta.ObjectMeta{Name: "example-deploy", Namespace: "work"}, Spec: apps.DeploymentSpec{Replicas: &one, Template: core.PodTemplateSpec{ObjectMeta: meta.ObjectMeta{Labels: map[string]string{egress.MigrationLabel: egress.MigrationVersion}}}}}
	k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(d).Build()
	r := &WorkspaceReconciler{Client: k}
	ws := &ai.Workspace{ObjectMeta: meta.ObjectMeta{Name: "example", Namespace: "work"}, Spec: ai.WorkspaceSpec{Stopped: true}}
	_, replicas, err := r.reconcileDeployment(context.Background(), ws, "", nil)
	if err != nil || replicas != 0 {
		t.Fatalf("stop failed: %d %v", replicas, err)
	}
	got := &apps.Deployment{}
	if err = k.Get(context.Background(), client.ObjectKeyFromObject(d), got); err != nil {
		t.Fatal(err)
	}
	if *got.Spec.Replicas != 0 || got.Spec.Template.Labels[egress.MigrationLabel] != egress.MigrationVersion {
		t.Fatal("scale down changed migration template")
	}
}

func TestEgressPreflightReportsMissingDNS(t *testing.T) {
	if err := (egress.Config{}).MigrationCheck(); err == nil || !strings.Contains(err.Error(), "DNS") {
		t.Fatal("missing explicit DNS diagnostic", err)
	}
}

func TestEgressMigrationRequiresProxyDeployment(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = apps.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = core.AddToScheme(scheme)
	k := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &WorkspaceReconciler{Client: k}
	if err := r.requireLoadedProxy(context.Background(), "revision"); err == nil {
		t.Fatal("missing proxy accepted")
	}
	zero := int32(0)
	d := &apps.Deployment{ObjectMeta: meta.ObjectMeta{Name: "workspace-egress", Namespace: egress.Namespace()}, Spec: apps.DeploymentSpec{Replicas: &zero}}
	if err := k.Create(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if err := r.requireLoadedProxy(context.Background(), "revision"); err == nil {
		t.Fatal("zero proxy replicas accepted")
	}
}

func TestNonProxyModesDoNotRequireProxyAndScopeAllowAll(t *testing.T) {
	for _, mode := range []egress.Mode{egress.ModeLegacy, egress.ModeUnrestricted} {
		t.Run(string(mode), func(t *testing.T) {
			t.Setenv("EGRESS_ENABLED", "true")
			t.Setenv("EGRESS_CONFIG_NAMESPACE", "system")
			scheme := runtime.NewScheme()
			_ = apps.AddToScheme(scheme)
			_ = core.AddToScheme(scheme)
			_ = net.AddToScheme(scheme)
			_ = ai.AddToScheme(scheme)
			k := fake.NewClientBuilder().WithScheme(scheme).Build()
			if err := egress.Save(context.Background(), k, "system", "", egress.Config{Mode: mode}); err != nil {
				t.Fatal(err)
			}
			r := &WorkspaceReconciler{Client: k}
			ws := &ai.Workspace{ObjectMeta: meta.ObjectMeta{Name: "example", Namespace: "work"}}
			proxy, err := r.prepareUnifiedEgress(context.Background(), ws, &apps.Deployment{})
			if err != nil || proxy {
				t.Fatalf("non-proxy mode requires proxy: %v %v", proxy, err)
			}
			policies := &net.NetworkPolicyList{}
			if err := k.List(context.Background(), policies, client.InNamespace("work")); err != nil {
				t.Fatal(err)
			}
			foundOpen := false
			for _, p := range policies.Items {
				if p.Name != "workspace-egress-unrestricted" {
					continue
				}
				foundOpen = true
				if p.Spec.PodSelector.MatchLabels[egress.MigrationLabel] != "unrestricted-v1" || p.Spec.PodSelector.MatchLabels["app"] != "workspace" {
					t.Fatal("allow-all can select old strict Pods")
				}
				if len(p.Spec.PolicyTypes) != 1 || p.Spec.PolicyTypes[0] != net.PolicyTypeEgress || len(p.Spec.Egress) != 1 {
					t.Fatal("unexpected allow-all or ingress mutation")
				}
			}
			if foundOpen != (mode == egress.ModeUnrestricted) {
				t.Fatal("wrong mode received allow-all")
			}
		})
	}
}

func TestModePolicyCleanupWaitsForTerminatingPods(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = core.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = net.AddToScheme(scheme)
	policy := &net.NetworkPolicy{ObjectMeta: meta.ObjectMeta{Name: "workspace-egress-unrestricted", Namespace: "work"}, Spec: net.NetworkPolicySpec{PodSelector: meta.LabelSelector{MatchLabels: map[string]string{egress.MigrationLabel: "unrestricted-v1"}}}}
	now := meta.Now()
	pod := &core.Pod{ObjectMeta: meta.ObjectMeta{Name: "old", Namespace: "work", Labels: map[string]string{egress.MigrationLabel: "unrestricted-v1"}, DeletionTimestamp: &now, Finalizers: []string{"test/hold"}}}
	k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy, pod).Build()
	r := &WorkspaceReconciler{Client: k}
	if err := r.cleanupUnusedEgressPolicies(context.Background(), "work", egress.ModeAllowlist); err != nil {
		t.Fatal(err)
	}
	if err := k.Get(context.Background(), client.ObjectKeyFromObject(policy), &net.NetworkPolicy{}); err != nil {
		t.Fatal("removed policy before terminating Pod disappeared", err)
	}
	pod.Finalizers = nil
	if err := k.Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	if err := r.cleanupUnusedEgressPolicies(context.Background(), "work", egress.ModeAllowlist); err != nil {
		t.Fatal(err)
	}
	list := &net.NetworkPolicyList{}
	if err := k.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 0 {
		t.Fatal("unused allow-all policy remained")
	}
}

func TestMigrationCleanupConvergedNamespaceSkipsRescan(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = core.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = net.AddToScheme(scheme)
	policy := &net.NetworkPolicy{ObjectMeta: meta.ObjectMeta{Name: "workspace-egress-unrestricted", Namespace: "work"}, Spec: net.NetworkPolicySpec{PodSelector: meta.LabelSelector{MatchLabels: map[string]string{egress.MigrationLabel: "unrestricted-v1"}}}}
	pod := &core.Pod{ObjectMeta: meta.ObjectMeta{Name: "old", Namespace: "work", Labels: map[string]string{egress.MigrationLabel: "unrestricted-v1"}}}
	k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy, pod).Build()
	r := &WorkspaceReconciler{Client: k}
	if err := r.cleanupUnusedEgressPolicies(context.Background(), "work", egress.ModeAllowlist); err != nil {
		t.Fatal(err)
	}
	if err := k.Get(context.Background(), client.ObjectKeyFromObject(policy), &net.NetworkPolicy{}); err != nil {
		t.Fatal("removed policy while a legacy Pod still used it", err)
	}
	if converged, ok := r.migrationCleanupDone.Load("work"); ok && converged != egress.ModeAllowlist {
		t.Fatal("namespace marked done while a legacy Pod still exists")
	}
	if err := k.Delete(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	if err := r.cleanupUnusedEgressPolicies(context.Background(), "work", egress.ModeAllowlist); err != nil {
		t.Fatal(err)
	}
	if err := k.Get(context.Background(), client.ObjectKeyFromObject(policy), &net.NetworkPolicy{}); !apierrors.IsNotFound(err) {
		t.Fatal("converged namespace did not drop its legacy policy", err)
	}
	// Reintroduced legacy objects must be ignored after convergence: the marker
	// exists precisely so the hot path never rescans the namespace.
	recreated := policy.DeepCopy()
	recreated.ResourceVersion = ""
	if err := k.Create(context.Background(), recreated); err != nil {
		t.Fatal(err)
	}
	if err := r.cleanupUnusedEgressPolicies(context.Background(), "work", egress.ModeAllowlist); err != nil {
		t.Fatal(err)
	}
	if err := k.Get(context.Background(), client.ObjectKeyFromObject(policy), &net.NetworkPolicy{}); err != nil {
		t.Fatal("converged namespace was rescanned", err)
	}
}

func TestMigrationCleanupIgnoresPodsOfOtherLabels(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = core.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = net.AddToScheme(scheme)
	policy := &net.NetworkPolicy{ObjectMeta: meta.ObjectMeta{Name: "workspace-egress-unrestricted", Namespace: "work"}, Spec: net.NetworkPolicySpec{PodSelector: meta.LabelSelector{MatchLabels: map[string]string{egress.MigrationLabel: "unrestricted-v1"}}}}
	pod := &core.Pod{ObjectMeta: meta.ObjectMeta{Name: "current", Namespace: "work", Labels: map[string]string{egress.MigrationLabel: egress.MigrationVersion, "app": "workspace"}}}
	k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy, pod).Build()
	r := &WorkspaceReconciler{Client: k}
	if err := r.cleanupUnusedEgressPolicies(context.Background(), "work", egress.ModeAllowlist); err != nil {
		t.Fatal(err)
	}
	if err := k.Get(context.Background(), client.ObjectKeyFromObject(policy), &net.NetworkPolicy{}); !apierrors.IsNotFound(err) {
		t.Fatal("Pod carrying the current migration label blocked legacy policy cleanup", err)
	}
	if converged, ok := r.migrationCleanupDone.Load("work"); !ok || converged != egress.ModeAllowlist {
		t.Fatal("namespace without any legacy Pod was not marked done")
	}
}

func TestMigrationCleanupRescansAfterModeSwitch(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = core.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = net.AddToScheme(scheme)
	// The strict allowlist policy is active for target=allowlist...
	strict := &net.NetworkPolicy{ObjectMeta: meta.ObjectMeta{Name: "workspace-egress-v1", Namespace: "work"}, Spec: net.NetworkPolicySpec{PodSelector: meta.LabelSelector{MatchLabels: map[string]string{egress.MigrationLabel: egress.MigrationVersion}}}}
	k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(strict).Build()
	r := &WorkspaceReconciler{Client: k}
	if err := r.cleanupUnusedEgressPolicies(context.Background(), "work", egress.ModeAllowlist); err != nil {
		t.Fatal(err)
	}
	if err := k.Get(context.Background(), client.ObjectKeyFromObject(strict), &net.NetworkPolicy{}); err != nil {
		t.Fatal("active policy for the current mode was disturbed", err)
	}
	// ...but once the mode switches to unrestricted it is retired cleanup
	// target: the per-mode marker must not keep skipping the rescan.
	if err := r.cleanupUnusedEgressPolicies(context.Background(), "work", egress.ModeUnrestricted); err != nil {
		t.Fatal(err)
	}
	if err := k.Get(context.Background(), client.ObjectKeyFromObject(strict), &net.NetworkPolicy{}); !apierrors.IsNotFound(err) {
		t.Fatal("retired policy of the previous mode survived the mode switch", err)
	}
	if converged, ok := r.migrationCleanupDone.Load("work"); !ok || converged != egress.ModeUnrestricted {
		t.Fatal("namespace was not marked done for the new mode")
	}
}

// Revisiting a mode must rescan: production ran legacy from day one, so the
// legacy marker exists before the first allowlist switch. A marker that is never
// invalidated would then skip the cleanup of the strict policy on rollback.
func TestMigrationCleanupRescansWhenRevisitingAMode(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = core.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = net.AddToScheme(scheme)
	k := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &WorkspaceReconciler{Client: k}
	ctx := context.Background()
	// Day one: legacy converged and was marked.
	if err := r.cleanupUnusedEgressPolicies(ctx, "work", egress.ModeLegacy); err != nil {
		t.Fatal(err)
	}
	if err := r.cleanupUnusedEgressPolicies(ctx, "work", egress.ModeAllowlist); err != nil {
		t.Fatal(err)
	}
	// allowlist created its strict policy and the ingress-only companion.
	for _, p := range []*net.NetworkPolicy{
		{ObjectMeta: meta.ObjectMeta{Name: "workspace-egress-v1", Namespace: "work"}, Spec: net.NetworkPolicySpec{PodSelector: meta.LabelSelector{MatchLabels: map[string]string{egress.MigrationLabel: egress.MigrationVersion}}}},
		{ObjectMeta: meta.ObjectMeta{Name: sharedIngressPolicyName, Namespace: "work"}, Spec: net.NetworkPolicySpec{PodSelector: meta.LabelSelector{MatchLabels: map[string]string{managedByLabelKey: managedByLabelValue}}}},
	} {
		if err := k.Create(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	// Emergency rollback to legacy, which was already marked done earlier.
	if err := r.cleanupUnusedEgressPolicies(ctx, "work", egress.ModeLegacy); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"workspace-egress-v1", sharedIngressPolicyName} {
		if err := k.Get(ctx, client.ObjectKey{Namespace: "work", Name: name}, &net.NetworkPolicy{}); !apierrors.IsNotFound(err) {
			t.Fatalf("retired policy %s survived a revisit of legacy", name)
		}
	}
	if converged, ok := r.migrationCleanupDone.Load("work"); !ok || converged != egress.ModeLegacy {
		t.Fatal("marker not updated to the revisited mode")
	}
	// While still on the strict policy the companion must be left alone.
	if err := k.Create(ctx, &net.NetworkPolicy{ObjectMeta: meta.ObjectMeta{Name: sharedIngressPolicyName, Namespace: "work"}, Spec: net.NetworkPolicySpec{PodSelector: meta.LabelSelector{MatchLabels: map[string]string{managedByLabelKey: managedByLabelValue}}}}); err != nil {
		t.Fatal(err)
	}
	if err := k.Create(ctx, &core.Pod{ObjectMeta: meta.ObjectMeta{Name: "strict", Namespace: "work", Labels: map[string]string{egress.MigrationLabel: egress.MigrationVersion}}}); err != nil {
		t.Fatal(err)
	}
	if err := r.cleanupUnusedEgressPolicies(ctx, "work", egress.ModeLegacy); err != nil {
		t.Fatal(err)
	}
	if err := k.Get(ctx, client.ObjectKey{Namespace: "work", Name: sharedIngressPolicyName}, &net.NetworkPolicy{}); err != nil {
		t.Fatal("companion removed while strict Pods still exist", err)
	}
}

func TestMigrationCleanupDropsStaleMarkerAfterIncompleteScan(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = core.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = net.AddToScheme(scheme)
	k := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &WorkspaceReconciler{Client: k}
	ctx := context.Background()
	if err := r.cleanupUnusedEgressPolicies(ctx, "work", egress.ModeLegacy); err != nil {
		t.Fatal(err)
	}
	unrestricted := &net.NetworkPolicy{ObjectMeta: meta.ObjectMeta{Name: "workspace-egress-unrestricted", Namespace: "work"}, Spec: net.NetworkPolicySpec{PodSelector: meta.LabelSelector{MatchLabels: map[string]string{egress.MigrationLabel: "unrestricted-v1"}}}}
	strictPod := &core.Pod{ObjectMeta: meta.ObjectMeta{Name: "strict", Namespace: "work", Labels: map[string]string{egress.MigrationLabel: egress.MigrationVersion}}}
	for _, o := range []client.Object{unrestricted, strictPod} {
		if err := k.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.cleanupUnusedEgressPolicies(ctx, "work", egress.ModeUnrestricted); err != nil {
		t.Fatal(err)
	}
	if err := k.Delete(ctx, strictPod); err != nil {
		t.Fatal(err)
	}
	if err := r.cleanupUnusedEgressPolicies(ctx, "work", egress.ModeLegacy); err != nil {
		t.Fatal(err)
	}
	if err := k.Get(ctx, client.ObjectKeyFromObject(unrestricted), &net.NetworkPolicy{}); !apierrors.IsNotFound(err) {
		t.Fatal("policy created during the unconverged visit survived the rollback", err)
	}
	if converged, ok := r.migrationCleanupDone.Load("work"); !ok || converged != egress.ModeLegacy {
		t.Fatal("marker not restored to the revisited mode")
	}
}

func TestMigrationCleanupRefusesRepurposedCompanion(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = core.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = net.AddToScheme(scheme)
	foreign := &net.NetworkPolicy{ObjectMeta: meta.ObjectMeta{Name: sharedIngressPolicyName, Namespace: "work"}, Spec: net.NetworkPolicySpec{PodSelector: meta.LabelSelector{MatchLabels: map[string]string{"someone": "else"}}}}
	k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(foreign).Build()
	r := &WorkspaceReconciler{Client: k}
	if err := r.cleanupUnusedEgressPolicies(context.Background(), "work", egress.ModeLegacy); err == nil {
		t.Fatal("repurposed policy deleted")
	}
	if err := k.Get(context.Background(), client.ObjectKeyFromObject(foreign), &net.NetworkPolicy{}); err != nil {
		t.Fatal(err)
	}
}

func TestInheritedEgressServicesMirrorGlobalExceptions(t *testing.T) {
	r := &WorkspaceReconciler{GlobalAllowedNamespaces: []ai.WorkspaceNetworkPolicyNamespaceRule{
		{Namespace: "monitoring", PodSelector: map[string]string{"app.kubernetes.io/name": "otel-collector"}, Ports: []int32{4318, 0, 70000}},
		{Namespace: " ", PodSelector: map[string]string{"a": "b"}, Ports: []int32{80}},
		{Namespace: "wide", Ports: []int32{80}},
	}}
	got := r.inheritedEgressServices()
	if len(got) != 1 || got[0].Namespace != "monitoring" || got[0].Protocol != "TCP" || got[0].Port != 4318 || got[0].PodSelector["app.kubernetes.io/name"] != "otel-collector" {
		t.Fatalf("unexpected inherited services: %+v", got)
	}
}

func TestInitContainersReceiveProxyEnvironmentOnlyWhenMigrated(t *testing.T) {
	ics := []core.Container{{Name: "fetch", Env: []core.EnvVar{{Name: "HTTPS_PROXY", Value: "http://user-set"}, {Name: "TOKEN", Value: "kept"}}}}
	if got := initContainerProxyEnvironment(ics, false); got[0].Env[0].Name != "HTTPS_PROXY" || got[0].Env[0].Value != "http://user-set" || len(got[0].Env) != 2 {
		t.Fatalf("legacy init container mutated: %+v", got[0].Env)
	}
	got := initContainerProxyEnvironment(ics, true)
	if len(got[0].Env) == 0 || got[0].Env[0].Name != "TOKEN" || got[0].Env[0].Value != "kept" {
		t.Fatalf("init container lost its own variables: %+v", got[0].Env)
	}
	rest := got[0].Env[1:]
	expected := proxyEnvironment(nil)
	if len(rest) != len(expected) {
		t.Fatalf("init container and main container disagree on proxy variables: %+v", rest)
	}
	for i := range expected {
		if rest[i].Name != expected[i].Name || rest[i].Value != expected[i].Value || (rest[i].ValueFrom == nil) != (expected[i].ValueFrom == nil) {
			t.Fatalf("proxy variable %d differs from the main container: %+v vs %+v", i, rest[i], expected[i])
		}
	}
}

func TestRequireLoadedProxyReusesSuccessPerRevision(t *testing.T) {
	t.Setenv("EGRESS_CONFIG_NAMESPACE", "system")
	scheme := runtime.NewScheme()
	_ = core.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	one := int32(1)
	now := time.Now().UTC().Format(time.RFC3339)
	status, _ := json.Marshal(map[string]any{"podUID": "pod-uid", "desiredRevision": "rev", "loadedRevision": "rev", "state": "loaded", "observedAt": now})
	d := &apps.Deployment{ObjectMeta: meta.ObjectMeta{Name: "workspace-egress", Namespace: "system", Generation: 1}, Spec: apps.DeploymentSpec{Replicas: &one}, Status: apps.DeploymentStatus{ObservedGeneration: 1}}
	pod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{Name: "workspace-egress-1", Namespace: "system", UID: "pod-uid", Labels: map[string]string{"app.kubernetes.io/name": "workspace-egress"}, Annotations: map[string]string{egress.StatusAnnotation: string(status)}},
		Status:     core.PodStatus{Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}},
	}
	lists := 0
	k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(d, pod).WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		lists++
		return c.List(ctx, list, opts...)
	}}).Build()
	r := &WorkspaceReconciler{Client: k}
	// A different revision is never masked by the cache.
	if err := r.requireLoadedProxy(context.Background(), "other"); err == nil {
		t.Fatal("other revision accepted")
	}
	if lists != 1 {
		t.Fatalf("expected one uncached list per failed check, got %d", lists)
	}
	for i := 0; i < 5; i++ {
		if err := r.requireLoadedProxy(context.Background(), "rev"); err != nil {
			t.Fatal(err)
		}
	}
	if lists != 2 {
		t.Fatalf("successful check not reused within TTL: %d lists", lists)
	}
	r.proxyCheck.checkedAt = time.Now().Add(-proxyCheckTTL - time.Second)
	if err := r.requireLoadedProxy(context.Background(), "rev"); err != nil {
		t.Fatal(err)
	}
	if lists != 3 {
		t.Fatalf("expired observation was not refreshed: %d lists", lists)
	}
}

func TestFirstInstallationDefaultsToLegacy(t *testing.T) {
	t.Setenv("EGRESS_CONFIG_NAMESPACE", "system")
	scheme := runtime.NewScheme()
	_ = core.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = net.AddToScheme(scheme)
	k := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &WorkspaceReconciler{Client: k}
	c, err := r.readOrInitializeEgress(context.Background())
	if err != nil || c.EffectiveMode() != egress.ModeLegacy {
		t.Fatalf("%v %v", c, err)
	}
	saved, version, err := egress.Read(context.Background(), k, "system")
	if err != nil || version == "" || saved.Mode != egress.ModeLegacy {
		t.Fatal("default not persisted", err)
	}
	if err := k.Delete(context.Background(), &core.ConfigMap{ObjectMeta: meta.ObjectMeta{Name: egress.ConfigMapName, Namespace: "system"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.readOrInitializeEgress(context.Background()); err == nil {
		t.Fatal("deleted policy initialized again")
	}
}

func TestInitializationPreservesExistingAllowlistAndRejectsMigrationEvidence(t *testing.T) {
	t.Setenv("EGRESS_CONFIG_NAMESPACE", "system")
	for _, evidence := range []string{"existing", "pod", "deployment", "policy"} {
		t.Run(evidence, func(t *testing.T) {
			scheme := runtime.NewScheme()
			_ = core.AddToScheme(scheme)
			_ = apps.AddToScheme(scheme)
			_ = net.AddToScheme(scheme)
			k := fake.NewClientBuilder().WithScheme(scheme).Build()
			var obj client.Object
			switch evidence {
			case "existing":
				obj = &core.ConfigMap{ObjectMeta: meta.ObjectMeta{Name: egress.ConfigMapName, Namespace: "system"}, Data: map[string]string{egress.ConfigKey: `{"domains":[{"host":"model.example.com","port":443}]}`}}
			case "pod":
				obj = &core.Pod{ObjectMeta: meta.ObjectMeta{Name: "old", Namespace: "work", Labels: map[string]string{egress.MigrationLabel: egress.MigrationVersion}}}
			case "deployment":
				obj = &apps.Deployment{ObjectMeta: meta.ObjectMeta{Name: "old", Namespace: "work"}, Spec: apps.DeploymentSpec{Template: core.PodTemplateSpec{ObjectMeta: meta.ObjectMeta{Labels: map[string]string{egress.MigrationLabel: egress.MigrationVersion}}}}}
			case "policy":
				obj = &net.NetworkPolicy{ObjectMeta: meta.ObjectMeta{Name: "workspace-egress-v1", Namespace: "work"}}
			}
			if err := k.Create(context.Background(), obj); err != nil {
				t.Fatal(err)
			}
			r := &WorkspaceReconciler{Client: k}
			c, err := r.readOrInitializeEgress(context.Background())
			if evidence == "existing" {
				if err != nil || c.EffectiveMode() != egress.ModeAllowlist || len(c.Domains) != 1 {
					t.Fatal("existing allowlist changed", err)
				}
			} else if err == nil {
				t.Fatal("migration evidence ignored")
			}
		})
	}
}
