package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"
	_ "time/tzdata"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aiv1alpha1 "github.com/example/workspace-operator/api/v1alpha1"
)

const (
	batchConfigMapName     = "api-server-batch-restart"
	batchConfigMapKey      = "status.json"
	batchItemsBinaryKey    = "items.json.gz"
	batchShardNamePrefix   = "api-server-batch-restart-shard-"
	batchFormatVersionV2   = 2
	batchMaxFailedSamples  = 50
	batchMaxErrorLen       = 256
	defaultTimezone        = "Asia/Shanghai"
	tzEnvName              = "TZ"
	batchTickInterval      = 5 * time.Second
	batchStaleThreshold    = 90 * time.Second
	defaultBatchSize       = 20
	defaultWakeWindow      = "10m"
	defaultRunTimeout      = "5m"
	defaultTargetNamespace = "bocomwork"
)

var (
	// Tunable vars so unit tests can exercise multi-shard persistence without
	// generating multi-megabyte random entropy payloads.
	batchInlineGzipMaxBytes = 800 * 1024
	batchShardItems         = 20000

	batchWorkerConcurrency = envPositiveInt("BATCH_RESTART_CONCURRENCY", 16)
	batchWorkerQPS         = envPositiveInt("BATCH_RESTART_QPS", 50)
	batchWorkerBurst       = envPositiveInt("BATCH_RESTART_BURST", 20)
)

func envPositiveInt(name string, fallback int) int {
	if raw := os.Getenv(name); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}

const (
	batchStateWaiting   = "waiting"
	batchStateRunning   = "running"
	batchStateStopping  = "stopping"
	batchStateCompleted = "completed"
	batchStateStopped   = "stopped"

	itemStatePending   = "pending"
	itemStateSubmitted = "submitted"
	itemStateRunning   = "running"
	itemStateStopped   = "stopped"
	itemStateFailed    = "failed"
	itemStateSkipped   = "skipped"
)

var beijingLoc = func() *time.Location {
	loc, err := time.LoadLocation(defaultTimezone)
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}()

var batchNow = func() time.Time { return time.Now() }

type batchItem struct {
	UserID      string    `json:"userId"`
	Name        string    `json:"name"`
	Namespace   string    `json:"namespace"`
	State       string    `json:"state"`
	SubmittedAt time.Time `json:"submittedAt,omitempty"`
	RunningAt   time.Time `json:"runningAt,omitempty"`
	Error       string    `json:"error,omitempty"`
}

// compactBatchItem is the compact JSON representation stored inside gzipped
// BinaryData (and optional shard ConfigMaps) so 50,000 items fit in ~200-400KB.
type compactBatchItem struct {
	U  string `json:"u"`
	N  string `json:"n"`
	NS string `json:"ns,omitempty"`
	S  string `json:"s"`
	SA int64  `json:"sa,omitempty"`
	RA int64  `json:"ra,omitempty"`
	E  string `json:"e,omitempty"`
}

type batchDocument struct {
	FormatVersion    int                 `json:"formatVersion,omitempty"`
	Owner            string              `json:"owner"`
	State            string              `json:"state"`
	Namespace        string              `json:"namespace"`
	Image            string              `json:"image"`
	BatchSize        int                 `json:"batchSize"`
	WakeWindow       string              `json:"wakeWindow"`
	RunTimeout       string              `json:"runTimeout"`
	StartTime        time.Time           `json:"startTime"`
	Deadline         time.Time           `json:"deadline"`
	StopRequested    bool                `json:"stopRequested"`
	Total            int                 `json:"total"`
	NextPendingIndex int                 `json:"nextPendingIndex,omitempty"`
	ShardCount       int                 `json:"shardCount,omitempty"`
	Pending          int                 `json:"pending,omitempty"`
	Submitted        int                 `json:"submitted,omitempty"`
	Running          int                 `json:"running,omitempty"`
	Stopped          int                 `json:"stopped,omitempty"`
	Failed           int                 `json:"failed,omitempty"`
	Skipped          int                 `json:"skipped,omitempty"`
	FailedSamples    []batchFailedSample `json:"failedSamples,omitempty"`
	StartedAt        time.Time           `json:"startedAt"`
	UpdatedAt        time.Time           `json:"updatedAt"`
	Items            []batchItem         `json:"items,omitempty"`
	Config           workspaceRequest    `json:"config"`
}

