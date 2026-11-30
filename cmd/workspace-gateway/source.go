package main

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aiv1alpha1 "github.com/example/workspace-operator/api/v1alpha1"
)

// Backend source selector (--backend-source).
const (
	backendEndpointSlice = "endpointslice" // Phase 1: reuse the Services' EndpointSlices
	backendPod           = "pod"           // Phase 2: read Pods directly once Services are gone
)

func gatewayScheme() (*runtime.Scheme, error) {
	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		return nil, err
	}
	if err := aiv1alpha1.AddToScheme(s); err != nil {
		return nil, err
	}
	return s, nil
}

// informerSet is the running informer cache.
type informerSet struct {
	cache cache.Cache
}

// startInformers registers the event handlers before the initial LIST starts,
// launches the cache and returns a channel that reports the initial sync
// result once, plus a channel that receives an error if the cache stops
// unexpectedly afterwards.
func startInformers(ctx context.Context, cfg *rest.Config, source string, namespaces []string, resync time.Duration, store *routeStore) (*informerSet, <-chan bool, <-chan error, error) {
	scheme, err := gatewayScheme()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to build scheme: %w", err)
	}

	wsSelector := labels.SelectorFromSet(labels.Set{workspaceAppLabel: workspaceAppValue})
	byObject := map[client.Object]cache.ByObject{
		&aiv1alpha1.Workspace{}: {},
	}
	var secondary client.Object
	switch source {
	case backendEndpointSlice:
		secondary = &discoveryv1.EndpointSlice{}
	case backendPod:
		secondary = &corev1.Pod{}
	default:
		return nil, nil, nil, fmt.Errorf("unknown --backend-source %q (want %q or %q)", source, backendEndpointSlice, backendPod)
	}
	byObject[secondary] = cache.ByObject{Label: wsSelector}

	opts := cache.Options{
		Scheme:           scheme,
		SyncPeriod:       &resync,
		DefaultTransform: stripForCache,
		ByObject:         byObject,
	}
	if len(namespaces) > 0 {
		opts.DefaultNamespaces = make(map[string]cache.Config, len(namespaces))
		for _, ns := range namespaces {
			opts.DefaultNamespaces[ns] = cache.Config{}
		}
	}

	crCache, err := cache.New(cfg, opts)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to create informer cache: %w", err)
	}

	wsInformer, err := crCache.GetInformer(ctx, &aiv1alpha1.Workspace{})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to get Workspace informer: %w", err)
	}
	if _, err := wsInformer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc:    store.UpsertWorkspaceAny,
		UpdateFunc: func(_, newObj any) { store.UpsertWorkspaceAny(newObj) },
		DeleteFunc: store.DeleteWorkspaceAny,
	}); err != nil {
		return nil, nil, nil, fmt.Errorf("failed to register Workspace handler: %w", err)
	}

	secInformer, err := crCache.GetInformer(ctx, secondary)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to get %T informer: %w", secondary, err)
	}
	var secHandler toolscache.ResourceEventHandler
	switch secondary.(type) {
	case *discoveryv1.EndpointSlice:
		secHandler = toolscache.ResourceEventHandlerFuncs{
			AddFunc:    store.UpsertSliceAny,
			UpdateFunc: func(_, newObj any) { store.UpsertSliceAny(newObj) },
			DeleteFunc: store.DeleteSliceAny,
		}
	case *corev1.Pod:
		secHandler = toolscache.ResourceEventHandlerFuncs{
			AddFunc:    store.UpsertPodAny,
			UpdateFunc: func(_, newObj any) { store.UpsertPodAny(newObj) },
			DeleteFunc: store.DeletePodAny,
		}
	}
	if _, err := secInformer.AddEventHandler(secHandler); err != nil {
		return nil, nil, nil, fmt.Errorf("failed to register %T handler: %w", secondary, err)
	}

	// cache.Cache.Start blocks until ctx is cancelled, so it runs in the
	// background; the initial LIST result is reported on synced.
	stopped := make(chan error, 1)
	go func() {
		if err := crCache.Start(ctx); err != nil && ctx.Err() == nil {
			stopped <- fmt.Errorf("informer cache stopped unexpectedly: %w", err)
		}
	}()
	synced := make(chan bool, 1)
	go func() { synced <- crCache.WaitForCacheSync(ctx) }()
	return &informerSet{cache: crCache}, synced, stopped, nil
}

// stripForCache is the informer transform: it keeps only the fields the router
// reads so 50,000 Workspace CRs and EndpointSlices stay small on the heap.
func stripForCache(obj any) (any, error) {
	switch o := obj.(type) {
	case *aiv1alpha1.Workspace:
		return stripWorkspace(o), nil
	case *discoveryv1.EndpointSlice:
		o.ManagedFields = nil
		return o, nil
	case *corev1.Pod:
		return stripPod(o), nil
	}
	return obj, nil
}

// stripWorkspace keeps ObjectMeta identity, the oa label, Owner, the port/image
// used to derive the container port, the deletion timestamp and the phase.
func stripWorkspace(ws *aiv1alpha1.Workspace) *aiv1alpha1.Workspace {
	out := &aiv1alpha1.Workspace{}
	out.TypeMeta = ws.TypeMeta
	out.Name = ws.Name
	out.Namespace = ws.Namespace
	out.UID = ws.UID
	out.ResourceVersion = ws.ResourceVersion
	out.DeletionTimestamp = ws.DeletionTimestamp
	if oa := ws.Labels["oa"]; oa != "" {
		out.Labels = map[string]string{"oa": oa}
	}
	out.Spec.Owner = ws.Spec.Owner
	out.Spec.Runtime.Port = ws.Spec.Runtime.Port
	out.Spec.Runtime.Image = ws.Spec.Runtime.Image
	out.Status.Phase = ws.Status.Phase
	return out
}

// stripPod keeps identity, the two Workspace labels, timestamps, the IP and the
// Ready condition.
func stripPod(p *corev1.Pod) *corev1.Pod {
	out := &corev1.Pod{}
	out.TypeMeta = p.TypeMeta
	out.Name = p.Name
	out.Namespace = p.Namespace
	out.UID = p.UID
	out.ResourceVersion = p.ResourceVersion
	out.DeletionTimestamp = p.DeletionTimestamp
	out.CreationTimestamp = p.CreationTimestamp
	if app, ws := p.Labels[workspaceAppLabel], p.Labels[workspaceNameLabel]; app != "" || ws != "" {
		out.Labels = map[string]string{workspaceAppLabel: app, workspaceNameLabel: ws}
	}
	out.Status.Phase = p.Status.Phase
	out.Status.PodIP = p.Status.PodIP
	for i := range p.Status.Conditions {
		if p.Status.Conditions[i].Type == corev1.PodReady {
			out.Status.Conditions = []corev1.PodCondition{p.Status.Conditions[i]}
			break
		}
	}
	return out
}
