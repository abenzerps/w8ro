package openclaw

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/localfs"
)

const (
	PlatformID                 = "openclaw"
	DisplayName                = "OpenClaw"
	CustomEndpointName         = config.PlatformConnectionName
	Protocol                   = "openai-compatible openai-completions"
	configFileName             = "openclaw.json"
	canonicalAPI               = "openai-completions"
	canonicalProviderAuth      = "api-key"
	canonicalToolSchemaProfile = "gemini"
	providerTimeoutSeconds     = uint64(config.PlatformProviderWait / time.Second)
)

const (
	MaxSafeContextTokens uint64 = 9007199254740991 // (1 << 53) - 1
)

var (
	ErrContextLimitInvalid  = errors.New("openclaw_context_limit_invalid")
	ErrContextLimitOverflow = errors.New("openclaw_context_limit_overflow")
)

// TokenLimit carries an optional safe-integer token limit for OpenClaw models.
type TokenLimit struct {
	value   uint64
	present bool
}

// ContextLimit is the token limit used for the context window.
type ContextLimit = TokenLimit

// AbsentContextLimit returns an absent context limit.
func AbsentContextLimit() ContextLimit {
	return ContextLimit{}
}

// NewContextLimit creates a present context limit with safe-integer validation.
func NewContextLimit(value uint64) (ContextLimit, error) {
	return NewTokenLimit(value)
}

// NewTokenLimit creates a present token limit with safe-integer validation.
func NewTokenLimit(value uint64) (TokenLimit, error) {
	limit := TokenLimit{value: value, present: true}
	if err := limit.Validate(); err != nil {
		return TokenLimit{}, err
	}
	return limit, nil
}

// Value returns the raw value and presence flag.
func (limit TokenLimit) Value() (uint64, bool) {
	return limit.value, limit.present
}

// Validate checks presence/value consistency and safe-integer bounds.
func (limit TokenLimit) Validate() error {
	if !limit.present {
		if limit.value != 0 {
			return ErrContextLimitInvalid
		}
		return nil
	}
	if limit.value == 0 {
		return ErrContextLimitInvalid
	}
	if limit.value > MaxSafeContextTokens {
		return ErrContextLimitOverflow
	}
	return nil
}

// ModelDescriptor carries minimal model presentation projection for OpenClaw.
type ModelDescriptor struct {
	ID               string
	Name             string
	ContextWindow    ContextLimit
	OutputTokenLimit TokenLimit
	ImageInput       bool
}

func (model ModelDescriptor) validateLimits() error {
	if err := model.ContextWindow.Validate(); err != nil {
		return err
	}
	return model.OutputTokenLimit.Validate()
}

// ModelSnapshot carries resolved model state for OpenClaw.
type ModelSnapshot struct {
	ModelSyncUnavailable bool
	Available            bool
	Models               []ModelDescriptor
}

// ModelResolver resolves model snapshot for OpenClaw.
type ModelResolver interface {
	ResolveOpenClawSnapshot(ctx context.Context) (ModelSnapshot, error)
}

type platformPort struct {
	configLstat func(string) (os.FileInfo, error)
	// Optional instance-local stat seam for directory-creation admission.
	parentLstat func(string) (os.FileInfo, error)
	home        string
	configPath  string
	validator   candidateValidator
	runtime     *runtimeStore
	entropy     io.Reader
	resolver    ModelResolver
	baseURL     string
}

type sourcePrecondition struct {
	path      string
	presence  app.PlatformPresence
	digest    [sha256.Size]byte
	file      filesystemIdentity
	directory filesystemIdentity
}

type filesystemIdentity struct {
	present bool
	mode    os.FileMode
	size    int64
	mtime   int64
	uid     uint32
	device  uint64
	inode   uint64
	links   uint64
}

type inspection struct {
	unsafeCode app.PlatformErrorCode
	view       app.PlatformInspectionView
	source     sourcePrecondition
	snapshot   ModelSnapshot
}