type batchRestartRequest struct {
	Namespace  string           `json:"namespace,omitempty"`
	BatchSize  int              `json:"batchSize,omitempty"`
	WakeWindow string           `json:"wakeWindow,omitempty"`
	RunTimeout string           `json:"runTimeout,omitempty"`
	StartTime  string           `json:"startTime,omitempty"`
	Deadline   string           `json:"deadline"`
	Config     workspaceRequest `json:"config"`
}

func (d *batchDocument) isActive() bool {
	return d.State == batchStateWaiting || d.State == batchStateRunning || d.State == batchStateStopping
}

func (d *batchDocument) isStale(now time.Time) bool {
	return now.Sub(d.UpdatedAt) > batchStaleThreshold
}

func shortItemState(state string) string {
	switch state {
	case itemStatePending:
		return "p"
	case itemStateSubmitted:
		return "sub"
	case itemStateRunning:
		return "r"
	case itemStateStopped:
		return "st"
	case itemStateFailed:
		return "f"
	case itemStateSkipped:
		return "sk"
	default:
		return state
	}
}

func longItemState(code string) string {
	switch code {
	case "p":
		return itemStatePending
	case "sub":
		return itemStateSubmitted
	case "r":
		return itemStateRunning
	case "st":
		return itemStateStopped
	case "f":
		return itemStateFailed
	case "sk":
		return itemStateSkipped
	default:
		return code
	}
}

func truncateBatchError(msg string) string {
	if len(msg) <= batchMaxErrorLen {
		return msg
	}
	return msg[:batchMaxErrorLen]
}

