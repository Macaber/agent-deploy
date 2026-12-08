package main

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	ai "github.com/example/workspace-operator/api/v1alpha1"
	"github.com/example/workspace-operator/internal/egress"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// pendingSampleLimit bounds the per-request JSON: the page needs the count and
// a glance at what is left, not thousands of names every poll.
const pendingSampleLimit = 100

type pendingWorkspaces struct {
	Count     int      `json:"pendingCount"`
	Sample    []string `json:"pendingWorkspaces"`
	Truncated bool     `json:"pendingTruncated"`
}

func (p *pendingWorkspaces) add(name string) {
	p.Count++
	if len(p.Sample) < pendingSampleLimit {
		p.Sample = append(p.Sample, name)
		return
	}
	p.Truncated = true
}

// egressFleetCache memoizes the two uncached fleet Lists behind the migration
// view for a short TTL, so every open admin page does not turn into its own
// full Deployment+Pod List per poll. Only labels and status are read, so a few
// seconds of staleness are harmless. The refresh runs under the lock on
// purpose: concurrent pollers wait for one List instead of stampeding the API
// server.
type egressFleetCache struct {
	mu        sync.Mutex
	ttl       time.Duration
	fetchedAt time.Time
	deploy    []appsv1.Deployment
	byKey     map[string]int
	pods      []corev1.Pod
}

func (f *egressFleetCache) load(ctx context.Context, k client.Client) ([]appsv1.Deployment, map[string]int, []corev1.Pod, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.byKey != nil && time.Since(f.fetchedAt) < f.ttl {
		return f.deploy, f.byKey, f.pods, nil
	}
	deployments := &appsv1.DeploymentList{}
	if err := k.List(ctx, deployments, client.MatchingLabels{"app": "workspace"}); err != nil {
		return nil, nil, nil, err
	}
	pods := &corev1.PodList{}
	if err := k.List(ctx, pods, client.MatchingLabels{"app": "workspace"}); err != nil {
		return nil, nil, nil, err
	}
	byKey := make(map[string]int, len(deployments.Items))
	for i := range deployments.Items {
		d := &deployments.Items[i]
		byKey[d.Namespace+"/"+d.Name] = i
	}
	f.deploy, f.byKey, f.pods, f.fetchedAt = deployments.Items, byKey, pods.Items, time.Now()
	return f.deploy, f.byKey, f.pods, nil
}

func egressStatusHandler(k client.Client, wc *workspaceCache, fleet *egressFleetCache) http.HandlerFunc {
	return requireAuth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "Method not allowed", 405)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		c, _, err := egress.Read(r.Context(), k, egress.Namespace())
		if err != nil {
			http.Error(w, err.Error(), 503)
			return
		}
		migrationState, pending, observeErr := observeEgressMigration(r.Context(), k, wc, fleet, c.EffectiveMode())
		if observeErr != nil {
			http.Error(w, "Workspace observation unavailable: "+observeErr.Error(), 503)
			return
		}
		if c.EffectiveMode() != egress.ModeAllowlist {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"revision": c.Revision(), "targetMode": c.EffectiveMode(), "proxyState": "not_required", "desiredReplicas": 0, "replicas": []egress.ReplicaStatus{}, "policyState": "unverified", "migrationState": migrationState, "pendingWorkspaces": pending.Sample, "pendingCount": pending.Count, "pendingTruncated": pending.Truncated})
			return
		}
		deployment := &appsv1.Deployment{}
		if err = k.Get(r.Context(), types.NamespacedName{Namespace: egress.Namespace(), Name: "workspace-egress"}, deployment); err != nil {
			http.Error(w, "Proxy deployment unavailable: "+err.Error(), 503)
			return
		}
		pods := &corev1.PodList{}
		if err = k.List(r.Context(), pods, client.InNamespace(egress.Namespace()), client.MatchingLabels{"app.kubernetes.io/name": "workspace-egress"}); err != nil {
			http.Error(w, err.Error(), 503)
			return
		}
		desired := int32(1)
		if deployment.Spec.Replicas != nil {
			desired = *deployment.Spec.Replicas
		}
		replicas := []egress.ReplicaStatus{}
		state := "syncing"
		loaded := int32(0)
		for _, p := range pods.Items {
			if p.DeletionTimestamp != nil {
				continue
			}
			s := egress.ObserveReplica(p, c.Revision(), time.Now())
			replicas = append(replicas, s)
			if s.State == "failed" {
				state = "failed"
			}
			if s.State == "loaded" {
				loaded++
			}
		}
		if state != "failed" && desired > 0 && loaded == desired && int32(len(replicas)) == desired && deployment.Status.ObservedGeneration >= deployment.Generation {
			state = "loaded"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"revision": c.Revision(), "targetMode": c.EffectiveMode(), "proxyState": state, "desiredReplicas": desired, "replicas": replicas, "policyState": "unverified", "migrationState": migrationState, "pendingWorkspaces": pending.Sample, "pendingCount": pending.Count, "pendingTruncated": pending.Truncated})
	})
}

// This observes templates and live Pods, not CNI enforcement. Policy state stays
// unverified until independent policy/data-plane checks can establish it.
// Workspaces come from the local informer view; Deployments and Pods from the
// short-TTL fleet cache. Lookups are map-based so the cost is linear in the
// fleet, never (Running Workspaces x all Deployments).
func observeEgressMigration(ctx context.Context, k client.Client, wc *workspaceCache, fleet *egressFleetCache, mode egress.Mode) (string, pendingWorkspaces, error) {
	deployments, byKey, pods, err := fleet.load(ctx, k)
	if err != nil {
		return "unverified", pendingWorkspaces{Sample: []string{}}, err
	}
	expected := ""
	if mode == egress.ModeAllowlist {
		expected = egress.MigrationVersion
	}
	if mode == egress.ModeUnrestricted {
		expected = "unrestricted-v1"
	}
	pending := pendingWorkspaces{Sample: []string{}}
	items := wc.snapshot().all
	for i := range items {
		ws := &items[i]
		if ws.Deleting || ws.Stopped || ws.Phase == string(ai.WorkspaceSleeping) || ws.Phase == string(ai.WorkspaceStopped) {
			continue
		}
		if _, found := byKey[ws.Namespace+"/"+ws.Name+"-deploy"]; !found {
			pending.add(ws.Namespace + "/" + ws.Name + " (Deployment missing)")
		}
	}

	for i := range deployments {
		d := &deployments[i]
		replicas := int32(1)
		if d.Spec.Replicas != nil {
			replicas = *d.Spec.Replicas
		}
		if replicas == 0 {
			continue
		}
		if d.Spec.Template.Labels[egress.MigrationLabel] != expected || d.Status.ObservedGeneration < d.Generation || d.Status.UpdatedReplicas != replicas || d.Status.ReadyReplicas != replicas {
			pending.add(d.Namespace + "/" + d.Name)
		}
	}
	for i := range pods {
		p := &pods[i]
		if p.Labels[egress.MigrationLabel] != expected || p.DeletionTimestamp != nil {
			pending.add(p.Namespace + "/" + p.Name)
		}
	}
	if pending.Count > 0 {
		return "pending", pending, nil
	}
	return "observed", pending, nil
}
