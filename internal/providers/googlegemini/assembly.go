package googlegemini

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

// BoundProfiles owns the opaque compiler-bound profile until its caller disposes
// it. Assembly clones the binding through NewConnector; it never takes ownership
// of the caller's profiles.
type BoundProfiles struct {
	binding *PersonalProfileBinding
}

// NewBoundProfiles validates provider-owned metadata and clones caller-owned values.
func NewBoundProfiles(profileID, version string, values map[string][]byte) (*BoundProfiles, error) {
	spec := CompatibilityProfileSpec()
	if profileID != spec.ProfileID || version != spec.ProfileVersion || len(values) != len(spec.Values) {
		return nil, profileError()
	}
	for _, required := range spec.Values {
		value, ok := values[required.Name]
		if !ok || len(value) < required.MinBytes || len(value) > required.MaxBytes || !validPrintableASCII(value) {
			return nil, profileError()
		}
	}
	kind, err := accounts.ParseAccountKind("personal")
	if err != nil {
		return nil, profileError()
	}
	profile, err := NewOAuthProfile(kind, profileID, version, values["client_id"], values["client_secret"])
	if err != nil {
		return nil, err
	}
	defer profile.Dispose()
	binding, err := NewPersonalProfileBinding(profile)
	if err != nil {
		return nil, err
	}
	return &BoundProfiles{binding: binding}, nil
}

func (profiles *BoundProfiles) Validate() error {
	if profiles == nil {
		return profileError()
	}
	return profiles.binding.Validate()
}

func (profiles *BoundProfiles) Dispose() {
	if profiles != nil {
		profiles.binding.Dispose()
		profiles.binding = nil
	}
}

func (BoundProfiles) String() string   { return "[REDACTED]" }
func (BoundProfiles) GoString() string { return "[REDACTED]" }
func (BoundProfiles) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[REDACTED]")
}
func (BoundProfiles) MarshalJSON() ([]byte, error) {
	return nil, errors.New(serializationErr)
}

// AssemblyInputs contains only synchronous composition dependencies. Context is
// passed separately and is never retained by assembly.
type AssemblyInputs struct {
	Home                  string
	Profiles              *BoundProfiles
	RoundTripper          http.RoundTripper
	ManifestRoundTripper  http.RoundTripper
	Entropy               io.Reader
	Clock                 func() time.Time
	CredentialUse         app.CredentialUsePort
	ClientPresentationLKG bool
	ClientPresentation    bool
	CompatibilityRejected func()
}

// Assembly transfers resource ownership to composition only on success.
type Assembly struct {
	diagnostics                *HTTPTransport
	Registration               app.ProviderRegistration
	Dispose                    func()
	ClientPresentation         *ProductionClientPresentation
	ClientPresentationRevision uint64
}

func Assemble(ctx context.Context, inputs AssemblyInputs) (result Assembly, err error) {
	if ctx == nil || ctx.Err() != nil || inputs.Profiles.Validate() != nil ||
		interfaceNil(inputs.RoundTripper) || interfaceNil(inputs.Entropy) || inputs.Clock == nil {
		return Assembly{}, oauthError()
	}
	transport, err := NewHTTPTransport(inputs.RoundTripper)
	if err != nil {
		return Assembly{}, err
	}
	transport.clock = inputs.Clock
	transport.compatibilityRejected = inputs.CompatibilityRejected
	var connector *Connector
	var presentation *ProductionClientPresentation
	var once sync.Once
	dispose := func() {
		once.Do(func() {
			connector.Dispose()
			presentation.Close()
			transport.closeOwnedIdleConnections()
		})
	}
	defer func() {
		if err != nil {
			dispose()
		}
	}()
	var revision uint64
	if inputs.ClientPresentation || inputs.ClientPresentationLKG {
		paths, pathsErr := config.PathsForHome(inputs.Home)
		if pathsErr != nil {
			return Assembly{}, pathsErr
		}
		if inputs.ClientPresentation {
			presentation, err = NewProductionClientPresentation(ctx, paths.Root, transport, inputs.ManifestRoundTripper)
			if err != nil {
				return Assembly{}, err
			}
		} else {
			revision, _ = LoadProductionClientPresentationLKG(ctx, paths.Root, transport)
		}
	}
	executor, err := NewExecutor(inputs.CredentialUse, transport, inputs.Clock)
	if err != nil {
		return Assembly{}, err
	}
	connector, err = NewConnector(inputs.Profiles.binding, transport, inputs.Entropy)
	if err != nil {
		return Assembly{}, err
	}
	registration, err := NewLifecycleRegistration(connector, executor)
	if err != nil {
		return Assembly{}, err
	}
	return Assembly{
		Registration: registration, Dispose: dispose, diagnostics: transport,
		ClientPresentation: presentation, ClientPresentationRevision: revision,
	}, nil
}

// CompatibilityDiagnostics reports only the transport's safe compatibility facts.
func (assembly Assembly) CompatibilityDiagnostics() (uint64, string) {
	return assembly.diagnostics.CompatibilityDiagnostics()
}
