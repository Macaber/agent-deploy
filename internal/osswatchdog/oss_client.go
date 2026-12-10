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
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// OSSConfig configures direct HTTP verification against Aliyun OSS (supporting V1 & V4 signatures).
type OSSConfig struct {
	Endpoint        string
	Bucket          string
	AccessKeyID     string
	AccessKeySecret string
	SigVersion      string // "v1" (default) or "v4"
	Region          string
	Prefix          string // default ".oss-canary"
	ForcePathStyle  bool
}

// OSSObjectMeta describes a single object returned by ListObjectsV2.
type OSSObjectMeta struct {
	Key          string
	Size         int64
	LastModified time.Time
}

// OSSClient verifies objects directly against OSS without going through FUSE.
type OSSClient interface {
	HeadObject(ctx context.Context, key string) (exists bool, size int64, etag string, err error)
	GetObjectSHA256(ctx context.Context, key string) (size int64, sha256Hex string, err error)
	DeleteObject(ctx context.Context, key string) error
	ListObjectsPrefix(ctx context.Context, prefix string) ([]OSSObjectMeta, error)
}

// HTTPOSSClient implements OSSClient using Go stdlib HTTP and HMAC signing.
type HTTPOSSClient struct {
	cfg        OSSConfig
	baseURL    *url.URL
	pathStyle  bool
	httpClient *http.Client
	nowFn      func() time.Time
}

// NewHTTPOSSClient validates cfg and returns a ready OSSClient.
func NewHTTPOSSClient(cfg OSSConfig, httpClient *http.Client) (*HTTPOSSClient, error) {
	ep := strings.TrimSpace(cfg.Endpoint)
	if ep == "" {
		return nil, fmt.Errorf("oss endpoint is required")
	}
	if !strings.HasPrefix(ep, "http://") && !strings.HasPrefix(ep, "https://") {
		ep = "http://" + ep
	}
	parsed, err := url.Parse(ep)
	if err != nil {
		return nil, fmt.Errorf("invalid oss endpoint %q: %w", cfg.Endpoint, err)
	}
	if strings.TrimSpace(cfg.Bucket) == "" {
		return nil, fmt.Errorf("oss bucket is required")
	}
	if strings.TrimSpace(cfg.AccessKeyID) == "" || strings.TrimSpace(cfg.AccessKeySecret) == "" {
		return nil, fmt.Errorf("oss credentials are required")
	}
	if cfg.SigVersion == "" {
		cfg.SigVersion = "v1"
	}
	cfg.SigVersion = strings.ToLower(strings.TrimSpace(cfg.SigVersion))
	if cfg.SigVersion != "v1" && cfg.SigVersion != "v4" {
		return nil, fmt.Errorf("unsupported oss sigVersion %q (want v1 or v4)", cfg.SigVersion)
	}
	if cfg.SigVersion == "v4" && strings.TrimSpace(cfg.Region) == "" {
		cfg.Region = inferRegionFromEndpoint(parsed.Hostname())
		if cfg.Region == "" {
			return nil, fmt.Errorf("oss region is required when sigVersion=v4")
		}
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}

	host := parsed.Hostname()
	pathStyle := cfg.ForcePathStyle || host == "localhost" || net.ParseIP(host) != nil

	return &HTTPOSSClient{
		cfg:        cfg,
		baseURL:    parsed,
		pathStyle:  pathStyle,
		httpClient: httpClient,
		nowFn:      time.Now,
	}, nil
}

func inferRegionFromEndpoint(host string) string {
	// e.g. oss-cn-hangzhou-internal.aliyuncs.com or oss-cn-hangzhou.aliyuncs.com
	parts := strings.Split(host, ".")
	if len(parts) == 0 {
		return ""
	}
	first := parts[0]
	if !strings.HasPrefix(first, "oss-") {
		return ""
	}
	first = strings.TrimPrefix(first, "oss-")
	first = strings.TrimSuffix(first, "-internal")
	return first
}