func encodeItemsGzip(items []batchItem, defaultNS string) ([]byte, error) {
	compact := make([]compactBatchItem, len(items))
	for i := range items {
		it := &items[i]
		ns := it.Namespace
		if ns == defaultNS {
			ns = ""
		}
		var sa, ra int64
		if !it.SubmittedAt.IsZero() {
			sa = it.SubmittedAt.Unix()
		}
		if !it.RunningAt.IsZero() {
			ra = it.RunningAt.Unix()
		}
		compact[i] = compactBatchItem{
			U:  it.UserID,
			N:  it.Name,
			NS: ns,
			S:  shortItemState(it.State),
			SA: sa,
			RA: ra,
			E:  truncateBatchError(it.Error),
		}
	}
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if err := json.NewEncoder(gw).Encode(compact); err != nil {
		_ = gw.Close()
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decodeItemsGzip(gz []byte, defaultNS string) ([]batchItem, error) {
	if len(gz) == 0 {
		return nil, nil
	}
	gr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, err
	}
	defer gr.Close()

	var compact []compactBatchItem
	if err := json.NewDecoder(gr).Decode(&compact); err != nil {
		return nil, err
	}
	items := make([]batchItem, len(compact))
	for i := range compact {
		c := &compact[i]
		ns := c.NS
		if ns == "" {
			ns = defaultNS
		}
		var sa, ra time.Time
		if c.SA > 0 {
			sa = time.Unix(c.SA, 0).UTC()
		}
		if c.RA > 0 {
			ra = time.Unix(c.RA, 0).UTC()
		}
		items[i] = batchItem{
			UserID:      c.U,
			Name:        c.N,
			Namespace:   ns,
			State:       longItemState(c.S),
			SubmittedAt: sa,
			RunningAt:   ra,
			Error:       c.E,
		}
	}
	return items, nil
}

func recomputeBatchStats(doc *batchDocument) {
	doc.Pending = 0
	doc.Submitted = 0
	doc.Running = 0
	doc.Stopped = 0
	doc.Failed = 0
	doc.Skipped = 0
	doc.FailedSamples = nil
	doc.Total = len(doc.Items)

	firstPending := len(doc.Items)
	for i := range doc.Items {
		it := &doc.Items[i]
		switch it.State {
		case itemStatePending:
			doc.Pending++
			if i < firstPending {
				firstPending = i
			}
		case itemStateSubmitted:
			doc.Submitted++
		case itemStateRunning:
			doc.Running++
		case itemStateStopped:
			doc.Stopped++
		case itemStateFailed:
			doc.Failed++
			if len(doc.FailedSamples) < batchMaxFailedSamples {
				doc.FailedSamples = append(doc.FailedSamples, batchFailedSample{
					Name:  it.Name,
					Error: truncateBatchError(it.Error),
				})
			}
		case itemStateSkipped:
			doc.Skipped++
		}
	}
	doc.NextPendingIndex = firstPending
}

func shardConfigMapName(index int) string {
	return fmt.Sprintf("%s%d", batchShardNamePrefix, index)
}

func mergeEnv(existing, configured []aiv1alpha1.EnvVar) []aiv1alpha1.EnvVar {
	merged := make([]aiv1alpha1.EnvVar, 0, len(existing)+len(configured)+1)
	seen := make(map[string]bool, len(existing)+len(configured)+1)
	tzConfigured := false
	for _, env := range configured {
		if env.Name == "" {
			continue
		}
		if env.Name == tzEnvName {
			tzConfigured = true
		}
		merged = append(merged, env)
		seen[env.Name] = true
	}
	for _, env := range existing {
		if env.Name == "" || seen[env.Name] || env.Name == tzEnvName {
			continue
		}
		merged = append(merged, env)
		seen[env.Name] = true
	}
	if !tzConfigured {
		merged = append(merged, aiv1alpha1.EnvVar{Name: tzEnvName, Value: defaultTimezone})
	}
	return merged
}

func parseBeijingTime(value string) (time.Time, error) {
	layouts := []string{"2006-01-02T15:04", "2006-01-02 15:04", "2006-01-02T15:04:05", time.RFC3339}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, value, beijingLoc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid Beijing time %q, expected like 2026-11-23T08:00", value)
}

func batchControlNamespace() string {
	if ns := os.Getenv("BATCH_CONTROL_NAMESPACE"); ns != "" {
		return ns
	}
	return "default"
}

// readBatchMeta reads only the lightweight control ConfigMap metadata without
// decompressing item lists or fetching shard ConfigMaps (used by GET status).
func readBatchMeta(ctx context.Context, c client.Client) (*batchDocument, *corev1.ConfigMap, error) {
	cm := &corev1.ConfigMap{}
	err := c.Get(ctx, types.NamespacedName{Namespace: batchControlNamespace(), Name: batchConfigMapName}, cm)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	raw, ok := cm.Data[batchConfigMapKey]
	if !ok {
		return nil, cm, nil
	}
	doc := &batchDocument{}
	if err := json.Unmarshal([]byte(raw), doc); err != nil {
		return nil, nil, fmt.Errorf("corrupted batch control configmap: %w", err)
	}
	return doc, cm, nil
}

func readBatchDoc(ctx context.Context, c client.Client) (*batchDocument, string, error) {
	doc, cm, err := readBatchMeta(ctx, c)
	if err != nil {
		return nil, "", err
	}
	if cm == nil {
		return nil, "", nil
	}
	if doc == nil {
		return nil, cm.ResourceVersion, nil
	}
	if doc.FormatVersion < batchFormatVersionV2 {
		return doc, cm.ResourceVersion, nil
	}

	if doc.ShardCount == 0 {
		if gz := cm.BinaryData[batchItemsBinaryKey]; len(gz) > 0 {
			items, err := decodeItemsGzip(gz, doc.Namespace)
			if err != nil {
				return nil, "", fmt.Errorf("corrupted batch items payload: %w", err)
			}
			doc.Items = items
		}
		return doc, cm.ResourceVersion, nil
	}

	ns := batchControlNamespace()
	allItems := make([]batchItem, 0, doc.Total)
	for i := 0; i < doc.ShardCount; i++ {
		shardCM := &corev1.ConfigMap{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: shardConfigMapName(i)}, shardCM); err != nil {
			return nil, "", fmt.Errorf("failed to read batch shard %d: %w", i, err)
		}
		gz := shardCM.BinaryData[batchItemsBinaryKey]
		items, err := decodeItemsGzip(gz, doc.Namespace)
		if err != nil {
			return nil, "", fmt.Errorf("corrupted batch shard %d payload: %w", i, err)
		}
		allItems = append(allItems, items...)
	}
	doc.Items = allItems
	return doc, cm.ResourceVersion, nil
}

func splitCompressedShards(items []batchItem, defaultNS string, maxChunk, maxBytes int) ([][]byte, error) {
	if maxChunk <= 0 {
		maxChunk = 20000
	}
	var shards [][]byte
	for start := 0; start < len(items); {
		end := min(start+maxChunk, len(items))
		for {
			gz, err := encodeItemsGzip(items[start:end], defaultNS)
			if err != nil {
				return nil, err
			}
			if len(gz) <= maxBytes || end-start <= 1 {
				shards = append(shards, gz)
				start = end
				break
			}
			// Halve chunk size until compressed shard fits under maxBytes.
			end = start + (end-start)/2
		}
	}
	return shards, nil
}

