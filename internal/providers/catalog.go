// Package providers owns the explicit compile-time provider catalog.
package providers

import (
	"context"
	"io"
	"net/http"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/providers/googlegemini"
)

// AssemblyInputs is the catalog-owned composition boundary.
type AssemblyInputs struct {
	Home                      string
	Profiles                  *BoundProfiles
	RoundTripper              http.RoundTripper
	ManifestRoundTripper      http.RoundTripper
	Entropy                   io.Reader
	Clock                     func() time.Time
	CredentialUse             app.CredentialUsePort
	ClientPresentationLKG     bool
	ClientPresentation        bool
	CompatibilityRejected     func()
	CompatibilityRejectedByID func(accounts.ProviderID)
}

// ClientPresentationSource is the consumer-owned compatibility source contract.
type ClientPresentationSource interface {
	InitialRevision() (uint64, bool)
	Update(context.Context) (uint64, bool)
}

// Assembly transfers only provider-neutral resources to composition.
type Assembly struct {
	Registration               app.ProviderRegistration
	Dispose                    func()
	ClientPresentation         ClientPresentationSource
	ClientPresentationRevision uint64
	Diagnostics                func() (uint64, string)
}

func (assembly Assembly) CompatibilityDiagnostics() (uint64, string) {
	if assembly.Diagnostics == nil {
		return 0, ""
	}
	return assembly.Diagnostics()
}

// Registrations returns fresh lightweight descriptors/codecs in stable ID order.
// It does not resolve profiles, build runtime resources or perform I/O.
func Registrations() ([]app.ProviderRegistration, error) {
	registration, err := googlegemini.NewRegistration()
	if err != nil {
		return nil, err
	}
	return []app.ProviderRegistration{registration}, nil
}

// Assemble returns the lifecycle catalog in the same explicit stable ID order.
// On error, no partially assembled resources are transferred to the caller.
func Assemble(ctx context.Context, inputs AssemblyInputs) ([]Assembly, error) {
	if inputs.Profiles.Validate() != nil {
		return nil, profileError()
	}
	compatibilityRejected := inputs.CompatibilityRejected
	if inputs.CompatibilityRejectedByID != nil {
		descriptor, err := googlegemini.LifecycleDescriptor()
		if err != nil || descriptor.ProviderID.Validate() != nil {
			return nil, profileError()
		}
		providerID := descriptor.ProviderID
		notifyProvider := inputs.CompatibilityRejectedByID
		compatibilityRejected = func() {
			notifyProvider(providerID)
		}
	}
	assembly, err := googlegemini.Assemble(ctx, googlegemini.AssemblyInputs{
		Home: inputs.Home, Profiles: inputs.Profiles.google,
		RoundTripper: inputs.RoundTripper, ManifestRoundTripper: inputs.ManifestRoundTripper,
		Entropy: inputs.Entropy, Clock: inputs.Clock,
		CredentialUse: inputs.CredentialUse, ClientPresentationLKG: inputs.ClientPresentationLKG,
		ClientPresentation:    inputs.ClientPresentation,
		CompatibilityRejected: compatibilityRejected,
	})
	if err != nil {
		return nil, err
	}
	result := Assembly{Registration: assembly.Registration, Dispose: assembly.Dispose,
		ClientPresentationRevision: assembly.ClientPresentationRevision, Diagnostics: assembly.CompatibilityDiagnostics}
	if assembly.ClientPresentation != nil {
		result.ClientPresentation = assembly.ClientPresentation
	}
	return []Assembly{result}, nil
}

// LifecycleDescriptors returns static support declarations for target selection.
// These are not runtime registrations and grant no operational capability.
func LifecycleDescriptors() ([]app.ProviderDescriptor, error) {
	descriptor, err := googlegemini.LifecycleDescriptor()
	if err != nil {
		return nil, err
	}
	return []app.ProviderDescriptor{descriptor}, nil
}

// ProfileSpec and ProfileValueSpec are the secret-free build catalog contract.
type ProfileSpec struct {
	Provider       string
	ProfileID      string
	ProfileVersion string
	Values         []ProfileValueSpec
}
type ProfileValueSpec struct {
	Name     string
	MinBytes int
	MaxBytes int
}

// Specs returns fresh provider-owned profile specifications in stable ID order.
func Specs() []ProfileSpec {
	google := googlegemini.CompatibilityProfileSpec()
	spec := ProfileSpec{Provider: google.Provider, ProfileID: google.ProfileID, ProfileVersion: google.ProfileVersion}
	for _, value := range google.Values {
		spec.Values = append(spec.Values, ProfileValueSpec(value))
	}
	return []ProfileSpec{spec}
}
