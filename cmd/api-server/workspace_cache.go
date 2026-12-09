package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aiv1alpha1 "github.com/example/workspace-operator/api/v1alpha1"
)

// This file implements the local Workspace informer cache required by the
// large-scale optimization plan (Task 4.2 & Task Package D): the API server must
// NEVER issue a full, unpaginated List against the K8s API Server on the hot
// request path, and must scale smoothly to 50,000+ workspaces.

// workspaceStats holds pre-aggregated phase counts for a namespace or cluster.
type workspaceStats struct {
	Running int `json:"running"`
	Idle    int `json:"idle"`
	Failed  int `json:"failed"`
	Total   int `json:"total"`
}

// workspaceEvent is emitted to SSE subscribers when a workspace changes or is deleted.
type workspaceEvent struct {
	Item    workspaceItem
	Deleted bool
}

// workspaceSnapshot is an immutable materialized view of all Workspace CRs.
// Instances are published via atomic.Pointer and are safe for concurrent reads.
type workspaceSnapshot struct {
	// all is the full item list, sorted by namespace then name, so pages are
	// stable across requests.
	all []workspaceItem
	// byNamespace / byOwner / byOA / byFilter / byPhase map a filter value to
	// offsets into `all` (same sorted order). Only non-empty values are indexed.
	byNamespace map[string][]int32
	byOwner     map[string][]int32
	byOA        map[string][]int32
	byFilter    map[string][]int32
	byPhase     map[string][]int32

	totalStats       workspaceStats
	statsByNamespace map[string]workspaceStats

	// allJSON is lazily encoded on first legacy unfiltered, non-paginated request
	// so rebuilds at 50k scale never allocate 15MB of JSON unless needed.
	allJSONOnce sync.Once
	allJSON     []byte
}

// legacyAllJSON lazily encodes and caches the bare JSON array of all items.
func (s *workspaceSnapshot) legacyAllJSON() []byte {
	s.allJSONOnce.Do(func() {
		if b, err := json.Marshal(s.all); err == nil {
			s.allJSON = b
		}
	})
	return s.allJSON
}

// statsFor returns precomputed O(1) phase counts for the given namespace (or all).
func (s *workspaceSnapshot) statsFor(namespace string) workspaceStats {
	if isAllNamespaceSentinel(namespace) {
		return s.totalStats
	}
	return s.statsByNamespace[namespace]
}

// workspaceCache maintains the materialized view from informer events and
// implements toolscache.ResourceEventHandler.
type workspaceCache struct {
	// rebuildDelay coalesces bursts of events into one index rebuild.
	rebuildDelay time.Duration

	mu      sync.RWMutex
	pending map[string]workspaceItem // key: "<namespace>/<name>"
	timer   *time.Timer

	subMu sync.RWMutex
	subs  map[string]map[chan workspaceEvent]struct{}

	snap  atomic.Pointer[workspaceSnapshot]
	ready atomic.Bool
}

// emptyWorkspaceSnapshot is the snapshot served before the first rebuild.
var emptyWorkspaceSnapshot = buildSnapshot([]workspaceItem{})

// newWorkspaceCache creates a cache with an empty snapshot already published,
// so early requests see a valid empty list instead of a nil dereference.
func newWorkspaceCache() *workspaceCache {
	c := &workspaceCache{
		rebuildDelay: cacheRebuildDelay(),
		pending:      make(map[string]workspaceItem),
		subs:         make(map[string]map[chan workspaceEvent]struct{}),
	}
	c.snap.Store(emptyWorkspaceSnapshot)
	return c
}

// snapshot returns the current published snapshot; never nil.
func (c *workspaceCache) snapshot() *workspaceSnapshot {
	if s := c.snap.Load(); s != nil {
		return s
	}
	return emptyWorkspaceSnapshot
}

// size returns the number of workspaces in the current snapshot.
func (c *workspaceCache) size() int {
	return len(c.snapshot().all)
}

// isReady reports whether at least one successful rebuild has completed.
func (c *workspaceCache) isReady() bool {
	return c.ready.Load()
}

