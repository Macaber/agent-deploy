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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHTTPOSSClient_V1AndV4SigningAndOperations(t *testing.T) {
	payload := []byte("oss-canary-hello-world")
	sum := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(sum[:])

	var lastAuth string
	var gotListType string
	deleted := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth = r.Header.Get("Authorization")
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/my-bucket/.oss-canary/test.bin":
			if deleted {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.Header().Set("ETag", `"abc123"`)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/my-bucket/.oss-canary/test.bin":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		case r.Method == http.MethodDelete && r.URL.Path == "/my-bucket/.oss-canary/test.bin":
			deleted = true
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/my-bucket/":
			gotListType = r.URL.Query().Get("list-type")
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult>
  <IsTruncated>false</IsTruncated>
  <Contents>
    <Key>.oss-canary/test.bin</Key>
    <Size>%d</Size>
    <LastModified>2026-12-08T08:00:00Z</LastModified>
  </Contents>
</ListBucketResult>`, len(payload))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// V1 signing test (path-style auto-enabled for 127.0.0.1)
	v1Client, err := NewHTTPOSSClient(OSSConfig{
		Endpoint:        srv.URL,
		Bucket:          "my-bucket",
		AccessKeyID:     "ak-test",
		AccessKeySecret: "sk-test",
		SigVersion:      "v1",
	}, srv.Client())
	if err != nil {
		t.Fatalf("NewHTTPOSSClient v1: %v", err)
	}
	v1Client.nowFn = func() time.Time { return time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC) }

	exists, size, etag, err := v1Client.HeadObject(context.Background(), ".oss-canary/test.bin")
	if err != nil || !exists || size != int64(len(payload)) || etag != "abc123" {
		t.Fatalf("HeadObject = (%v, %d, %q, %v)", exists, size, etag, err)
	}
	if !strings.HasPrefix(lastAuth, "OSS ak-test:") {
		t.Fatalf("expected OSS v1 Authorization header, got %q", lastAuth)
	}

	gotSize, gotSHA, err := v1Client.GetObjectSHA256(context.Background(), ".oss-canary/test.bin")
	if err != nil || gotSize != int64(len(payload)) || gotSHA != wantSHA {
		t.Fatalf("GetObjectSHA256 = (%d, %q, %v), want (%d, %q)", gotSize, gotSHA, err, len(payload), wantSHA)
	}

	objs, err := v1Client.ListObjectsPrefix(context.Background(), ".oss-canary/")
	if err != nil || gotListType != "2" || len(objs) != 1 || objs[0].Key != ".oss-canary/test.bin" {
		t.Fatalf("ListObjectsPrefix = (%+v, list-type=%q, err=%v)", objs, gotListType, err)
	}

	if err := v1Client.DeleteObject(context.Background(), ".oss-canary/test.bin"); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	exists, _, _, err = v1Client.HeadObject(context.Background(), ".oss-canary/test.bin")
	if err != nil || exists {
		t.Fatalf("expected deleted object absent, got exists=%v err=%v", exists, err)
	}

	// V4 signing test
	deleted = false
	v4Client, err := NewHTTPOSSClient(OSSConfig{
		Endpoint:        srv.URL,
		Bucket:          "my-bucket",
		AccessKeyID:     "ak-test",
		AccessKeySecret: "sk-test",
		SigVersion:      "v4",
		Region:          "cn-hangzhou",
	}, srv.Client())
	if err != nil {
		t.Fatalf("NewHTTPOSSClient v4: %v", err)
	}
	_, _, _, err = v4Client.HeadObject(context.Background(), ".oss-canary/test.bin")
	if err != nil {
		t.Fatalf("v4 HeadObject: %v", err)
	}
	if !strings.HasPrefix(lastAuth, "OSS4-HMAC-SHA256 Credential=ak-test/") || !strings.Contains(lastAuth, "/cn-hangzhou/oss/aliyun_v4_request") {
		t.Fatalf("expected OSS4-HMAC-SHA256 header, got %q", lastAuth)
	}
}
