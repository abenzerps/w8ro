package googlegemini

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestAssemblyPartialFailureCleansCreatedResourcesAndSuccessTransfersOwnership(t *testing.T) {
	offlineTransport := roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("assembly performed network I/O")
		return nil, errors.New("SENTINEL_ASSEMBLY_FAILURE")
	})
	var typedNilManifest roundTripFunc
	for _, phase := range []string{"invalid_home", "presentation_nil", "presentation_typed_nil", "executor", "success"} {
		t.Run(phase, func(t *testing.T) {
			profiles := &BoundProfiles{binding: testPersonalBinding(t)}
			defer profiles.Dispose()
			inputs := AssemblyInputs{
				Home: t.TempDir(), Profiles: profiles,
				RoundTripper:         offlineTransport,
				ManifestRoundTripper: offlineTransport,
				Entropy:              bytes.NewReader(bytes.Repeat([]byte{5}, 96)), Clock: time.Now,
				CredentialUse: &testExecutionCredentialPort{}, ClientPresentation: true,
			}
			switch phase {
			case "invalid_home":
				inputs.Home = "relative"
			case "presentation_nil":
				inputs.ManifestRoundTripper = nil
			case "presentation_typed_nil":
				inputs.ManifestRoundTripper = typedNilManifest
			case "executor":
				inputs.CredentialUse = nil
			}
			assembly, err := Assemble(t.Context(), inputs)
			if phase == "success" {
				if err != nil || assembly.Dispose == nil || assembly.ClientPresentation == nil {
					t.Fatalf("successful assembly did not transfer live resources: %v", err)
				}
				connector, ok := assembly.Registration.AccountConnector.(*Connector)
				if !ok || connector == nil || connector.validate() != nil {
					t.Fatal("successful assembly did not transfer live connector")
				}
				ownedSecret := connector.binding.personal.clientSecret
				assembly.Dispose()
				assembly.Dispose()
				if connector.validate() == nil || !allZero(ownedSecret) {
					t.Fatal("assembly did not dispose and clear its connector")
				}
				closed := true
				assembly.ClientPresentation.closeOnce.Do(func() { closed = false })
				if !closed {
					t.Fatal("assembly did not close its presentation")
				}
			} else if err == nil || assembly.Dispose != nil || assembly.Registration.ProviderID.String() != "" ||
				assembly.ClientPresentation != nil || assembly.ClientPresentationRevision != 0 || assembly.diagnostics != nil {
				t.Fatal("failed assembly transferred partial resources")
			}
			if profiles.Validate() != nil {
				t.Fatal("assembly disposed caller-owned profiles")
			}
		})
	}
}

func TestBoundProfilesOpaqueFormattingSerializationAndCleanup(t *testing.T) {
	profiles := &BoundProfiles{binding: testPersonalBinding(t)}
	present := profiles.Validate() == nil
	if !present || profiles.Validate() != nil {
		t.Fatal("bound profiles unavailable")
	}
	defer profiles.Dispose()
	for _, value := range []any{profiles, *profiles} {
		for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
			if fmt.Sprintf(format, value) != "[REDACTED]" {
				t.Fatal("profile wrapper formatting was not opaque")
			}
		}
		if _, err := json.Marshal(value); err == nil || err.Error() == "" {
			t.Fatal("profile wrapper serialization succeeded")
		}
	}
	owned := profiles.binding.personal.clientSecret
	profiles.Dispose()
	profiles.Dispose()
	if !allZero(owned) || profiles.Validate() == nil {
		t.Fatal("profile wrapper cleanup failed")
	}
	if missing, err := NewBoundProfiles("", "", nil); err == nil || missing != nil {
		t.Fatal("unbound profiles changed presence")
	}
}

func TestNewBoundProfilesEnforcesPrintableASCIIValues(t *testing.T) {
	spec := CompatibilityProfileSpec()
	for _, invalid := range [][]byte{
		[]byte("bad space"),
		[]byte("bad\x00nul"),
		[]byte("bad\nlf"),
		[]byte("bad\x1fctrl"),
		[]byte("bad\x7fdel"),
		[]byte("bad\x80high"),
	} {
		if profiles, err := NewBoundProfiles(spec.ProfileID, spec.ProfileVersion, map[string][]byte{
			"client_id":     invalid,
			"client_secret": []byte(clientSecretSentinel),
		}); err == nil || profiles != nil {
			profiles.Dispose()
			t.Fatalf("NewBoundProfiles accepted invalid client_id %q", invalid)
		}
		if profiles, err := NewBoundProfiles(spec.ProfileID, spec.ProfileVersion, map[string][]byte{
			"client_id":     []byte(clientIDSentinel),
			"client_secret": invalid,
		}); err == nil || profiles != nil {
			profiles.Dispose()
			t.Fatalf("NewBoundProfiles accepted invalid client_secret %q", invalid)
		}
	}

	boundary := []byte("!~client-value")
	profiles, err := NewBoundProfiles(spec.ProfileID, spec.ProfileVersion, map[string][]byte{
		"client_id":     boundary,
		"client_secret": boundary,
	})
	if err != nil || profiles == nil || profiles.Validate() != nil {
		t.Fatalf("NewBoundProfiles rejected printable ASCII boundary values: %v", err)
	}
	profiles.Dispose()
}