// get returns the projected view of a single Workspace from the pending map.
func (c *workspaceCache) get(namespace, name string) (workspaceItem, bool) {
	if c == nil {
		return workspaceItem{}, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	item, ok := c.pending[namespace+"/"+name]
	return item, ok
}

// subscribe registers a channel for live status changes on a single workspace.
func (c *workspaceCache) subscribe(namespace, name string) (<-chan workspaceEvent, func()) {
	key := namespace + "/" + name
	ch := make(chan workspaceEvent, 8)
	c.subMu.Lock()
	set := c.subs[key]
	if set == nil {
		set = make(map[chan workspaceEvent]struct{})
		c.subs[key] = set
	}
	set[ch] = struct{}{}
	c.subMu.Unlock()

	unsub := func() {
		c.subMu.Lock()
		if set := c.subs[key]; set != nil {
			delete(set, ch)
			if len(set) == 0 {
				delete(c.subs, key)
			}
		}
		c.subMu.Unlock()
	}
	return ch, unsub
}

// notify sends an event to all subscribers of key without blocking informer callbacks.
func (c *workspaceCache) notify(key string, ev workspaceEvent) {
	c.subMu.RLock()
	set := c.subs[key]
	if len(set) == 0 {
		c.subMu.RUnlock()
		return
	}
	for ch := range set {
		select {
		case ch <- ev:
		default:
			// Drop oldest queued event so slow readers receive the latest state.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- ev:
			default:
			}
		}
	}
	c.subMu.RUnlock()
}

// --- ResourceEventHandler implementation (informer events) ---

// OnAdd projects a Workspace CR into the view. Called for initial-list objects
// and watch ADD events.
func (c *workspaceCache) OnAdd(obj any, _ bool) {
	c.upsert(obj)
}

// OnUpdate replaces the projected item when its projected fields changed.
func (c *workspaceCache) OnUpdate(_, newObj any) {
	c.upsert(newObj)
}

// OnDelete removes the projected item. Handles tombstones for objects whose
// last state is unknown (e.g. after a watch reconnection).
func (c *workspaceCache) OnDelete(obj any) {
	key, err := toolscache.DeletionHandlingMetaNamespaceKeyFunc(obj)
	if err != nil {
		log.Printf("Workspace cache: could not derive key for deleted object: %v", err)
		return
	}
	c.mu.Lock()
	prev, exists := c.pending[key]
	if !exists {
		c.mu.Unlock()
		return
	}
	delete(c.pending, key)
	c.mu.Unlock()

	c.notify(key, workspaceEvent{Item: prev, Deleted: true})
	c.scheduleRebuild()
}

func workspaceItemsEqual(a, b workspaceItem) bool {
	if a.UserID != b.UserID ||
		a.Name != b.Name ||
		a.Namespace != b.Namespace ||
		a.OA != b.OA ||
		a.Phase != b.Phase ||
		a.URL != b.URL ||
		a.Image != b.Image ||
		a.CPU != b.CPU ||
		a.Memory != b.Memory ||
		a.Endpoint != b.Endpoint ||
		a.HealthPath != b.HealthPath ||
		a.Stopped != b.Stopped ||
		a.Deleting != b.Deleting {
		return false
	}
	if a.StartedAt == nil && b.StartedAt == nil {
		return true
	}
	if a.StartedAt == nil || b.StartedAt == nil {
		return false
	}
	return a.StartedAt.Equal(b.StartedAt)
}

func (c *workspaceCache) upsert(obj any) {
	ws, ok := obj.(*aiv1alpha1.Workspace)
	if !ok || ws == nil {
		return
	}
	key := ws.Namespace + "/" + ws.Name
	next := toWorkspaceItem(ws)

	c.mu.Lock()
	if prev, exists := c.pending[key]; exists && workspaceItemsEqual(prev, next) {
		c.mu.Unlock()
		return
	}
	c.pending[key] = next
	c.mu.Unlock()

	c.notify(key, workspaceEvent{Item: next})
	c.scheduleRebuild()
}

// scheduleRebuild arms a debounced rebuild if none is pending.
func (c *workspaceCache) scheduleRebuild() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timer != nil {
		return // a rebuild is already scheduled; it will see this change
	}
	c.timer = time.AfterFunc(c.rebuildDelay, c.rebuild)
}