func upsertBatchShard(ctx context.Context, c client.Client, ns, name string, gz []byte) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cm := &corev1.ConfigMap{}
		err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, cm)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return c.Create(ctx, &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
					BinaryData: map[string][]byte{batchItemsBinaryKey: gz},
				})
			}
			return err
		}
		cm.Data = nil
		cm.BinaryData = map[string][]byte{batchItemsBinaryKey: gz}
		return c.Update(ctx, cm)
	})
}

func saveBatchDoc(ctx context.Context, c client.Client, doc *batchDocument, resourceVersion string) error {
	doc.FormatVersion = batchFormatVersionV2
	recomputeBatchStats(doc)

	compressed, err := encodeItemsGzip(doc.Items, doc.Namespace)
	if err != nil {
		return err
	}

	ns := batchControlNamespace()
	var mainBinary map[string][]byte
	if len(compressed) <= batchInlineGzipMaxBytes {
		doc.ShardCount = 0
		mainBinary = map[string][]byte{batchItemsBinaryKey: compressed}
	} else {
		shards, err := splitCompressedShards(doc.Items, doc.Namespace, batchShardItems, batchInlineGzipMaxBytes)
		if err != nil {
			return err
		}
		for i, gz := range shards {
			if err := upsertBatchShard(ctx, c, ns, shardConfigMapName(i), gz); err != nil {
				return fmt.Errorf("failed to persist batch shard %d: %w", i, err)
			}
		}
		doc.ShardCount = len(shards)
		mainBinary = nil
	}

	metaCopy := *doc
	metaCopy.Items = nil
	payload, err := json.Marshal(&metaCopy)
	if err != nil {
		return err
	}

	if resourceVersion == "" {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: batchConfigMapName, Namespace: ns},
			Data:       map[string]string{batchConfigMapKey: string(payload)},
			BinaryData: mainBinary,
		}
		if err := c.Create(ctx, cm); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return errBatchConflict
			}
			return err
		}
		return nil
	}

	prevShardCount := 0
	update := func() error {
		cm := &corev1.ConfigMap{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: batchConfigMapName}, cm); err != nil {
			return err
		}
		if cm.ResourceVersion != resourceVersion {
			return errBatchConflict
		}
		if raw, ok := cm.Data[batchConfigMapKey]; ok {
			var prev batchDocument
			if json.Unmarshal([]byte(raw), &prev) == nil {
				prevShardCount = prev.ShardCount
			}
		}
		if cm.Data == nil {
			cm.Data = map[string]string{}
		}
		cm.Data[batchConfigMapKey] = string(payload)
		cm.BinaryData = mainBinary
		return c.Update(ctx, cm)
	}
	if err := retry.OnError(retry.DefaultRetry, func(err error) bool {
		return apierrors.IsConflict(err) || apierrors.IsNotFound(err)
	}, update); err != nil {
		return err
	}

	for i := doc.ShardCount; i < prevShardCount; i++ {
		_ = c.Delete(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: shardConfigMapName(i), Namespace: ns},
		})
	}
	return nil
}

var errBatchBusy = fmt.Errorf("batch restart task already active")
var errBatchConflict = fmt.Errorf("batch control configmap conflict")

func claimBatchTask(ctx context.Context, c client.Client, doc *batchDocument) error {
	for attempt := 0; attempt < 4; attempt++ {
		existing, cm, err := readBatchMeta(ctx, c)
		if err != nil {
			return err
		}
		if existing != nil && existing.isActive() && !existing.isStale(batchNow()) {
			return errBatchBusy
		}
		rv := ""
		if cm != nil {
			rv = cm.ResourceVersion
		}
		if err := saveBatchDoc(ctx, c, doc, rv); err != nil {
			if errors.Is(err, errBatchConflict) || apierrors.IsConflict(err) {
				continue
			}
			return err
		}
		return nil
	}
	return errBatchBusy
}

func wcPhase(wc *workspaceCache, item *batchItem) string {
	if cached, ok := wc.get(item.Namespace, item.Name); ok {
		return cached.Phase
	}
	return ""
}

func submitBatchItem(ctx context.Context, c client.Client, doc *batchDocument, item *batchItem) error {
	ws := &aiv1alpha1.Workspace{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: item.Namespace, Name: item.Name}, ws); err != nil {
		return err
	}
	req := doc.Config
	req.UserID = item.UserID
	req.Namespace = item.Namespace
	req.Env = mergeEnv(ws.Spec.Runtime.Env, req.Env)
	return updateExistingWorkspace(ctx, c, ws, &req, item.Name, item.Namespace)
}