func (value inspection) View() app.PlatformInspectionView {
	view := value.view
	view.ConnectedActionReason = value.actionBlockReason(app.PlatformDesiredConnected)
	view.DisconnectedActionReason = value.actionBlockReason(app.PlatformDesiredDisconnected)
	return view
}

func (value inspection) actionBlockReason(desired app.PlatformDesiredState) app.PlatformActionBlockReason {
	if value.view.ConnectionIssue == app.PlatformIssueConfigUnsafe {
		return ""
	}
	if desired == app.PlatformDesiredConnected && (!value.snapshot.Available || len(value.snapshot.Models) == 0) {
		return app.PlatformActionModelsUnavailable
	}
	return ""
}
func (inspection) String() string                 { return "[REDACTED]" }
func (inspection) GoString() string               { return "[REDACTED]" }
func (inspection) Format(state fmt.State, _ rune) { _, _ = state.Write([]byte("[REDACTED]")) }

type plan struct {
	view   app.PlatformPlanView
	source sourcePrecondition
	models []ModelDescriptor
}

func (value plan) View() app.PlatformPlanView { return value.view }
func (plan) String() string                   { return "[REDACTED]" }
func (plan) GoString() string                 { return "[REDACTED]" }
func (plan) Format(state fmt.State, _ rune)   { _, _ = state.Write([]byte("[REDACTED]")) }

func PlatformRegistration(home string) app.PlatformRegistration {
	return PlatformRegistrationWithResolver(home, nil)
}

func PlatformRegistrationWithResolver(home string, resolver ModelResolver) app.PlatformRegistration {
	return app.PlatformRegistration{
		Descriptor: platformDescriptor(),
		Factory: func() (app.PlatformPort, error) {
			return NewPlatformPortWithResolver(home, resolver)
		},
	}
}

func NewPlatformPortWithResolver(home string, resolver ModelResolver) (app.PlatformPort, error) {
	paths, err := config.PathsForHome(home)
	if err != nil {
		return nil, failure("openclaw_unavailable", nil)
	}
	configPath, err := discoverConfig(home)
	if err != nil {
		return nil, failure("openclaw_unavailable", err)
	}
	port, err := newPlatformPort(configPath, newCLIValidator("openclaw", nil, paths.Root, nil), resolver, config.GatewayBaseURL())
	if err != nil {
		return nil, err
	}
	store, err := newRuntimeStore(home)
	if err != nil {
		return nil, failure("openclaw_unavailable", nil)
	}
	concrete := port.(*platformPort)
	concrete.home = filepath.Clean(home)
	concrete.runtime = store
	return port, nil
}

func newPlatformPort(
	configPath string,
	validator candidateValidator,
	resolver ModelResolver,
	baseURL string,
) (app.PlatformPort, error) {
	if !filepath.IsAbs(configPath) || filepath.Clean(configPath) != configPath ||
		validator == nil || baseURL == "" {
		return nil, failure("openclaw_unavailable", nil)
	}
	if baseURL != config.GatewayBaseURL() {
		u, err := url.Parse(baseURL)
		if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "/v1" {
			return nil, failure("openclaw_unavailable", nil)
		}
		host, portStr, err := net.SplitHostPort(u.Host)
		if err != nil {
			return nil, failure("openclaw_unavailable", nil)
		}
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return nil, failure("openclaw_unavailable", nil)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port <= 0 || port > 65535 || port == config.GatewayPort {
			return nil, failure("openclaw_unavailable", nil)
		}
	}
	return &platformPort{
		configPath: configPath,
		validator:  validator,
		entropy:    rand.Reader,
		resolver:   resolver,
		baseURL:    baseURL,
	}, nil
}

