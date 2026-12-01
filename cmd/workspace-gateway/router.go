package main

import (
	"context"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	toolscache "k8s.io/client-go/tools/cache"

	aiv1alpha1 "github.com/example/workspace-operator/api/v1alpha1"
)

// Decision reasons. They are returned to clients in the X-Gateway-Reason
// header and exported to Prometheus as the requests_total{reason} label.
const (
	reasonOK              = "ok"
	reasonHostMismatch    = "host-not-workspace"
	reasonRouteNotFound   = "route-not-found"
	reasonHostAmbiguous   = "host-ambiguous"
	reasonBackendNotReady = "backend-not-ready"
	reasonOwnerMismatch   = "owner-mismatch"
	reasonTargetBlocked   = "target-not-allowed"
	reasonConnLimit       = "ws-conn-limit"
	reasonUpstreamError   = "upstream-error"
	reasonBodyTooLarge    = "body-too-large"
	reasonClientClosed    = "client-closed"
)

const (
	workspaceAppLabel         = "app"
	workspaceAppValue         = "workspace"
	workspaceNameLabel        = "workspace"
	endpointSliceServiceLabel = "kubernetes.io/service-name"
	workspaceServiceSuffix    = "-svc"
	httpPortName              = "http"
)

// RouteEntry is the immutable per-Workspace routing record published in a
// RouteTable snapshot. Request handling only reads it.
type RouteEntry struct {
	Namespace     string
	WorkspaceName string
	Owner         string
	OA            string
	TargetIP      string
	TargetPort    int32
	PodUID        string
	Ready         bool
}

// Key returns the "namespace/name" index key of the Workspace.
func (e *RouteEntry) Key() string { return e.Namespace + "/" + e.WorkspaceName }

// RouteTable is an immutable snapshot of the routing index. Lookups never take
// locks; a new table replaces the previous one atomically after every rebuild.
type RouteTable struct {
	domain         string
	byHost         map[string]*RouteEntry // lower-cased wsName -> entry
	byKey          map[string]*RouteEntry // namespace/name -> entry
	ambiguousNames map[string]struct{}    // wsName present in several non-default namespaces
}

// LookupHost resolves "<wsName>.<domain>" (optionally with a port) and reports
// the decision reason. A nil entry means the Workspace cannot be routed at all;
// a non-nil entry with reasonBackendNotReady exists but has no Ready backend.
func (t *RouteTable) LookupHost(host string) (*RouteEntry, string) {
	name, ok := t.WorkspaceNameFromHost(host)
	if !ok {
		return nil, reasonHostMismatch
	}
	if entry, ok := t.byHost[name]; ok {
		if !entry.Ready {
			return entry, reasonBackendNotReady
		}
		return entry, reasonOK
	}
	if _, ambiguous := t.ambiguousNames[name]; ambiguous {
		return nil, reasonHostAmbiguous
	}
	return nil, reasonRouteNotFound
}

// WorkspaceNameFromHost strips the port and the domain suffix. Hosts with more
// than one label before the domain (e.g. launcher.workspace.bocomcode when the
// wildcard *.bocomcode routes them to the gateway) are not Workspace names.
func (t *RouteTable) WorkspaceNameFromHost(host string) (string, bool) {
	h := strings.ToLower(strings.TrimSpace(host))
	if i := strings.LastIndex(h, "]"); i >= 0 {
		if len(h) > i+1 && h[i+1] == ':' {
			h = h[:i+1]
		}
	} else if i := strings.LastIndex(h, ":"); i >= 0 && !strings.Contains(h[i+1:], "]") {
		h = h[:i]
	}
	h = strings.TrimSuffix(h, ".")
	suffix := "." + t.domain
	if !strings.HasSuffix(h, suffix) {
		return "", false
	}
	name := h[:len(h)-len(suffix)]
	if name == "" || strings.Contains(name, ".") || strings.Contains(name, "[") {
		return "", false
	}
	return name, true
}

// LookupKey resolves a Workspace by namespace/name regardless of host ambiguity.
func (t *RouteTable) LookupKey(key string) (*RouteEntry, bool) {
	e, ok := t.byKey[key]
	return e, ok
}

// Len returns the number of Workspace entries in the snapshot.
func (t *RouteTable) Len() int { return len(t.byKey) }

// ReadyEntries returns the number of entries that currently have a Ready backend.
func (t *RouteTable) ReadyEntries() int {
	n := 0
	for _, e := range t.byKey {
		if e.Ready {
			n++
		}
	}
	return n
}

// AmbiguousNames returns the number of wsNames that cannot be routed by host.
func (t *RouteTable) AmbiguousNames() int { return len(t.ambiguousNames) }