func stopWorkspaceByName(ctx context.Context, c client.Client, namespace, name string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		ws := &aiv1alpha1.Workspace{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, ws); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		if ws.Spec.Stopped {
			return nil
		}
		ws.Spec.Stopped = true
		return c.Update(ctx, ws)
	})
}

// rateLimiter is a lightweight stdlib token bucket used to cap K8s mutation QPS
// across batch-restart worker goroutines without external dependencies.
type rateLimiter struct {
	tokens chan struct{}
	done   chan struct{}
	once   sync.Once
}

func newRateLimiter(qps, burst int) *rateLimiter {
	if qps <= 0 {
		return nil
	}
	if burst <= 0 {
		burst = 1
	}
	rl := &rateLimiter{
		tokens: make(chan struct{}, burst),
		done:   make(chan struct{}),
	}
	for i := 0; i < burst; i++ {
		rl.tokens <- struct{}{}
	}
	interval := time.Second / time.Duration(qps)
	if interval <= 0 {
		interval = time.Millisecond
	}
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-rl.done:
				return
			case <-ticker.C:
				select {
				case rl.tokens <- struct{}{}:
				default:
				}
			}
		}
	}()
	return rl
}

func (rl *rateLimiter) wait(ctx context.Context) error {
	if rl == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-rl.tokens:
		return nil
	}
}

func (rl *rateLimiter) stop() {
	if rl == nil {
		return
	}
	rl.once.Do(func() { close(rl.done) })
}

func runConcurrentJobs(ctx context.Context, total, concurrency, qps, burst int, fn func(jobIdx int)) {
	if total <= 0 {
		return
	}
	if concurrency <= 1 || total == 1 {
		rl := newRateLimiter(qps, burst)
		defer rl.stop()
		for i := 0; i < total; i++ {
			if err := rl.wait(ctx); err != nil {
				return
			}
			fn(i)
		}
		return
	}
	workers := min(concurrency, total)
	jobs := make(chan int, total)
	for i := 0; i < total; i++ {
		jobs <- i
	}
	close(jobs)

	rl := newRateLimiter(qps, burst)
	defer rl.stop()

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if err := rl.wait(ctx); err != nil {
					return
				}
				fn(idx)
			}
		}()
	}
	wg.Wait()
}

