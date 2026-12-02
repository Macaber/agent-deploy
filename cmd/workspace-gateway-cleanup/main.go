// workspace-gateway-cleanup migrates the cluster between per-Workspace
// Ingresses and the unified workspace-gateway.
//
// It is a one-shot operations tool; it never runs as a controller.
//
//	# Phase 1 wave 1: delete Ingresses of sleeping Workspaces
//	workspace-gateway-cleanup --delete --phases=Sleeping,Stopped --dry-run
//	workspace-gateway-cleanup --delete --phases=Sleeping,Stopped
//
//	# Phase 1 wave 2: delete the remaining (online) Ingresses off-peak
//	workspace-gateway-cleanup --delete --phases=Running,Starting,Pending,Failed
//
//	# Bounded wave: delete at most 200 of the safest Ingresses
//	workspace-gateway-cleanup --delete --phases=Sleeping,Stopped --limit=200
//
//	# Targeted: delete only the named Workspaces, regardless of phase
//	workspace-gateway-cleanup --delete --workspaces=ws-123,ws-456
//
//	# Rollback: recreate the Ingresses of online Workspaces first
//	workspace-gateway-cleanup --rebuild --phases=Running,Starting,Pending --workspace-domain=bocomcode
package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	aiv1alpha1 "github.com/example/workspace-operator/api/v1alpha1"
	"github.com/example/workspace-operator/internal/controller"
)

type options struct {
	doDelete, doRebuild, dryRun   bool
	namespace, phases, kubeconfig string
	workspaces                    string
	workspaceSet                  map[string]struct{}
	workspaceDomain               string
	qps                           float64
	batchLimit, limit             int
	batchInterval                 time.Duration
}

func main() {
	var opts options
	flag.BoolVar(&opts.doDelete, "delete", false, "Delete per-Workspace Ingresses (migration to the unified gateway).")
	flag.BoolVar(&opts.doRebuild, "rebuild", false, "Recreate per-Workspace Ingresses (rollback), using the operator's exact spec.")
	flag.BoolVar(&opts.dryRun, "dry-run", false, "Print the plan without writing to the API server.")
	flag.StringVar(&opts.namespace, "namespace", "", "Comma-separated namespaces to process. Empty means all namespaces.")
	flag.StringVar(&opts.phases, "phases", "", "Comma-separated Workspace phases to process. Empty means all phases.")
	flag.StringVar(&opts.workspaces, "workspaces", "",
		"Comma-separated Workspace names to process (name or namespace/name). Empty means all. Applies to --delete and --rebuild.")
	flag.IntVar(&opts.limit, "limit", 0, "Maximum number of Workspaces/Ingresses to change in this run. 0 means unlimited.")
	flag.Float64Var(&opts.qps, "qps", 30, "Maximum write requests per second.")
	flag.IntVar(&opts.batchLimit, "batch-limit", 2000, "Pause after this many writes (0 disables batching).")
	flag.DurationVar(&opts.batchInterval, "batch-interval", 5*time.Minute, "Pause between batches.")
	// controller-runtime registers "kubeconfig" on flag.CommandLine from its init();
	// registering it again here panics with "flag redefined". RegisterFlags is
	// idempotent and keeps --kubeconfig working for this one-shot tool.
	ctrlconfig.RegisterFlags(flag.CommandLine)
	flag.StringVar(&opts.workspaceDomain, "workspace-domain", os.Getenv("WORKSPACE_DOMAIN"),
		"Domain suffix used by --rebuild (<ws>.<domain>). Required for --rebuild when WORKSPACE_DOMAIN is unset.")
	flag.Parse()
	if f := flag.Lookup(ctrlconfig.KubeconfigFlagName); f != nil {
		opts.kubeconfig = f.Value.String()
	}

	if opts.doDelete == opts.doRebuild {
		fmt.Fprintln(os.Stderr, "exactly one of --delete or --rebuild is required")
		os.Exit(2)
	}
	if opts.qps <= 0 {
		fmt.Fprintln(os.Stderr, "--qps must be greater than zero")
		os.Exit(2)
	}
	if opts.batchLimit < 0 {
		fmt.Fprintln(os.Stderr, "--batch-limit must not be negative")
		os.Exit(2)
	}
	if opts.limit < 0 {
		fmt.Fprintln(os.Stderr, "--limit must not be negative")
		os.Exit(2)
	}
	opts.workspaceDomain = strings.Trim(strings.TrimSpace(opts.workspaceDomain), ".")
	if opts.doRebuild && opts.workspaceDomain == "" {
		fmt.Fprintln(os.Stderr, "--workspace-domain (or WORKSPACE_DOMAIN) is required for --rebuild; refusing to create *.localhost Ingresses")
		os.Exit(2)
	}

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))

	cfg, err := kubeConfig(opts.kubeconfig)
	if err != nil {
		slog.Error("failed to load kubeconfig", "error", err.Error())
		os.Exit(1)
	}
	configureClientRateLimits(cfg, opts.qps)
	scheme, err := newScheme()
	if err != nil {
		slog.Error("failed to build scheme", "error", err.Error())
		os.Exit(1)
	}
	cli, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		slog.Error("failed to create Kubernetes client", "error", err.Error())
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	namespaces := stringSet(opts.namespace)
	phases := stringSet(opts.phases)
	opts.workspaceSet = stringSet(opts.workspaces)
	limiter := rate.NewLimiter(rate.Limit(opts.qps), max(1, int(opts.qps)))

	var summary migrationSummary
	if opts.doDelete {
		summary, err = deleteIngresses(ctx, cli, &opts, namespaces, phases, limiter)
	} else {
		summary, err = rebuildIngresses(ctx, cli, scheme, &opts, namespaces, phases, limiter)
	}
	if err != nil {
		slog.Error("migration stopped", "error", err.Error())
	}
	slog.Info("migration finished", "mode", modeName(opts), "dry_run", opts.dryRun,
		"changed", summary.changed, "skipped", summary.skipped, "failed", summary.failed)
	if err != nil || summary.failed > 0 {
		os.Exit(1)
	}
}

