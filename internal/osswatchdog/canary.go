/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package osswatchdog

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrProbeInProgress is returned when a manual or scheduled canary run is already active.
var ErrProbeInProgress = errors.New("sync probe is already running")

// CanaryConfig configures the end-to-end FUSE -> OSS sync verification probe.
type CanaryConfig struct {
	MountDir           string
	Prefix             string
	SmallFileBytes     int64
	MultipartFileBytes int64
	VerifyTimeout      time.Duration
	VerifyPollInterval time.Duration
	TTL                time.Duration
	Interval           time.Duration
}

func (c *CanaryConfig) applyDefaults() {
	if c.Prefix == "" {
		c.Prefix = ".oss-canary"
	}
	c.Prefix = strings.Trim(c.Prefix, "/")
	if c.SmallFileBytes <= 0 {
		c.SmallFileBytes = 4096
	}
	if c.MultipartFileBytes <= 0 {
		c.MultipartFileBytes = 4 * 1024 * 1024
	}
	if c.VerifyTimeout <= 0 {
		c.VerifyTimeout = 15 * time.Second
	}
	if c.VerifyPollInterval <= 0 {
		c.VerifyPollInterval = 250 * time.Millisecond
	}
	if c.TTL <= 0 {
		c.TTL = 10 * time.Minute
	}
	if c.Interval <= 0 {
		c.Interval = 2 * time.Minute
	}
}

// CanaryRunner performs end-to-end write -> OSS verify -> double-insurance cleanup cycles.
type CanaryRunner struct {
	cfg     CanaryConfig
	oss     OSSClient
	metrics *Metrics
	nowFn   func() time.Time

	running atomic.Bool
	mu      sync.RWMutex
	latest  *CanaryResult
	seq     atomic.Uint64
}

// NewCanaryRunner constructs a CanaryRunner. oss may be nil when canary is unconfigured.
func NewCanaryRunner(cfg CanaryConfig, ossClient OSSClient, metrics *Metrics) *CanaryRunner {
	cfg.applyDefaults()
	return &CanaryRunner{
		cfg:     cfg,
		oss:     ossClient,
		metrics: metrics,
		nowFn:   time.Now,
	}
}

// Configured reports whether both MountDir and OSSClient are available for probing.
func (r *CanaryRunner) Configured() bool {
	return r != nil && strings.TrimSpace(r.cfg.MountDir) != "" && r.oss != nil
}

// Latest returns a copy of the most recent CanaryResult, or nil if never executed.
func (r *CanaryRunner) Latest() *CanaryResult {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.latest == nil {
		return nil
	}
	cp := *r.latest
	cp.Steps = append([]CanaryStepResult(nil), r.latest.Steps...)
	return &cp
}

// Run executes a single end-to-end canary probe with small + multipart files and double cleanup.
func (r *CanaryRunner) Run(ctx context.Context, trigger string) (*CanaryResult, error) {
	if !r.Configured() {
		return nil, fmt.Errorf("oss canary is not configured (mountDir=%q, ossConfigured=%v)", r.cfg.MountDir, r.oss != nil)
	}
	if trigger == "" {
		trigger = "scheduled"
	}
	if !r.running.CompareAndSwap(false, true) {
		return nil, ErrProbeInProgress
	}
	defer r.running.Store(false)

	started := r.nowFn()
	runID := fmt.Sprintf("%d-%d", started.Unix(), r.seq.Add(1))
	result := &CanaryResult{
		RunID:     runID,
		Trigger:   trigger,
		StartedAt: started,
	}

	if err := os.MkdirAll(r.cfg.MountDir, 0o755); err != nil {
		result.FinishedAt = r.nowFn()
		result.TotalDurationMs = result.FinishedAt.Sub(started).Milliseconds()
		result.Error = fmt.Sprintf("prepare canary mount dir: %v", err)
		r.recordResult(result)
		return result, fmt.Errorf("%s", result.Error)
	}

	specs := []struct {
		name string
		size int64
	}{
		{name: "small_file", size: r.cfg.SmallFileBytes},
		{name: "multipart_file", size: r.cfg.MultipartFileBytes},
	}

	allOK := true
	var firstErr string
	for _, spec := range specs {
		step := r.runStep(ctx, runID, spec.name, spec.size)
		result.Steps = append(result.Steps, step)
		if !step.Verified || !step.CleanedUp || step.Error != "" {
			allOK = false
			if firstErr == "" {
				firstErr = step.Error
			}
		}
	}

	// Best-effort TTL GC for any stale canary files left by prior interrupted runs.
	r.cleanupStaleFiles(ctx)

	result.Success = allOK
	result.Error = firstErr
	result.FinishedAt = r.nowFn()
	result.TotalDurationMs = result.FinishedAt.Sub(started).Milliseconds()
	r.recordResult(result)
	return result, nil
}