// workspaceInfo is the stripped Workspace data the router needs.
type workspaceInfo struct {
	name, namespace string
	owner, oa       string
	port            int32 // container port, used when the backend does not carry one
	deleting        bool
}

// backendInfo is the single Ready backend of a Workspace (Workspace = 1 Pod).
type backendInfo struct {
	ip   string
	port int32 // 0 = fall back to the Workspace container port
	uid  string
}

// sliceEndpoint is one endpoint of an EndpointSlice.
type sliceEndpoint struct {
	ip    string
	port  int32
	uid   string
	ready bool
}

type sliceInfo struct {
	endpoints []sliceEndpoint
}

// podInfo is the stripped Pod data used by the "pod" backend source.
type podInfo struct {
	wsKey    string
	uid, ip  string
	ready    bool
	deleting bool
	created  metav1.Time
}

// routeStore owns the mutable indexes fed by informer events and publishes
// immutable RouteTable snapshots. Event handling only updates the indexes and
// marks the store dirty; the actual rebuild is coalesced by Run.
type routeStore struct {
	domain       string
	defaultNS    string
	rebuildDelay time.Duration
	metrics      *Metrics

	mu         sync.Mutex
	workspaces map[string]*workspaceInfo
	backends   map[string]*backendInfo          // ws key -> Ready backend
	slices     map[string]map[string]*sliceInfo // ws key -> slice name -> endpoints (endpointslice source)
	pods       map[string]*podInfo              // ns/pod -> info (pod source)

	dirty  chan struct{}
	table  atomic.Pointer[RouteTable]
	synced atomic.Bool
}

func newRouteStore(domain, defaultNamespace string, rebuildDelay time.Duration, m *Metrics) *routeStore {
	s := &routeStore{
		domain:       strings.ToLower(strings.TrimPrefix(strings.TrimSpace(domain), ".")),
		defaultNS:    defaultNamespace,
		rebuildDelay: rebuildDelay,
		metrics:      m,
		workspaces:   map[string]*workspaceInfo{},
		backends:     map[string]*backendInfo{},
		slices:       map[string]map[string]*sliceInfo{},
		pods:         map[string]*podInfo{},
		dirty:        make(chan struct{}, 1),
	}
	s.table.Store(&RouteTable{domain: s.domain, byHost: map[string]*RouteEntry{}, byKey: map[string]*RouteEntry{}, ambiguousNames: map[string]struct{}{}})
	return s
}

// Table returns the current immutable snapshot.
func (s *routeStore) Table() *RouteTable { return s.table.Load() }

// Synced reports whether the informers finished their initial list.
func (s *routeStore) Synced() bool { return s.synced.Load() }

// SetSynced flips the initial-sync gate. The gateway answers 503 (not 404) for
// every Workspace until the first snapshot is complete, so that readiness and
// route decisions never rely on a partially loaded cache.
func (s *routeStore) SetSynced(v bool) {
	s.synced.Store(v)
	s.metrics.cacheSynced.Set(float64(btoi(v)))
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *routeStore) notify() {
	select {
	case s.dirty <- struct{}{}:
	default:
	}
}

// Run coalesces events into rebuildDelay-sized batches and republishes the
// snapshot. It never extends the window: during an early-morning burst of
// wake-ups events arrive continuously, and route changes must still land.
func (s *routeStore) Run(ctx context.Context) {
	timer := time.NewTimer(s.rebuildDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.dirty:
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(s.rebuildDelay)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		s.rebuild()
	}
}

// ---------------------------------------------------------------- Workspace

// UpsertWorkspaceAny is the informer callback for Workspace add/update.
func (s *routeStore) UpsertWorkspaceAny(obj any) {
	ws, ok := obj.(*aiv1alpha1.Workspace)
	if !ok || ws == nil {
		return
	}
	s.mu.Lock()
	s.workspaces[ws.Namespace+"/"+ws.Name] = &workspaceInfo{
		name:      ws.Name,
		namespace: ws.Namespace,
		owner:     ws.Spec.Owner,
		oa:        ws.Labels["oa"],
		port:      containerPort(ws),
		deleting:  ws.DeletionTimestamp != nil,
	}
	s.mu.Unlock()
	s.notify()
}

// DeleteWorkspaceAny is the informer callback for Workspace deletion.
func (s *routeStore) DeleteWorkspaceAny(obj any) {
	if d, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
		obj = d.Obj
	}
	ws, ok := obj.(*aiv1alpha1.Workspace)
	if !ok || ws == nil {
		return
	}
	key := ws.Namespace + "/" + ws.Name
	s.mu.Lock()
	delete(s.workspaces, key)
	delete(s.backends, key)
	delete(s.slices, key)
	s.mu.Unlock()
	s.notify()
}