// rebuild materializes a new snapshot from the pending map and publishes it
// atomically. Safe to call directly (initial sync, tests) or via the timer.
func (c *workspaceCache) rebuild() {
	c.mu.Lock()
	c.timer = nil
	items := make([]workspaceItem, 0, len(c.pending))
	for _, it := range c.pending {
		items = append(items, it)
	}
	c.mu.Unlock()

	snap := buildSnapshot(items)
	c.snap.Store(snap)
	c.ready.Store(true)
}

// rebuildNow forces an immediate rebuild, cancelling any pending debounce.
func (c *workspaceCache) rebuildNow() {
	c.mu.Lock()
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.mu.Unlock()
	c.rebuild()
}

// buildSnapshot sorts items, builds filter/phase indexes, and precomputes
// namespace/cluster stats without eagerly marshaling the full 50k JSON array.
func buildSnapshot(items []workspaceItem) *workspaceSnapshot {
	slices.SortStableFunc(items, func(a, b workspaceItem) int {
		if c := strings.Compare(a.Namespace, b.Namespace); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})

	snap := &workspaceSnapshot{
		all:              items,
		byNamespace:      make(map[string][]int32),
		byOwner:          make(map[string][]int32),
		byOA:             make(map[string][]int32),
		byFilter:         make(map[string][]int32, 3),
		byPhase:          make(map[string][]int32, 6),
		statsByNamespace: make(map[string]workspaceStats),
	}
	for i := range snap.all {
		it := &snap.all[i]
		idx := int32(i)
		if it.Namespace != "" {
			snap.byNamespace[it.Namespace] = append(snap.byNamespace[it.Namespace], idx)
		}
		if it.UserID != "" {
			snap.byOwner[it.UserID] = append(snap.byOwner[it.UserID], idx)
		}
		if it.OA != "" {
			snap.byOA[it.OA] = append(snap.byOA[it.OA], idx)
		}

		nsStats := snap.statsByNamespace[it.Namespace]
		nsStats.Total++
		snap.totalStats.Total++

		phaseLower := strings.ToLower(it.Phase)
		if phaseLower != "" {
			snap.byPhase[phaseLower] = append(snap.byPhase[phaseLower], idx)
		}
		switch phaseLower {
		case "running":
			snap.byFilter["running"] = append(snap.byFilter["running"], idx)
			nsStats.Running++
			snap.totalStats.Running++
		case "sleeping", "stopped":
			snap.byFilter["idle"] = append(snap.byFilter["idle"], idx)
			nsStats.Idle++
			snap.totalStats.Idle++
		case "failed":
			snap.byFilter["failed"] = append(snap.byFilter["failed"], idx)
			nsStats.Failed++
			snap.totalStats.Failed++
		}
		if it.Namespace != "" {
			snap.statsByNamespace[it.Namespace] = nsStats
		}
	}
	return snap
}

func normalizePhaseFilter(raw string) string {
	f := strings.ToLower(strings.TrimSpace(raw))
	if f == "all" {
		return ""
	}
	return f
}

func matchesPhaseFilter(phase, filterLower string) bool {
	if filterLower == "" {
		return true
	}
	p := strings.ToLower(phase)
	switch filterLower {
	case "running":
		return p == "running"
	case "idle":
		return p == "sleeping" || p == "stopped"
	case "failed":
		return p == "failed"
	default:
		return p == filterLower
	}
}

