package opencode

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
)

type platformPort struct {
	directoryACL   directoryACLState
	configLstat    func(string) (os.FileInfo, error)
	directoryLstat func(string) (os.FileInfo, error)
	directory      string
	resolver       ModelResolver
	entropy        io.Reader
	baseURL        string
	// Tests inject drift at the final precondition boundary without sleeps.
	beforeCommit func()
	beforeRename func()
}

type inspection struct {
	unsafeCause error
	unsafeCode  app.PlatformErrorCode
	view        app.PlatformInspectionView
	source      sourcePrecondition
	snapshot    ModelSnapshot
}

func (value inspection) View() app.PlatformInspectionView {
	view := value.view
	// Unsafe observations suppress public action hints, not Plan admission.
	if view.ConnectionIssue == app.PlatformIssueConfigUnsafe || value.source.unsafeDirectory {
		view.ConnectedActionReason, view.DisconnectedActionReason = "", ""
		return view
	}
	view.ConnectedActionReason = value.actionBlockReason(app.PlatformDesiredConnected)
	view.DisconnectedActionReason = value.actionBlockReason(app.PlatformDesiredDisconnected)
	return view
}

func (value inspection) actionBlockReason(desired app.PlatformDesiredState) app.PlatformActionBlockReason {
	if value.source.conflict {
		return app.PlatformActionConfigConflict
	}
	if desired == app.PlatformDesiredConnected && (!value.snapshot.Available || !validModels(value.snapshot.Models)) {
		return app.PlatformActionModelsUnavailable
	}
	return ""
}
func (inspection) String() string             { return "[REDACTED]" }
func (inspection) GoString() string           { return "[REDACTED]" }
func (inspection) Format(s fmt.State, _ rune) { _, _ = s.Write([]byte("[REDACTED]")) }

type plan struct {
	view   app.PlatformPlanView
	source sourcePrecondition
	models []ModelDescriptor
}

func (v plan) View() app.PlatformPlanView { return v.view }
func (plan) String() string               { return "[REDACTED]" }
func (plan) GoString() string             { return "[REDACTED]" }
func (plan) Format(s fmt.State, _ rune)   { _, _ = s.Write([]byte("[REDACTED]")) }

func platformDescriptor() app.PlatformDescriptor {
	return app.PlatformDescriptor{
		ID: PlatformID, DisplayName: DisplayName, CustomEndpointName: CustomEndpointName, Protocol: Protocol,
		Capabilities: []app.PlatformCapability{app.PlatformCapabilityInspect, app.PlatformCapabilityPlan, app.PlatformCapabilityApply, app.PlatformCapabilityStaticModelList},
		ModelSyncErrorCodes: []app.PlatformErrorCode{
			"opencode_inspect_unavailable",
			"opencode_inspect_invalid",
			"opencode_inspect_too_large",
			"opencode_model_sync_unavailable",
			"opencode_model_sync_blocked",
			"opencode_directory_unsafe",
			"opencode_apply_invalid",
			"opencode_apply_stale",
			"opencode_apply_unavailable",
			"opencode_apply_uncertain",
			"opencode_apply_verification_failed",
		},
	}
}

func PlatformRegistrationWithResolver(home string, resolver ModelResolver) app.PlatformRegistration {
	return app.PlatformRegistration{Descriptor: platformDescriptor(), Factory: func() (app.PlatformPort, error) { return NewPlatformPortWithResolver(home, resolver) }}
}

func NewPlatformPortWithResolver(home string, resolver ModelResolver) (app.PlatformPort, error) {
	if _, err := config.PathsForHome(home); err != nil {
		return nil, failure("opencode_unavailable", err)
	}
	directory := os.Getenv("OPENCODE_CONFIG_DIR")
	if directory == "" {
		root := os.Getenv("XDG_CONFIG_HOME")
		if root == "" {
			root = filepath.Join(home, ".config")
		}
		if !filepath.IsAbs(root) {
			return nil, failure("opencode_unavailable", nil)
		}
		directory = filepath.Join(root, "opencode")
	}
	if !filepath.IsAbs(directory) {
		return nil, failure("opencode_unavailable", nil)
	}
	return &platformPort{directory: filepath.Clean(directory), resolver: resolver, entropy: rand.Reader, baseURL: config.GatewayBaseURL()}, nil
}

func (port *platformPort) Descriptor() app.PlatformDescriptor {
	if port == nil {
		return app.PlatformDescriptor{}
	}
	return platformDescriptor()
}

