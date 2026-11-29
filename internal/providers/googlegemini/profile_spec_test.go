package googlegemini

import "testing"

func TestCompatibilityProfileSpecUsesProviderConstants(t *testing.T) {
	spec := CompatibilityProfileSpec()
	if spec.Provider != providerIDValue || spec.ProfileID != personalProfile || spec.ProfileVersion != profileVersion || len(spec.Values) != 2 {
		t.Fatal("profile spec differs from provider constants")
	}
	for _, value := range spec.Values {
		if value.MinBytes != 1 || value.MaxBytes != maxOAuthClientValueBytes {
			t.Fatal("profile value bounds differ from provider validation")
		}
	}
}
