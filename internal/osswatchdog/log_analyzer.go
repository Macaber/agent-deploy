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
	"regexp"
	"sort"
	"strings"
)

type logErrorRule struct {
	category       string
	patterns       []*regexp.Regexp
	rootCause      string
	recommendation string
}

var ossfsErrorRules = []logErrorRule{
	{
		category: "slowdown_503",
		patterns: []*regexp.Regexp{
			regexp.MustCompile(`(?i)(503|SlowDown|ServiceUnavailable|please reduce your request rate)`),
		},
		rootCause:      "OSS Bucket 触发 QPS/带宽限流（503 SlowDown），通常由高并发扫描目录、HeadObject/ListObjects 风暴引起。",
		recommendation: "通过 Grafana Top-10 噪邻面板排查高吞吐/高频扫描 Workspace，必要时评估降低并发或拆分 Bucket。",
	},
	{
		category: "access_denied",
		patterns: []*regexp.Regexp{
			regexp.MustCompile(`(?i)(AccessDenied|403 Forbidden|InvalidAccessKeyId|SecurityTokenExpired)`),
		},
		rootCause:      "OSS 访问凭证（AccessKey / RAM 权限）无效、过期或无权操作目标 Bucket 前缀。",
		recommendation: "检查 default/oss-secret 凭证及 RAM 授权，确认未被吊销或更改权限，并用主动同步探针复测。",
	},
	{
		category: "signature_mismatch",
		patterns: []*regexp.Regexp{
			regexp.MustCompile(`(?i)(SignatureDoesNotMatch|sigVersion)`),
		},
		rootCause:      "OSS 请求签名版本或 Region 与 Bucket 要求不匹配（如 2025-09-01 后新建公共云 Bucket 需 V4 签名）。",
		recommendation: "核对 StorageClass alicloud-oss 与 PV 中的 sigVersion / region / url 配置。",
	},
	{
		category: "enospc",
		patterns: []*regexp.Regexp{
			regexp.MustCompile(`(?i)(ENOSPC|no space left on device|disk full)`),
		},
		rootCause:      "宿主机或 FUSE Pod 临时缓存目录空间耗尽，无法写入缓存或分片。",
		recommendation: "检查目标节点磁盘使用率（df -h /var/lib/containerd /tmp），清理异常大文件或临时驱逐部分工作负载。",
	},
	{
		category: "transport_disconnected",
		patterns: []*regexp.Regexp{
			regexp.MustCompile(`(?i)(Transport endpoint is not connected|ENOTCONN|fuse: device not found|connection reset by peer)`),
		},
		rootCause:      "ossfs FUSE 进程异常退出或连接断开，业务容器内挂载点可能已变成失效状态（假 Running）。",
		recommendation: "检查 ack-csi-fuse 下对应 FUSE Pod 状态与退出码；若业务容器已报 ENOTCONN，需在业务侧重启恢复挂载。",
	},
	{
		category: "network_timeout",
		patterns: []*regexp.Regexp{
			regexp.MustCompile(`(?i)(timeout|timed out|unable to connect|could not resolve host|i/o timeout|connection refused)`),
		},
		rootCause:      "节点到内网 OSS Endpoint 的网络连通性异常、DNS 解析失败或请求超时。",
		recommendation: "检查目标节点网络及内网 OSS Endpoint 可达性，确认 StorageClass url 协议（http/https）和 PRIVATE_CLOUD_TAG=true 一致。",
	},
}

// AnalyzeFuseLogs scans ossfs / CSI log lines and groups matched error signatures.
func AnalyzeFuseLogs(lines []string) []LogErrorMatch {
	if len(lines) == 0 {
		return nil
	}
	type agg struct {
		rule   logErrorRule
		count  int
		sample string
	}
	byCategory := make(map[string]*agg)
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		for _, rule := range ossfsErrorRules {
			matched := false
			for _, re := range rule.patterns {
				if re.MatchString(line) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
			cur, ok := byCategory[rule.category]
			if !ok {
				sample := line
				if len(sample) > 240 {
					sample = sample[:240] + "..."
				}
				cur = &agg{rule: rule, sample: sample}
				byCategory[rule.category] = cur
			}
			cur.count++
			break
		}
	}
	if len(byCategory) == 0 {
		return nil
	}
	out := make([]LogErrorMatch, 0, len(byCategory))
	for _, item := range byCategory {
		out = append(out, LogErrorMatch{
			Category:       item.rule.category,
			Count:          item.count,
			Sample:         item.sample,
			RootCause:      item.rule.rootCause,
			Recommendation: item.rule.recommendation,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Category < out[j].Category
	})
	return out
}
