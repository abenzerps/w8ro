package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestPathsForHome(t *testing.T) {
	tests := []struct {
		name string
		home string
		want Paths
	}{
		{
			name: "macOS home",
			home: "/Users/alice",
			want: Paths{
				Root:              "/Users/alice/.w8ro",
				State:             "/Users/alice/.w8ro/state.json",
				Catalog:           "/Users/alice/.w8ro/catalog.json",
				CatalogProvenance: "/Users/alice/.w8ro/catalog-provenance.json",
				Quota:             "/Users/alice/.w8ro/quota.json",
			},
		},
		{
			name: "Linux home",
			home: "/home/alice",
			want: Paths{
				Root:              "/home/alice/.w8ro",
				State:             "/home/alice/.w8ro/state.json",
				Catalog:           "/home/alice/.w8ro/catalog.json",
				CatalogProvenance: "/home/alice/.w8ro/catalog-provenance.json",
				Quota:             "/home/alice/.w8ro/quota.json",
			},
		},
		{
			name: "home containing spaces",
			home: "/Users/Alice Smith",
			want: Paths{
				Root:              "/Users/Alice Smith/.w8ro",
				State:             "/Users/Alice Smith/.w8ro/state.json",
				Catalog:           "/Users/Alice Smith/.w8ro/catalog.json",
				CatalogProvenance: "/Users/Alice Smith/.w8ro/catalog-provenance.json",
				Quota:             "/Users/Alice Smith/.w8ro/quota.json",
			},
		},
		{
			name: "trailing separator",
			home: "/home/alice/",
			want: Paths{
				Root:              "/home/alice/.w8ro",
				State:             "/home/alice/.w8ro/state.json",
				Catalog:           "/home/alice/.w8ro/catalog.json",
				CatalogProvenance: "/home/alice/.w8ro/catalog-provenance.json",
				Quota:             "/home/alice/.w8ro/quota.json",
			},
		},
		{
			name: "cleanable path",
			home: "/home/alice/../bob",
			want: Paths{
				Root:              "/home/bob/.w8ro",
				State:             "/home/bob/.w8ro/state.json",
				Catalog:           "/home/bob/.w8ro/catalog.json",
				CatalogProvenance: "/home/bob/.w8ro/catalog-provenance.json",
				Quota:             "/home/bob/.w8ro/quota.json",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := PathsForHome(tt.home)
			if err != nil {
				t.Fatalf("PathsForHome(%q) error = %v", tt.home, err)
			}
			if got != tt.want {
				t.Fatalf("PathsForHome(%q) = %#v, want %#v", tt.home, got, tt.want)
			}
		})
	}
}

func TestPathsForHomeRejectsInvalidInput(t *testing.T) {
	for _, home := range []string{"", " \t\n", "relative/home"} {
		t.Run(home, func(t *testing.T) {
			got, err := PathsForHome(home)
			if !errors.Is(err, ErrInvalidHome) {
				t.Fatalf("PathsForHome(%q) error = %v, want ErrInvalidHome", home, err)
			}
			if got != (Paths{}) {
				t.Fatalf("PathsForHome(%q) = %#v, want zero Paths", home, got)
			}
		})
	}
}

func TestPathsForHomeHasNoFilesystemSideEffects(t *testing.T) {
	parent := t.TempDir()
	home := filepath.Join(parent, "missing-home")

	paths, err := PathsForHome(home)
	if err != nil {
		t.Fatalf("PathsForHome(%q) error = %v", home, err)
	}

	for _, path := range []string{paths.Root, paths.State, paths.Catalog, paths.CatalogProvenance, paths.Quota} {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("os.Stat(%q) error = %v, want fs.ErrNotExist", path, err)
		}
	}

	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatalf("os.ReadDir(%q) error = %v", parent, err)
	}
	if len(entries) != 0 {
		t.Fatalf("os.ReadDir(%q) returned %d entries, want none", parent, len(entries))
	}
}

func TestGatewayConfig(t *testing.T) {
	if StateDirName != ".w8ro" {
		t.Fatalf("StateDirName = %q", StateDirName)
	}
	if StateFileName != "state.json" {
		t.Fatalf("StateFileName = %q", StateFileName)
	}
	if MutationLockFileName != "mutation.lock" {
		t.Fatalf("MutationLockFileName = %q", MutationLockFileName)
	}
	if CatalogFileName != "catalog.json" {
		t.Fatalf("CatalogFileName = %q", CatalogFileName)
	}
	if CatalogProvenanceFileName != "catalog-provenance.json" {
		t.Fatalf("CatalogProvenanceFileName = %q", CatalogProvenanceFileName)
	}
	if QuotaFileName != "quota.json" {
		t.Fatalf("QuotaFileName = %q", QuotaFileName)
	}
	if GatewayHost != "127.0.0.1" {
		t.Fatalf("GatewayHost = %q", GatewayHost)
	}
	if GatewayPort != 8765 {
		t.Fatalf("GatewayPort = %d", GatewayPort)
	}
	if got := GatewayAddress(); got != "127.0.0.1:8765" {
		t.Fatalf("GatewayAddress() = %q", got)
	}
	if got := GatewayBaseURL(); got != "http://127.0.0.1:8765/v1" {
		t.Fatalf("GatewayBaseURL() = %q", got)
	}
}
