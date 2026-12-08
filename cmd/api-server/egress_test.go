package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/example/workspace-operator/internal/egress"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestEgressOptionalAuthAndConflicts(t *testing.T) {
	previousEnabled, previousToken := authEnabled, expectedToken
	t.Cleanup(func() { authEnabled = previousEnabled; expectedToken = previousToken })
	t.Setenv("EGRESS_CONFIG_NAMESPACE", "test")
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	k := fake.NewClientBuilder().WithScheme(scheme).Build()
	handler := egressConfigHandler(k)
	request := func(method string, doc egressDocument, token string) *httptest.ResponseRecorder {
		b, _ := json.Marshal(doc)
		r := httptest.NewRequest(method, "/api/egress/config", bytes.NewReader(b))
		if token != "" {
			r.AddCookie(&http.Cookie{Name: "session_token", Value: token})
		}
		w := httptest.NewRecorder()
		handler(w, r)
		return w
	}
	authEnabled = false
	c := egress.Config{Mode: egress.ModeLegacy, Domains: []egress.Domain{{Host: "model.example.com", Port: 443}}}
	if w := request(http.MethodPut, egressDocument{Config: c, ConfirmModeChange: true}, ""); w.Code != http.StatusAccepted {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := request(http.MethodPut, egressDocument{Config: c, ConfirmModeChange: true}, ""); w.Code != http.StatusConflict {
		t.Fatal("create overwrite accepted", w.Code)
	}
	_, version, err := egress.Read(context.Background(), k, "test")
	if err != nil {
		t.Fatal(err)
	}
	c.Domains[0].Port = 8443
	if w := request(http.MethodPut, egressDocument{Config: c, ResourceVersion: version}, ""); w.Code != http.StatusAccepted {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := request(http.MethodPut, egressDocument{Config: c, ResourceVersion: version}, ""); w.Code != http.StatusConflict {
		t.Fatal("stale write accepted", w.Code)
	}
	authEnabled = true
	expectedToken = "test-token"
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		if w := request(method, egressDocument{}, ""); w.Code != http.StatusUnauthorized {
			t.Fatal("anonymous authenticated-mode access", method, w.Code)
		}
	}
	if w := request(http.MethodGet, egressDocument{}, expectedToken); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestUnconfirmedModeDoesNotOverwriteSavedRules(t *testing.T) {
	previous := authEnabled
	authEnabled = false
	t.Cleanup(func() { authEnabled = previous })
	t.Setenv("EGRESS_CONFIG_NAMESPACE", "test")
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	k := fake.NewClientBuilder().WithScheme(scheme).Build()
	original := egress.Config{Domains: []egress.Domain{{Host: "model.example.com", Port: 443}}}
	if err := egress.Save(context.Background(), k, "test", "", original); err != nil {
		t.Fatal(err)
	}
	_, version, err := egress.Read(context.Background(), k, "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []egress.Mode{egress.ModeLegacy, egress.ModeUnrestricted} {
		target := original
		target.Mode = mode
		body, err := json.Marshal(egressDocument{Config: target, ResourceVersion: version})
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		egressConfigHandler(k)(response, httptest.NewRequest(http.MethodPut, "/api/egress/config", bytes.NewReader(body)))
		if response.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s: %d %s", mode, response.Code, response.Body.String())
		}
		saved, currentVersion, err := egress.Read(context.Background(), k, "test")
		if err != nil {
			t.Fatal(err)
		}
		if currentVersion != version || saved.Revision() != original.Revision() {
			t.Fatalf("%s changed saved rules despite rejection", mode)
		}
	}
}

func TestConfirmedModeSwitchPreservesRules(t *testing.T) {
	previous := authEnabled
	authEnabled = false
	t.Cleanup(func() { authEnabled = previous })
	t.Setenv("EGRESS_CONFIG_NAMESPACE", "test")
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	k := fake.NewClientBuilder().WithScheme(scheme).Build()
	cfg := egress.Config{Mode: egress.ModeLegacy, Domains: []egress.Domain{{Host: "model.example.com", Port: 443}}, Services: dnsServices}
	if err := egress.Save(context.Background(), k, "test", "", cfg); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []egress.Mode{egress.ModeAllowlist, egress.ModeUnrestricted, egress.ModeLegacy, egress.ModeUnrestricted, egress.ModeAllowlist, egress.ModeLegacy} {
		_, version, err := egress.Read(context.Background(), k, "test")
		if err != nil {
			t.Fatal(err)
		}
		cfg.Mode = mode
		body, err := json.Marshal(egressDocument{Config: cfg, ResourceVersion: version, ConfirmModeChange: true})
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		egressConfigHandler(k)(response, httptest.NewRequest(http.MethodPut, "/api/egress/config", bytes.NewReader(body)))
		if response.Code != http.StatusAccepted {
			t.Fatalf("%s: %d %s", mode, response.Code, response.Body.String())
		}
		saved, _, err := egress.Read(context.Background(), k, "test")
		if err != nil {
			t.Fatal(err)
		}
		if saved.EffectiveMode() != mode || len(saved.Domains) != 1 || saved.Domains[0] != cfg.Domains[0] {
			t.Fatal("mode switch lost rules")
		}
	}
}

