package controller

import (
	"context"
	"fmt"
	"maps"
	"os"
	"strings"
	"sync"
	"time"

	ai "github.com/example/workspace-operator/api/v1alpha1"
	"github.com/example/workspace-operator/internal/egress"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	net "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func unifiedEgressEnabled() bool { return os.Getenv("EGRESS_ENABLED") == "true" }

func (r *WorkspaceReconciler) prepareUnifiedEgress(ctx context.Context, ws *ai.Workspace, d *apps.Deployment) (bool, error) {
	if !unifiedEgressEnabled() {
		return false, nil
	}
	c, err := r.readOrInitializeEgress(ctx)
	if err != nil {
		return false, err
	}
	return r.prepareEgressConfig(ctx, ws, c)
}

// Use one configuration snapshot for both policies and the Pod template.
func (r *WorkspaceReconciler) prepareEgressConfig(ctx context.Context, ws *ai.Workspace, c egress.Config) (bool, error) {
	return r.ensureEgressPolicies(ctx, ws, c, true)
}

func (r *WorkspaceReconciler) ensureEgressPolicies(ctx context.Context, ws *ai.Workspace, c egress.Config, verifyProxyForMigration bool) (bool, error) {
	if err := egress.RememberConfiguration(ctx, r.Client, egress.Namespace()); err != nil {
		return false, err
	}
	if err := r.cleanupUnusedEgressPolicies(ctx, ws.Namespace, c.EffectiveMode()); err != nil {
		return false, err
	}
	if c.EffectiveMode() != egress.ModeAllowlist {
		// Policies select immutable per-Pod mode labels. Old proxy Pods retain
		// their strict policy until rollout removes them; no union opens them.
		if c.EffectiveMode() == egress.ModeUnrestricted {
			policy := &net.NetworkPolicy{ObjectMeta: meta.ObjectMeta{Name: "workspace-egress-unrestricted", Namespace: ws.Namespace}, Spec: net.NetworkPolicySpec{PodSelector: meta.LabelSelector{MatchLabels: map[string]string{"app": "workspace", egress.MigrationLabel: "unrestricted-v1"}}, PolicyTypes: []net.PolicyType{net.PolicyTypeEgress}, Egress: []net.NetworkPolicyEgressRule{{}}}}
			if err := r.upsertEgressPolicy(ctx, policy); err != nil {
				return false, err
			}
		}
		return false, r.ensureSharedNetworkPolicy(ctx, ws.Namespace)
	}
	if err := c.MigrationCheck(); err != nil {
		return false, err
	}
	protected := []string{}
	for _, s := range strings.Split(os.Getenv("EGRESS_PROTECTED_CIDRS"), ",") {
		if s = strings.TrimSpace(s); s != "" {
			protected = append(protected, s)
		}
	}
	desired, err := c.WorkspacePolicy(ws.Namespace, egress.Namespace(), protected, r.inheritedEgressServices())
	if err != nil {
		return false, err
	}
	if verifyProxyForMigration {
		// Refuse migration if another policy would add egress allowances. Do not
		// silently delete or rewrite administrator-owned/test policies.
		candidate := buildPodLabels(ws)
		candidate[egress.MigrationLabel] = egress.MigrationVersion
		policies := &net.NetworkPolicyList{}
		if err = r.List(ctx, policies, client.InNamespace(ws.Namespace)); err != nil {
			return false, err
		}
		for _, p := range policies.Items {
			if p.Name == sharedNetpolName || p.Name == desired.Name {
				continue
			}
			sel, e := meta.LabelSelectorAsSelector(&p.Spec.PodSelector)
			if e != nil {
				return false, e
			}
			if sel.Matches(labels.Set(candidate)) && len(p.Spec.Egress) > 0 {
				return false, fmt.Errorf("migration blocked by additive egress policy %s/%s", p.Namespace, p.Name)
			}
		}
		if err := r.requireLoadedProxy(ctx, c.Revision()); err != nil {
			return false, err
		}
	}
	// Preserve legacy ingress separately before excluding migrated Pods from
	// the old combined ingress/egress policy. Disabled legacy Pods retain their
	// absent managed-by label; migration does not force an ingress change.
	ingress := &net.NetworkPolicy{ObjectMeta: meta.ObjectMeta{Name: sharedIngressPolicyName, Namespace: ws.Namespace}, Spec: net.NetworkPolicySpec{PodSelector: meta.LabelSelector{MatchLabels: map[string]string{managedByLabelKey: managedByLabelValue}}, PolicyTypes: []net.PolicyType{net.PolicyTypeIngress}, Ingress: []net.NetworkPolicyIngressRule{{}}}}
	if err = r.upsertEgressPolicy(ctx, ingress); err != nil {
		return false, err
	}
	if err = r.upsertEgressPolicy(ctx, desired); err != nil {
		return false, err
	}
	if err = r.ensureSharedNetworkPolicy(ctx, ws.Namespace); err != nil {
		return false, err
	}
	return true, nil
}

func (r *WorkspaceReconciler) upsertEgressPolicy(ctx context.Context, desired *net.NetworkPolicy) error {
	existing := &net.NetworkPolicy{}
	err := r.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	if apierrors.IsNotFound(err) {
		return r.Create(ctx, desired)
	}
	if err != nil {
		return err
	}
	// Merge patch preserves metadata belonging to other actors.
	before := existing.DeepCopy()
	existing.Spec = desired.Spec
	if len(desired.Annotations) > 0 {
		if existing.Annotations == nil {
			existing.Annotations = map[string]string{}
		}
		for k, v := range desired.Annotations {
			existing.Annotations[k] = v
		}
	}
	if equality.Semantic.DeepEqual(before.Spec, existing.Spec) && maps.Equal(before.Annotations, existing.Annotations) {
		return nil
	}
	return r.Patch(ctx, existing, client.MergeFrom(before))
}

// deleteEgressPolicy removes a managed policy. A same-name resource whose
// selector no longer carries the marker it was created with belongs to another
// actor and is left alone.
func (r *WorkspaceReconciler) deleteEgressPolicy(ctx context.Context, namespace, name, markerKey, markerValue string) error {
	policy := &net.NetworkPolicy{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, policy); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if policy.Spec.PodSelector.MatchLabels[markerKey] != markerValue {
		return fmt.Errorf("refusing cleanup of modified policy %s/%s", namespace, name)
	}
	if err := r.Delete(ctx, policy); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// inheritedEgressServices mirrors the controller-wide exceptions granted by
// the legacy shared policy (--netpol-allowed-namespaces, e.g. the shared OTel
// collector) into the strict allowlist policy. Migrated Pods are excluded from
// the shared template, so without this a mode switch would silently cut every
// such exception. Rules without a pod selector cannot be expressed safely and
// must be configured explicitly in the allowlist.
func (r *WorkspaceReconciler) inheritedEgressServices() []egress.Service {
	out := make([]egress.Service, 0, len(r.GlobalAllowedNamespaces))
	for _, rule := range r.GlobalAllowedNamespaces {
		ns := strings.TrimSpace(rule.Namespace)
		if ns == "" || len(rule.PodSelector) == 0 {
			continue
		}
		for _, p := range rule.Ports {
			if p < 1 || p > 65535 {
				continue
			}
			out = append(out, egress.Service{Name: "inherited-" + ns, Namespace: ns, PodSelector: rule.PodSelector, Protocol: "TCP", Port: p})
		}
	}
	return out
}

func proxyEnvironment(env []core.EnvVar) []core.EnvVar {
	out := make([]core.EnvVar, 0, len(env)+6)
	for _, v := range env {
		switch strings.ToUpper(v.Name) {
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "WORKSPACE_POD_IP":
			continue
		}
		out = append(out, v)
	}
	out = append(out, core.EnvVar{Name: "WORKSPACE_POD_IP", ValueFrom: &core.EnvVarSource{FieldRef: &core.ObjectFieldSelector{APIVersion: "v1", FieldPath: "status.podIP"}}})
	proxy := "http://workspace-egress." + egress.Namespace() + ".svc:3128"
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		out = append(out, core.EnvVar{Name: name, Value: proxy})
	}
	// Stable local/cluster service routing bypass does not authorize network access.
	// NetworkPolicy still enforces every direct destination. IP direct callers select direct mode;
	// changing allowlists never changes these env vars or rolls Workspace Pods.
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		out = append(out, core.EnvVar{Name: name, Value: "localhost,127.0.0.1,::1,$(WORKSPACE_POD_IP),.svc,.svc.cluster.local"})
	}
	return out
}

