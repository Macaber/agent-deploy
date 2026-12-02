package main

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"

	aiv1alpha1 "github.com/example/workspace-operator/api/v1alpha1"
)

func TestWorkspaceNameFromHost(t *testing.T) {
	table := &RouteTable{domain: "bocomcode"}
	cases := map[string]struct {
		host string
		name string
		ok   bool
	}{
		"plain":                 {host: "ws-u1.bocomcode", name: "ws-u1", ok: true},
		"case insensitive":      {host: "WS-U1.BocomCode", name: "ws-u1", ok: true},
		"with port":             {host: "ws-u1.bocomcode:8080", name: "ws-u1", ok: true},
		"trailing dot":          {host: "ws-u1.bocomcode.", name: "ws-u1", ok: true},
		"multi-label subdomain": {host: "launcher.workspace.bocomcode"},
		"other domain":          {host: "ws-u1.example.com"},
		"bare domain":           {host: "bocomcode"},
		"empty":                 {host: ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, ok := table.WorkspaceNameFromHost(tc.host)
			if ok != tc.ok || got != tc.name {
				t.Fatalf("WorkspaceNameFromHost(%q) = (%q, %v), want (%q, %v)", tc.host, got, ok, tc.name, tc.ok)
			}
		})
	}
}

func testWorkspace(ns, name, owner string) *aiv1alpha1.Workspace {
	return &aiv1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{"oa": "oa-" + owner}},
		Spec:       aiv1alpha1.WorkspaceSpec{Owner: owner, Runtime: aiv1alpha1.RuntimeSpec{Image: "nginx"}},
		Status:     aiv1alpha1.WorkspaceStatus{Phase: aiv1alpha1.WorkspaceRunning},
	}
}

func boolPtr(b bool) *bool { return &b }

func testSlice(ns, wsName, sliceName string, eps ...discoveryv1.Endpoint) *discoveryv1.EndpointSlice {
	httpName, tcp := "http", corev1.ProtocolTCP
	port := int32(3001)
	return &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sliceName,
			Namespace: ns,
			Labels: map[string]string{
				"app":                        "workspace",
				"kubernetes.io/service-name": wsName + "-svc",
			},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints:   eps,
		Ports:       []discoveryv1.EndpointPort{{Name: &httpName, Port: &port, Protocol: &tcp}},
	}
}

func endpoint(ip, uid string, ready, terminating *bool) discoveryv1.Endpoint {
	return discoveryv1.Endpoint{
		Addresses:  []string{ip},
		Conditions: discoveryv1.EndpointConditions{Ready: ready, Terminating: terminating},
		TargetRef:  &corev1.ObjectReference{Kind: "Pod", Name: "p-" + uid, UID: ktypes.UID(uid)},
	}
}

func TestEndpointSliceSourceLifecycle(t *testing.T) {
	s := newRouteStore("bocomcode", "bocomwork", time.Hour, NewMetrics())
	s.UpsertWorkspaceAny(testWorkspace("bocomwork", "ws-u1", "u1"))
	s.rebuild()

	// Workspace exists, no backend yet (sleeping / starting): 503, not 404.
	entry, reason := s.Table().LookupHost("ws-u1.bocomcode")
	if entry == nil || reason != reasonBackendNotReady {
		t.Fatalf("before slice: got (%v, %q), want backend-not-ready", entry, reason)
	}

	// Ready endpoint: routed to the Pod IP and the named "http" port.
	s.UpsertSliceAny(testSlice("bocomwork", "ws-u1", "ws-u1-svc-a", endpoint("10.244.1.2", "uid-1", boolPtr(true), boolPtr(false))))
	s.rebuild()
	entry, reason = s.Table().LookupHost("ws-u1.bocomcode")
	if reason != reasonOK || entry == nil || entry.TargetIP != "10.244.1.2" || entry.TargetPort != 3001 || entry.PodUID != "uid-1" || entry.Owner != "u1" {
		t.Fatalf("ready slice: got (%+v, %q)", entry, reason)
	}

	// Endpoint becomes terminating: immediately not routable.
	s.UpsertSliceAny(testSlice("bocomwork", "ws-u1", "ws-u1-svc-a", endpoint("10.244.1.2", "uid-1", boolPtr(true), boolPtr(true))))
	s.rebuild()
	if _, reason = s.Table().LookupHost("ws-u1.bocomcode"); reason != reasonBackendNotReady {
		t.Fatalf("terminating endpoint: got %q, want backend-not-ready", reason)
	}

	// Empty slice (scaled to zero) and slice deletion both drop the backend.
	s.UpsertSliceAny(testSlice("bocomwork", "ws-u1", "ws-u1-svc-a"))
	s.rebuild()
	if _, reason = s.Table().LookupHost("ws-u1.bocomcode"); reason != reasonBackendNotReady {
		t.Fatalf("empty slice: got %q, want backend-not-ready", reason)
	}
	s.DeleteSliceAny(testSlice("bocomwork", "ws-u1", "ws-u1-svc-a"))
	s.rebuild()
	if _, reason = s.Table().LookupHost("ws-u1.bocomcode"); reason != reasonBackendNotReady {
		t.Fatalf("deleted slice: got %q, want backend-not-ready", reason)
	}

	// Unknown Workspace is 404; deleting Workspace is 404 too.
	if _, reason = s.Table().LookupHost("ws-nope.bocomcode"); reason != reasonRouteNotFound {
		t.Fatalf("unknown host: got %q, want route-not-found", reason)
	}
	s.DeleteWorkspaceAny(testWorkspace("bocomwork", "ws-u1", "u1"))
	s.rebuild()
	if _, reason = s.Table().LookupHost("ws-u1.bocomcode"); reason != reasonRouteNotFound {
		t.Fatalf("deleted workspace: got %q, want route-not-found", reason)
	}

	// Slices of unrelated Services are ignored.
	s.UpsertWorkspaceAny(testWorkspace("bocomwork", "ws-u2", "u2"))
	other := testSlice("bocomwork", "ws-u2", "other", endpoint("10.244.1.9", "uid-9", boolPtr(true), nil))
	other.Labels["app"] = "api-server"
	s.UpsertSliceAny(other)
	s.rebuild()
	if _, reason = s.Table().LookupHost("ws-u2.bocomcode"); reason != reasonBackendNotReady {
		t.Fatalf("unrelated slice: got %q, want backend-not-ready", reason)
	}
}