func batchTick(ctx context.Context, c client.Client, wc *workspaceCache, owner string) (bool, error) {
	doc, rv, err := readBatchDoc(ctx, c)
	if err != nil {
		return false, err
	}
	if doc == nil || doc.Owner != owner || !doc.isActive() {
		return true, nil
	}

	now := batchNow()
	wakeWindow, err := time.ParseDuration(doc.WakeWindow)
	if err != nil {
		wakeWindow, _ = time.ParseDuration(defaultWakeWindow)
	}
	runTimeout, err := time.ParseDuration(doc.RunTimeout)
	if err != nil {
		runTimeout, _ = time.ParseDuration(defaultRunTimeout)
	}

	halting := doc.StopRequested || !now.Before(doc.Deadline)
	changed := false
	if halting {
		if doc.State == batchStateRunning || doc.State == batchStateWaiting {
			doc.State = batchStateStopping
			for i := range doc.Items {
				if doc.Items[i].State == itemStatePending {
					doc.Items[i].State = itemStateSkipped
				}
			}
			changed = true
		}
	} else if doc.State == batchStateWaiting && !now.Before(doc.StartTime) {
		doc.State = batchStateRunning
		changed = true
	}
	waiting := doc.State == batchStateWaiting

	type stopJob struct {
		index     int
		isTimeout bool
	}
	var stopJobs []stopJob
	inFlight := 0
	for i := range doc.Items {
		item := &doc.Items[i]
		switch item.State {
		case itemStateSubmitted:
			switch {
			case wcPhase(wc, item) == string(aiv1alpha1.WorkspaceRunning):
				item.State = itemStateRunning
				item.RunningAt = now
				changed = true
				inFlight++
			case now.Sub(item.SubmittedAt) > runTimeout:
				stopJobs = append(stopJobs, stopJob{index: i, isTimeout: true})
			default:
				inFlight++
			}
		case itemStateRunning:
			if !now.Before(item.RunningAt.Add(wakeWindow)) {
				stopJobs = append(stopJobs, stopJob{index: i, isTimeout: false})
			} else {
				inFlight++
			}
		}
	}

	if len(stopJobs) > 0 {
		stopErrs := make([]error, len(stopJobs))
		runConcurrentJobs(ctx, len(stopJobs), batchWorkerConcurrency, batchWorkerQPS, batchWorkerBurst, func(j int) {
			it := &doc.Items[stopJobs[j].index]
			stopErrs[j] = stopWorkspaceByName(ctx, c, it.Namespace, it.Name)
		})
		for j, job := range stopJobs {
			it := &doc.Items[job.index]
			if job.isTimeout {
				if stopErrs[j] != nil {
					log.Printf("Batch restart: failed to stop timed-out Workspace %s/%s: %v", it.Namespace, it.Name, stopErrs[j])
				}
				it.State = itemStateFailed
				it.Error = "start timed out"
				changed = true
			} else {
				if stopErrs[j] != nil {
					log.Printf("Batch restart: failed to stop Workspace %s/%s: %v", it.Namespace, it.Name, stopErrs[j])
					inFlight++
				} else {
					it.State = itemStateStopped
					changed = true
				}
			}
		}
	}

	if !halting && !waiting {
		slots := doc.BatchSize - inFlight
		if slots > 0 {
			var submitIndices []int
			idx := max(doc.NextPendingIndex, 0)
			for idx < len(doc.Items) && len(submitIndices) < slots {
				if doc.Items[idx].State == itemStatePending {
					submitIndices = append(submitIndices, idx)
				}
				idx++
			}
			doc.NextPendingIndex = idx
			if len(submitIndices) > 0 {
				submitErrs := make([]error, len(submitIndices))
				runConcurrentJobs(ctx, len(submitIndices), batchWorkerConcurrency, batchWorkerQPS, batchWorkerBurst, func(j int) {
					submitErrs[j] = submitBatchItem(ctx, c, doc, &doc.Items[submitIndices[j]])
				})
				for j, itemIdx := range submitIndices {
					next := &doc.Items[itemIdx]
					if submitErrs[j] != nil {
						next.State = itemStateFailed
						next.Error = truncateBatchError(submitErrs[j].Error())
						log.Printf("Batch restart: failed to submit Workspace %s/%s: %v", next.Namespace, next.Name, submitErrs[j])
					} else {
						next.State = itemStateSubmitted
						next.SubmittedAt = now
					}
					changed = true
				}
			}
		}
	}

	if allItemsTerminal(doc) {
		if halting {
			doc.State = batchStateStopped
		} else {
			doc.State = batchStateCompleted
		}
		changed = true
	}

	if changed || now.Sub(doc.UpdatedAt) > 30*time.Second {
		doc.UpdatedAt = now
		if err := saveBatchDoc(ctx, c, doc, rv); err != nil {
			if errors.Is(err, errBatchConflict) || apierrors.IsConflict(err) {
				return false, nil
			}
			return false, err
		}
	}
	return false, nil
}

func allItemsTerminal(doc *batchDocument) bool {
	for i := range doc.Items {
		switch doc.Items[i].State {
		case itemStatePending, itemStateSubmitted, itemStateRunning:
			return false
		}
	}
	return true
}

func runBatchLoop(ctx context.Context, c client.Client, wc *workspaceCache, owner string) {
	ticker := time.NewTicker(batchTickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			done, err := batchTick(ctx, c, wc, owner)
			if err != nil {
				log.Printf("Batch restart tick failed: %v", err)
			}
			if done {
				return
			}
		}
	}
}

func enumerateBatchTargets(wc *workspaceCache, namespace string) []batchItem {
	snap := wc.snapshot()
	offsets, ok := snap.byNamespace[namespace]
	if !ok {
		return nil
	}
	items := make([]batchItem, 0, len(offsets))
	for _, idx := range offsets {
		it := &snap.all[idx]
		if it.Phase != string(aiv1alpha1.WorkspaceSleeping) && it.Phase != string(aiv1alpha1.WorkspaceStopped) {
			continue
		}
		items = append(items, batchItem{
			UserID:    it.UserID,
			Name:      it.Name,
			Namespace: it.Namespace,
			State:     itemStatePending,
		})
	}
	return items
}

type batchFailedSample struct {
	Name  string `json:"name"`
	Error string `json:"error,omitempty"`
}