func (c *HTTPOSSClient) buildRequest(ctx context.Context, method, key string, query url.Values) (*http.Request, error) {
	cleanKey := strings.TrimLeft(key, "/")
	u := *c.baseURL
	if c.pathStyle {
		u.Host = c.baseURL.Host
		if cleanKey == "" {
			u.Path = "/" + c.cfg.Bucket + "/"
		} else {
			u.Path = "/" + c.cfg.Bucket + "/" + cleanKey
		}
	} else {
		hostPort := c.baseURL.Host
		if strings.Contains(hostPort, ":") {
			h, p, _ := net.SplitHostPort(hostPort)
			u.Host = c.cfg.Bucket + "." + h + ":" + p
		} else {
			u.Host = c.cfg.Bucket + "." + hostPort
		}
		if cleanKey == "" {
			u.Path = "/"
		} else {
			u.Path = "/" + cleanKey
		}
	}
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return nil, err
	}
	now := c.nowFn().UTC()
	if c.cfg.SigVersion == "v4" {
		c.signV4(req, cleanKey, query, now)
	} else {
		c.signV1(req, cleanKey, now)
	}
	return req, nil
}

func (c *HTTPOSSClient) signV1(req *http.Request, cleanKey string, now time.Time) {
	dateStr := now.Format(http.TimeFormat)
	req.Header.Set("Date", dateStr)

	canonicalResource := "/" + c.cfg.Bucket + "/"
	if cleanKey != "" {
		canonicalResource += cleanKey
	}
	stringToSign := req.Method + "\n\n\n" + dateStr + "\n" + canonicalResource

	mac := hmac.New(sha1.New, []byte(c.cfg.AccessKeySecret))
	_, _ = mac.Write([]byte(stringToSign))
	sig := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	req.Header.Set("Authorization", "OSS "+c.cfg.AccessKeyID+":"+sig)
}

func (c *HTTPOSSClient) signV4(req *http.Request, cleanKey string, query url.Values, now time.Time) {
	dateISO := now.Format("20060102T150405Z")
	shortDate := now.Format("20060102")
	const emptyPayloadHash = "UNSIGNED-PAYLOAD"

	req.Header.Set("x-oss-date", dateISO)
	req.Header.Set("x-oss-content-sha256", emptyPayloadHash)

	canonicalURI := "/" + c.cfg.Bucket + "/"
	if cleanKey != "" {
		canonicalURI += ossPercentEncodePath(cleanKey)
	}

	canonicalQuery := encodeOSSV4Query(query)
	canonicalHeaders := fmt.Sprintf("host:%s\nx-oss-content-sha256:%s\nx-oss-date:%s\n",
		req.URL.Host, emptyPayloadHash, dateISO)
	additionalHeaders := "host"

	canonicalReq := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders,
		additionalHeaders,
		emptyPayloadHash,
	}, "\n")

	reqHash := sha256.Sum256([]byte(canonicalReq))
	scope := fmt.Sprintf("%s/%s/oss/aliyun_v4_request", shortDate, c.cfg.Region)
	stringToSign := strings.Join([]string{
		"OSS4-HMAC-SHA256",
		dateISO,
		scope,
		hex.EncodeToString(reqHash[:]),
	}, "\n")

	kDate := hmacSHA256([]byte("aliyun_v4"+c.cfg.AccessKeySecret), shortDate)
	kRegion := hmacSHA256(kDate, c.cfg.Region)
	kService := hmacSHA256(kRegion, "oss")
	kSigning := hmacSHA256(kService, "aliyun_v4_request")
	sig := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	auth := fmt.Sprintf("OSS4-HMAC-SHA256 Credential=%s/%s, AdditionalHeaders=%s, Signature=%s",
		c.cfg.AccessKeyID, scope, additionalHeaders, sig)
	req.Header.Set("Authorization", auth)
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

func ossPercentEncodePath(path string) string {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		parts[i] = ossPercentEncode(p)
	}
	return strings.Join(parts, "/")
}

