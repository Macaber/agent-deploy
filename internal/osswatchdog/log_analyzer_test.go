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

import "testing"

func TestAnalyzeFuseLogs(t *testing.T) {
	lines := []string{
		"2026-12-08 INFO mounted successfully",
		"2026-12-08 ERR HTTP 503 SlowDown: Please reduce your request rate",
		"2026-12-08 ERR HTTP 503 ServiceUnavailable",
		"2026-12-08 ERR AccessDenied by bucket policy",
		"2026-12-08 ERR SignatureDoesNotMatch",
		"2026-12-08 ERR write failed: ENOSPC no space left on device",
		"2026-12-08 ERR stat /workspace: Transport endpoint is not connected",
		"2026-12-08 ERR curl operation timed out",
	}

	got := AnalyzeFuseLogs(lines)
	counts := make(map[string]int, len(got))
	for _, m := range got {
		counts[m.Category] = m.Count
		if m.RootCause == "" || m.Recommendation == "" || m.Sample == "" {
			t.Fatalf("incomplete LogErrorMatch: %+v", m)
		}
	}

	want := map[string]int{
		"slowdown_503":           2,
		"access_denied":          1,
		"signature_mismatch":     1,
		"enospc":                 1,
		"transport_disconnected": 1,
		"network_timeout":        1,
	}
	for cat, wantCount := range want {
		if counts[cat] != wantCount {
			t.Errorf("category %s count = %d, want %d", cat, counts[cat], wantCount)
		}
	}
}
