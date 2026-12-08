package egress

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// ReplaceRoutes uses a same-directory rename, the filesystem notification Envoy
// subscribes to. Production runs on Linux. No in-place edits or symlink swaps.
func ReplaceRoutes(path string, c Config) error {
	data, err := c.Routes()
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".routes-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if err = f.Chmod(0644); err != nil {
		_ = f.Close()
		return err
	}
	if _, err = f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// LoadedRevision inspects the active named RDS resource, not an arbitrary
// occurrence of version_info or a filesystem write acknowledgement. It returns
// the version Envoy is actually serving together with any rejection of a newer
// update: a rejected update leaves the previous version active, and callers
// that only need "is the data plane serving something" must not treat that as
// dead. Both admin shapes are accepted: the full dump nests entries under
// RoutesConfigDump.dynamic_route_configs, the filtered dump
// (?resource=dynamic_route_configs) flattens them into configs[] entries typed
// RoutesConfigDump.DynamicRouteConfig.
func LoadedRevision(data []byte) (string, error) {
	type entry struct {
		Version string `json:"version_info"`
		Route   struct {
			Name string `json:"name"`
		} `json:"route_config"`
		Error json.RawMessage `json:"error_state"`
	}
	var dump struct {
		Configs []struct {
			// Embedded entry lets encoding/json promote the flattened fields.
			entry
			Type   string  `json:"@type"`
			Nested []entry `json:"dynamic_route_configs"`
		} `json:"configs"`
	}
	if err := json.Unmarshal(data, &dump); err != nil {
		return "", err
	}
	resolve := func(e entry) (string, error, bool) {
		if e.Route.Name != "egress" {
			return "", nil, false
		}
		if len(e.Error) > 0 && string(e.Error) != "null" {
			return e.Version, fmt.Errorf("Envoy rejected route configuration: %s", e.Error), true
		}
		if e.Version == "" {
			return "", fmt.Errorf("active route has no version"), true
		}
		return e.Version, nil, true
	}
	for _, c := range dump.Configs {
		switch c.Type {
		case "", "type.googleapis.com/envoy.admin.v3.RoutesConfigDump", "type.googleapis.com/envoy.admin.v3.RoutesConfigDump.DynamicRouteConfig":
		default:
			continue
		}
		if v, err, ok := resolve(c.entry); ok {
			return v, err
		}
		for _, e := range c.Nested {
			if v, err, ok := resolve(e); ok {
				return v, err
			}
		}
	}
	return "", fmt.Errorf("egress routes have not been loaded")
}