func discoverConfig(home string) (string, error) {
	if configured := os.Getenv("OPENCLAW_CONFIG_PATH"); configured != "" {
		if !filepath.IsAbs(configured) {
			return "", errConfigInvalid
		}
		return filepath.Clean(configured), nil
	}
	stateDir := os.Getenv("OPENCLAW_STATE_DIR")
	if stateDir == "" {
		if !filepath.IsAbs(home) || filepath.Clean(home) != home {
			return "", errConfigInvalid
		}
		stateDir = filepath.Join(home, ".openclaw")
	}
	if !filepath.IsAbs(stateDir) {
		return "", errConfigInvalid
	}
	stateDir = filepath.Clean(stateDir)
	return filepath.Join(stateDir, configFileName), nil
}

func (port *platformPort) Descriptor() app.PlatformDescriptor {
	if port == nil {
		return app.PlatformDescriptor{}
	}
	return platformDescriptor()
}

func platformDescriptor() app.PlatformDescriptor {
	return app.PlatformDescriptor{
		ID:                 PlatformID,
		DisplayName:        DisplayName,
		CustomEndpointName: CustomEndpointName,
		Protocol:           Protocol,
		Capabilities: []app.PlatformCapability{
			app.PlatformCapabilityInspect,
			app.PlatformCapabilityPlan,
			app.PlatformCapabilityApply,
			app.PlatformCapabilityStaticModelList,
		},
		ModelSyncErrorCodes: []app.PlatformErrorCode{
			"openclaw_inspect_unavailable",
			"openclaw_inspect_invalid",
			"openclaw_inspect_too_large",
			"openclaw_model_sync_unavailable",
			"openclaw_model_sync_blocked",
			"openclaw_cli_unavailable",
			"openclaw_validation_unavailable",
			"openclaw_directory_unsafe",
			"openclaw_apply_invalid",
			"openclaw_apply_stale",
			"openclaw_apply_unavailable",
			"openclaw_apply_uncertain",
			"openclaw_apply_verification_failed",
		},
	}
}

func (port *platformPort) Inspect(ctx context.Context) (app.PlatformInspection, error) {
	if port == nil || ctx == nil || ctx.Err() != nil {
		return nil, failure("openclaw_inspect_unavailable", contextCause(ctx))
	}
	raw, source, err := readSource(ctx, port.configPath)
	if err != nil {
		if errors.Is(err, errConfigTooLarge) {
			return nil, failure("openclaw_inspect_too_large", err)
		}
		return nil, configReadError("openclaw_inspect_unavailable", err)
	}
	defer clear(raw)

	var snapshot ModelSnapshot
	if port.resolver != nil {
		resolved, resErr := port.resolver.ResolveOpenClawSnapshot(ctx)
		if resErr != nil {
			if errors.Is(resErr, ErrContextLimitInvalid) || errors.Is(resErr, ErrContextLimitOverflow) {
				return nil, failure("openclaw_inspect_invalid", resErr)
			}
		} else if resolved.Available && len(resolved.Models) > 0 {
			for _, m := range resolved.Models {
				if err := m.validateLimits(); err != nil {
					return nil, failure("openclaw_inspect_invalid", err)
				}
			}
			snapshot = ModelSnapshot{
				ModelSyncUnavailable: resolved.ModelSyncUnavailable,
				Available:            true,
				Models:               append([]ModelDescriptor(nil), resolved.Models...),
			}
		}
	}

	view := app.PlatformInspectionView{
		PlatformID:         PlatformID,
		Presence:           source.presence,
		EndpointVisibility: app.PlatformEndpointAbsent,
		HostFallback:       nil,
	}
	if source.presence == app.PlatformPresencePresent {
		root, parseErr := parseJSON5(raw)
		if parseErr != nil {
			if errors.Is(parseErr, errConfigTooLarge) {
				return nil, failure("openclaw_inspect_too_large", parseErr)
			}
			return nil, failure("openclaw_inspect_invalid", parseErr)
		}
		if err := validateOwnedPathUniqueness(root); err != nil {
			return nil, failure("openclaw_inspect_invalid", err)
		}
		visibility, projectionErr := endpointVisibility(raw, root, snapshot, port.baseURL)
		if projectionErr != nil {
			return nil, failure("openclaw_inspect_invalid", projectionErr)
		}
		view.EndpointVisibility = visibility
	}
	if err := view.Validate(); err != nil {
		return nil, failure("openclaw_inspect_invalid", err)
	}
	return inspection{view: view, source: source, snapshot: snapshot}, nil
}

