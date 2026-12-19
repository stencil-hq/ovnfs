package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stencil-hq/ovnfs/api"
)

func TestPrintMemory(t *testing.T) {
	var out bytes.Buffer
	printMemory(&out, &api.MemoryReport{
		Checkouts: []api.CheckoutMemory{{Name: "editor", WriteBytes: 1500, Busy: true}},
		Caches:    []api.CacheMemory{{ID: "cache", LocatorEntries: 1234, Busy: true, Checkouts: []string{"a", "b", "c", "editor"}}},
		Layers:    []api.LayerMemory{{ID: "snapshot", ManifestBytes: 2345}},
	})
	for _, want := range []string{"not RSS", "editor", "1.5 KB", "busy", "1,234", "a, b, c (+1)", "snapshot", "2.3 KB", "--json"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q:\n%s", want, &out)
		}
	}
}

// TestPrintStatusVersions checks version reporting and actionable warnings without
// mistaking older clients, legacy daemons or development builds for stale daemons.
func TestPrintStatusVersions(t *testing.T) {
	for _, tt := range []struct {
		name           string
		client, daemon string
		warn           bool
	}{
		{name: "same release", client: "v0.6.0", daemon: "v0.6.0"},
		{name: "older daemon", client: "v0.6.1", daemon: "v0.6.0", warn: true},
		{name: "older client", client: "v0.6.0", daemon: "v0.6.1", warn: true},
		{name: "legacy daemon", client: "v0.6.1"},
		{name: "development daemon", client: "v0.6.1", daemon: "(devel)"},
		{name: "development client", client: "(devel)", daemon: "v0.6.1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			st := api.Status{BuildVersion: tt.daemon, Proto: "nfs", Port: 2049}
			var out, warnings bytes.Buffer
			printStatus(&out, &warnings, &st, tt.client)
			daemon := tt.daemon
			if daemon == "" {
				daemon = "unknown"
			}
			if !hasRow(out.String(), "daemon", daemon) || !hasRow(out.String(), "client", tt.client) {
				t.Fatalf("missing process versions:\n%s", &out)
			}
			if strings.Contains(out.String(), "ovnfs restart") {
				t.Fatalf("warning mixed into status output:\n%s", &out)
			}
			if !tt.warn {
				if warnings.Len() != 0 {
					t.Fatalf("unwarranted version warning: %s", &warnings)
				}
				return
			}
			for _, detail := range []string{tt.client, tt.daemon, "ovnfs restart", "--state", "--mount"} {
				if !strings.Contains(warnings.String(), detail) {
					t.Errorf("warning omits %q: %s", detail, &warnings)
				}
			}
		})
	}
}