// New/waking Pods cannot switch to proxy-only egress until all desired proxy
// replicas have acknowledged the exact revision. A missing deployment is not
// equivalent to an empty successfully-loaded replica set.
//
// A positive observation is reused for proxyCheckTTL: a mode switch pushes every
// Running Workspace through the slow path at once, and each of them would
// otherwise issue the same two uncached API reads for the same revision. The
// cache is keyed by revision so a configuration change is never masked, and
// failures are never cached so recovery is seen on the next reconcile.
func (r *WorkspaceReconciler) requireLoadedProxy(ctx context.Context, revision string) (err error) {
	defer func() {
		if err != nil {
			workspaceEgressProxyCheckErrorsTotal.Inc()
		}
	}()
	r.proxyCheck.mu.Lock()
	cachedRevision, cachedAt := r.proxyCheck.revision, r.proxyCheck.checkedAt
	r.proxyCheck.mu.Unlock()
	if cachedRevision == revision && time.Since(cachedAt) < proxyCheckTTL {
		return nil
	}
	if err = r.observeLoadedProxy(ctx, revision); err != nil {
		return err
	}
	r.proxyCheck.mu.Lock()
	r.proxyCheck.revision, r.proxyCheck.checkedAt = revision, time.Now()
	r.proxyCheck.mu.Unlock()
	return nil
}

