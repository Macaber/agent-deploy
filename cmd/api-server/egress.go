package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/example/workspace-operator/internal/egress"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type egressDocument struct {
	ConfirmModeChange bool          `json:"confirmModeChange,omitempty"`
	Config            egress.Config `json:"config"`
	ResourceVersion   string        `json:"resourceVersion"`
	Revision          string        `json:"revision"`
	State             string        `json:"state"`
	Warnings          []string      `json:"warnings,omitempty"`
}

// Authentication is deliberately the same optional portal authentication used
// elsewhere. Ordinary Workspace handlers retain their existing public access.
func egressConfigHandler(k client.Client) http.HandlerFunc {
	return requireAuth(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		namespace := egress.Namespace()
		switch r.Method {
		case http.MethodGet:
			c, version, err := egress.Read(r.Context(), k, namespace)
			state := "saved"
			if apierrors.IsNotFound(err) {
				c = egress.Config{Mode: egress.ModeLegacy}
				err = nil
				state = "unconfigured"
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			var warnings []string
			if err := c.MigrationCheck(); c.EffectiveMode() == egress.ModeAllowlist && err != nil {
				warnings = append(warnings, err.Error())
			}
			if protected, inventoryErr := readProtectedInventory(r.Context(), k); inventoryErr == nil {
				if err := c.CheckProtected(protected); err != nil {
					warnings = append(warnings, err.Error())
				}
			}
			_ = json.NewEncoder(w).Encode(egressDocument{Config: c, ResourceVersion: version, Revision: c.Revision(), State: state, Warnings: warnings})
		case http.MethodPut:
			r.Body = http.MaxBytesReader(w, r.Body, 256*1024)
			var doc egressDocument
			decoder := json.NewDecoder(r.Body)
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&doc); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var trailing any
			if err := decoder.Decode(&trailing); err != io.EOF {
				http.Error(w, "Expected one JSON document", http.StatusBadRequest)
				return
			}
			if err := doc.Config.Validate(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			// Saving an allowlist that cannot be migrated leaves every Workspace
			// pending with no reason on the page; reject it here instead.
			if doc.Config.EffectiveMode() == egress.ModeAllowlist {
				if err := doc.Config.MigrationCheck(); err != nil {
					http.Error(w, err.Error(), http.StatusUnprocessableEntity)
					return
				}
			}
			warning := ""
			protected, inventoryErr := readProtectedInventory(r.Context(), k)
			switch {
			case inventoryErr != nil:
				// The Operator still enforces the inventory; only the early check is skipped.
				warning = "protected network inventory unavailable; direct rules were not prechecked: " + inventoryErr.Error()
			case doc.Config.EffectiveMode() == egress.ModeAllowlist && len(protected) == 0:
				http.Error(w, "protected network inventory is required in configmap "+egress.BoundaryConfigMapName+" before allowlist can be saved", http.StatusUnprocessableEntity)
				return
			default:
				if err := doc.Config.CheckProtected(protected); err != nil {
					http.Error(w, err.Error(), http.StatusUnprocessableEntity)
					return
				}
			}
			previous, _, readErr := egress.Read(r.Context(), k, namespace)
			if apierrors.IsNotFound(readErr) {
				previous.Mode = egress.ModeLegacy
			} else if readErr != nil {
				http.Error(w, readErr.Error(), http.StatusServiceUnavailable)
				return
			}
			if previous.EffectiveMode() != doc.Config.EffectiveMode() && !doc.ConfirmModeChange {
				http.Error(w, "Mode change rebuilds Workspace Pods and interrupts connections; confirmModeChange is required", http.StatusUnprocessableEntity)
				return
			}
			if err := egress.Save(r.Context(), k, namespace, doc.ResourceVersion, doc.Config); err != nil {
				status := http.StatusInternalServerError
				if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
					status = http.StatusConflict
				}
				http.Error(w, err.Error(), status)
				return
			}
			// Saving is not a claim that the controller or any proxy has loaded it.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			result := map[string]string{"state": "saved", "revision": doc.Config.Revision()}
			if warning != "" {
				result["warning"] = warning
			}
			_ = json.NewEncoder(w).Encode(result)
		default:
			w.Header().Set("Allow", "GET, PUT")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})
}

// readProtectedInventory loads the Operator's protected network inventory from
// the boundary ConfigMap. Any read failure is returned so the caller can skip
// the early check rather than block saves on RBAC or ordering gaps.
func readProtectedInventory(ctx context.Context, k client.Client) ([]string, error) {
	cm := &corev1.ConfigMap{}
	if err := k.Get(ctx, types.NamespacedName{Namespace: egress.Namespace(), Name: egress.BoundaryConfigMapName}, cm); err != nil {
		return nil, err
	}
	return egress.ParseProtectedCIDRs(cm.Data[egress.BoundaryProtectedKey]), nil
}