func (port *platformPort) Inspect(ctx context.Context) (app.PlatformInspection, error) {
	if port == nil || ctx == nil || ctx.Err() != nil {
		return nil, failure("opencode_inspect_unavailable", contextCause(ctx))
	}
	doc, source, err := port.readSource(ctx)
	if err != nil {
		code := "opencode_inspect_unavailable"
		if errors.Is(err, errConfigTooLarge) {
			code = "opencode_inspect_too_large"
		}
		if errors.Is(err, errConfigInvalid) {
			code = "opencode_inspect_invalid"
		}
		return nil, configReadError(code, err)
	}
	defer doc.clear()
	snapshot := ModelSnapshot{}
	if port.resolver != nil {
		resolved, err := port.resolver.ResolveOpenCodeSnapshot(ctx)
		if errors.Is(err, ErrTokenLimitInvalid) || errors.Is(err, ErrTokenLimitOverflow) {
			return nil, failure("opencode_inspect_invalid", err)
		}
		if err == nil && resolved.Available && len(resolved.Models) > 0 {
			if !validModels(resolved.Models) {
				return nil, failure("opencode_inspect_invalid", nil)
			}
			snapshot = resolved
			snapshot.Models = append([]ModelDescriptor(nil), resolved.Models...)
		}
	}
	view := app.PlatformInspectionView{PlatformID: PlatformID, Presence: app.PlatformPresenceAbsent, EndpointVisibility: app.PlatformEndpointAbsent}
	if source.files[source.selected].identity.present {
		view.Presence = app.PlatformPresencePresent
	}
	if source.conflict {
		view.EndpointVisibility = app.PlatformEndpointMisconfigured
	} else if root := doc.roots[source.selected]; root != nil {
		owned, found, _ := ownedMember(root)
		if found {
			view.EndpointVisibility = app.PlatformEndpointMisconfigured
			if key, ok := port.retainedProviderKey(doc.raw[source.selected], owned.value); ok {
				if !snapshot.Available || snapshot.ModelSyncUnavailable || canonicalWithKey(doc.raw[source.selected], root, key, snapshot.Models, port.baseURL) {
					view.EndpointVisibility = app.PlatformEndpointVisible
				}
				clear(key)
			}
		}
	}
	if source.unsafeDirectory && view.Presence == app.PlatformPresencePresent {
		view.EndpointVisibility = app.PlatformEndpointMisconfigured
	}
	return inspection{view: view, source: source, snapshot: snapshot}, nil
}

func (port *platformPort) Plan(value app.PlatformInspection, desired app.PlatformDesiredState) (app.PlatformPlan, error) {
	if port == nil || (desired != app.PlatformDesiredConnected && desired != app.PlatformDesiredDisconnected) {
		return nil, failure("opencode_plan_invalid", nil)
	}
	inspected, ok := value.(inspection)
	if ok && inspected.view.PlatformID == PlatformID && inspected.view.ConnectionIssue == app.PlatformIssueConfigUnsafe {
		return nil, failure(string(inspected.unsafeCode), inspected.unsafeCause)
	}
	if !ok || inspected.source.directory != port.directory || inspected.view.PlatformID != PlatformID {
		return nil, failure("opencode_plan_invalid", nil)
	}

	if reason := inspected.actionBlockReason(desired); reason != "" {
		return nil, failure("opencode_plan_invalid", reason)
	}

	view := app.PlatformPlanView{MakeConfigPrivate: (desired == app.PlatformDesiredConnected || inspected.view.EndpointVisibility != app.PlatformEndpointAbsent) && inspected.source.files[inspected.source.selected].identity.present && inspected.source.files[inspected.source.selected].identity.mode.Perm() != 0o600, PlatformID: PlatformID, DesiredState: desired, OwnedEndpoint: CustomEndpointName, Disposition: app.PlatformPlanReconcileRequired}
	switch desired {
	case app.PlatformDesiredConnected:
		view.EndpointOperation = app.PlatformEndpointEnsure
		view.CredentialIntent = app.PlatformCredentialEnsurePresent
	case app.PlatformDesiredDisconnected:
		view.EndpointOperation = app.PlatformEndpointRemove
		view.CredentialIntent = app.PlatformCredentialRemoveWithEndpoint
		if inspected.view.EndpointVisibility == app.PlatformEndpointAbsent {
			view.Disposition = app.PlatformPlanNoOp
		}
	default:
		return nil, failure("opencode_plan_invalid", nil)
	}
	return plan{view: view, source: inspected.source, models: append([]ModelDescriptor(nil), inspected.snapshot.Models...)}, nil
}

func failure(code string, cause error) error {
	parsed, err := app.ParsePlatformErrorCode(code)
	if err != nil {
		parsed = app.PlatformCodeUnavailable
	}
	value, err := app.NewPlatformError(parsed, cause)
	if err != nil {
		return errors.New("platform_unavailable")
	}
	return value
}
func contextCause(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

func configReadError(code string, err error) error {
	var classified *app.PlatformError
	if errors.As(err, &classified) && classified.Code() == "opencode_directory_unsafe" {
		return err
	}
	return failure(code, err)
}
