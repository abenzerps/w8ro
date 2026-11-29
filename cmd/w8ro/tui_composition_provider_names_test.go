package main

import (
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func TestTUIProviderDescriptorNamesValidateAndFallback(t *testing.T) {
	id, err := accounts.ParseProviderID("sentinel-provider")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Sentinel Provider", "", " padded", "bad\nname", "bad\x1b[31m", "\xff", strings.Repeat("x", 129)} {
		names := tuiProviderDisplayNames([]app.ProviderDescriptor{{ProviderID: id, DisplayName: name}})
		want := "sentinel-provider"
		if name == "Sentinel Provider" {
			want = name
		}
		if got := tuiProviderName(names, id.String()); got != want {
			t.Fatalf("descriptor name %q = %q, want %q", name, got, want)
		}
		if got := tuiProviderName(names, "unregistered"); got != "unregistered" {
			t.Fatalf("unknown provider fallback = %q", got)
		}
	}
}