func (r *CanaryRunner) runStep(ctx context.Context, runID, stepName string, sizeBytes int64) (step CanaryStepResult) {
	fileName := fmt.Sprintf("canary-%s-%s.bin", runID, stepName)
	localPath := filepath.Join(r.cfg.MountDir, fileName)
	objectKey := fileName
	if r.cfg.Prefix != "" {
		objectKey = r.cfg.Prefix + "/" + fileName
	}

	step = CanaryStepResult{
		Name:      stepName,
		SizeBytes: sizeBytes,
		ObjectKey: objectKey,
	}

	// Always guarantee cleanup on both FUSE and OSS even if write/verify fails or context cancels.
	defer func() {
		cleanStart := r.nowFn()
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		cleaned, cleanErr := r.ensureCleaned(cleanCtx, localPath, objectKey)
		step.CleanedUp = cleaned
		step.CleanupDurationMs = r.nowFn().Sub(cleanStart).Milliseconds()
		if r.metrics != nil {
			r.metrics.CanaryStepDuration.WithLabelValues(stepName, "cleanup").Observe(float64(step.CleanupDurationMs) / 1000.0)
		}
		if cleanErr != nil && step.Error == "" {
			step.Error = cleanErr.Error()
		}
	}()

	// 1. Write random payload via FUSE mount, sync, and close so ossfs flushes to OSS.
	writeStart := r.nowFn()
	checksum, writeErr := writeRandomFileAndClose(localPath, sizeBytes)
	step.WriteDurationMs = r.nowFn().Sub(writeStart).Milliseconds()
	step.Checksum = checksum
	if r.metrics != nil {
		r.metrics.CanaryStepDuration.WithLabelValues(stepName, "write").Observe(float64(step.WriteDurationMs) / 1000.0)
	}
	if writeErr != nil {
		step.Error = fmt.Sprintf("fuse write %s: %v", fileName, writeErr)
		return step
	}

	// 2. Verify directly via OSS HTTP API that object exists and SHA-256 matches.
	verifyStart := r.nowFn()
	verifyErr := r.verifyObjectInOSS(ctx, objectKey, sizeBytes, checksum)
	step.VerifyDurationMs = r.nowFn().Sub(verifyStart).Milliseconds()
	if r.metrics != nil {
		r.metrics.CanaryStepDuration.WithLabelValues(stepName, "verify").Observe(float64(step.VerifyDurationMs) / 1000.0)
	}
	if verifyErr != nil {
		step.Error = verifyErr.Error()
		return step
	}
	step.Verified = true
	return step
}

func writeRandomFileAndClose(path string, sizeBytes int64) (string, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	mw := io.MultiWriter(f, h)
	if _, err := io.CopyN(mw, rand.Reader, sizeBytes); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return "", fmt.Errorf("fsync: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("close: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (r *CanaryRunner) verifyObjectInOSS(ctx context.Context, objectKey string, wantSize int64, wantSHA string) error {
	deadline := r.nowFn().Add(r.cfg.VerifyTimeout)
	var lastErr error
	for {
		gotSize, gotSHA, err := r.oss.GetObjectSHA256(ctx, objectKey)
		if err == nil {
			if gotSize != wantSize {
				return fmt.Errorf("oss size mismatch for %s: got %d, want %d", objectKey, gotSize, wantSize)
			}
			if gotSHA != wantSHA {
				return fmt.Errorf("oss sha256 mismatch for %s: got %s, want %s", objectKey, gotSHA, wantSHA)
			}
			return nil
		}
		lastErr = err
		if r.nowFn().After(deadline) || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("verify %s cancelled: %w", objectKey, ctx.Err())
		case <-time.After(r.cfg.VerifyPollInterval):
		}
	}
	return fmt.Errorf("verify %s in OSS failed after %s: %w", objectKey, r.cfg.VerifyTimeout, lastErr)
}

func (r *CanaryRunner) ensureCleaned(ctx context.Context, localPath, objectKey string) (bool, error) {
	removeErr := os.Remove(localPath)
	if removeErr != nil && !os.IsNotExist(removeErr) {
		// Fall through to direct OSS DeleteObject fallback.
		if delErr := r.oss.DeleteObject(ctx, objectKey); delErr != nil {
			return false, fmt.Errorf("fuse remove (%v) and oss fallback delete (%v) failed", removeErr, delErr)
		}
	}

	// Confirm absence in OSS; if ossfs hasn't propagated unlink yet, delete directly via OSS API.
	waitEnd := r.nowFn().Add(3 * time.Second)
	for {
		exists, _, _, err := r.oss.HeadObject(ctx, objectKey)
		if err == nil && !exists {
			return true, nil
		}
		if r.nowFn().After(waitEnd) || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
			break
		case <-time.After(200 * time.Millisecond):
		}
	}

	if err := r.oss.DeleteObject(ctx, objectKey); err != nil {
		return false, fmt.Errorf("oss fallback delete %s: %w", objectKey, err)
	}
	exists, _, _, err := r.oss.HeadObject(ctx, objectKey)
	if err != nil {
		return false, fmt.Errorf("confirm cleanup %s: %w", objectKey, err)
	}
	if exists {
		return false, fmt.Errorf("object %s still exists after cleanup", objectKey)
	}
	return true, nil
}

func (r *CanaryRunner) cleanupStaleFiles(ctx context.Context) {
	cutoff := r.nowFn().Add(-r.cfg.TTL)
	if entries, err := os.ReadDir(r.cfg.MountDir); err == nil {
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasPrefix(entry.Name(), "canary-") {
				continue
			}
			info, infoErr := entry.Info()
			if infoErr == nil && info.ModTime().Before(cutoff) {
				_ = os.Remove(filepath.Join(r.cfg.MountDir, entry.Name()))
			}
		}
	}

	listPrefix := "canary-"
	if r.cfg.Prefix != "" {
		listPrefix = r.cfg.Prefix + "/canary-"
	}
	if objs, err := r.oss.ListObjectsPrefix(ctx, listPrefix); err == nil {
		for _, obj := range objs {
			if !obj.LastModified.IsZero() && obj.LastModified.Before(cutoff) {
				_ = r.oss.DeleteObject(ctx, obj.Key)
			}
		}
	}
}

func (r *CanaryRunner) recordResult(res *CanaryResult) {
	r.mu.Lock()
	cp := *res
	cp.Steps = append([]CanaryStepResult(nil), res.Steps...)
	r.latest = &cp
	r.mu.Unlock()

	if r.metrics != nil {
		r.metrics.ObserveCanary(res)
	}
}
