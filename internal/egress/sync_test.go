package egress

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAtomicRoutesKeepGoodFileOnInvalidConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.json")
	c := Config{Domains: []Domain{{Host: "good.example.com", Port: 443}}}
	if err := ReplaceRoutes(path, c); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	c.Domains[0].Host = "*.example.com"
	if err := ReplaceRoutes(path, c); err == nil {
		t.Fatal("invalid replacement accepted")
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("last valid snapshot lost")
	}
}
func TestLoadedRevisionRequiresActiveNamedRoute(t *testing.T) {
	fixtures := []struct {
		json    string
		want    string
		wantErr bool
	}{
		{`{"configs":[{"@type":"other","dynamic_route_configs":[{"version_info":"wrong","route_config":{"name":"egress"}}]}]}`, "", true},
		{`{"configs":[{"@type":"type.googleapis.com/envoy.admin.v3.RoutesConfigDump","dynamic_route_configs":[{"version_info":"right","route_config":{"name":"egress"}}]}]}`, "right", false},
		// A rejected update leaves the previous version active: report it with the error.
		{`{"configs":[{"@type":"type.googleapis.com/envoy.admin.v3.RoutesConfigDump","dynamic_route_configs":[{"version_info":"old","route_config":{"name":"egress"},"error_state":{"details":"invalid"}}]}]}`, "old", true},
		// Filtered dumps (?resource=dynamic_route_configs) flatten the entry into
		// configs[] with a DynamicRouteConfig @type (captured from Envoy v1.40.2).
		{`{"configs":[{"@type":"type.googleapis.com/envoy.admin.v3.RoutesConfigDump.DynamicRouteConfig","version_info":"628d4d93","route_config":{"@type":"type.googleapis.com/envoy.config.route.v3.RouteConfiguration","name":"egress"},"last_updated":"2026-12-07T12:17:17.123Z"}]}`, "628d4d93", false},
		{`{"configs":[{"@type":"type.googleapis.com/envoy.admin.v3.RoutesConfigDump.DynamicRouteConfig","version_info":"old","route_config":{"name":"egress"},"error_state":{"details":"invalid"}}]}`, "old", true},
		{`{"configs":[{"@type":"type.googleapis.com/envoy.admin.v3.RoutesConfigDump.DynamicRouteConfig","route_config":{"name":"egress"}}]}`, "", true},
		{`{"configs":[{"@type":"type.googleapis.com/envoy.admin.v3.RoutesConfigDump.DynamicRouteConfig","route_config":{"name":"other"},"version_info":"x"}]}`, "", true},
	}
	for _, f := range fixtures {
		got, err := LoadedRevision([]byte(f.json))
		if got != f.want || (err != nil) != f.wantErr {
			t.Fatalf("got %q %v for %s", got, err, f.json)
		}
	}
}