// containsFoldASCII performs a zero-allocation case-insensitive substring check
// for ASCII inputs, falling back to strings.ToLower for non-ASCII UTF-8.
func containsFoldASCII(haystack, needleLower string) bool {
	if needleLower == "" {
		return true
	}
	if len(haystack) < len(needleLower) {
		return false
	}
	for i := 0; i < len(needleLower); i++ {
		if needleLower[i] >= 0x80 {
			return strings.Contains(strings.ToLower(haystack), needleLower)
		}
	}
	for i := 0; i < len(haystack); i++ {
		if haystack[i] >= 0x80 {
			return strings.Contains(strings.ToLower(haystack), needleLower)
		}
	}
	limit := len(haystack) - len(needleLower)
	first := needleLower[0]
	for i := 0; i <= limit; i++ {
		c := haystack[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != first {
			continue
		}
		matched := true
		for j := 1; j < len(needleLower); j++ {
			hc := haystack[i+j]
			if hc >= 'A' && hc <= 'Z' {
				hc += 'a' - 'A'
			}
			if hc != needleLower[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func matchesSearch(it *workspaceItem, searchLower string) bool {
	if searchLower == "" {
		return true
	}
	return containsFoldASCII(it.UserID, searchLower) ||
		containsFoldASCII(it.OA, searchLower) ||
		containsFoldASCII(it.Name, searchLower) ||
		containsFoldASCII(it.Image, searchLower) ||
		containsFoldASCII(it.Namespace, searchLower)
}

// selectCandidates picks the smallest pre-indexed offset slice matching the
// supplied filters. Returns (nil, 0, true) when no indexed filter is active,
// or (nil, 0, false) when a known indexed filter matches zero items.
func (s *workspaceSnapshot) selectCandidates(namespace, owner, oa, phaseFilter string) (candidates []int32, filterCount int, possible bool) {
	if !isAllNamespaceSentinel(namespace) {
		list, ok := s.byNamespace[namespace]
		if !ok {
			return nil, 0, false
		}
		candidates = list
		filterCount++
	}
	if owner != "" {
		list, ok := s.byOwner[owner]
		if !ok {
			return nil, 0, false
		}
		if candidates == nil || len(list) < len(candidates) {
			candidates = list
		}
		filterCount++
	}
	if oa != "" {
		list, ok := s.byOA[oa]
		if !ok {
			return nil, 0, false
		}
		if candidates == nil || len(list) < len(candidates) {
			candidates = list
		}
		filterCount++
	}
	if phaseFilter != "" {
		var list []int32
		var ok bool
		switch phaseFilter {
		case "running", "idle", "failed":
			list, ok = s.byFilter[phaseFilter]
		default:
			list, ok = s.byPhase[phaseFilter]
		}
		if !ok || len(list) == 0 {
			return nil, 0, false
		}
		if candidates == nil || len(list) < len(candidates) {
			candidates = list
		}
		filterCount++
	}
	return candidates, filterCount, true
}

// matchOffsets returns the offsets into `all` matching namespace, owner, and OA.
func (s *workspaceSnapshot) matchOffsets(namespace, owner, oa string) []int32 {
	return s.matchOffsetsFiltered(namespace, owner, oa, "", "")
}

// matchOffsetsFiltered returns the offsets into `all` matching every filter,
// preserving the canonical sorted order.
func (s *workspaceSnapshot) matchOffsetsFiltered(namespace, owner, oa, phaseFilter, search string) []int32 {
	phaseFilter = normalizePhaseFilter(phaseFilter)
	searchLower := strings.ToLower(strings.TrimSpace(search))

	candidates, filterCount, possible := s.selectCandidates(namespace, owner, oa, phaseFilter)
	if !possible {
		return nil
	}

	namespaceRestricted := !isAllNamespaceSentinel(namespace)
	matches := func(it *workspaceItem) bool {
		if namespaceRestricted && it.Namespace != namespace {
			return false
		}
		if owner != "" && it.UserID != owner {
			return false
		}
		if oa != "" && it.OA != oa {
			return false
		}
		if phaseFilter != "" && !matchesPhaseFilter(it.Phase, phaseFilter) {
			return false
		}
		if searchLower != "" && !matchesSearch(it, searchLower) {
			return false
		}
		return true
	}

	if candidates == nil {
		result := make([]int32, 0, len(s.all))
		for i := range s.all {
			if matches(&s.all[i]) {
				result = append(result, int32(i))
			}
		}
		return result
	}

	if filterCount == 1 && searchLower == "" {
		result := make([]int32, len(candidates))
		copy(result, candidates)
		return result
	}

	result := make([]int32, 0, len(candidates))
	for _, i := range candidates {
		if matches(&s.all[i]) {
			result = append(result, i)
		}
	}
	return result
}

// queryPage returns a single sorted page window and total match count without
// allocating an intermediate offset slice over all matching workspaces.
func (s *workspaceSnapshot) queryPage(namespace, owner, oa, phaseFilter, search string, page, pageSize int) ([]workspaceItem, int) {
	phaseFilter = normalizePhaseFilter(phaseFilter)
	searchLower := strings.ToLower(strings.TrimSpace(search))

	candidates, filterCount, possible := s.selectCandidates(namespace, owner, oa, phaseFilter)
	if !possible {
		return []workspaceItem{}, 0
	}

	start := max((page-1)*pageSize, 0)
	endLimit := start + pageSize

	// Fast path 1: no filters at all — direct O(pageSize) slice window.
	if candidates == nil && searchLower == "" {
		total := len(s.all)
		if start >= total {
			return []workspaceItem{}, total
		}
		end := min(endLimit, total)
		items := make([]workspaceItem, end-start)
		copy(items, s.all[start:end])
		return items, total
	}

	// Fast path 2: single indexed filter and no keyword search — O(pageSize).
	if filterCount == 1 && searchLower == "" {
		total := len(candidates)
		if start >= total {
			return []workspaceItem{}, total
		}
		end := min(endLimit, total)
		items := make([]workspaceItem, 0, end-start)
		for _, idx := range candidates[start:end] {
			items = append(items, s.all[idx])
		}
		return items, total
	}

	namespaceRestricted := !isAllNamespaceSentinel(namespace)
	matches := func(it *workspaceItem) bool {
		if namespaceRestricted && it.Namespace != namespace {
			return false
		}
		if owner != "" && it.UserID != owner {
			return false
		}
		if oa != "" && it.OA != oa {
			return false
		}
		if phaseFilter != "" && !matchesPhaseFilter(it.Phase, phaseFilter) {
			return false
		}
		if searchLower != "" && !matchesSearch(it, searchLower) {
			return false
		}
		return true
	}

	items := make([]workspaceItem, 0, min(pageSize, 64))
	total := 0
	if candidates == nil {
		for i := range s.all {
			if !matches(&s.all[i]) {
				continue
			}
			if total >= start && total < endLimit {
				items = append(items, s.all[i])
			}
			total++
		}
		return items, total
	}

	for _, idx := range candidates {
		if !matches(&s.all[idx]) {
			continue
		}
		if total >= start && total < endLimit {
			items = append(items, s.all[idx])
		}
		total++
	}
	return items, total
}

// isAllNamespaceSentinel reports whether a namespace filter means "no restriction".
func isAllNamespaceSentinel(namespace string) bool {
	switch namespace {
	case "", "all", "*", "_all":
		return true
	default:
		return false
	}
}

// namespaceOffsets resolves a namespace filter to candidate offsets.
// Returns ok=false when the namespace is known to have no workspaces.
// A nil slice with ok=true means "no namespace restriction".
func (s *workspaceSnapshot) namespaceOffsets(namespace string) (offsets []int32, ok bool) {
	if isAllNamespaceSentinel(namespace) {
		return nil, true
	}
	list, exists := s.byNamespace[namespace]
	if !exists {
		return nil, false
	}
	return list, true
}

// toWorkspaceItem projects a Workspace CR into the response DTO. Only reads
// the shared informer object — never mutates or retains it.
func toWorkspaceItem(ws *aiv1alpha1.Workspace) workspaceItem {
	var startedAt *metav1.Time
	if ws.Status.StartedAt != nil {
		t := *ws.Status.StartedAt
		startedAt = &t
	}
	return workspaceItem{
		UserID:    ws.Spec.Owner,
		Name:      ws.Name,
		Namespace: ws.Namespace,
		OA:        getOAFromWorkspace(ws),
		Phase:     string(ws.Status.Phase),
		URL:       getWorkspaceURL(ws.Spec.Owner, ws.Name, ws.Status.Endpoint),
		Image:     ws.Spec.Runtime.Image,
		CPU:       ws.Spec.Runtime.CPU,
		Memory:    ws.Spec.Runtime.Memory,
		StartedAt: startedAt,
		// Internal probe inputs (never serialized to clients).
		Endpoint:   ws.Status.Endpoint,
		HealthPath: ws.Spec.Runtime.HealthPath,
		Stopped:    ws.Spec.Stopped,
		Deleting:   !ws.DeletionTimestamp.IsZero(),
	}
}

// stripWorkspaceForCache trims heavy CR fields (managedFields, annotations,
// mounts, scripts, initContainers, unused env vars) before storing objects in
// the informer cache so 50,000 Workspace CRs occupy minimal heap.
func stripWorkspaceForCache(obj any) (any, error) {
	ws, ok := obj.(*aiv1alpha1.Workspace)
	if !ok || ws == nil {
		if m, ok := obj.(metav1.Object); ok {
			m.SetManagedFields(nil)
		}
		return obj, nil
	}

	ws.ManagedFields = nil
	ws.Annotations = nil

	if len(ws.Labels) > 0 {
		if oa, ok := ws.Labels["oa"]; ok && oa != "" {
			ws.Labels = map[string]string{"oa": oa}
		} else {
			ws.Labels = nil
		}
	}

	var keptEnv []aiv1alpha1.EnvVar
	if ws.Labels["oa"] == "" && len(ws.Spec.Runtime.Env) > 0 {
		for _, env := range ws.Spec.Runtime.Env {
			if strings.EqualFold(env.Name, "OA") && strings.TrimSpace(env.Value) != "" {
				keptEnv = []aiv1alpha1.EnvVar{{Name: env.Name, Value: strings.TrimSpace(env.Value)}}
				break
			}
		}
	}

	ws.Spec.Runtime.Env = keptEnv
	ws.Spec.Runtime.PostStartScript = ""
	ws.Spec.Runtime.Command = nil
	ws.Spec.Runtime.Args = nil
	ws.Spec.Runtime.VolumeMounts = nil
	ws.Spec.Runtime.InitContainers = nil
	ws.Spec.SharedVolumeMounts = nil
	ws.Spec.ConfigMapVolumeMounts = nil
	ws.Spec.NetworkPolicy = nil
	ws.Spec.Storage = aiv1alpha1.StorageSpec{}
	return ws, nil
}

// startWorkspaceCache builds the informer-backed cache: it registers the event
// handler before the initial LIST so no object is missed, starts the shared
// informer (paginated LIST + WATCH handled by the informer — the API server
// process itself never issues full unpaginated Lists) and returns once the
// initial LIST has been materialized. The informers keep running in the
// background until ctx is cancelled.
const workspaceCacheResyncPeriod = 15 * time.Minute

func startWorkspaceCache(ctx context.Context, cfg *rest.Config, scheme *runtime.Scheme) (*workspaceCache, error) {
	// Periodic resync acts as a self-healing safety net; 15m avoids frequent
	// 50,000-object callbacks while upsert skips unchanged items.
	resync := workspaceCacheResyncPeriod
	crCache, err := cache.New(cfg, cache.Options{
		Scheme:           scheme,
		SyncPeriod:       &resync,
		DefaultTransform: stripWorkspaceForCache,
		// Only watch the Workspace type: bounds informer memory to what the
		// API server actually serves.
		ByObject: map[client.Object]cache.ByObject{
			&aiv1alpha1.Workspace{}: {},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create informer cache: %w", err)
	}

	// GetInformer before Start creates (but does not run) the informer, so the
	// event handler below is registered before the initial LIST begins.
	informer, err := crCache.GetInformer(ctx, &aiv1alpha1.Workspace{})
	if err != nil {
		return nil, fmt.Errorf("failed to get Workspace informer: %w", err)
	}

	wc := newWorkspaceCache()
	if _, err := informer.AddEventHandler(wc); err != nil {
		return nil, fmt.Errorf("failed to register Workspace event handler: %w", err)
	}

	// cache.Cache.Start blocks until ctx is cancelled — it runs the informers
	// for the lifetime of the process, so it must not be called synchronously
	// here. Wait for the initial LIST separately; select on both so a startup
	// failure surfaces as an error instead of hanging until shutdown.
	startErr := make(chan error, 1)
	go func() {
		if err := crCache.Start(ctx); err != nil && ctx.Err() == nil {
			startErr <- fmt.Errorf("informer cache stopped unexpectedly: %w", err)
		}
	}()
	synced := make(chan bool, 1)
	go func() { synced <- crCache.WaitForCacheSync(ctx) }()
	select {
	case err := <-startErr:
		return nil, err
	case ok := <-synced:
		if !ok {
			return nil, errors.New("informer cache failed to sync")
		}
	}

	// Deterministic initial snapshot; from here on rebuilds are event-driven.
	wc.rebuildNow()
	return wc, nil
}

// cacheRebuildDelay returns the event→rebuild debounce window.
func cacheRebuildDelay() time.Duration {
	if raw := os.Getenv("WORKSPACE_CACHE_REBUILD_MS"); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms >= 0 {
			return time.Duration(ms) * time.Millisecond
		}
		log.Printf("Invalid WORKSPACE_CACHE_REBUILD_MS %q, using default", raw)
	}
	return 500 * time.Millisecond
}