func (port *platformPort) Plan(
	inspected app.PlatformInspection,
	desired app.PlatformDesiredState,
) (app.PlatformPlan, error) {
	if port == nil || (desired != app.PlatformDesiredConnected && desired != app.PlatformDesiredDisconnected) {
		return nil, failure("openclaw_plan_invalid", nil)
	}
	concrete, ok := inspected.(inspection)
	if ok && concrete.view.PlatformID == PlatformID && concrete.view.ConnectionIssue == app.PlatformIssueConfigUnsafe {
		return nil, failure(string(concrete.unsafeCode), nil)
	}
	if !ok || concrete.source.path != port.configPath || concrete.view.PlatformID != PlatformID {
		return nil, failure("openclaw_plan_invalid", nil)
	}

	view := app.PlatformPlanView{
		MakeConfigPrivate: (desired == app.PlatformDesiredConnected || concrete.view.EndpointVisibility != app.PlatformEndpointAbsent) && concrete.source.file.present && concrete.source.file.mode.Perm() != 0o600,
		PlatformID:        PlatformID,
		DesiredState:      desired,
		OwnedEndpoint:     CustomEndpointName,
	}
	switch desired {
	case app.PlatformDesiredConnected:
		if reason := concrete.actionBlockReason(desired); reason != "" {
			return nil, failure("openclaw_plan_invalid", reason)
		}
		for _, m := range concrete.snapshot.Models {
			if err := m.validateLimits(); err != nil {
				return nil, failure("openclaw_plan_invalid", err)
			}
		}
		view.Disposition = app.PlatformPlanReconcileRequired
		view.EndpointOperation = app.PlatformEndpointEnsure
		view.CredentialIntent = app.PlatformCredentialEnsurePresent
	case app.PlatformDesiredDisconnected:
		view.Disposition = app.PlatformPlanReconcileRequired
		if concrete.view.EndpointVisibility == app.PlatformEndpointAbsent {
			view.Disposition = app.PlatformPlanNoOp
		}
		view.EndpointOperation = app.PlatformEndpointRemove
		view.CredentialIntent = app.PlatformCredentialRemoveWithEndpoint
	default:
		return nil, failure("openclaw_plan_invalid", nil)
	}
	if err := view.Validate(); err != nil {
		return nil, failure("openclaw_plan_invalid", err)
	}
	return plan{
		view:   view,
		source: concrete.source,
		models: append([]ModelDescriptor(nil), concrete.snapshot.Models...),
	}, nil
}

func readSource(
	ctx context.Context,
	path string,
) ([]byte, sourcePrecondition, error) {
	return (configSourceReader{}).read(ctx, path)
}

// Hooks are instance-local seams at the source snapshot boundaries.
type configSourceReader struct {
	beforeOpen func()
	afterRead  func()
}