type migrationSummary struct {
	changed, skipped, failed int
}

func modeName(opts options) string {
	if opts.doDelete {
		return "delete"
	}
	return "rebuild"
}

func kubeConfig(path string) (*rest.Config, error) {
	if path == "" {
		if cfg, err := rest.InClusterConfig(); err == nil {
			return cfg, nil
		}
	}
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if path != "" {
		rules.ExplicitPath = path
	}
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
}

// configureClientRateLimits raises client-go's default 5 QPS / 10 Burst cap
// above --qps so the explicit write limiter actually governs throughput and
// emergency rollbacks are not silently throttled to 5 QPS.
func configureClientRateLimits(cfg *rest.Config, writeQPS float64) {
	if cfg == nil {
		return
	}
	cfg.QPS = float32(max(writeQPS*4, 100))
	cfg.Burst = max(int(writeQPS*8), 200)
}

func newScheme() (*runtime.Scheme, error) {
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		return nil, err
	}
	if err := networkingv1.AddToScheme(s); err != nil {
		return nil, err
	}
	if err := aiv1alpha1.AddToScheme(s); err != nil {
		return nil, err
	}
	return s, nil
}

func stringSet(raw string) map[string]struct{} {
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

func inNamespaceFilter(namespaces map[string]struct{}, namespace string) bool {
	if len(namespaces) == 0 {
		return true
	}
	_, ok := namespaces[namespace]
	return ok
}

func phaseAllowed(phases map[string]struct{}, phase aiv1alpha1.WorkspacePhase) bool {
	if len(phases) == 0 {
		return true
	}
	_, ok := phases[string(phase)]
	return ok
}

// workspaceAllowed applies --workspaces. An entry may be a bare Workspace name
// or namespace/name; a bare name matches in every selected namespace.
func workspaceAllowed(filter map[string]struct{}, namespace, name string) bool {
	if len(filter) == 0 {
		return true
	}
	if _, ok := filter[namespace+"/"+name]; ok {
		return true
	}
	_, ok := filter[name]
	return ok
}

// applyLimit truncates a sorted plan so one run cannot exceed --limit. It
// returns the number of entries to process.
func applyLimit(limit, total int) int {
	if limit > 0 && total > limit {
		return limit
	}
	return total
}

// workspaceNameFromIngress derives the owning Workspace from the Ingress. The
// workspace label is authoritative; the name suffix is the fallback for objects
// created before the label existed.
func workspaceNameFromIngress(ing *networkingv1.Ingress) string {
	if name := ing.Labels["workspace"]; name != "" {
		return name
	}
	return strings.TrimSuffix(ing.Name, "-ingress")
}

// managedWorkspaceIngress rejects the static wildcard Ingress and anything the
// operator does not own. Both checks are deliberate: never delete the gateway.
func managedWorkspaceIngress(ing *networkingv1.Ingress) bool {
	if ing.Name == controller.UnifiedWildcardIngressName {
		return false
	}
	if ing.Labels["app"] != "workspace" {
		return false
	}
	return strings.HasSuffix(ing.Name, "-ingress") && workspaceNameFromIngress(ing) != ""
}

func deleteIngresses(ctx context.Context, cli client.Client, opts *options, namespaces, phases map[string]struct{}, limiter *rate.Limiter) (migrationSummary, error) {
	var summary migrationSummary
	wsPhases, err := listWorkspacePhases(ctx, cli, namespaces)
	if err != nil {
		return summary, fmt.Errorf("list Workspaces: %w", err)
	}

	ingresses := &networkingv1.IngressList{}
	listOpts := append([]client.ListOption{client.MatchingLabels{"app": "workspace"}}, namespaceListOptions(namespaces)...)
	if err := cli.List(ctx, ingresses, listOpts...); err != nil {
		return summary, fmt.Errorf("list Ingresses: %w", err)
	}

	type candidate struct {
		ing   networkingv1.Ingress
		phase aiv1alpha1.WorkspacePhase
	}
	var candidates []candidate
	for i := range ingresses.Items {
		ing := ingresses.Items[i]
		if !inNamespaceFilter(namespaces, ing.Namespace) || !managedWorkspaceIngress(&ing) {
			continue
		}
		if !workspaceAllowed(opts.workspaceSet, ing.Namespace, workspaceNameFromIngress(&ing)) {
			continue
		}
		phase := wsPhases[ing.Namespace+"/"+workspaceNameFromIngress(&ing)]
		if !phaseAllowed(phases, phase) {
			continue
		}
		candidates = append(candidates, candidate{ing: ing, phase: phase})
	}
	slices.SortFunc(candidates, func(a, b candidate) int {
		if c := cmp.Compare(deleteRank(a.phase), deleteRank(b.phase)); c != 0 {
			return c
		}
		return cmp.Compare(a.ing.Namespace+"/"+a.ing.Name, b.ing.Namespace+"/"+b.ing.Name)
	})
	matched := len(candidates)
	if n := applyLimit(opts.limit, matched); n < matched {
		candidates = candidates[:n]
	}
	slog.Info("delete plan", "candidates", len(candidates), "matched", matched, "limit", opts.limit, "dry_run", opts.dryRun)

	done := 0
	for i := range candidates {
		c := &candidates[i]
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		if !opts.dryRun {
			if err := limiter.Wait(ctx); err != nil {
				return summary, err
			}
			ing := c.ing
			if err := cli.Delete(ctx, &ing); err != nil && !apierrors.IsNotFound(err) {
				summary.failed++
				slog.Error("failed to delete Ingress", "namespace", ing.Namespace, "name", ing.Name, "error", err.Error())
				continue
			}
		}
		done++
		summary.changed++
		if done%250 == 0 {
			slog.Info("delete progress", "done", done, "total", len(candidates), "phase", c.phase)
		}
		if reachedBatchBoundary(opts, done, len(candidates)) {
			slog.Info("batch complete, pausing before next wave", "deleted", done, "pause", opts.batchInterval.String())
			if !pauseBetweenBatches(ctx, opts) {
				return summary, ctx.Err()
			}
		}
	}
	return summary, nil
}

func rebuildIngresses(ctx context.Context, cli client.Client, scheme *runtime.Scheme, opts *options, namespaces, phases map[string]struct{}, limiter *rate.Limiter) (migrationSummary, error) {
	var summary migrationSummary
	listOpts := namespaceListOptions(namespaces)
	workspaces := &aiv1alpha1.WorkspaceList{}
	if err := cli.List(ctx, workspaces, listOpts...); err != nil {
		return summary, fmt.Errorf("list Workspaces: %w", err)
	}
	existingSvcs, err := listServicesSet(ctx, cli, namespaces)
	if err != nil {
		return summary, fmt.Errorf("list Services: %w", err)
	}
	existingIngs, err := listIngressesMap(ctx, cli, namespaces)
	if err != nil {
		return summary, fmt.Errorf("list Ingresses: %w", err)
	}

	var selected []aiv1alpha1.Workspace
	for i := range workspaces.Items {
		ws := workspaces.Items[i]
		if ws.DeletionTimestamp != nil || !inNamespaceFilter(namespaces, ws.Namespace) || !phaseAllowed(phases, ws.Status.Phase) {
			continue
		}
		if !workspaceAllowed(opts.workspaceSet, ws.Namespace, ws.Name) {
			continue
		}
		selected = append(selected, ws)
	}
	slices.SortFunc(selected, func(a, b aiv1alpha1.Workspace) int {
		if c := cmp.Compare(rebuildRank(a.Status.Phase), rebuildRank(b.Status.Phase)); c != 0 {
			return c
		}
		return cmp.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
	})
	matched := len(selected)
	if n := applyLimit(opts.limit, matched); n < matched {
		selected = selected[:n]
	}
	slog.Info("rebuild plan", "candidates", len(selected), "matched", matched, "limit", opts.limit, "dry_run", opts.dryRun)

	done := 0
	for i := range selected {
		ws := &selected[i]
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		svcName := ws.Name + "-svc"
		if _, ok := existingSvcs[ws.Namespace+"/"+svcName]; !ok {
			summary.skipped++
			slog.Warn("skipping Workspace without Service", "workspace", ws.Namespace+"/"+ws.Name, "service", svcName)
			continue
		}

		desired := controller.BuildWorkspaceIngressForDomain(ws, svcName, opts.workspaceDomain)
		if err := controllerutil.SetControllerReference(ws, desired, scheme); err != nil {
			summary.failed++
			slog.Error("failed to set owner reference", "workspace", ws.Namespace+"/"+ws.Name, "error", err.Error())
			continue
		}
		ingKey := desired.Namespace + "/" + desired.Name
		current, exists := existingIngs[ingKey]
		action := ""
		switch {
		case !exists:
			action = "create"
			current = desired
		case mergeIngress(current, desired):
			action = "update"
		default:
			summary.skipped++
			continue
		}

		if !opts.dryRun {
			if err := limiter.Wait(ctx); err != nil {
				return summary, err
			}
			if action == "create" {
				if err := cli.Create(ctx, current); err != nil {
					if apierrors.IsAlreadyExists(err) {
						summary.skipped++
						continue
					}
					summary.failed++
					slog.Error("failed to create Ingress", "workspace", ws.Namespace+"/"+ws.Name, "error", err.Error())
					continue
				}
			} else if err := cli.Update(ctx, current); err != nil {
				summary.failed++
				slog.Error("failed to update Ingress", "workspace", ws.Namespace+"/"+ws.Name, "error", err.Error())
				continue
			}
		}
		done++
		summary.changed++
		if done%250 == 0 {
			slog.Info("rebuild progress", "done", done, "total", len(selected))
		}
		if reachedBatchBoundary(opts, done, len(selected)) {
			slog.Info("batch complete, pausing before next wave", "rebuilt", done, "pause", opts.batchInterval.String())
			if !pauseBetweenBatches(ctx, opts) {
				return summary, ctx.Err()
			}
		}
	}
	return summary, nil
}

func listServicesSet(ctx context.Context, cli client.Client, namespaces map[string]struct{}) (map[string]struct{}, error) {
	list := &corev1.ServiceList{}
	if err := cli.List(ctx, list, namespaceListOptions(namespaces)...); err != nil {
		return nil, err
	}
	out := make(map[string]struct{}, len(list.Items))
	for i := range list.Items {
		svc := &list.Items[i]
		if !inNamespaceFilter(namespaces, svc.Namespace) {
			continue
		}
		out[svc.Namespace+"/"+svc.Name] = struct{}{}
	}
	return out, nil
}

func listIngressesMap(ctx context.Context, cli client.Client, namespaces map[string]struct{}) (map[string]*networkingv1.Ingress, error) {
	list := &networkingv1.IngressList{}
	if err := cli.List(ctx, list, namespaceListOptions(namespaces)...); err != nil {
		return nil, err
	}
	out := make(map[string]*networkingv1.Ingress, len(list.Items))
	for i := range list.Items {
		ing := list.Items[i].DeepCopy()
		if !inNamespaceFilter(namespaces, ing.Namespace) {
			continue
		}
		out[ing.Namespace+"/"+ing.Name] = ing
	}
	return out, nil
}

// mergeIngress applies the desired state onto the existing Ingress exactly
// like the operator's reconcileIngress: labels are replaced (they are derived
// from the Workspace), the expected annotations are merged so unrelated
// annotations (cert-manager, custom tooling) survive, and the spec is
// replaced. It reports whether anything changed.
func mergeIngress(current, desired *networkingv1.Ingress) bool {
	needsUpdate := false
	if !maps.Equal(current.Labels, desired.Labels) {
		current.Labels = desired.Labels
		needsUpdate = true
	}
	if current.Annotations == nil {
		current.Annotations = make(map[string]string, len(desired.Annotations))
		needsUpdate = true
	}
	for k, v := range desired.Annotations {
		if current.Annotations[k] != v {
			current.Annotations[k] = v
			needsUpdate = true
		}
	}
	if !equality.Semantic.DeepEqual(current.Spec, desired.Spec) {
		current.Spec = desired.Spec
		needsUpdate = true
	}
	return needsUpdate
}

func listWorkspacePhases(ctx context.Context, cli client.Client, namespaces map[string]struct{}) (map[string]aiv1alpha1.WorkspacePhase, error) {
	list := &aiv1alpha1.WorkspaceList{}
	if err := cli.List(ctx, list, namespaceListOptions(namespaces)...); err != nil {
		return nil, err
	}
	out := make(map[string]aiv1alpha1.WorkspacePhase, len(list.Items))
	for i := range list.Items {
		ws := &list.Items[i]
		if !inNamespaceFilter(namespaces, ws.Namespace) {
			continue
		}
		out[ws.Namespace+"/"+ws.Name] = ws.Status.Phase
	}
	return out, nil
}

// deleteRank deletes sleeping traffic first: their Ingress removal cannot
// disturb an active session, and every batch still triggers an nginx reload.
func deleteRank(phase aiv1alpha1.WorkspacePhase) int {
	switch phase {
	case aiv1alpha1.WorkspaceSleeping:
		return 0
	case aiv1alpha1.WorkspaceStopped:
		return 1
	case aiv1alpha1.WorkspaceFailed:
		return 2
	case aiv1alpha1.WorkspacePending:
		return 3
	case aiv1alpha1.WorkspaceStarting:
		return 4
	case aiv1alpha1.WorkspaceRunning:
		return 5
	default:
		return 6
	}
}

// rebuildRank restores online traffic first during a rollback.
func rebuildRank(phase aiv1alpha1.WorkspacePhase) int {
	switch phase {
	case aiv1alpha1.WorkspaceRunning:
		return 0
	case aiv1alpha1.WorkspaceStarting:
		return 1
	case aiv1alpha1.WorkspacePending:
		return 2
	case aiv1alpha1.WorkspaceFailed:
		return 3
	case aiv1alpha1.WorkspaceStopped:
		return 4
	case aiv1alpha1.WorkspaceSleeping:
		return 5
	default:
		return 6
	}
}

// namespaceListOptions scopes a List to a single namespace. With zero or
// several namespaces the caller lists cluster-wide and filters itself.
func namespaceListOptions(namespaces map[string]struct{}) []client.ListOption {
	if len(namespaces) != 1 {
		return nil
	}
	for ns := range namespaces {
		return []client.ListOption{client.InNamespace(ns)}
	}
	return nil
}

// reachedBatchBoundary reports whether the wave just finished a batch and
// more items remain.
func reachedBatchBoundary(opts *options, done, total int) bool {
	return opts.batchLimit > 0 && done%opts.batchLimit == 0 && done < total
}

// pauseBetweenBatches waits between waves. A dry run has no impact on the
// cluster, so it never waits.
func pauseBetweenBatches(ctx context.Context, opts *options) bool {
	if opts.dryRun {
		return true
	}
	return sleepCtx(ctx, opts.batchInterval)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