func TestHostAmbiguityResolvedByDefaultNamespace(t *testing.T) {
	s := newRouteStore("bocomcode", "bocomwork", time.Hour, NewMetrics())
	s.UpsertWorkspaceAny(testWorkspace("ns-a", "ws-dup", "a"))
	s.rebuild()
	if e, reason := s.Table().LookupHost("ws-dup.bocomcode"); reason != reasonBackendNotReady || e == nil || e.Namespace != "ns-a" {
		t.Fatalf("single namespace (no backend yet): got (%+v, %q)", e, reason)
	}

	s.UpsertWorkspaceAny(testWorkspace("ns-b", "ws-dup", "b"))
	s.rebuild()
	if e, reason := s.Table().LookupHost("ws-dup.bocomcode"); e != nil || reason != reasonHostAmbiguous {
		t.Fatalf("two non-default namespaces: got (%+v, %q), want host-ambiguous", e, reason)
	}
	if s.Table().AmbiguousNames() != 1 {
		t.Fatalf("AmbiguousNames = %d, want 1", s.Table().AmbiguousNames())
	}
	// Still addressable by key for diagnostics.
	if e, ok := s.Table().LookupKey("ns-a/ws-dup"); !ok || e == nil {
		t.Fatal("ns-a/ws-dup should remain in byKey")
	}

	s.UpsertWorkspaceAny(testWorkspace("bocomwork", "ws-dup", "default"))
	s.rebuild()
	if e, reason := s.Table().LookupHost("ws-dup.bocomcode"); reason != reasonBackendNotReady || e == nil || e.Namespace != "bocomwork" {
		t.Fatalf("default namespace wins: got (%+v, %q)", e, reason)
	}
	if s.Table().AmbiguousNames() != 0 {
		t.Fatalf("AmbiguousNames = %d, want 0", s.Table().AmbiguousNames())
	}
}

// rebuild iterates a Go map, so the insertion order of the namespaces is
// random. The default-namespace rule must hold for every order.
func TestAmbiguityResolutionIsOrderIndependent(t *testing.T) {
	s := newRouteStore("bocomcode", "bocomwork", time.Hour, NewMetrics())
	for _, ns := range []string{"ns-a", "ns-b", "ns-c", "bocomwork"} {
		s.UpsertWorkspaceAny(testWorkspace(ns, "ws-dup", ns))
	}
	for i := 0; i < 300; i++ {
		s.rebuild()
		e, reason := s.Table().LookupHost("ws-dup.bocomcode")
		if reason != reasonBackendNotReady || e == nil || e.Namespace != "bocomwork" {
			t.Fatalf("iteration %d: default namespace must always win, got (%+v, %q)", i, e, reason)
		}
		if s.Table().AmbiguousNames() != 0 || s.Table().Len() != 4 {
			t.Fatalf("iteration %d: ambiguous=%d len=%d, want 0/4", i, s.Table().AmbiguousNames(), s.Table().Len())
		}
	}

	// Once the default-namespace copy disappears, three non-default copies are
	// not routable by host regardless of order.
	s.DeleteWorkspaceAny(testWorkspace("bocomwork", "ws-dup", "bocomwork"))
	for i := 0; i < 300; i++ {
		s.rebuild()
		if e, reason := s.Table().LookupHost("ws-dup.bocomcode"); e != nil || reason != reasonHostAmbiguous {
			t.Fatalf("iteration %d: got (%+v, %q), want host-ambiguous", i, e, reason)
		}
	}
}

