package app

import (
	"testing"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func TestProviderComponentResolutionFailuresAndGuardFields(t *testing.T) {
	for _, component := range []string{"quota", "executor", "catalog"} {
		for _, state := range []string{
			"valid", "nil registry", "invalid provider", "unknown provider", "invalid kind", "unknown kind",
			"negative index", "out of range index", "mismatched descriptor", "missing capabilities",
			"missing kind capabilities", "missing capability", "missing component", "typed nil component",
			"invalid catalog revision",
		} {
			t.Run(component+"/"+state, func(t *testing.T) {
				registration := providerRegistrationFixture(t, "provider-a")
				registration.Descriptor.AccountKinds[0].Capabilities = []ProviderCapability{
					ProviderCapabilityQuota, ProviderCapabilityExecution, ProviderCapabilityModelDiscovery,
				}
				registration.QuotaReader = &testQuotaReader{}
				registration.Executor = &providerTestExecutor{}
				registration.ModelSource = &providerTestModelSource{}
				registry, err := NewProviderRegistry([]ProviderRegistration{registration})
				if err != nil {
					t.Fatal(err)
				}
				providerID := registration.ProviderID
				kind := registration.Descriptor.AccountKinds[0].Kind
				capability := ProviderCapabilityQuota
				if component == "executor" {
					capability = ProviderCapabilityExecution
				} else if component == "catalog" {
					capability = ProviderCapabilityModelDiscovery
				}
				switch state {
				case "nil registry":
					registry = nil
				case "invalid provider":
					providerID = accounts.ProviderID{}
				case "unknown provider":
					providerID = mustProviderID(t, "provider-unknown")
				case "invalid kind":
					kind = accounts.AccountKind{}
				case "unknown kind":
					kind = mustAccountKind(t, "kind-unknown")
				case "negative index":
					registry.byID[providerID.String()] = -1
				case "out of range index":
					registry.byID[providerID.String()] = len(registry.entries)
				case "mismatched descriptor":
					registry.entries[0].descriptor.ProviderID = mustProviderID(t, "provider-other")
				case "missing capabilities":
					registry.entries[0].capabilities = nil
				case "missing kind capabilities":
					delete(registry.entries[0].capabilities, kind.String())
				case "missing capability":
					delete(registry.entries[0].capabilities[kind.String()], capability)
				case "missing component":
					registry.entries[0].quotaReader = nil
					registry.entries[0].executor = nil
					registry.entries[0].modelSource = nil
				case "typed nil component":
					registry.entries[0].quotaReader = (*testQuotaReader)(nil)
					registry.entries[0].executor = (*providerTestExecutor)(nil)
					registry.entries[0].modelSource = (*providerTestModelSource)(nil)
				case "invalid catalog revision":
					registry.entries[0].modelCatalogSemanticRevision = ModelCatalogSemanticRevision{}
				}
				var got any
				var revision ModelCatalogSemanticRevision
				switch component {
				case "quota":
					got, err = registry.ResolveQuotaReader(providerID, kind)
				case "executor":
					got, err = registry.ResolveExecutor(providerID, kind)
				case "catalog":
					got, revision, err = registry.ResolveModelCatalog(providerID, kind)
				}
				accepted := state == "valid" || state == "invalid catalog revision" && component != "catalog"
				if !accepted {
					if got != nil || revision != (ModelCatalogSemanticRevision{}) || err != (safeProviderRegistryError{code: "provider_capability_unavailable"}) || err.Error() != "provider_capability_unavailable" {
						t.Fatalf("failed resolution = %#v, %q, %#v", got, revision.String(), err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				switch component {
				case "quota":
					guard, ok := got.(*guardedQuotaReader)
					if !ok || guard.source != registration.QuotaReader || guard.providerID != providerID || guard.kind != kind {
						t.Fatalf("quota guard = %#v", got)
					}
				case "executor":
					guard, ok := got.(*guardedExecutor)
					if !ok || guard.source != registration.Executor || guard.providerID != providerID || guard.kind != kind {
						t.Fatalf("executor guard = %#v", got)
					}
				case "catalog":
					guard, ok := got.(*guardedModelSource)
					if !ok || guard.source != registration.ModelSource || guard.providerID != providerID || guard.kind != kind || revision != registration.ModelCatalogSemanticRevision {
						t.Fatalf("catalog guard = %#v, revision = %q", got, revision.String())
					}
				}
				if registration.Executor.(*providerTestExecutor).calls != 0 || registration.ModelSource.(*providerTestModelSource).calls != 0 {
					t.Fatal("component resolution invoked a provider")
				}
			})
		}
	}
}
