package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	gomemstats "runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	aiv1alpha1 "github.com/example/workspace-operator/api/v1alpha1"
)

type countingClient struct {
	client.Client
	gets    atomic.Int64
	updates atomic.Int64
}

func (c *countingClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	c.gets.Add(1)
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *countingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	c.updates.Add(1)
	return c.Client.Update(ctx, obj, opts...)
}

func new50kWorkspaceCache(tb testing.TB, n int) *workspaceCache {
	tb.Helper()
	wc := newWorkspaceCache()
	wc.rebuildDelay = time.Hour
	phases := []aiv1alpha1.WorkspacePhase{
		aiv1alpha1.WorkspaceRunning,
		aiv1alpha1.WorkspaceSleeping,
		aiv1alpha1.WorkspaceStopped,
		aiv1alpha1.WorkspaceFailed,
		aiv1alpha1.WorkspaceSleeping,
	}
	for i := range n {
		ns := fmt.Sprintf("ns-%d", i%10)
		if i%3 == 0 {
			ns = "bocomwork"
		}
		oa := ""
		if i%2 == 0 {
			oa = fmt.Sprintf("oa%05d", i)
		}
		ws := &aiv1alpha1.Workspace{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("ws-user-%05d", i),
				Namespace: ns,
				Labels:    map[string]string{"oa": oa},
			},
			Spec: aiv1alpha1.WorkspaceSpec{
				Owner: fmt.Sprintf("user-%05d", i),
				Runtime: aiv1alpha1.RuntimeSpec{
					Image:  fmt.Sprintf("registry.example.com/devbox:v%d", i%5),
					CPU:    "2",
					Memory: "4Gi",
				},
			},
			Status: aiv1alpha1.WorkspaceStatus{
				Phase: phases[i%len(phases)],
			},
		}
		_, _ = stripWorkspaceForCache(ws)
		wc.OnAdd(ws, false)
	}
	wc.rebuildNow()
	return wc
}

func TestScaleD_50kListP99AndMemoryStability(t *testing.T) {
	wc := new50kWorkspaceCache(t, 50000)
	if wc.size() != 50000 {
		t.Fatalf("expected 50000 items, got %d", wc.size())
	}
	snap := wc.snapshot()
	if snap.allJSON != nil {
		t.Fatalf("buildSnapshot must not eagerly marshal 50k allJSON")
	}

	listHandler := listWorkspacesHandler(wc)
	statsHandler := workspaceStatsHandler(wc)

	// Measure P99 latency across 1,000 requests at 50,000 scale.
	const sampleReqs = 1000
	durations := make([]time.Duration, sampleReqs)
	for i := range sampleReqs {
		req := httptest.NewRequest(http.MethodGet, "/api/workspaces?namespace=bocomwork&page=1&pageSize=50&filter=running", nil)
		rr := httptest.NewRecorder()
		start := time.Now()
		listHandler(rr, req)
		durations[i] = time.Since(start)
		if rr.Code != http.StatusOK {
			t.Fatalf("unexpected status %d", rr.Code)
		}
	}
	slices.Sort(durations)
	p99 := durations[(sampleReqs*99)/100]
	t.Logf("50k paginated list P99 = %v", p99)
	if p99 >= 20*time.Millisecond {
		t.Errorf("P99 latency %v exceeds 20ms budget", p99)
	}

	// Verify continuous 50,000 requests do not drift heap.
	fire := func(count int) {
		paths := []string{
			"/api/workspaces?page=1&pageSize=50",
			"/api/workspaces?namespace=bocomwork&page=1&pageSize=50",
			"/api/workspaces?namespace=bocomwork&page=2&pageSize=50&filter=idle",
			"/api/workspaces?namespace=bocomwork&page=1&pageSize=50&filter=running",
		}
		for i := range count {
			target := paths[i%len(paths)]
			if i%250 == 0 {
				target = "/api/workspaces?namespace=bocomwork&page=1&pageSize=50&search=user-00042"
			}
			req := httptest.NewRequest(http.MethodGet, target, nil)
			rr := httptest.NewRecorder()
			listHandler(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("unexpected list status %d", rr.Code)
			}
			if i%5 == 0 {
				sreq := httptest.NewRequest(http.MethodGet, "/api/workspaces/stats?namespace=bocomwork", nil)
				srr := httptest.NewRecorder()
				statsHandler(srr, sreq)
				if srr.Code != http.StatusOK {
					t.Fatalf("unexpected stats status %d", srr.Code)
				}
			}
		}
	}

	gcHeap := func() uint64 {
		gomemstats.GC()
		gomemstats.GC()
		var m gomemstats.MemStats
		gomemstats.ReadMemStats(&m)
		return m.HeapAlloc
	}

	fire(1000)
	baseline := gcHeap()
	fire(50000)
	after := gcHeap()

	growthMB := float64(int64(after)-int64(baseline)) / (1 << 20)
	t.Logf("50k requests heap: baseline=%.2fMB after=%.2fMB growth=%.2fMB", float64(baseline)/(1<<20), float64(after)/(1<<20), growthMB)
	if growthMB > 32 {
		t.Errorf("heap grew by %.2fMB over 50k requests", growthMB)
	}
}