// containerPort mirrors the operator's getWorkspaceContainerPort: an explicit
// Spec.Runtime.Port wins, nginx images default to 80, everything else to 8080.
func containerPort(ws *aiv1alpha1.Workspace) int32 {
	if ws.Spec.Runtime.Port != 0 {
		return ws.Spec.Runtime.Port
	}
	if strings.Contains(ws.Spec.Runtime.Image, "nginx") {
		return 80
	}
	return 8080
}

// -------------------------------------------------------------- EndpointSlice

// UpsertSliceAny is the informer callback for EndpointSlice add/update.
func (s *routeStore) UpsertSliceAny(obj any) {
	sl, ok := obj.(*discoveryv1.EndpointSlice)
	if !ok || sl == nil {
		return
	}
	key, ok := workspaceKeyFromSlice(sl)
	if !ok {
		return
	}
	info := &sliceInfo{}
	for i := range sl.Endpoints {
		ep := &sl.Endpoints[i]
		if !endpointReady(ep) {
			continue
		}
		ip := firstIPv4(ep.Addresses)
		if ip == "" {
			continue
		}
		var port int32
		for _, p := range sl.Ports {
			if p.Port != nil && (p.Name == nil || *p.Name == httpPortName || len(sl.Ports) == 1) {
				port = *p.Port
				if p.Name != nil && *p.Name == httpPortName {
					break
				}
			}
		}
		uid := ""
		if ep.TargetRef != nil {
			uid = string(ep.TargetRef.UID)
		}
		info.endpoints = append(info.endpoints, sliceEndpoint{ip: ip, port: port, uid: uid, ready: true})
	}
	s.mu.Lock()
	m := s.slices[key]
	if m == nil {
		m = map[string]*sliceInfo{}
		s.slices[key] = m
	}
	if len(info.endpoints) == 0 {
		// An empty slice (e.g. scaled to zero) must remove the backend.
		delete(m, sl.Name)
	} else {
		m[sl.Name] = info
	}
	s.recomputeFromSlicesLocked(key)
	s.mu.Unlock()
	s.notify()
}

// DeleteSliceAny is the informer callback for EndpointSlice deletion.
func (s *routeStore) DeleteSliceAny(obj any) {
	if d, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
		obj = d.Obj
	}
	sl, ok := obj.(*discoveryv1.EndpointSlice)
	if !ok || sl == nil {
		return
	}
	key, ok := workspaceKeyFromSlice(sl)
	if !ok {
		return
	}
	s.mu.Lock()
	if m := s.slices[key]; m != nil {
		delete(m, sl.Name)
		if len(m) == 0 {
			delete(s.slices, key)
		}
	}
	s.recomputeFromSlicesLocked(key)
	s.mu.Unlock()
	s.notify()
}

func workspaceKeyFromSlice(sl *discoveryv1.EndpointSlice) (string, bool) {
	if sl.Labels[workspaceAppLabel] != workspaceAppValue {
		return "", false
	}
	svc := sl.Labels[endpointSliceServiceLabel]
	if !strings.HasSuffix(svc, workspaceServiceSuffix) {
		return "", false
	}
	return sl.Namespace + "/" + strings.TrimSuffix(svc, workspaceServiceSuffix), true
}

// endpointReady applies the Kubernetes semantics: Ready==nil means ready,
// Terminating==nil means not terminating.
func endpointReady(ep *discoveryv1.Endpoint) bool {
	if ep.Conditions.Ready != nil && !*ep.Conditions.Ready {
		return false
	}
	if ep.Conditions.Terminating != nil && *ep.Conditions.Terminating {
		return false
	}
	return true
}

func firstIPv4(addrs []string) string {
	for _, a := range addrs {
		if ip := net.ParseIP(a); ip != nil && ip.To4() != nil {
			return a
		}
	}
	return ""
}

func (s *routeStore) recomputeFromSlicesLocked(key string) {
	var best *backendInfo
	for _, si := range s.slices[key] {
		for _, ep := range si.endpoints {
			if best == nil || (best.port == 0 && ep.port != 0) {
				best = &backendInfo{ip: ep.ip, port: ep.port, uid: ep.uid}
			}
		}
	}
	if best == nil {
		delete(s.backends, key)
		return
	}
	s.backends[key] = best
}

// ----------------------------------------------------------------------- Pod