func ossPercentEncode(s string) string {
	escaped := url.QueryEscape(s)
	escaped = strings.ReplaceAll(escaped, "+", "%20")
	escaped = strings.ReplaceAll(escaped, "*", "%2A")
	escaped = strings.ReplaceAll(escaped, "%7E", "~")
	return escaped
}

func encodeOSSV4Query(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		vals := q[k]
		if len(vals) == 0 {
			parts = append(parts, ossPercentEncode(k))
			continue
		}
		for _, v := range vals {
			if v == "" {
				parts = append(parts, ossPercentEncode(k))
			} else {
				parts = append(parts, ossPercentEncode(k)+"="+ossPercentEncode(v))
			}
		}
	}
	return strings.Join(parts, "&")
}

// HeadObject checks whether key exists in the configured OSS bucket and returns its size and ETag.
func (c *HTTPOSSClient) HeadObject(ctx context.Context, key string) (bool, int64, string, error) {
	req, err := c.buildRequest(ctx, http.MethodHead, key, nil)
	if err != nil {
		return false, 0, "", err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return false, 0, "", nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, 0, "", fmt.Errorf("HEAD %s returned HTTP %d", key, resp.StatusCode)
	}
	var size int64
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		if parsed, parseErr := strconv.ParseInt(cl, 10, 64); parseErr == nil {
			size = parsed
		}
	}
	etag := strings.Trim(resp.Header.Get("ETag"), `"`)
	return true, size, etag, nil
}

// GetObjectSHA256 downloads key directly from OSS and computes its byte size and SHA-256 hex digest.
func (c *HTTPOSSClient) GetObjectSHA256(ctx context.Context, key string) (int64, string, error) {
	req, err := c.buildRequest(ctx, http.MethodGet, key, nil)
	if err != nil {
		return 0, "", err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return 0, "", fmt.Errorf("object %s not found (HTTP 404)", key)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return 0, "", fmt.Errorf("GET %s returned HTTP %d: %s", key, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	h := sha256.New()
	n, err := io.Copy(h, resp.Body)
	if err != nil {
		return 0, "", fmt.Errorf("read object %s body: %w", key, err)
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// DeleteObject deletes key directly via OSS HTTP API. 404 is treated as success.
func (c *HTTPOSSClient) DeleteObject(ctx context.Context, key string) error {
	req, err := c.buildRequest(ctx, http.MethodDelete, key, nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("DELETE %s returned HTTP %d: %s", key, resp.StatusCode, strings.TrimSpace(string(body)))
}

type listBucketResultXML struct {
	Contents []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	} `xml:"Contents"`
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
}

// ListObjectsPrefix lists objects under prefix using OSS ListObjectsV2.
func (c *HTTPOSSClient) ListObjectsPrefix(ctx context.Context, prefix string) ([]OSSObjectMeta, error) {
	var out []OSSObjectMeta
	token := ""
	for {
		q := url.Values{}
		q.Set("list-type", "2")
		if prefix != "" {
			q.Set("prefix", strings.TrimLeft(prefix, "/"))
		}
		if token != "" {
			q.Set("continuation-token", token)
		}
		req, err := c.buildRequest(ctx, http.MethodGet, "", q)
		if err != nil {
			return nil, err
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("list prefix %q returned HTTP %d: %s", prefix, resp.StatusCode, strings.TrimSpace(string(body)))
		}

		var parsed listBucketResultXML
		if err := xml.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("decode ListBucketResult XML: %w", err)
		}
		for _, item := range parsed.Contents {
			lm, _ := time.Parse(time.RFC3339, item.LastModified)
			out = append(out, OSSObjectMeta{
				Key:          item.Key,
				Size:         item.Size,
				LastModified: lm,
			})
		}
		if !parsed.IsTruncated || parsed.NextContinuationToken == "" {
			break
		}
		token = parsed.NextContinuationToken
	}
	return out, nil
}