func TestPodSourcePrefersNewestReadyAndGuardsIPReuse(t *testing.T) {
	s := newRouteStore("bocomcode", "bocomwork", time.Hour, NewMetrics())
	s.UpsertWorkspaceAny(testWorkspace("bocomwork", "ws-a", "a"))
	s.UpsertWorkspaceAny(testWorkspace("bocomwork", "ws-b", "b"))
	s.rebuild()
	if e, _ := s.Table().LookupHost("ws-a.bocomcode"); e == nil || e.Ready || e.TargetPort != 80 {
		t.Fatalf("nginx workspace without pod: got %+v, want not ready with port 80", e)
	}

	older := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := older.Add(time.Minute)
	s.UpsertPodAny(testPod("bocomwork", "p-old", "ws-a", "uid-old", "10.244.0.1", older, true, false))
	s.UpsertPodAny(testPod("bocomwork", "p-new", "ws-a", "uid-new", "10.244.0.2", newer, true, false))
	s.rebuild()
	if e, reason := s.Table().LookupHost("ws-a.bocomcode"); reason != reasonOK || e.TargetIP != "10.244.0.2" || e.PodUID != "uid-new" {
		t.Fatalf("newest ready pod should win: got (%+v, %q)", e, reason)
	}

	// A newer Pod of ANOTHER Workspace reuses 10.244.0.2: the old owner loses it.
	s.UpsertPodAny(testPod("bocomwork", "p-b", "ws-b", "uid-b", "10.244.0.2", newer.Add(time.Minute), true, false))
	s.rebuild()
	if e, reason := s.Table().LookupHost("ws-a.bocomcode"); reason != reasonBackendNotReady || e.TargetIP != "" {
		t.Fatalf("stale IP owner must not be routed: got (%+v, %q)", e, reason)
	}
	if e, reason := s.Table().LookupHost("ws-b.bocomcode"); reason != reasonOK || e.TargetIP != "10.244.0.2" {
		t.Fatalf("IP reuse winner: got (%+v, %q)", e, reason)
	}

	// Terminating Pod is dropped at once; unready Pod is never routed.
	s.UpsertPodAny(testPod("bocomwork", "p-b", "ws-b", "uid-b", "10.244.0.2", newer.Add(time.Minute), true, true))
	s.rebuild()
	if _, reason := s.Table().LookupHost("ws-b.bocomcode"); reason != reasonBackendNotReady {
		t.Fatalf("terminating pod: got %q", reason)
	}
	s.UpsertPodAny(testPod("bocomwork", "p-c", "ws-b", "uid-c", "10.244.0.3", newer.Add(2*time.Minute), false, false))
	s.rebuild()
	if _, reason := s.Table().LookupHost("ws-b.bocomcode"); reason != reasonBackendNotReady {
		t.Fatalf("unready pod: got %q", reason)
	}
}

func testPod(ns, name, wsName, uid, ip string, created time.Time, ready, deleting bool) *corev1.Pod {
	cond := corev1.ConditionFalse
	if ready {
		cond = corev1.ConditionTrue
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         ns,
			UID:               ktypes.UID(uid),
			CreationTimestamp: metav1.NewTime(created),
			Labels:            map[string]string{"app": "workspace", "workspace": wsName},
		},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			PodIP:      ip,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: cond}},
		},
	}
	if deleting {
		ts := metav1.NewTime(created.Add(time.Hour))
		pod.DeletionTimestamp = &ts
	}
	return pod
}

func TestRunCoalescesEventsIntoOneRebuild(t *testing.T) {
	m := NewMetrics()
	s := newRouteStore("bocomcode", "bocomwork", 20*time.Millisecond, m)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	for i := 0; i < 50; i++ {
		s.UpsertWorkspaceAny(testWorkspace("bocomwork", "ws-"+string(rune('a'+i%26))+string(rune('a'+i/26)), "u"))
	}
	deadline := time.Now().Add(2 * time.Second)
	for s.Table().Len() < 50 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := s.Table().Len(); got != 50 {
		t.Fatalf("route table has %d entries, want 50", got)
	}
	// 50 events within the 20ms window must not produce 50 rebuilds.
	if n := testutil.ToFloat64(m.rebuilds); n == 0 || n > 10 {
		t.Fatalf("rebuilds = %v, want a small coalesced number", n)
	}
}