// UpsertPodAny is the informer callback for Pod add/update (pod source).
func (s *routeStore) UpsertPodAny(obj any) {
	p, ok := obj.(*corev1.Pod)
	if !ok || p == nil {
		return
	}
	wsName := p.Labels[workspaceNameLabel]
	if wsName == "" || p.Labels[workspaceAppLabel] != workspaceAppValue {
		return
	}
	s.mu.Lock()
	s.pods[p.Namespace+"/"+p.Name] = &podInfo{
		wsKey:    p.Namespace + "/" + wsName,
		uid:      string(p.UID),
		ip:       p.Status.PodIP,
		ready:    p.Status.Phase == corev1.PodRunning && podReady(p),
		deleting: p.DeletionTimestamp != nil,
		created:  p.CreationTimestamp,
	}
	s.rebuildBackendsFromPodsLocked()
	s.mu.Unlock()
	s.notify()
}

// DeletePodAny is the informer callback for Pod deletion (pod source).
func (s *routeStore) DeletePodAny(obj any) {
	if d, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
		obj = d.Obj
	}
	p, ok := obj.(*corev1.Pod)
	if !ok || p == nil {
		return
	}
	s.mu.Lock()
	delete(s.pods, p.Namespace+"/"+p.Name)
	s.rebuildBackendsFromPodsLocked()
	s.mu.Unlock()
	s.notify()
}

func podReady(p *corev1.Pod) bool {
	for i := range p.Status.Conditions {
		if p.Status.Conditions[i].Type == corev1.PodReady {
			return p.Status.Conditions[i].Status == corev1.ConditionTrue
		}
	}
	return false
}

// rebuildBackendsFromPodsLocked picks, per Workspace, the newest Ready and
// non-terminating Pod, then guards against PodIP reuse: when two live Pods
// claim the same IP, only the newest one may be routed.
func (s *routeStore) rebuildBackendsFromPodsLocked() {
	best := map[string]*podInfo{}
	ipOwner := map[string]*podInfo{}
	for _, p := range s.pods {
		if p.deleting || p.ip == "" {
			continue
		}
		if cur := ipOwner[p.ip]; cur == nil || p.created.After(cur.created.Time) {
			ipOwner[p.ip] = p
		}
		if !p.ready {
			continue
		}
		if cur := best[p.wsKey]; cur == nil || p.created.After(cur.created.Time) {
			best[p.wsKey] = p
		}
	}
	s.backends = map[string]*backendInfo{}
	for key, p := range best {
		if ipOwner[p.ip] == p {
			s.backends[key] = &backendInfo{ip: p.ip, uid: p.uid}
		}
	}
}

// -------------------------------------------------------------------- rebuild

// rebuild publishes a new immutable snapshot from the mutable indexes.
func (s *routeStore) rebuild() {
	s.mu.Lock()
	t := &RouteTable{
		domain:         s.domain,
		byHost:         make(map[string]*RouteEntry, len(s.workspaces)),
		byKey:          make(map[string]*RouteEntry, len(s.workspaces)),
		ambiguousNames: map[string]struct{}{},
	}
	claimedBy := map[string]string{} // wsName -> namespace of the entry that claimed the host
	for key, ws := range s.workspaces {
		if ws.deleting {
			continue
		}
		entry := &RouteEntry{
			Namespace:     ws.namespace,
			WorkspaceName: ws.name,
			Owner:         ws.owner,
			OA:            ws.oa,
			TargetPort:    ws.port,
		}
		if b := s.backends[key]; b != nil {
			entry.TargetIP = b.ip
			entry.PodUID = b.uid
			if b.port != 0 {
				entry.TargetPort = b.port
			}
			entry.Ready = true
		}
		t.byKey[key] = entry

		prevNS, claimed := claimedBy[ws.name]
		switch {
		case !claimed:
			claimedBy[ws.name] = ws.namespace
			t.byHost[ws.name] = entry
		case prevNS == ws.namespace:
			// Same object key seen twice: nothing to do.
		case ws.namespace == s.defaultNS:
			// The default namespace always wins over other namespaces.
			claimedBy[ws.name] = ws.namespace
			t.byHost[ws.name] = entry
			delete(t.ambiguousNames, ws.name)
		case prevNS != s.defaultNS:
			// Two non-default namespaces share the name: not routable by host.
			delete(t.byHost, ws.name)
			t.ambiguousNames[ws.name] = struct{}{}
		}
	}
	s.mu.Unlock()

	s.table.Store(t)
	s.metrics.rebuilds.Inc()
	s.metrics.routeEntries.Reset()
	s.metrics.routeEntries.WithLabelValues("ready").Set(float64(t.ReadyEntries()))
	s.metrics.routeEntries.WithLabelValues("not_ready").Set(float64(t.Len() - t.ReadyEntries()))
	s.metrics.ambiguousHosts.Set(float64(t.AmbiguousNames()))
}