type batchStatusResponse struct {
	Active        bool                `json:"active"`
	State         string              `json:"state"`
	Orphaned      bool                `json:"orphaned"`
	ServerTime    string              `json:"serverTime"`
	Timezone      string              `json:"timezone"`
	Namespace     string              `json:"namespace,omitempty"`
	Image         string              `json:"image,omitempty"`
	Total         int                 `json:"total"`
	Pending       int                 `json:"pending"`
	Submitted     int                 `json:"submitted"`
	Running       int                 `json:"running"`
	Stopped       int                 `json:"stopped"`
	Failed        int                 `json:"failed"`
	Skipped       int                 `json:"skipped"`
	InFlight      int                 `json:"inFlight"`
	BatchSize     int                 `json:"batchSize,omitempty"`
	WakeWindow    string              `json:"wakeWindow,omitempty"`
	StartTime     string              `json:"startTime,omitempty"`
	Deadline      string              `json:"deadline,omitempty"`
	StartedAt     string              `json:"startedAt,omitempty"`
	UpdatedAt     string              `json:"updatedAt,omitempty"`
	FailedSamples []batchFailedSample `json:"failedSamples,omitempty"`
}

func statusFromDoc(doc *batchDocument) batchStatusResponse {
	now := batchNow()
	resp := batchStatusResponse{
		State:      "none",
		ServerTime: now.In(beijingLoc).Format("2006-01-02 15:04:05"),
		Timezone:   fmt.Sprintf("%s (UTC+8)", defaultTimezone),
	}
	if doc == nil {
		return resp
	}
	resp.State = doc.State
	resp.Namespace = doc.Namespace
	resp.Image = doc.Image
	resp.Total = doc.Total
	resp.BatchSize = doc.BatchSize
	resp.WakeWindow = doc.WakeWindow
	resp.Active = doc.isActive() && !doc.isStale(now)
	resp.Orphaned = doc.isActive() && doc.isStale(now)
	resp.Deadline = doc.Deadline.In(beijingLoc).Format("2006-01-02 15:04")
	resp.StartTime = doc.StartTime.In(beijingLoc).Format("2006-01-02 15:04")
	resp.StartedAt = doc.StartedAt.In(beijingLoc).Format("2006-01-02 15:04:05")
	resp.UpdatedAt = doc.UpdatedAt.In(beijingLoc).Format("2006-01-02 15:04:05")
	if doc.FormatVersion >= batchFormatVersionV2 && len(doc.Items) == 0 {
		resp.Pending = doc.Pending
		resp.Submitted = doc.Submitted
		resp.Running = doc.Running
		resp.Stopped = doc.Stopped
		resp.Failed = doc.Failed
		resp.Skipped = doc.Skipped
		resp.FailedSamples = doc.FailedSamples
		resp.InFlight = resp.Submitted + resp.Running
		return resp
	}
	for i := range doc.Items {
		item := &doc.Items[i]
		switch item.State {
		case itemStatePending:
			resp.Pending++
		case itemStateSubmitted:
			resp.Submitted++
		case itemStateRunning:
			resp.Running++
		case itemStateStopped:
			resp.Stopped++
		case itemStateFailed:
			resp.Failed++
			if len(resp.FailedSamples) < batchMaxFailedSamples {
				resp.FailedSamples = append(resp.FailedSamples, batchFailedSample{Name: item.Name, Error: item.Error})
			}
		case itemStateSkipped:
			resp.Skipped++
		}
	}
	resp.InFlight = resp.Submitted + resp.Running
	return resp
}

func writeBatchStatus(w http.ResponseWriter, resp batchStatusResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(resp)
}