func TestScaleD_CacheNoOpUpsertAndLazyAllJSON(t *testing.T) {
	ws := &aiv1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name:          "ws-alice",
			Namespace:     "bocomwork",
			ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubectl"}},
			Annotations:   map[string]string{"kubectl.kubernetes.io/last-applied-configuration": "huge-json"},
			Labels:        map[string]string{"extra": "drop-me"},
		},
		Spec: aiv1alpha1.WorkspaceSpec{
			Owner: "alice",
			Runtime: aiv1alpha1.RuntimeSpec{
				Image:           "img:v1",
				PostStartScript: "echo huge script",
				Command:         []string{"sh"},
				Args:            []string{"-c", "sleep"},
				Env: []aiv1alpha1.EnvVar{
					{Name: "SECRET_TOKEN", Value: "big"},
					{Name: "OA", Value: "oa_alice"},
				},
			},
		},
		Status: aiv1alpha1.WorkspaceStatus{
			Phase: aiv1alpha1.WorkspaceRunning,
		},
	}
	transformedAny, err := stripWorkspaceForCache(ws.DeepCopy())
	if err != nil {
		t.Fatalf("stripWorkspaceForCache failed: %v", err)
	}
	transformed := transformedAny.(*aiv1alpha1.Workspace)
	if len(transformed.ManagedFields) != 0 || transformed.Annotations != nil {
		t.Errorf("expected managedFields and annotations cleared")
	}
	if transformed.Spec.Runtime.PostStartScript != "" || len(transformed.Spec.Runtime.Command) != 0 {
		t.Errorf("expected heavy runtime fields cleared")
	}
	if len(transformed.Spec.Runtime.Env) != 1 || transformed.Spec.Runtime.Env[0].Name != "OA" {
		t.Errorf("expected only OA fallback env preserved, got %+v", transformed.Spec.Runtime.Env)
	}

	wc := newWorkspaceCache()
	wc.rebuildDelay = time.Hour
	wc.OnAdd(transformed, false)
	wc.rebuildNow()

	ch, unsub := wc.subscribe("bocomwork", "ws-alice")
	defer unsub()

	// Unchanged OnUpdate (like periodic resync) must not schedule rebuild or notify.
	wc.OnUpdate(transformed, transformed.DeepCopy())
	wc.mu.RLock()
	timerArmed := wc.timer != nil
	wc.mu.RUnlock()
	if timerArmed {
		t.Fatalf("unchanged upsert must not arm rebuild timer")
	}
	select {
	case ev := <-ch:
		t.Fatalf("unchanged upsert must not notify subscribers, got %+v", ev)
	default:
	}

	// Lazy allJSON only materializes when legacy unfiltered endpoint is requested.
	if wc.snapshot().allJSON != nil {
		t.Fatalf("snapshot allJSON must stay nil until legacy endpoint is called")
	}
	handler := listWorkspacesHandler(wc)
	rr := httptest.NewRecorder()
	handler(rr, httptest.NewRequest(http.MethodGet, "/api/workspaces", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	if wc.snapshot().allJSON == nil {
		t.Fatalf("expected legacyAllJSON to populate allJSON on demand")
	}
}

func TestScaleD_StatsFilterSearchExportAndGzip(t *testing.T) {
	ws1 := &aiv1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: "ws-alice", Namespace: "bocomwork", Labels: map[string]string{"oa": "oa-100"}},
		Spec:       aiv1alpha1.WorkspaceSpec{Owner: "alice", Runtime: aiv1alpha1.RuntimeSpec{Image: "ide:v1"}},
		Status:     aiv1alpha1.WorkspaceStatus{Phase: aiv1alpha1.WorkspaceRunning},
	}
	ws2 := &aiv1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: "ws-bob", Namespace: "bocomwork"},
		Spec:       aiv1alpha1.WorkspaceSpec{Owner: "bob", Runtime: aiv1alpha1.RuntimeSpec{Image: "python:3.12"}},
		Status:     aiv1alpha1.WorkspaceStatus{Phase: aiv1alpha1.WorkspaceSleeping},
	}
	ws3 := &aiv1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: "ws-carol", Namespace: "other"},
		Spec:       aiv1alpha1.WorkspaceSpec{Owner: "carol", Runtime: aiv1alpha1.RuntimeSpec{Image: "go:1.26"}},
		Status:     aiv1alpha1.WorkspaceStatus{Phase: aiv1alpha1.WorkspaceFailed},
	}
	wc := newTestWorkspaceCache(t, ws1, ws2, ws3)
	scheme := runtime.NewScheme()
	_ = aiv1alpha1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	handler := gzipMiddleware(buildAPIMux(context.Background(), c, wc))

	// Stats
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/workspaces/stats?namespace=bocomwork", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("stats status %d", rr.Code)
	}
	var st workspaceStats
	if err := json.Unmarshal(rr.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Total != 2 || st.Running != 1 || st.Idle != 1 || st.Failed != 0 {
		t.Fatalf("unexpected bocomwork stats: %+v", st)
	}

	// Filter + Search (case-insensitive)
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/workspaces?namespace=bocomwork&page=1&pageSize=50&filter=idle&search=PYTHON", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("filtered list status %d", rr.Code)
	}
	env := decodeEnvelope(t, rr)
	if env.Total != 1 || len(env.Items) != 1 || env.Items[0].UserID != "bob" {
		t.Fatalf("expected bob only, got %+v", env)
	}

	// Export OA CSV + Gzip
	req := httptest.NewRequest(http.MethodGet, "/api/workspaces/export-oa?namespace=bocomwork", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("export-oa status %d", rr.Code)
	}
	if rr.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzipped response")
	}
	gr, err := gzip.NewReader(bytes.NewReader(rr.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	csvBytes, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil {
		t.Fatal(err)
	}
	csvStr := string(csvBytes)
	if !strings.Contains(csvStr, "alice,oa-100") || strings.Contains(csvStr, "bob") {
		t.Fatalf("unexpected CSV output: %q", csvStr)
	}

	// Empty OA export returns 204 without gzip body
	req = httptest.NewRequest(http.MethodGet, "/api/workspaces/export-oa?namespace=other", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for empty OA export, got %d", rr.Code)
	}
	if rr.Header().Get("Content-Encoding") != "" || rr.Body.Len() != 0 {
		t.Fatalf("204 must have no encoding or body")
	}

	// 304 ETag on / must not emit gzip body
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("If-None-Match", portalETag)
	req.Header.Set("Accept-Encoding", "gzip")
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotModified || rr.Body.Len() != 0 {
		t.Fatalf("304 must return empty body, got code=%d len=%d", rr.Code, rr.Body.Len())
	}
}

func TestScaleD_AsyncCreateWakeupReducedGetsAndSSE(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = aiv1alpha1.AddToScheme(scheme)

	ws := &aiv1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: "ws-alice", Namespace: "bocomwork"},
		Spec: aiv1alpha1.WorkspaceSpec{
			Owner:   "alice",
			Stopped: true,
			Runtime: aiv1alpha1.RuntimeSpec{Image: "ide:v1"},
		},
		Status: aiv1alpha1.WorkspaceStatus{Phase: aiv1alpha1.WorkspaceStopped},
	}
	baseClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&aiv1alpha1.Workspace{}).WithObjects(ws).Build()
	cc := &countingClient{Client: baseClient}
	wc := newTestWorkspaceCache(t, ws)
	mux := buildAPIMux(context.Background(), cc, wc)

	// 1. Async wakeup returns 202 immediately and issues only 1 Get.
	req := httptest.NewRequest(http.MethodPost, "/api/workspaces/wakeup", strings.NewReader(`{"userId":"alice","namespace":"bocomwork","async":true}`))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted for async wakeup, got %d: %s", rr.Code, rr.Body.String())
	}
	if gets := cc.gets.Load(); gets != 1 {
		t.Fatalf("expected 1 Get on wakeup happy path, got %d", gets)
	}

	// 2. Async create for new workspace returns 202 Accepted immediately.
	req = httptest.NewRequest(http.MethodPost, "/api/workspaces?async=true", strings.NewReader(`{"userId":"bob","namespace":"bocomwork","image":"ide:v1"}`))
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted for async create, got %d: %s", rr.Code, rr.Body.String())
	}

	// 3. Summary status and /api/workspaces/status hit cache with 0 K8s Gets.
	beforeGets := cc.gets.Load()
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/workspaces?userId=alice&namespace=bocomwork&summary=true", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("summary status failed: %d", rr.Code)
	}
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/workspaces/status?userId=alice&namespace=bocomwork", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("/api/workspaces/status failed: %d", rr.Code)
	}
	if cc.gets.Load() != beforeGets {
		t.Fatalf("expected 0 K8s Gets for cached status endpoints, got %d", cc.gets.Load()-beforeGets)
	}

	// 4. SSE /api/workspaces/events streams initial state and live cache updates, then closes on Running.
	srv := httptest.NewServer(gzipMiddleware(mux))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/workspaces/events?userId=alice&namespace=bocomwork&closeOnTerminal=true")
	if err != nil {
		t.Fatalf("SSE connect failed: %v", err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("expected text/event-stream, got %q", ct)
	}
	if ce := resp.Header.Get("Content-Encoding"); ce != "" {
		t.Fatalf("SSE must not be gzipped, got Content-Encoding=%q", ce)
	}

	scanner := bufio.NewScanner(resp.Body)
	readEventData := func() map[string]any {
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "data: ") {
				var out map[string]any
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &out); err != nil {
					t.Fatalf("invalid SSE JSON: %v", err)
				}
				return out
			}
		}
		t.Fatalf("SSE closed unexpectedly: %v", scanner.Err())
		return nil
	}

	ev1 := readEventData()
	if ev1["phase"] != string(aiv1alpha1.WorkspaceStopped) {
		t.Fatalf("expected initial phase Stopped, got %+v", ev1)
	}

	runningWs := ws.DeepCopy()
	runningWs.Status.Phase = aiv1alpha1.WorkspaceRunning
	wc.OnUpdate(ws, runningWs)

	ev2 := readEventData()
	if ev2["phase"] != string(aiv1alpha1.WorkspaceRunning) {
		t.Fatalf("expected Running event, got %+v", ev2)
	}
}

