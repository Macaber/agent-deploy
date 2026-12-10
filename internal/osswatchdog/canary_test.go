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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type fakeOSSStore struct {
	mu           sync.Mutex
	mountDir     string
	prefix       string
	corruptData  bool
	extraObjects map[string]OSSObjectMeta
	deleteCalls  int
}

func (f *fakeOSSStore) keyToLocal(key string) string {
	name := key
	if f.prefix != "" && len(key) > len(f.prefix)+1 {
		name = key[len(f.prefix)+1:]
	}
	return filepath.Join(f.mountDir, filepath.Base(name))
}

func (f *fakeOSSStore) HeadObject(_ context.Context, key string) (bool, int64, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.extraObjects[key]; ok {
		return true, 128, "extra", nil
	}
	info, err := os.Stat(f.keyToLocal(key))
	if err != nil {
		if os.IsNotExist(err) {
			return false, 0, "", nil
		}
		return false, 0, "", err
	}
	return true, info.Size(), "etag", nil
}

func (f *fakeOSSStore) GetObjectSHA256(_ context.Context, key string) (int64, string, error) {
	f.mu.Lock()
	corrupt := f.corruptData
	f.mu.Unlock()

	data, err := os.ReadFile(f.keyToLocal(key))
	if err != nil {
		return 0, "", err
	}
	if corrupt && len(data) > 0 {
		data[0] ^= 0xff
	}
	sum := sha256.Sum256(data)
	return int64(len(data)), hex.EncodeToString(sum[:]), nil
}

func (f *fakeOSSStore) DeleteObject(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls++
	delete(f.extraObjects, key)
	err := os.Remove(f.keyToLocal(key))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (f *fakeOSSStore) ListObjectsPrefix(_ context.Context, _ string) ([]OSSObjectMeta, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]OSSObjectMeta, 0, len(f.extraObjects))
	for _, meta := range f.extraObjects {
		out = append(out, meta)
	}
	return out, nil
}

func TestCanaryRunner_SuccessCleansUpAndTTLGCs(t *testing.T) {
	mountDir := t.TempDir()
	staleLocal := filepath.Join(mountDir, "canary-stale.bin")
	if err := os.WriteFile(staleLocal, []byte("stale"), 0o644); err != nil {
		t.Fatalf("write stale file: %v", err)
	}
	oldTime := time.Now().Add(-30 * time.Minute)
	if err := os.Chtimes(staleLocal, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes stale file: %v", err)
	}

	store := &fakeOSSStore{
		mountDir: mountDir,
		prefix:   ".oss-canary",
		extraObjects: map[string]OSSObjectMeta{
			".oss-canary/canary-remote-stale.bin": {
				Key:          ".oss-canary/canary-remote-stale.bin",
				Size:         10,
				LastModified: oldTime,
			},
		},
	}

	metrics := NewMetrics()
	runner := NewCanaryRunner(CanaryConfig{
		MountDir:           mountDir,
		Prefix:             ".oss-canary",
		SmallFileBytes:     1024,
		MultipartFileBytes: 8192,
		VerifyTimeout:      2 * time.Second,
		VerifyPollInterval: 20 * time.Millisecond,
		TTL:                10 * time.Minute,
	}, store, metrics)

	res, err := runner.Run(context.Background(), "manual")
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !res.Success || len(res.Steps) != 2 {
		t.Fatalf("expected success with 2 steps, got %+v", res)
	}
	for _, st := range res.Steps {
		if !st.Verified || !st.CleanedUp || st.Error != "" {
			t.Fatalf("unexpected step result: %+v", st)
		}
	}

	// Verify both step files and stale TTL files were removed.
	entries, err := os.ReadDir(mountDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected mountDir empty after cleanup + TTL GC, got %d files", len(entries))
	}
	if len(store.extraObjects) != 0 {
		t.Fatalf("expected remote stale object deleted, remaining=%+v", store.extraObjects)
	}
}

func TestCanaryRunner_MismatchStillCleansUp(t *testing.T) {
	mountDir := t.TempDir()
	store := &fakeOSSStore{
		mountDir:    mountDir,
		prefix:      ".oss-canary",
		corruptData: true,
	}
	runner := NewCanaryRunner(CanaryConfig{
		MountDir:           mountDir,
		Prefix:             ".oss-canary",
		SmallFileBytes:     512,
		MultipartFileBytes: 1024,
		VerifyTimeout:      200 * time.Millisecond,
		VerifyPollInterval: 20 * time.Millisecond,
	}, store, nil)

	res, err := runner.Run(context.Background(), "scheduled")
	if err != nil {
		t.Fatalf("Run returned unexpected err: %v", err)
	}
	if res.Success || res.Error == "" {
		t.Fatalf("expected checksum mismatch failure, got %+v", res)
	}
	for _, st := range res.Steps {
		if !st.CleanedUp {
			t.Fatalf("expected step file cleaned up even on mismatch: %+v", st)
		}
	}
	entries, _ := os.ReadDir(mountDir)
	if len(entries) != 0 {
		t.Fatalf("expected no residual canary files on failure, got %d", len(entries))
	}
}

func TestCanaryRunner_RejectsConcurrentProbe(t *testing.T) {
	runner := NewCanaryRunner(CanaryConfig{MountDir: t.TempDir()}, &fakeOSSStore{}, nil)
	runner.running.Store(true)
	_, err := runner.Run(context.Background(), "manual")
	if !errors.Is(err, ErrProbeInProgress) {
		t.Fatalf("expected ErrProbeInProgress, got %v", err)
	}
}