func (reader configSourceReader) read(ctx context.Context, path string) ([]byte, sourcePrecondition, error) {
	source := sourcePrecondition{
		path:     path,
		presence: app.PlatformPresenceAbsent,
	}
	if _, err := localfs.ResolveConfigParents(ctx, filepath.Dir(path)); err != nil {
		return nil, source, configParentError(err)
	}
	directory, err := inspectFilesystemIdentity(filepath.Dir(path))
	if err != nil {
		return nil, sourcePrecondition{}, err
	}
	source.directory = directory
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, source, nil
	}
	if err != nil || ctx.Err() != nil || !info.Mode().IsRegular() ||
		info.Mode()&os.ModeSymlink != 0 {
		return nil, sourcePrecondition{}, errConfigInvalid
	}
	if info.Size() > maxConfigBytes {
		return nil, sourcePrecondition{}, errConfigTooLarge
	}
	identityBefore, identityErr := filesystemIdentityFromInfo(info)
	if identityErr != nil || identityBefore.uid != uint32(os.Geteuid()) || identityBefore.links != 1 { //nolint:gosec // The supported OS effective UID is nonnegative and fits the native uint32 UID.
		return nil, sourcePrecondition{}, errConfigInvalid
	}
	if reader.beforeOpen != nil {
		reader.beforeOpen()
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, sourcePrecondition{}, errConfigInvalid
	}
	defer func() { _ = file.Close() }()
	openedInfo, err := file.Stat()
	if err != nil || !matchesSourceFile(openedInfo, identityBefore) {
		return nil, sourcePrecondition{}, errConfigInvalid
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxConfigBytes+1))
	if reader.afterRead != nil {
		reader.afterRead()
	}
	if err == nil && ctx.Err() == nil && len(raw) > maxConfigBytes {
		clear(raw)
		return nil, sourcePrecondition{}, errConfigTooLarge
	}
	if err != nil || ctx.Err() != nil {
		clear(raw)
		return nil, sourcePrecondition{}, errConfigInvalid
	}

	afterInfo, statErr := file.Stat()
	linkedInfo, linkErr := os.Lstat(path)
	if statErr != nil || linkErr != nil || !matchesSourceFile(afterInfo, identityBefore) || !matchesSourceFile(linkedInfo, identityBefore) || int64(len(raw)) != identityBefore.size {
		clear(raw)
		return nil, sourcePrecondition{}, errConfigInvalid
	}
	source.presence = app.PlatformPresencePresent
	source.digest = sha256.Sum256(raw)
	source.file = identityBefore
	return raw, source, nil
}

// A stable inode alone cannot admit a changed owner, mode, size, mtime or link count.
func matchesSourceFile(info os.FileInfo, expected filesystemIdentity) bool {
	actual, err := filesystemIdentityFromInfo(info)
	return err == nil && actual == expected
}

func inspectFilesystemIdentity(path string) (filesystemIdentity, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return filesystemIdentity{}, nil
	}
	if err != nil {
		return filesystemIdentity{}, err
	}
	identity, identityErr := filesystemIdentityFromInfo(info)
	identity.size = 0
	identity.mtime = 0
	identity.links = 0
	return identity, identityErr
}

func filesystemIdentityFromInfo(info os.FileInfo) (filesystemIdentity, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return filesystemIdentity{}, errConfigInvalid
	}
	return filesystemIdentity{
		present: true,
		mode:    info.Mode(),
		size:    info.Size(),
		mtime:   info.ModTime().UnixNano(),
		uid:     stat.Uid,
		device:  uint64(stat.Dev), //nolint:gosec,nolintlint // Darwin signed device IDs preserve their bits; Linux uint64 IDs need no G115 suppression.
		inode:   stat.Ino,
		links:   uint64(stat.Nlink),
	}, nil
}

func validateOwnedPathUniqueness(root *json5Node) error {
	if err := validateObjectUnique(root); err != nil {
		return err
	}
	models, found, err := findUniqueMember(root, "models")
	if err != nil || !found {
		return err
	}
	if models.value.kind != json5Object {
		return errConfigInvalid
	}
	if err := validateObjectUnique(models.value); err != nil {
		return err
	}
	providers, found, err := findUniqueMember(models.value, "providers")
	if err != nil || !found {
		return err
	}
	if providers.value.kind != json5Object {
		return errConfigInvalid
	}
	return validateObjectUnique(providers.value)
}

func validateObjectUnique(node *json5Node) error {
	if node == nil || node.kind != json5Object || node.object == nil {
		return errConfigInvalid
	}
	seen := make(map[string]struct{}, len(node.object.members))
	for _, member := range node.object.members {
		if _, duplicate := seen[member.key]; duplicate {
			return errConfigAmbiguous
		}
		seen[member.key] = struct{}{}
	}
	return nil
}