func TestScaleD_PollTimeoutBypassesStaleCache(t *testing.T) {
	t.Setenv("WORKSPACE_POLL_TIMEOUT", "40ms")
	t.Setenv("WORKSPACE_BASE_URL", "http://mock-probe/bocomwork/ws")
	stubProbeTransport(t, http.StatusOK)

	staleWs := runningWorkspace("bocomwork", "ws-u1", "u1", "ws-u1.example.com", "/health")
	staleWs.Status.Phase = aiv1alpha1.WorkspaceStarting
	wc := newTestWorkspaceCache(t, staleWs)

	liveWs := runningWorkspace("bocomwork", "ws-u1", "u1", "ws-u1.example.com", "/health")
	k8sClient := newPollTestClient(t, liveWs).Build()

	rr := httptest.NewRecorder()
	pollWorkspaceRunning(context.Background(), k8sClient, wc, rr, "u1", "ws-u1", "bocomwork", "timed out")
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 via direct read on timeout fallback, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestScaleD_ProbeConnectionReuse500Concurrent(t *testing.T) {
	var newConns atomic.Int64
	payload := strings.Repeat("ok", 1024) // 2 KiB non-trivial body to ensure draining is exercised
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, payload)
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	orig := probeHTTPClient.Transport
	probeHTTPClient.Transport = newProbeTransport()
	defer func() { probeHTTPClient.Transport = orig }()

	// 200 concurrent workers * 25 probes = 5,000 probes (matches MaxIdleConnsPerHost=200).
	const workers = 200
	const perWorker = 25
	var wg sync.WaitGroup
	var failed atomic.Int64
	for range workers {
		wg.Go(func() {
			for range perWorker {
				if !doSingleProbe(context.Background(), srv.URL+"/health", "oa=u1", "u1") {
					failed.Add(1)
				}
			}
		})
	}
	wg.Wait()

	if failed.Load() != 0 {
		t.Fatalf("expected all probes to succeed, %d failed", failed.Load())
	}
	totalReqs := float64(workers * perWorker)
	opened := float64(newConns.Load())
	reuseRate := 1.0 - opened/totalReqs
	t.Logf("probe requests=%.0f new_conns=%.0f reuse_rate=%.2f%%", totalReqs, opened, reuseRate*100)
	if reuseRate <= 0.95 {
		t.Errorf("TCP connection reuse rate %.2f%% <= 95%%", reuseRate*100)
	}
}