const proxyCheckTTL = 2 * time.Second

// proxyCheckCache records the last successful proxy observation.
type proxyCheckCache struct {
	mu        sync.Mutex
	revision  string
	checkedAt time.Time
}

func (r *WorkspaceReconciler) observeLoadedProxy(ctx context.Context, revision string) error {
	d := &apps.Deployment{}
	if err := r.uncachedReader().Get(ctx, client.ObjectKey{Namespace: egress.Namespace(), Name: "workspace-egress"}, d); err != nil {
		return fmt.Errorf("proxy is not ready for migration: %w", err)
	}
	desired := int32(1)
	if d.Spec.Replicas != nil {
		desired = *d.Spec.Replicas
	}
	if desired < 1 || d.Status.ObservedGeneration < d.Generation {
		return fmt.Errorf("proxy deployment has not converged")
	}
	pods := &core.PodList{}
	if err := r.uncachedReader().List(ctx, pods, client.InNamespace(egress.Namespace()), client.MatchingLabels{"app.kubernetes.io/name": "workspace-egress"}); err != nil {
		return err
	}
	active := int32(0)
	for _, p := range pods.Items {
		if p.DeletionTimestamp != nil {
			continue
		}
		active++
		if s := egress.ObserveReplica(p, revision, time.Now()); s.State != "loaded" {
			return fmt.Errorf("proxy %s has not loaded revision %s: %s", p.Name, revision, s.State)
		}
	}
	if active != desired {
		return fmt.Errorf("proxy replica count %d does not match desired %d", active, desired)
	}
	return nil
}