func endpointVisibility(
	raw []byte,
	root *json5Node,
	snapshot ModelSnapshot,
	expectedBaseURL string,
) (app.PlatformEndpointVisibility, error) {
	owned, found, err := ownedMember(root)
	if err != nil {
		return "", err
	}
	if !found {
		return app.PlatformEndpointAbsent, nil
	}
	parsedModels, ok := ownedModelFacts(raw, owned.value, nil, expectedBaseURL)
	if !ok {
		return app.PlatformEndpointMisconfigured, nil
	}

	if !snapshot.Available || snapshot.ModelSyncUnavailable {
		return app.PlatformEndpointVisible, nil
	}

	if len(parsedModels) != len(snapshot.Models) {
		return app.PlatformEndpointMisconfigured, nil
	}
	for i, m := range snapshot.Models {
		if !parsedModels[i].matches(m) {
			return app.PlatformEndpointMisconfigured, nil
		}
	}
	return app.PlatformEndpointVisible, nil
}

// ownedModelFacts validates the canonical owned provider and model structure.
// Only raw Inspect passes key == nil to check non-empty apiKey without key matching.
func ownedModelFacts(raw []byte, owned *json5Node, key []byte, expectedBaseURL string) ([]endpointModelFact, bool) {
	if owned == nil || owned.kind != json5Object || validateObjectUnique(owned) != nil {
		return nil, false
	}
	if len(owned.object.members) != 6 ||
		!hasCanonicalProviderTimeout(raw, owned) ||
		!hasCanonicalProviderAuth(raw, owned) {
		return nil, false
	}
	baseURL, baseOK := objectString(raw, owned, "baseUrl")
	defer clear(baseURL)
	apiKey, keyOK := objectString(raw, owned, "apiKey")
	defer clear(apiKey)
	api, apiOK := objectString(raw, owned, "api")
	defer clear(api)
	modelsNode, modelsFound, modelsErr := findUniqueMember(owned, "models")
	if !baseOK || !keyOK || !apiOK || modelsErr != nil || !modelsFound ||
		!bytes.Equal(baseURL, []byte(expectedBaseURL)) ||
		!bytes.Equal(api, []byte(canonicalAPI)) || modelsNode.value.kind != json5Array {
		return nil, false
	}
	if key != nil {
		if !connectionKeysEqual(apiKey, key) {
			return nil, false
		}
	} else if len(apiKey) == 0 {
		return nil, false
	}
	return endpointModelFacts(raw, modelsNode.value.array)
}

type endpointModelFact struct {
	id               string
	name             string
	contextWindow    ContextLimit
	outputTokenLimit TokenLimit
	input            modelInput
}

func (fact endpointModelFact) matches(model ModelDescriptor) bool {
	return fact.id == model.ID && fact.name == model.Name &&
		fact.contextWindow == model.ContextWindow && fact.outputTokenLimit == model.OutputTokenLimit &&
		fact.input.matches(model.ImageInput)
}

type modelInput uint8

const (
	inputInvalid modelInput = iota
	inputText
	inputImage
)

func (input modelInput) matches(imageInput bool) bool {
	if imageInput {
		return input == inputImage
	}
	return input == inputText
}