func TestScaleD_BatchRestart50kAndSharding(t *testing.T) {
	base := time.Date(2026, 11, 20, 22, 0, 0, 0, time.UTC)
	setBatchClock(t, base)

	wc := newWorkspaceCache()
	wc.rebuildDelay = time.Hour
	for i := range 50000 {
		ws := &aiv1alpha1.Workspace{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("ws-%05d", i),
				Namespace: "bocomwork",
			},
			Spec:   aiv1alpha1.WorkspaceSpec{Owner: fmt.Sprintf("u%05d", i)},
			Status: aiv1alpha1.WorkspaceStatus{Phase: aiv1alpha1.WorkspaceSleeping},
		}
		wc.OnAdd(ws, false)
	}
	wc.rebuildNow()

	targets := enumerateBatchTargets(wc, "bocomwork")
	if len(targets) != 50000 {
		t.Fatalf("expected all 50000 targets without 5000 cap, got %d", len(targets))
	}

	scheme := batchTestScheme(t)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&aiv1alpha1.Workspace{}).Build()
	ctx := context.Background()

	doc := newBatchTestDoc(t, targets, 200, base)
	if err := saveBatchDoc(ctx, fakeClient, doc, ""); err != nil {
		t.Fatalf("saveBatchDoc 50k failed: %v", err)
	}
	if doc.ShardCount != 0 {
		t.Fatalf("expected 50k gzipped payload to fit inline without sharding, got ShardCount=%d", doc.ShardCount)
	}

	cm := &corev1.ConfigMap{}
	if err := fakeClient.Get(ctx, types.NamespacedName{Namespace: batchControlNamespace(), Name: batchConfigMapName}, cm); err != nil {
		t.Fatal(err)
	}
	totalSize := len(cm.Data[batchConfigMapKey]) + len(cm.BinaryData[batchItemsBinaryKey])
	t.Logf("50k batch ConfigMap size: meta=%d bytes, gzipped_items=%d bytes, total=%d bytes",
		len(cm.Data[batchConfigMapKey]), len(cm.BinaryData[batchItemsBinaryKey]), totalSize)
	if totalSize >= 1<<20 {
		t.Fatalf("50k ConfigMap exceeded 1MiB: %d bytes", totalSize)
	}

	meta, _, err := readBatchMeta(ctx, fakeClient)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Total != 50000 || meta.Pending != 50000 || len(meta.Items) != 0 {
		t.Fatalf("unexpected meta: total=%d pending=%d items=%d", meta.Total, meta.Pending, len(meta.Items))
	}

	loaded, rv, err := readBatchDoc(ctx, fakeClient)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Items) != 50000 || loaded.Items[49999].Name != "ws-49999" {
		t.Fatalf("roundtrip mismatch: len=%d", len(loaded.Items))
	}

	// Test auto-sharding + concurrent batchTick + stale shard cleanup.
	origMaxBytes, origShardItems := batchInlineGzipMaxBytes, batchShardItems
	batchInlineGzipMaxBytes = 4096
	batchShardItems = 500
	t.Cleanup(func() {
		batchInlineGzipMaxBytes = origMaxBytes
		batchShardItems = origShardItems
	})

	var objs []client.Object
	var smallTargets []batchItem
	smallCache := newWorkspaceCache()
	smallCache.rebuildDelay = time.Hour
	for i := range 1500 {
		name := fmt.Sprintf("ws-s-%04d", i)
		user := fmt.Sprintf("su%04d", i)
		ws := batchTestWorkspace(name, "bocomwork", user, string(aiv1alpha1.WorkspaceSleeping))
		if i < 50 {
			objs = append(objs, ws)
		}
		smallCache.OnAdd(ws, false)
	}
	smallCache.rebuildNow()
	smallTargets = enumerateBatchTargets(smallCache, "bocomwork")

	shardClient := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&aiv1alpha1.Workspace{}).
		WithObjects(objs...).Build()

	sDoc := newBatchTestDoc(t, smallTargets, 50, base)
	if err := saveBatchDoc(ctx, shardClient, sDoc, ""); err != nil {
		t.Fatalf("sharded saveBatchDoc failed: %v", err)
	}
	if sDoc.ShardCount < 2 {
		t.Fatalf("expected >= 2 shards under 4KiB limit, got %d", sDoc.ShardCount)
	}

	reloaded, _, err := readBatchDoc(ctx, shardClient)
	if err != nil {
		t.Fatalf("sharded readBatchDoc failed: %v", err)
	}
	if len(reloaded.Items) != 1500 {
		t.Fatalf("expected 1500 items across shards, got %d", len(reloaded.Items))
	}

	if _, err := batchTick(ctx, shardClient, smallCache, "test-owner"); err != nil {
		t.Fatalf("sharded batchTick failed: %v", err)
	}
	afterTick, tickRV, err := readBatchDoc(ctx, shardClient)
	if err != nil {
		t.Fatal(err)
	}
	if afterTick.Submitted != 50 || afterTick.NextPendingIndex < 50 {
		t.Fatalf("expected 50 submitted and cursor >= 50, got submitted=%d cursor=%d", afterTick.Submitted, afterTick.NextPendingIndex)
	}

	// Restore inline threshold and verify excess shards are cleaned up.
	batchInlineGzipMaxBytes = origMaxBytes
	oldShards := afterTick.ShardCount
	if err := saveBatchDoc(ctx, shardClient, afterTick, tickRV); err != nil {
		t.Fatal(err)
	}
	if afterTick.ShardCount != 0 {
		t.Fatalf("expected inline storage after restoring threshold, got ShardCount=%d", afterTick.ShardCount)
	}
	for i := 0; i < oldShards; i++ {
		err := shardClient.Get(ctx, types.NamespacedName{Namespace: batchControlNamespace(), Name: shardConfigMapName(i)}, &corev1.ConfigMap{})
		if !apierrors.IsNotFound(err) {
			t.Errorf("expected old shard %d to be deleted, got err=%v", i, err)
		}
	}
	_ = rv
}