func TestNoOpUpdatesSkipRebuildAndAvoidEmptySliceMapLeak(t *testing.T) {
	m := NewMetrics()
	s := newRouteStore("bocomcode", "bocomwork", time.Hour, m)

	ws := testWorkspace("bocomwork", "ws-u1", "u1")
	s.UpsertWorkspaceAny(ws)
	// Drain initial dirty signal.
	select {
	case <-s.dirty:
	default:
		t.Fatal("expected initial Workspace upsert to mark store dirty")
	}

	// Changing only status fields (e.g. Phase / LastActiveTime) must not re-dirty.
	wsCopy := ws.DeepCopy()
	wsCopy.Status.Phase = aiv1alpha1.WorkspaceSleeping
	now := metav1.Now()
	wsCopy.Status.LastActiveTime = &now
	s.UpsertWorkspaceAny(wsCopy)
	select {
	case <-s.dirty:
		t.Fatal("no-op Workspace status update must not mark store dirty")
	default:
	}

	// Empty sleeping EndpointSlice must neither dirty the store nor leak an empty map.
	s.UpsertSliceAny(testSlice("bocomwork", "ws-u1", "ws-u1-svc-empty"))
	select {
	case <-s.dirty:
		t.Fatal("empty EndpointSlice for workspace without backend must not mark store dirty")
	default:
	}
	s.mu.Lock()
	sliceKeys := len(s.slices)
	s.mu.Unlock()
	if sliceKeys != 0 {
		t.Fatalf("s.slices leaked %d empty entries, want 0", sliceKeys)
	}

	// Ready EndpointSlice marks dirty once; resync with identical slice is a no-op.
	readySlice := testSlice("bocomwork", "ws-u1", "ws-u1-svc-a", endpoint("10.244.1.2", "uid-1", boolPtr(true), boolPtr(false)))
	s.UpsertSliceAny(readySlice)
	select {
	case <-s.dirty:
	default:
		t.Fatal("ready EndpointSlice must mark store dirty")
	}
	s.UpsertSliceAny(readySlice.DeepCopy())
	select {
	case <-s.dirty:
		t.Fatal("identical EndpointSlice resync must not mark store dirty")
	default:
	}

	// Scaling to zero cleans up the per-workspace map in s.slices completely.
	s.UpsertSliceAny(testSlice("bocomwork", "ws-u1", "ws-u1-svc-a"))
	select {
	case <-s.dirty:
	default:
		t.Fatal("removing ready endpoint must mark store dirty")
	}
	s.mu.Lock()
	sliceKeys = len(s.slices)
	s.mu.Unlock()
	if sliceKeys != 0 {
		t.Fatalf("s.slices retained %d entries after scale-to-zero, want 0", sliceKeys)
	}
}

func TestPodSourceDefersRebuildUntilCoalescedRebuild(t *testing.T) {
	m := NewMetrics()
	s := newRouteStore("bocomcode", "bocomwork", time.Hour, m)
	s.UpsertWorkspaceAny(testWorkspace("bocomwork", "ws-a", "a"))

	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p1 := testPod("bocomwork", "p-1", "ws-a", "uid-1", "10.244.0.1", ts, true, false)
	p2 := testPod("bocomwork", "p-2", "ws-a", "uid-2", "10.244.0.2", ts, true, false)
	s.UpsertPodAny(p1)
	s.UpsertPodAny(p2)

	// UpsertPodAny must not rebuild s.backends inline (prevents O(N^2) startup/resync).
	s.mu.Lock()
	dirty := s.podsDirty
	backendsBefore := len(s.backends)
	s.mu.Unlock()
	if !dirty || backendsBefore != 0 {
		t.Fatalf("before rebuild: podsDirty=%v len(backends)=%d, want true/0", dirty, backendsBefore)
	}

	// Resync with identical Pod must not mark dirty again after draining.
	select {
	case <-s.dirty:
	default:
	}
	s.UpsertPodAny(p2.DeepCopy())
	select {
	case <-s.dirty:
		t.Fatal("identical Pod resync must not mark store dirty")
	default:
	}

	// Coalesced rebuild computes backends once and tie-breaks equal timestamps by UID.
	s.rebuild()
	s.mu.Lock()
	dirtyAfter := s.podsDirty
	s.mu.Unlock()
	if dirtyAfter {
		t.Fatal("podsDirty must be cleared by rebuild")
	}
	entry, reason := s.Table().LookupHost("ws-a.bocomcode")
	if reason != reasonOK || entry == nil || entry.PodUID != "uid-2" || entry.TargetIP != "10.244.0.2" {
		t.Fatalf("after rebuild: got (%+v, %q), want uid-2/10.244.0.2", entry, reason)
	}
	if got := testutil.ToFloat64(m.routeEntries.WithLabelValues("ready")); got != 1 {
		t.Fatalf("ready gauge = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.routeEntries.WithLabelValues("not_ready")); got != 0 {
		t.Fatalf("not_ready gauge = %v, want 0", got)
	}
}
