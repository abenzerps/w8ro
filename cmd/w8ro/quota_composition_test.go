package main

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/abenzerps/w8ro/internal/testhome"
)

func TestProductionQuotaComposerComposeUsesStaticLifecycleDescriptors(t *testing.T) {
	home := testhome.PrivateDir(t, ".quota-read-compose-")
	t.Setenv("HOME", home)
	service, err := (productionQuotaComposer{}).Compose(t.Context())
	if err != nil || service == nil {
		t.Fatalf("Compose() = (%v, %v), want valid service", service, err)
	}
	rows, err := service.Execute(t.Context())
	if err != nil || len(rows) != 0 {
		t.Fatalf("Execute() on absent home = (%v, %v), want empty rows", rows, err)
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatalf("read-only quota composition mutated home: entries=%d err=%v", len(entries), err)
	}
}

func TestProductionQuotaComposerComposeRefreshRequiresContextAndHome(t *testing.T) {
	home := testhome.PrivateDir(t, ".quota-refresh-compose-")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, test := range []struct {
		name string
		ctx  context.Context
		home string
	}{
		{"nil context", nil, home},
		{"canceled context", canceled, home},
		{"missing home", t.Context(), ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("HOME", test.home)
			service, cleanup, err := (productionQuotaComposer{}).ComposeRefresh(test.ctx)
			if cleanup != nil {
				defer func() { _ = cleanup(t.Context()) }()
			}
			if service != nil || cleanup != nil || !errors.Is(err, errQuotaComposition) {
				t.Fatalf("quota composition: service present = %t, cleanup present = %t, error = %v", service != nil, cleanup != nil, err)
			}
			if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
				t.Fatalf("failed composition changed the fixture home: entries = %d, error = %v", len(entries), err)
			}
		})
	}
}