func endpointModelFacts(raw []byte, models []*json5Node) ([]endpointModelFact, bool) {
	if len(models) == 0 {
		return nil, false
	}
	parsedModels := make([]endpointModelFact, 0, len(models))
	seen := make(map[string]bool, len(models))
	for _, item := range models {
		if item == nil || item.kind != json5Object || validateObjectUnique(item) != nil ||
			!hasCanonicalModelCompat(raw, item) {
			return nil, false
		}
		input := readModelInput(raw, item)
		if input == inputInvalid {
			return nil, false
		}
		idBytes, idOK := objectString(raw, item, "id")
		nameBytes, nameOK := objectString(raw, item, "name")
		if !idOK || !nameOK || len(idBytes) == 0 || len(nameBytes) == 0 {
			clear(idBytes)
			clear(nameBytes)
			return nil, false
		}
		idStr := string(idBytes)
		nameStr := string(nameBytes)
		clear(idBytes)
		clear(nameBytes)
		if seen[idStr] {
			return nil, false
		}
		seen[idStr] = true

		contextWindow, contextValid := readTokenLimit(raw, item, "contextWindow")
		outputLimit, outputValid := readTokenLimit(raw, item, "maxTokens")
		if !contextValid || !outputValid {
			return nil, false
		}
		expectedMembers := 4
		if contextWindow.present {
			expectedMembers++
		}
		if outputLimit.present {
			expectedMembers++
		}
		if len(item.object.members) != expectedMembers {
			return nil, false
		}

		parsedModels = append(parsedModels, endpointModelFact{
			id:               idStr,
			name:             nameStr,
			contextWindow:    contextWindow,
			outputTokenLimit: outputLimit,
			input:            input,
		})
	}

	return parsedModels, true
}

func readTokenLimit(raw []byte, object *json5Node, key string) (TokenLimit, bool) {
	member, found, err := findUniqueMember(object, key)
	if err != nil || !found {
		return TokenLimit{}, err == nil
	}
	node := member.value
	if node == nil || node.kind != json5Scalar || node.scalarKind != 'n' {
		return TokenLimit{}, false
	}
	token := string(raw[node.start:node.end])
	value, err := strconv.ParseUint(token, 10, 64)
	if err != nil || token != strconv.FormatUint(value, 10) {
		return TokenLimit{}, false
	}
	limit, err := NewTokenLimit(value)
	return limit, err == nil
}

func hasCanonicalProviderTimeout(raw []byte, provider *json5Node) bool {
	timeout, ok := readTokenLimit(raw, provider, "timeoutSeconds")
	return ok && timeout.present && timeout.value == providerTimeoutSeconds
}

func hasCanonicalProviderAuth(raw []byte, provider *json5Node) bool {
	auth, ok := objectString(raw, provider, "auth")
	defer clear(auth)
	return ok && bytes.Equal(auth, []byte(canonicalProviderAuth))
}

func readModelInput(raw []byte, item *json5Node) modelInput {
	member, found, err := findUniqueMember(item, "input")
	if err != nil || !found || member.value.kind != json5Array ||
		len(member.value.array) == 0 || len(member.value.array) > 2 {
		return inputInvalid
	}
	modalities := [...]string{"text", "image"}
	for i, node := range member.value.array {
		value, ok := decodeNodeString(raw, node)
		matches := ok && bytes.Equal(value, []byte(modalities[i]))
		clear(value)
		if !matches {
			return inputInvalid
		}
	}
	if len(member.value.array) == 2 {
		return inputImage
	}
	return inputText
}

func objectString(raw []byte, object *json5Node, key string) ([]byte, bool) {
	member, found, err := findUniqueMember(object, key)
	if err != nil || !found {
		return nil, false
	}
	return decodeNodeString(raw, member.value)
}

func failure(code string, cause error) error {
	parsed, err := app.ParsePlatformErrorCode(code)
	if err != nil {
		parsed = app.PlatformCodeUnavailable
	}
	failure, err := app.NewPlatformError(parsed, cause)
	if err != nil {
		return errors.New("platform_unavailable")
	}
	return failure
}

func contextCause(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

var (
	_ app.PlatformInspection = inspection{}
	_ app.PlatformPlan       = plan{}
	_ app.PlatformPort       = (*platformPort)(nil)
)

func configParentError(err error) error {
	var classified *localfs.Error
	if errors.As(err, &classified) && (classified.Code() == localfs.CodeParentUnsafe || classified.Code() == localfs.CodeRaced) {
		return failure("openclaw_directory_unsafe", err)
	}
	return err
}

func configReadError(code string, err error) error {
	var classified *app.PlatformError
	if errors.As(err, &classified) && classified.Code() == "openclaw_directory_unsafe" {
		return err
	}
	return failure(code, err)
}
