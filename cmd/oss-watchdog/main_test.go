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

package main

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestLoadOSSConfigFromStorageClassAndSecret(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	if err := storagev1.AddToScheme(scheme); err != nil {
		t.Fatalf("storage scheme: %v", err)
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&storagev1.StorageClass{
			ObjectMeta:  metav1.ObjectMeta{Name: "alicloud-oss"},
			Provisioner: "ossplugin.csi.alibabacloud.com",
			Parameters: map[string]string{
				"bucket": "ws-bucket",
				"url":    "http://oss-cn-hangzhou-internal.aliyuncs.com",
				"csi.storage.k8s.io/provisioner-secret-name":      "oss-secret",
				"csi.storage.k8s.io/provisioner-secret-namespace": "default",
			},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "oss-secret", Namespace: "default"},
			Data: map[string][]byte{
				"akId":     []byte("ak-from-secret"),
				"akSecret": []byte("sk-from-secret"),
			},
		},
	).Build()

	cfg, err := loadOSSConfig(context.Background(), c, "alicloud-oss", "oss-watchdog-canary-pv", "default", ".oss-canary")
	if err != nil {
		t.Fatalf("loadOSSConfig: %v", err)
	}
	if cfg.Bucket != "ws-bucket" || cfg.AccessKeyID != "ak-from-secret" || cfg.AccessKeySecret != "sk-from-secret" || cfg.SigVersion != "v1" {
		t.Fatalf("unexpected OSSConfig: %+v", cfg)
	}
}