// cleanupUnusedEgressPolicies waits for all old Pods (including terminating
// Pods) and active Deployment templates before removing a mode-specific policy.
// The marker stores, per namespace, the mode whose cleanup last converged and
// only short-circuits while the target mode is the same. A per-mode marker that is
// never invalidated would skip the cleanup of a policy that was created
// after an earlier visit to the same mode (allowlist -> legacy -> allowlist ->
// legacy leaves the strict policy behind until the process restarts), and a
// visit that never converged must drop the marker as well, otherwise switching
// straight back short-circuits and leaves the visitor's policy behind.
func (r *WorkspaceReconciler) cleanupUnusedEgressPolicies(ctx context.Context, namespace string, target egress.Mode) error {
	if converged, ok := r.migrationCleanupDone.Load(namespace); ok && converged == target {
		return nil
	}
	r.migrationCleanupDone.Delete(namespace)
	// The migration label sits in the Deployment pod template, not on the
	// object itself, so this list cannot be pushed down as a label selector;
	// it only runs until the namespace converges (once per mode per process).
	deployments := &apps.DeploymentList{}
	if err := r.List(ctx, deployments, client.InNamespace(namespace)); err != nil {
		return err
	}
	complete := true
	for _, item := range []struct {
		mode        egress.Mode
		label, name string
	}{
		{egress.ModeUnrestricted, "unrestricted-v1", "workspace-egress-unrestricted"},
		{egress.ModeAllowlist, egress.MigrationVersion, "workspace-egress-v1"},
	} {
		if target == item.mode {
			continue
		}
		// Pods carry the migration label themselves, so the check selects by
		// label instead of copying every Pod of the namespace.
		legacyPods := &core.PodList{}
		if err := r.List(ctx, legacyPods, client.InNamespace(namespace), client.MatchingLabels{egress.MigrationLabel: item.label}); err != nil {
			return err
		}
		used := len(legacyPods.Items) > 0
		for _, d := range deployments.Items {
			if d.Spec.Replicas != nil && *d.Spec.Replicas == 0 {
				continue
			}
			if d.Spec.Template.Labels[egress.MigrationLabel] == item.label {
				used = true
				break
			}
		}
		if used {
			complete = false
			continue
		}
		if err := r.deleteEgressPolicy(ctx, namespace, item.name, egress.MigrationLabel, item.label); err != nil {
			return err
		}
	}
	// The ingress-only companion of the strict policy is redundant once no Pod
	// carries the migration label: the shared template selects them again.
	if complete && target != egress.ModeAllowlist {
		if err := r.deleteEgressPolicy(ctx, namespace, sharedIngressPolicyName, managedByLabelKey, managedByLabelValue); err != nil {
			return err
		}
	}
	if complete {
		r.migrationCleanupDone.Store(namespace, target)
	}
	return nil
}

const sharedIngressPolicyName = "workspace-shared-ingress"

// Only a genuinely unconfigured installation may initialize legacy mode.
// Read distinguishes a missing policy with history from a first installation.
func (r *WorkspaceReconciler) readOrInitializeEgress(ctx context.Context) (egress.Config, error) {
	c, _, err := egress.Read(ctx, r.Client, egress.Namespace())
	if !apierrors.IsNotFound(err) {
		return c, err
	}
	pods := &core.PodList{}
	if err := r.List(ctx, pods); err != nil {
		return c, err
	}
	for _, p := range pods.Items {
		if p.Labels[egress.MigrationLabel] != "" {
			return c, fmt.Errorf("egress configuration missing but migrated Pod %s/%s exists", p.Namespace, p.Name)
		}
	}
	deployments := &apps.DeploymentList{}
	if err := r.List(ctx, deployments); err != nil {
		return c, err
	}
	for _, d := range deployments.Items {
		if d.Spec.Template.Labels[egress.MigrationLabel] != "" {
			return c, fmt.Errorf("egress configuration missing but migrated Deployment %s/%s exists", d.Namespace, d.Name)
		}
	}
	policies := &net.NetworkPolicyList{}
	if err := r.List(ctx, policies); err != nil {
		return c, err
	}
	for _, p := range policies.Items {
		if p.Name == "workspace-egress-v1" || p.Name == "workspace-egress-unrestricted" {
			return c, fmt.Errorf("egress configuration missing but managed policy %s/%s exists", p.Namespace, p.Name)
		}
	}
	c = egress.Config{Mode: egress.ModeLegacy}
	// Create-only: another administrator's saved policy always wins.
	if err := egress.Save(ctx, r.Client, egress.Namespace(), "", c); err != nil && !apierrors.IsAlreadyExists(err) {
		return c, err
	}
	c, _, err = egress.Read(ctx, r.Client, egress.Namespace())
	return c, err
}