var dnsServices = []egress.Service{
	{Name: "dns-udp", Namespace: "kube-system", PodSelector: map[string]string{"k8s-app": "kube-dns"}, Protocol: "UDP", Port: 53},
	{Name: "dns-tcp", Namespace: "kube-system", PodSelector: map[string]string{"k8s-app": "kube-dns"}, Protocol: "TCP", Port: 53},
}

// An allowlist the Operator could never apply used to be saved (202) and only
// fail later as an unexplained pending list. The prechecks reject it up front;
// when the inventory cannot be read the save proceeds with a warning instead
// of blocking on RBAC or ordering gaps, because the Operator still enforces it.
func TestEgressPUTRejectsUnmigratableAllowlistAndProtectedDirectRules(t *testing.T) {
	previous := authEnabled
	authEnabled = false
	t.Cleanup(func() { authEnabled = previous })
	t.Setenv("EGRESS_CONFIG_NAMESPACE", "test")
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	k := fake.NewClientBuilder().WithScheme(scheme).Build()
	put := func(c egress.Config) *httptest.ResponseRecorder {
		_, version, _ := egress.Read(context.Background(), k, "test")
		body, err := json.Marshal(egressDocument{Config: c, ConfirmModeChange: true, ResourceVersion: version})
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		egressConfigHandler(k)(w, httptest.NewRequest(http.MethodPut, "/api/egress/config", bytes.NewReader(body)))
		return w
	}
	domain := []egress.Domain{{Host: "model.example.com", Port: 443}}
	clusterIPDNS := []egress.IP{{CIDR: "10.243.0.10/32", Protocol: "UDP", Port: 53}, {CIDR: "10.243.0.10/32", Protocol: "TCP", Port: 53}}

	// Allowlist without DNS rules: rejected even though syntactically valid.
	w := put(egress.Config{Mode: egress.ModeAllowlist, Domains: domain})
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "DNS") {
		t.Fatalf("unmigratable allowlist accepted: %d %s", w.Code, w.Body.String())
	}
	// Legacy needs no DNS; with no boundary ConfigMap the inventory precheck is skipped with a warning.
	w = put(egress.Config{Mode: egress.ModeLegacy, Domains: domain})
	if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), "inventory unavailable") {
		t.Fatalf("legacy save blocked or missing warning: %d %s", w.Code, w.Body.String())
	}
	// With the inventory present, the runbook's old ClusterIP DNS rule is refused
	// even while in legacy, because the rules carry over on the next switch.
	boundary := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: egress.BoundaryConfigMapName, Namespace: "test"}, Data: map[string]string{egress.BoundaryProtectedKey: "10.243.0.0/16, 10.244.0.0/16"}}
	if err := k.Create(context.Background(), boundary); err != nil {
		t.Fatal(err)
	}
	w = put(egress.Config{Mode: egress.ModeLegacy, Domains: domain, IPs: clusterIPDNS, Services: dnsServices})
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "targets protected addresses") {
		t.Fatalf("protected direct rule accepted: %d %s", w.Code, w.Body.String())
	}
	// A proper allowlist passes with no warning.
	w = put(egress.Config{Mode: egress.ModeAllowlist, Domains: domain, IPs: []egress.IP{{CIDR: "198.51.100.0/24", Protocol: "TCP", Port: 443}}, Services: dnsServices})
	if w.Code != http.StatusAccepted || strings.Contains(w.Body.String(), "warning") {
		t.Fatalf("valid allowlist rejected or warned: %d %s", w.Code, w.Body.String())
	}
	// Editing an already-saved allowlist runs the same gate: the runbook's old
	// ClusterIP DNS rule is refused even when the DNS services stay in place.
	saved, version, err := egress.Read(context.Background(), k, "test")
	if err != nil {
		t.Fatal(err)
	}
	saved.IPs = append(saved.IPs, clusterIPDNS...)
	body, _ := json.Marshal(egressDocument{Config: saved, ResourceVersion: version})
	w = httptest.NewRecorder()
	egressConfigHandler(k)(w, httptest.NewRequest(http.MethodPut, "/api/egress/config", bytes.NewReader(body)))
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "targets protected addresses") {
		t.Fatalf("direct-rule regression accepted on edit: %d %s", w.Code, w.Body.String())
	}
	// An inventory that exists but is empty cannot support allowlist.
	boundary.Data[egress.BoundaryProtectedKey] = ""
	if err := k.Update(context.Background(), boundary); err != nil {
		t.Fatal(err)
	}
	w = put(egress.Config{Mode: egress.ModeAllowlist, Domains: domain, Services: dnsServices})
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "inventory is required") {
		t.Fatalf("empty inventory accepted for allowlist: %d %s", w.Code, w.Body.String())
	}
}