func batchRestartHandler(ctx context.Context, c client.Client, wc *workspaceCache) http.HandlerFunc {
	return requireAuth(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			doc, _, err := readBatchMeta(r.Context(), c)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			writeBatchStatus(w, statusFromDoc(doc))
		case http.MethodPost:
			r.Body = http.MaxBytesReader(w, r.Body, 256*1024)
			var req batchRestartRequest
			decoder := json.NewDecoder(r.Body)
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var trailing any
			if err := decoder.Decode(&trailing); err != io.EOF {
				http.Error(w, "Expected one JSON document", http.StatusBadRequest)
				return
			}
			if req.Config.Image == "" {
				http.Error(w, "Missing required parameter: config.image", http.StatusBadRequest)
				return
			}
			namespace := req.Namespace
			if namespace == "" {
				namespace = defaultTargetNamespace
			}
			wakeWindow := req.WakeWindow
			if wakeWindow == "" {
				wakeWindow = defaultWakeWindow
			}
			if _, err := time.ParseDuration(wakeWindow); err != nil {
				http.Error(w, fmt.Sprintf("Invalid wakeWindow %q: %v", req.WakeWindow, err), http.StatusBadRequest)
				return
			}
			runTimeout := req.RunTimeout
			if runTimeout == "" {
				runTimeout = defaultRunTimeout
			}
			if _, err := time.ParseDuration(runTimeout); err != nil {
				http.Error(w, fmt.Sprintf("Invalid runTimeout %q: %v", req.RunTimeout, err), http.StatusBadRequest)
				return
			}
			batchSize := req.BatchSize
			if batchSize <= 0 {
				batchSize = defaultBatchSize
			}
			if batchSize > 200 {
				batchSize = 200
			}
			deadline, err := parseBeijingTime(req.Deadline)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			now := batchNow()
			if !deadline.After(now.Add(time.Minute)) {
				http.Error(w, "deadline must be at least 1 minute in the future (Beijing time)", http.StatusBadRequest)
				return
			}
			startTime := now
			if req.StartTime != "" {
				startTime, err = parseBeijingTime(req.StartTime)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if !startTime.After(now) {
					http.Error(w, "startTime must be in the future (Beijing time); omit it to start immediately", http.StatusBadRequest)
					return
				}
				if !startTime.Before(deadline) {
					http.Error(w, "startTime must be earlier than deadline", http.StatusBadRequest)
					return
				}
			}
			if !wc.isReady() {
				http.Error(w, "workspace informer cache not synced yet", http.StatusServiceUnavailable)
				return
			}
			targets := enumerateBatchTargets(wc, namespace)
			if len(targets) == 0 {
				http.Error(w, fmt.Sprintf("no Sleeping/Stopped workspaces found in namespace %q", namespace), http.StatusUnprocessableEntity)
				return
			}
			owner, _ := os.Hostname()
			initialState := batchStateRunning
			if startTime.After(now) {
				initialState = batchStateWaiting
			}
			doc := &batchDocument{
				FormatVersion: batchFormatVersionV2,
				Owner:         owner,
				State:         initialState,
				Namespace:     namespace,
				Image:         req.Config.Image,
				BatchSize:     batchSize,
				WakeWindow:    wakeWindow,
				RunTimeout:    runTimeout,
				StartTime:     startTime,
				Deadline:      deadline,
				Total:         len(targets),
				StartedAt:     now,
				UpdatedAt:     now,
				Items:         targets,
				Config:        req.Config,
			}
			if err := claimBatchTask(ctx, c, doc); err != nil {
				if err == errBatchBusy {
					http.Error(w, "a batch restart task is already active on another replica", http.StatusConflict)
					return
				}
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			go runBatchLoop(ctx, c, wc, owner)
			log.Printf("Batch restart started: %d targets in namespace %s, batchSize=%d, wakeWindow=%s, deadline=%s",
				len(targets), namespace, batchSize, wakeWindow, deadline.In(beijingLoc).Format("2006-01-02 15:04"))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(statusFromDoc(doc))
		case http.MethodDelete:
			var savedDoc *batchDocument
			for attempt := 0; attempt < 4; attempt++ {
				doc, rv, err := readBatchDoc(r.Context(), c)
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				if doc == nil {
					http.Error(w, "no batch restart task exists", http.StatusNotFound)
					return
				}
				if doc.isActive() && !doc.StopRequested {
					doc.StopRequested = true
					if doc.State == batchStateRunning || doc.State == batchStateWaiting {
						doc.State = batchStateStopping
						for i := range doc.Items {
							if doc.Items[i].State == itemStatePending {
								doc.Items[i].State = itemStateSkipped
							}
						}
					}
					doc.UpdatedAt = batchNow()
					if err := saveBatchDoc(r.Context(), c, doc, rv); err != nil {
						if errors.Is(err, errBatchConflict) || apierrors.IsConflict(err) {
							continue
						}
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
					log.Printf("Batch restart stop requested by operator")
				}
				savedDoc = doc
				break
			}
			if savedDoc == nil {
				http.Error(w, "concurrent update conflict while stopping batch restart", http.StatusConflict)
				return
			}
			writeBatchStatus(w, statusFromDoc(savedDoc))
		default:
			w.Header().Set("Allow", "GET, POST, DELETE")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})
}
