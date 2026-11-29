package openclaw

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/localfs"
)

const maxValidatorOutputBytes = 64 << 10

const postCommitVerificationTimeout = 2 * time.Second

// applyHooks are invocation-local observation points at the commit/publication
// boundary. Production calls use the zero value.
type applyHooks struct {
	afterCommit   func()
	beforeRuntime func(context.Context)
}

type candidateValidator interface {
	Validate(context.Context, []byte) error
}

type cliValidator struct {
	beforeStart func() error
	executable  string
	prefixArgs  []string
	tempBase    string
	baseEnv     []string
}

func newCLIValidator(executable string, prefixArgs []string, tempBase string, baseEnv []string) cliValidator {
	var clonedPrefix []string
	if prefixArgs != nil {
		clonedPrefix = append([]string(nil), prefixArgs...)
	}
	var clonedEnv []string
	if baseEnv != nil {
		clonedEnv = append([]string(nil), baseEnv...)
	}
	return cliValidator{
		executable: executable,
		prefixArgs: clonedPrefix,
		tempBase:   tempBase,
		baseEnv:    clonedEnv,
	}
}

func (validator cliValidator) Validate(ctx context.Context, candidate []byte) (result error) {
	if ctx == nil || ctx.Err() != nil || validator.executable == "" ||
		len(candidate) == 0 || len(candidate) > maxConfigBytes {
		return failure("openclaw_validation_unavailable", contextCause(ctx))
	}
	target, _ := localfs.NewEntryName(config.OpenClawRuntimeFileName)
	lock, _ := localfs.NewEntryName(config.MutationLockFileName)
	entry, err := localfs.NewScopedEntry(validator.tempBase, target, lock)
	if err != nil {
		return failure("openclaw_validation_unavailable", err)
	}
	workspace, err := entry.CreateValidationDirectory(ctx, candidate)
	if err != nil {
		return failure("openclaw_validation_unavailable", err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := workspace.Close(cleanupCtx); err != nil {
			result = failure("openclaw_validation_unavailable", errors.Join(result, err))
		}
	}()
	configPath := filepath.Join(workspace.Path(), configFileName)
	stateDir := filepath.Join(workspace.Path(), "state")

	var stdout, stderr boundedBuffer
	stdout.remaining = maxValidatorOutputBytes
	stderr.remaining = maxValidatorOutputBytes
	args := append([]string(nil), validator.prefixArgs...)
	args = append(args, "config", "validate", "--json")
	command := exec.CommandContext(ctx, validator.executable, args...)
	command.Env = validator.environment(configPath, stateDir)
	command.Stdout = &stdout
	command.Stderr = &stderr
	if validator.beforeStart != nil {
		if err := validator.beforeStart(); err != nil {
			return err
		}
	}
	runErr := command.Run()
	defer clear(stdout.value)
	defer clear(stderr.value)
	if runErr != nil {
		return failure("openclaw_validation_unavailable", runErr)
	}
	var response struct {
		Valid bool `json:"valid"`
	}
	decoder := json.NewDecoder(bytes.NewReader(stdout.value))
	if err := decoder.Decode(&response); err != nil || !response.Valid {
		return failure("openclaw_validation_unavailable", errValidatorOutput)
	}
	if err := ensureJSONEOF(decoder); err != nil {
		return failure("openclaw_validation_unavailable", errValidatorOutput)
	}
	after, err := os.ReadFile(configPath)
	if err != nil {
		return failure("openclaw_validation_unavailable", err)
	}
	defer clear(after)
	if !bytes.Equal(after, candidate) {
		return failure("openclaw_validation_unavailable", errValidatorMutation)
	}
	return nil
}

type boundedBuffer struct {
	value     []byte
	remaining int
}

func (buffer *boundedBuffer) Write(value []byte) (int, error) {
	if len(value) > buffer.remaining {
		return 0, errValidatorOutput
	}
	buffer.value = append(buffer.value, value...)
	buffer.remaining -= len(value)
	return len(value), nil
}

func (validator cliValidator) environment(configPath, stateDir string) []string {
	base := validator.baseEnv
	if base == nil {
		base = os.Environ()
	}
	environment := make([]string, 0, len(base)+2)
	for _, entry := range base {
		if strings.HasPrefix(entry, "OPENCLAW_CONFIG_PATH=") ||
			strings.HasPrefix(entry, "OPENCLAW_STATE_DIR=") {
			continue
		}
		environment = append(environment, entry)
	}
	return append(environment,
		"OPENCLAW_CONFIG_PATH="+configPath,
		"OPENCLAW_STATE_DIR="+stateDir,
	)
}

func ensureJSONEOF(decoder *json.Decoder) error {
	if _, err := decoder.Token(); err != io.EOF {
		return errValidatorOutput
	}
	return nil
}

func (port *platformPort) Apply(
	ctx context.Context,
	planned app.PlatformPlan,
	coordinator app.PlatformCredentialCoordinator,
) (app.PlatformApplyResult, error) {
	if port == nil || ctx == nil || ctx.Err() != nil || coordinator == nil {
		return app.PlatformApplyResult{}, failure("openclaw_apply_invalid", contextCause(ctx))
	}
	concrete, ok := planned.(plan)
	if !ok || concrete.source.path != port.configPath || concrete.view.PlatformID != PlatformID {
		return app.PlatformApplyResult{}, failure("openclaw_apply_invalid", nil)
	}
	raw, current, err := readSource(ctx, port.configPath)
	if err != nil {
		return app.PlatformApplyResult{}, configReadError("openclaw_apply_unavailable", err)
	}
	defer clear(raw)
	if current != concrete.source {
		return app.PlatformApplyResult{}, failure("openclaw_apply_stale", nil)
	}
	// Directory creation is admitted only after the checked source is current.
	if concrete.view.DesiredState == app.PlatformDesiredConnected && !current.directory.present {
		if err := validateCreateDirectoryParent(filepath.Dir(port.configPath), port.parentLstat); err != nil {
			return app.PlatformApplyResult{}, failure("openclaw_apply_unavailable", err)
		}
	}
	if current.directory.present && validatePrivateDirectory(filepath.Dir(port.configPath)) != nil {
		return app.PlatformApplyResult{}, failure("openclaw_apply_unavailable", nil)
	}
	var root *json5Node
	if current.presence == app.PlatformPresencePresent {
		root, err = parseJSON5(raw)
		if err != nil || validateOwnedPathUniqueness(root) != nil {
			return app.PlatformApplyResult{}, failure("openclaw_apply_invalid", err)
		}
	}

	switch concrete.view.DesiredState {
	case app.PlatformDesiredConnected:
		for _, m := range concrete.models {
			if err := m.validateLimits(); err != nil {
				return app.PlatformApplyResult{}, failure("openclaw_apply_invalid", err)
			}
		}
		return port.applyConnected(ctx, concrete.source, raw, root, concrete.models, coordinator)
	case app.PlatformDesiredDisconnected:
		return port.applyDisconnected(ctx, concrete.source, raw, root, coordinator)
	default:
		return app.PlatformApplyResult{}, failure("openclaw_apply_invalid", nil)
	}
}

func (port *platformPort) applyConnected(
	ctx context.Context,
	source sourcePrecondition,
	raw []byte,
	root *json5Node,
	models []ModelDescriptor,
	coordinator app.PlatformCredentialCoordinator,
) (app.PlatformApplyResult, error) {
	return port.applyConnectedWithPolicy(ctx, source, raw, root, models, coordinator, false)
}

func (port *platformPort) applyConnectedWithPolicy(
	ctx context.Context, source sourcePrecondition, raw []byte, root *json5Node,
	models []ModelDescriptor, coordinator app.PlatformCredentialCoordinator, syncOnly bool,
) (app.PlatformApplyResult, error) {
	return port.applyConnectedWithHooks(ctx, source, raw, root, models, coordinator, syncOnly, applyHooks{})
}

// connectedApplyState holds only invocation-local results shared by the
// credential callback and the subsequent runtime publication.
type connectedApplyState struct {
	validator       candidateValidator
	binding         runtimeBinding
	bindings        []runtimeBinding
	publishedSource sourcePrecondition
	status          app.PlatformApplyStatus
}

func (port *platformPort) applyConnectedWithHooks(
	ctx context.Context, source sourcePrecondition, raw []byte, root *json5Node,
	models []ModelDescriptor, coordinator app.PlatformCredentialCoordinator, syncOnly bool, hooks applyHooks,
) (app.PlatformApplyResult, error) {
	state := connectedApplyState{validator: port.validator, publishedSource: source, status: app.PlatformApplyNoOp}
	runtimeCtx := ctx
	if port.runtime != nil {
		var err error
		if syncOnly {
			state.binding, err = port.runtime.load(ctx)
		} else {
			var cancel context.CancelFunc
			runtimeCtx, cancel = context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			state.bindings, err = port.connectedRuntimeCandidates(runtimeCtx, ctx, source)
			if err != nil {
				return app.PlatformApplyResult{}, err
			}
		}
		if err != nil {
			return app.PlatformApplyResult{}, failure("openclaw_cli_unavailable", nil)
		}
		state.validator = registeredValidator{binding: state.binding, tempBase: port.runtime.root, home: port.runtimeHome()}
	}
	action, err := coordinator.WithGatewayKey(
		ctx,
		PlatformID,
		func(key *app.PlatformGatewayKey) error { return key.Validate() },
		func() (*app.PlatformGatewayKey, error) {
			if syncOnly {
				return nil, failure("openclaw_model_sync_blocked", nil)
			}
			return port.generateGatewayKey()
		},
		func(key *app.PlatformGatewayKey, action app.PlatformCredentialAction) error {
			return port.applyConnectedCredential(ctx, runtimeCtx, source, raw, root, models, key, action, syncOnly, hooks, &state)
		},
	)
	if err != nil {
		return app.PlatformApplyResult{}, err
	}
	if action != app.PlatformCredentialReused && action != app.PlatformCredentialGenerated {
		return app.PlatformApplyResult{}, failure("openclaw_apply_invalid", nil)
	}
	if state.status == app.PlatformApplyNoOp && action == app.PlatformCredentialGenerated {
		state.status = app.PlatformApplyChanged
	}
	if port.runtime != nil && !syncOnly {
		if hooks.beforeRuntime != nil {
			hooks.beforeRuntime(ctx)
		}
		if err := state.binding.validate(ctx, port.runtimeHome()); err != nil {
			return app.PlatformApplyResult{}, failure("openclaw_apply_partial_mutation", nil)
		}
		if err := port.runtime.mutate(ctx, port.sourceGuard(ctx, state.publishedSource), &state.binding); err != nil {
			return app.PlatformApplyResult{}, runtimePublicationFailure(err)
		}
	}
	return app.PlatformApplyResult{
		PlatformID:         PlatformID,
		Status:             state.status,
		EndpointVisibility: app.PlatformEndpointVisible,
		CredentialAction:   action,
	}, nil
}

func (port *platformPort) runtimeHome() string {
	if port == nil {
		return ""
	}
	if port.home != "" {
		return port.home
	}
	if port.runtime != nil {
		return port.runtime.home
	}
	return ""
}

func (port *platformPort) connectedRuntimeCandidates(runtimeCtx, sourceCtx context.Context, source sourcePrecondition) ([]runtimeBinding, error) {
	bindings, err := runtimeBindingCandidates(runtimeCtx, port.runtimeHome())
	if err != nil {
		// A missing command must not create a new state directory. Revoke
		// an existing usable registration even when discovery now fails.
		if _, loadErr := port.runtime.load(runtimeCtx); loadErr == nil {
			if invalidateErr := port.runtime.mutate(runtimeCtx, port.sourceGuard(sourceCtx, source), nil); invalidateErr != nil {
				return nil, invalidateErr
			}
		}
		return nil, failure("openclaw_cli_unavailable", nil)
	}
	// Invalidate before child validation or config mutation.
	if err := port.runtime.mutate(runtimeCtx, port.sourceGuard(sourceCtx, source), nil); err != nil {
		return nil, err
	}
	return bindings, nil
}

func (port *platformPort) applyConnectedCredential(
	ctx, runtimeCtx context.Context, source sourcePrecondition, raw []byte, root *json5Node,
	models []ModelDescriptor, key *app.PlatformGatewayKey, action app.PlatformCredentialAction,
	syncOnly bool, hooks applyHooks, state *connectedApplyState,
) error {
	if action != app.PlatformCredentialReused && action != app.PlatformCredentialGenerated {
		return failure("openclaw_apply_invalid", nil)
	}
	var keyBytes []byte
	if err := key.UseBytes(func(value []byte) error {
		keyBytes = bytes.Clone(value)
		return nil
	}); err != nil {
		return failure("openclaw_apply_unavailable", err)
	}
	defer clear(keyBytes)
	if !utf8.Valid(keyBytes) {
		return failure("openclaw_apply_invalid", nil)
	}
	if syncOnly && !port.modelSyncHealthy(raw, root, keyBytes) {
		return failure("openclaw_model_sync_blocked", nil)
	}
	if source.file.mode.Perm() == 0o600 && root != nil && ownedCanonicalWithKey(raw, root, keyBytes, models, port.baseURL) {
		if port.runtime != nil && !syncOnly {
			var err error
			state.binding, err = validateServiceRuntime(runtimeCtx, state.bindings, raw, port.runtime.root, port.runtimeHome())
			return err
		}
		return nil
	}
	candidate, err := spliceConnected(raw, root, keyBytes, models, port.baseURL)
	if err != nil {
		return failure("openclaw_apply_invalid", err)
	}
	defer clear(candidate)
	if len(candidate) > maxConfigBytes {
		return failure("openclaw_apply_invalid", errConfigTooLarge)
	}
	if port.runtime != nil && !syncOnly {
		state.binding, err = validateServiceRuntime(runtimeCtx, state.bindings, candidate, port.runtime.root, port.runtimeHome())
	} else {
		err = state.validator.Validate(ctx, candidate)
	}
	if err != nil {
		return err
	}
	if err := port.commitCandidate(ctx, source, candidate); err != nil {
		return err
	}
	if hooks.afterCommit != nil {
		hooks.afterCommit()
	}
	state.status = app.PlatformApplyChanged
	if port.runtime != nil && !syncOnly {
		verificationCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), postCommitVerificationTimeout)
		defer cancel()
		post, captured, err := readSource(verificationCtx, port.configPath)
		defer clear(post)
		if err != nil || !bytes.Equal(post, candidate) {
			return failure("openclaw_apply_partial_mutation", nil)
		}
		state.publishedSource = captured
	}
	return nil
}

func (port *platformPort) generateGatewayKey() (*app.PlatformGatewayKey, error) {
	if port == nil || port.entropy == nil {
		return nil, failure("openclaw_apply_unavailable", nil)
	}
	raw := make([]byte, 32)
	defer clear(raw)
	if _, err := io.ReadFull(port.entropy, raw); err != nil {
		return nil, failure("openclaw_apply_unavailable", err)
	}
	encoded := make([]byte, hex.EncodedLen(len(raw)))
	defer clear(encoded)
	hex.Encode(encoded, raw)
	key, err := app.NewPlatformGatewayKey(encoded)
	if err != nil {
		return nil, failure("openclaw_apply_unavailable", err)
	}
	return key, nil
}

func (port *platformPort) applyDisconnected(
	ctx context.Context,
	source sourcePrecondition,
	raw []byte,
	root *json5Node,
	coordinator app.PlatformCredentialCoordinator,
) (app.PlatformApplyResult, error) {
	return port.applyDisconnectedWithHooks(ctx, source, raw, root, coordinator, applyHooks{})
}

func (port *platformPort) applyDisconnectedWithHooks(
	ctx context.Context, source sourcePrecondition, raw []byte, root *json5Node,
	coordinator app.PlatformCredentialCoordinator, hooks applyHooks,
) (app.PlatformApplyResult, error) {
	publishedSource := source
	status := app.PlatformApplyNoOp
	action, err := coordinator.RemoveGatewayKeyAfter(
		ctx,
		PlatformID,
		func() error {
			if root == nil {
				return nil
			}
			_, found, err := ownedMember(root)
			if err != nil {
				return failure("openclaw_apply_invalid", err)
			}
			if !found {
				return nil
			}
			candidate, err := spliceDisconnected(raw, root)
			if err != nil {
				return failure("openclaw_apply_invalid", err)
			}
			defer clear(candidate)
			if err := port.commitCandidate(ctx, source, candidate); err != nil {
				return err
			}
			if hooks.afterCommit != nil {
				hooks.afterCommit()
			}
			status = app.PlatformApplyChanged
			if port.runtime != nil {
				verificationCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), postCommitVerificationTimeout)
				defer cancel()
				post, captured, err := readSource(verificationCtx, port.configPath)
				defer clear(post)
				if err != nil || !bytes.Equal(post, candidate) {
					return failure("openclaw_apply_partial_mutation", nil)
				}
				publishedSource = captured
			}
			return nil
		},
	)
	if err != nil {
		return app.PlatformApplyResult{}, err
	}
	if action != app.PlatformCredentialRemoved && action != app.PlatformCredentialUnchanged {
		return app.PlatformApplyResult{}, failure("openclaw_apply_invalid", nil)
	}
	if status == app.PlatformApplyNoOp && action == app.PlatformCredentialRemoved {
		status = app.PlatformApplyChanged
	}
	if port.runtime != nil {
		if hooks.beforeRuntime != nil {
			hooks.beforeRuntime(ctx)
		}
		if err := port.runtime.mutate(ctx, port.sourceGuard(ctx, publishedSource), nil); err != nil {
			return app.PlatformApplyResult{}, runtimePublicationFailure(err)
		}
	}
	return app.PlatformApplyResult{
		PlatformID:         PlatformID,
		Status:             status,
		EndpointVisibility: app.PlatformEndpointAbsent,
		CredentialAction:   action,
	}, nil
}

func hasCanonicalModelCompat(raw []byte, item *json5Node) bool {
	if item == nil || item.kind != json5Object || validateObjectUnique(item) != nil {
		return false
	}
	compatNode, compatFound, compatErr := findUniqueMember(item, "compat")
	if compatErr != nil || !compatFound || compatNode.value == nil ||
		compatNode.value.kind != json5Object || validateObjectUnique(compatNode.value) != nil ||
		len(compatNode.value.object.members) != 5 {
		return false
	}
	expectedBools := [...]struct {
		name string
		val  string
	}{
		{"supportsStore", "false"},
		{"supportsDeveloperRole", "false"},
		{"supportsStrictMode", "false"},
		{"supportsTools", "true"},
	}
	for _, exp := range expectedBools {
		member, found, err := findUniqueMember(compatNode.value, exp.name)
		if err != nil || !found || member.value == nil ||
			member.value.kind != json5Scalar || member.value.scalarKind != 'b' ||
			!bytes.Equal(raw[member.value.start:member.value.end], []byte(exp.val)) {
			return false
		}
	}
	tsp, tspOK := objectString(raw, compatNode.value, "toolSchemaProfile")
	defer clear(tsp)
	if !tspOK || !bytes.Equal(tsp, []byte(canonicalToolSchemaProfile)) {
		return false
	}
	return true
}

func ownedCanonicalWithKey(raw []byte, root *json5Node, key []byte, models []ModelDescriptor, expectedBaseURL string) bool {
	facts, ok := ownedModelFactsWithKey(raw, root, key, expectedBaseURL)
	if !ok || len(facts) != len(models) {
		return false
	}
	for i, model := range models {
		if !facts[i].matches(model) {
			return false
		}
	}
	return true
}

func ownedModelFactsWithKey(raw []byte, root *json5Node, key []byte, expectedBaseURL string) ([]endpointModelFact, bool) {
	if len(key) == 0 {
		return nil, false
	}
	owned, found, err := ownedMember(root)
	if err != nil || !found {
		return nil, false
	}
	return ownedModelFacts(raw, owned.value, key, expectedBaseURL)
}

func spliceConnected(raw []byte, root *json5Node, key []byte, models []ModelDescriptor, baseURL string) ([]byte, error) {
	provider, err := canonicalProvider(key, models, baseURL)
	if err != nil {
		return nil, err
	}
	defer clear(provider)
	if root == nil {
		const prefix = "{\n  \"models\": {\n    \"providers\": {\n      \"" + CustomEndpointName + "\": "
		const suffix = "\n    }\n  }\n}\n"
		candidate := make([]byte, 0, len(prefix)+len(provider)+len(suffix))
		candidate = append(candidate, prefix...)
		candidate = append(candidate, provider...)
		candidate = append(candidate, suffix...)
		return candidate, nil
	}
	modelsNode, modelsFound, err := findUniqueMember(root, "models")
	if err != nil {
		return nil, err
	}
	if !modelsFound {
		const prefix = "\"models\": {\"providers\": {\"" + CustomEndpointName + "\": "
		const suffix = "}}"
		pair := make([]byte, 0, len(prefix)+len(provider)+len(suffix))
		pair = append(pair, prefix...)
		pair = append(pair, provider...)
		pair = append(pair, suffix...)
		defer clear(pair)
		return insertObjectMember(raw, root.object, pair, "  ")
	}
	if modelsNode.value.kind != json5Object {
		return nil, errConfigInvalid
	}
	providers, providersFound, err := findUniqueMember(modelsNode.value, "providers")
	if err != nil {
		return nil, err
	}
	if !providersFound {
		const prefix = "\"providers\": {\"" + CustomEndpointName + "\": "
		pair := make([]byte, 0, len(prefix)+len(provider)+1)
		pair = append(pair, prefix...)
		pair = append(pair, provider...)
		pair = append(pair, '}')
		defer clear(pair)
		return insertObjectMember(raw, modelsNode.value.object, pair, "    ")
	}
	if providers.value.kind != json5Object {
		return nil, errConfigInvalid
	}
	owned, ownedFound, err := findUniqueMember(providers.value, CustomEndpointName)
	if err != nil {
		return nil, err
	}
	if !ownedFound {
		const prefix = "\"" + CustomEndpointName + "\": "
		pair := make([]byte, 0, len(prefix)+len(provider))
		pair = append(pair, prefix...)
		pair = append(pair, provider...)
		defer clear(pair)
		return insertObjectMember(raw, providers.value.object, pair, "      ")
	}
	return spliceReplace(raw, owned.value.start, owned.value.end, provider), nil
}

func spliceDisconnected(raw []byte, root *json5Node) ([]byte, error) {
	models, found, err := findUniqueMember(root, "models")
	if err != nil || !found || models.value.kind != json5Object {
		return nil, errConfigInvalid
	}
	providers, found, err := findUniqueMember(models.value, "providers")
	if err != nil || !found || providers.value.kind != json5Object {
		return nil, errConfigInvalid
	}
	ownedIndex := -1
	for index, member := range providers.value.object.members {
		if member.key == CustomEndpointName {
			if ownedIndex >= 0 {
				return nil, errConfigAmbiguous
			}
			ownedIndex = index
		}
	}
	if ownedIndex < 0 {
		return append([]byte(nil), raw...), nil
	}
	owned := providers.value.object.members[ownedIndex]
	if start, end, ok := isolatedObjectMemberLine(raw, owned); ok {
		return spliceReplace(raw, start, end, nil), nil
	}
	if owned.comma >= 0 {
		return spliceReplace(raw, owned.keyStart, owned.comma+1, nil), nil
	}
	if ownedIndex > 0 {
		previous := providers.value.object.members[ownedIndex-1]
		if previous.comma >= 0 &&
			horizontalWhitespace(raw[previous.comma+1:owned.keyStart]) {
			return spliceReplace(raw, previous.comma, owned.value.end, nil), nil
		}
	}
	return spliceReplace(raw, owned.keyStart, owned.value.end, nil), nil
}

func insertObjectMember(
	raw []byte,
	object *json5ObjectValue,
	pair []byte,
	indent string,
) ([]byte, error) {
	if object == nil || object.close < 0 || object.close > len(raw) {
		return nil, errConfigInvalid
	}
	if _, lineEnding, ok := objectClosingLine(raw, object.close); ok {
		memberIndent := objectMemberIndent(raw, object, indent)
		insertion := make([]byte, 0, len(pair)+len(memberIndent)+len(lineEnding)+1)
		return insertObjectMemberInto(raw, object, pair, indent, insertion)
	}
	insertion := make([]byte, 0, len(pair)+1)
	return insertObjectMemberInto(raw, object, pair, indent, insertion)
}

func insertObjectMemberInto(
	raw []byte,
	object *json5ObjectValue,
	pair []byte,
	indent string,
	insertion []byte,
) ([]byte, error) {
	if object == nil || object.close < 0 || object.close > len(raw) {
		return nil, errConfigInvalid
	}
	defer func() { clear(insertion[:cap(insertion)]) }()
	if lineStart, lineEnding, ok := objectClosingLine(raw, object.close); ok {
		memberIndent := objectMemberIndent(raw, object, indent)
		insertion = append(insertion[:0], memberIndent...)
		if len(object.members) != 0 && object.members[len(object.members)-1].comma < 0 {
			insertion = append(insertion, ',')
		}
		insertion = append(insertion, pair...)
		insertion = append(insertion, lineEnding...)
		return spliceInsert(raw, lineStart, insertion), nil
	}

	insertion = insertion[:0]
	offset := object.close
	if len(object.members) != 0 {
		last := object.members[len(object.members)-1]
		insertion = append(insertion, ',')
		if last.comma >= 0 {
			offset = last.comma
		}
	}
	insertion = append(insertion, pair...)
	return spliceInsert(raw, offset, insertion), nil
}

func objectClosingLine(raw []byte, close int) (int, []byte, bool) {
	if close <= 0 || close > len(raw) {
		return 0, nil, false
	}
	lineStart := bytes.LastIndexByte(raw[:close], '\n') + 1
	if lineStart <= 0 || !horizontalWhitespace(raw[lineStart:close]) {
		return 0, nil, false
	}
	lineEnding := []byte{'\n'}
	if lineStart >= 2 && raw[lineStart-2] == '\r' {
		lineEnding = []byte{'\r', '\n'}
	}
	return lineStart, lineEnding, true
}

func objectMemberIndent(raw []byte, object *json5ObjectValue, fallback string) []byte {
	if object != nil && len(object.members) != 0 {
		keyStart := object.members[len(object.members)-1].keyStart
		if keyStart >= 0 && keyStart <= len(raw) {
			lineStart := bytes.LastIndexByte(raw[:keyStart], '\n') + 1
			if horizontalWhitespace(raw[lineStart:keyStart]) {
				return bytes.Clone(raw[lineStart:keyStart])
			}
		}
	}
	return []byte(fallback)
}

func isolatedObjectMemberLine(raw []byte, member json5Member) (int, int, bool) {
	if member.keyStart < 0 || member.value == nil || member.value.end < member.keyStart ||
		member.value.end > len(raw) {
		return 0, 0, false
	}
	lineStart := bytes.LastIndexByte(raw[:member.keyStart], '\n') + 1
	prefix := bytes.Trim(raw[lineStart:member.keyStart], " \t")
	if len(prefix) != 0 && !bytes.Equal(prefix, []byte{','}) {
		return 0, 0, false
	}
	tokenEnd := member.value.end
	if member.comma >= 0 {
		if member.comma < tokenEnd || member.comma >= len(raw) ||
			!horizontalWhitespace(raw[tokenEnd:member.comma]) {
			return 0, 0, false
		}
		tokenEnd = member.comma + 1
	}
	lineBreak := bytes.IndexByte(raw[tokenEnd:], '\n')
	lineEnd := len(raw)
	contentEnd := len(raw)
	if lineBreak >= 0 {
		contentEnd = tokenEnd + lineBreak
		lineEnd = contentEnd + 1
		if contentEnd > tokenEnd && raw[contentEnd-1] == '\r' {
			contentEnd--
		}
	}
	if !horizontalWhitespace(raw[tokenEnd:contentEnd]) {
		return 0, 0, false
	}
	return lineStart, lineEnd, true
}

func horizontalWhitespace(raw []byte) bool {
	for _, value := range raw {
		if value != ' ' && value != '\t' {
			return false
		}
	}
	return true
}

func appendQuotedJSONBytes(dst, src []byte) ([]byte, error) {
	if !utf8.Valid(src) {
		return nil, errConfigInvalid
	}
	const hexDigits = "0123456789abcdef"
	dst = append(dst, '"')
	for _, b := range src {
		switch b {
		case '"', '\\':
			dst = append(dst, '\\', b)
		case '\b':
			dst = append(dst, '\\', 'b')
		case '\f':
			dst = append(dst, '\\', 'f')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		default:
			if b < 0x20 {
				dst = append(dst, '\\', 'u', '0', '0', hexDigits[b>>4], hexDigits[b&0x0f])
			} else {
				dst = append(dst, b)
			}
		}
	}
	dst = append(dst, '"')
	return dst, nil
}

func canonicalProvider(key []byte, models []ModelDescriptor, baseURLStr string) ([]byte, error) {
	quotedKeyBuf := make([]byte, 0, len(key)*6+2)
	defer func() { clear(quotedKeyBuf[:cap(quotedKeyBuf)]) }()
	quotedKey, err := appendQuotedJSONBytes(quotedKeyBuf, key)
	defer func() { clear(quotedKey[:cap(quotedKey)]) }()
	if err != nil {
		return nil, err
	}
	baseURL, _ := json.Marshal(baseURLStr)

	type configModelCompat struct {
		SupportsStore         bool   `json:"supportsStore"`
		SupportsDeveloperRole bool   `json:"supportsDeveloperRole"`
		SupportsStrictMode    bool   `json:"supportsStrictMode"`
		SupportsTools         bool   `json:"supportsTools"`
		ToolSchemaProfile     string `json:"toolSchemaProfile"`
	}
	type configModel struct {
		ID            string            `json:"id"`
		Name          string            `json:"name"`
		ContextWindow *uint64           `json:"contextWindow,omitempty"`
		MaxTokens     *uint64           `json:"maxTokens,omitempty"`
		Compat        configModelCompat `json:"compat"`
		Input         []string          `json:"input"`
	}
	configModels := make([]configModel, 0, len(models))
	for _, m := range models {
		if err := m.validateLimits(); err != nil {
			return nil, err
		}
		var contextWindow, outputLimit *uint64
		if val, present := m.ContextWindow.Value(); present {
			contextWindow = &val
		}
		if val, present := m.OutputTokenLimit.Value(); present {
			outputLimit = &val
		}
		input := []string{"text"}
		if m.ImageInput {
			input = append(input, "image")
		}
		configModels = append(configModels, configModel{
			ID:            m.ID,
			Name:          m.Name,
			ContextWindow: contextWindow,
			MaxTokens:     outputLimit,
			Compat: configModelCompat{
				SupportsStore:         false,
				SupportsDeveloperRole: false,
				SupportsStrictMode:    false,
				SupportsTools:         true,
				ToolSchemaProfile:     canonicalToolSchemaProfile,
			},
			Input: input,
		})
	}
	modelsJSON, err := json.Marshal(configModels)
	if err != nil {
		return nil, err
	}

	const (
		baseURLPrefix  = `{"baseUrl":`
		keyFieldPrefix = `,"apiKey":`
		apiAuthPrefix  = `,"api":"` + canonicalAPI + `","auth":"` + canonicalProviderAuth + `","timeoutSeconds":`
		modelsPrefix   = `,"models":`
	)
	var timeoutBuf [20]byte
	timeoutBytes := strconv.AppendUint(timeoutBuf[:0], providerTimeoutSeconds, 10)
	totalLen := len(baseURLPrefix) + len(baseURL) + len(keyFieldPrefix) + len(quotedKey) +
		len(apiAuthPrefix) + len(timeoutBytes) + len(modelsPrefix) + len(modelsJSON) + 1
	provider := make([]byte, 0, totalLen)
	provider = append(provider, baseURLPrefix...)
	provider = append(provider, baseURL...)
	provider = append(provider, keyFieldPrefix...)
	provider = append(provider, quotedKey...)
	provider = append(provider, apiAuthPrefix...)
	provider = append(provider, timeoutBytes...)
	provider = append(provider, modelsPrefix...)
	provider = append(provider, modelsJSON...)
	provider = append(provider, '}')
	return provider, nil
}

func spliceReplace(raw []byte, start, end int, replacement []byte) []byte {
	candidate := make([]byte, 0, len(raw)-(end-start)+len(replacement))
	candidate = append(candidate, raw[:start]...)
	candidate = append(candidate, replacement...)
	candidate = append(candidate, raw[end:]...)
	return candidate
}

func spliceInsert(raw []byte, offset int, insertion []byte) []byte {
	candidate := make([]byte, 0, len(raw)+len(insertion))
	candidate = append(candidate, raw[:offset]...)
	candidate = append(candidate, insertion...)
	candidate = append(candidate, raw[offset:]...)
	return candidate
}

func (port *platformPort) commitCandidate(
	ctx context.Context,
	source sourcePrecondition,
	candidate []byte,
) error {
	return port.commitCandidateAfterRename(ctx, source, candidate, nil)
}

type pinnedDirectory struct {
	fd     int
	device uint64
	inode  uint64
}

func (dir *pinnedDirectory) close() {
	if dir != nil && dir.fd >= 0 {
		_ = unix.Close(dir.fd)
		dir.fd = -1
	}
}

type createdPrivateDirectory struct {
	parentFD int
	name     string
	pinned   *pinnedDirectory
	done     bool
}

func (dir *createdPrivateDirectory) cleanup() {
	if dir == nil {
		return
	}
	if !dir.done && dir.parentFD >= 0 && dir.pinned != nil {
		var st unix.Stat_t
		if err := unix.Fstatat(dir.parentFD, dir.name, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
			if statDevice(&st) == dir.pinned.device && st.Ino == dir.pinned.inode &&
				st.Mode&unix.S_IFMT == unix.S_IFDIR && st.Uid == currentEUID() {
				_ = unix.Unlinkat(dir.parentFD, dir.name, unix.AT_REMOVEDIR)
			}
		}
	}
	if dir.pinned != nil {
		dir.pinned.close()
	}
	if dir.parentFD >= 0 {
		_ = unix.Close(dir.parentFD)
		dir.parentFD = -1
	}
}

func directoryFileModeFromStat(rawMode uint32) os.FileMode {
	mode := os.ModeDir | os.FileMode(rawMode&0o777)
	if rawMode&unix.S_ISUID != 0 {
		mode |= os.ModeSetuid
	}
	if rawMode&unix.S_ISGID != 0 {
		mode |= os.ModeSetgid
	}
	if rawMode&unix.S_ISVTX != 0 {
		mode |= os.ModeSticky
	}
	return mode
}

func createPinnedPrivateDirectory(directory string) (*createdPrivateDirectory, filesystemIdentity, error) {
	if err := validateCreateDirectoryParent(directory, nil); err != nil {
		return nil, filesystemIdentity{}, err
	}
	parentFD, err := unix.Open(filepath.Dir(directory), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, filesystemIdentity{}, err
	}
	var parentSt unix.Stat_t
	if err := unix.Fstat(parentFD, &parentSt); err != nil ||
		parentSt.Mode&unix.S_IFMT != unix.S_IFDIR || parentSt.Uid != currentEUID() {
		_ = unix.Close(parentFD)
		return nil, filesystemIdentity{}, errConfigInvalid
	}
	dirBase := filepath.Base(directory)
	if err := unix.Mkdirat(parentFD, dirBase, 0o700); err != nil {
		_ = unix.Close(parentFD)
		return nil, filesystemIdentity{}, err
	}
	childFD, err := unix.Openat(parentFD, dirBase, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = unix.Close(parentFD)
		return nil, filesystemIdentity{}, err
	}
	var childSt unix.Stat_t
	if err := unix.Fstat(childFD, &childSt); err != nil ||
		childSt.Mode&unix.S_IFMT != unix.S_IFDIR || childSt.Mode&0o777 != 0o700 ||
		childSt.Uid != currentEUID() || statDevice(&childSt) != statDevice(&parentSt) {
		_ = unix.Close(childFD)
		_ = unix.Close(parentFD)
		return nil, filesystemIdentity{}, errConfigInvalid
	}
	pinned := &pinnedDirectory{fd: childFD, device: statDevice(&childSt), inode: childSt.Ino}
	created := &createdPrivateDirectory{parentFD: parentFD, name: dirBase, pinned: pinned}
	identity := filesystemIdentity{
		present: true,
		mode:    directoryFileModeFromStat(uint32(childSt.Mode)),
		uid:     childSt.Uid,
		device:  pinned.device,
		inode:   pinned.inode,
	}
	return created, identity, nil
}

type stagedTemp struct {
	dirFD  int
	name   string
	file   *os.File
	device uint64
	inode  uint64
	hasID  bool
	done   bool
}

func (temp *stagedTemp) closeFile() error {
	if temp == nil || temp.file == nil {
		return nil
	}
	file := temp.file
	temp.file = nil
	return file.Close()
}

func (temp *stagedTemp) cleanup() {
	if temp == nil {
		return
	}
	if !temp.done && temp.hasID && temp.dirFD >= 0 {
		var st unix.Stat_t
		if err := unix.Fstatat(temp.dirFD, temp.name, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
			if statDevice(&st) == temp.device && st.Ino == temp.inode &&
				st.Mode&unix.S_IFMT == unix.S_IFREG && st.Uid == currentEUID() && st.Nlink == 1 {
				_ = unix.Unlinkat(temp.dirFD, temp.name, 0)
			}
		}
	}
	_ = temp.closeFile()
}

func (temp *stagedTemp) verify() error {
	if temp == nil || !temp.hasID || temp.dirFD < 0 || temp.file == nil {
		return failure("openclaw_apply_unavailable", nil)
	}
	var openSt unix.Stat_t
	if err := unix.Fstat(int(temp.file.Fd()), &openSt); err != nil {
		return failure("openclaw_apply_unavailable", err)
	}
	if statDevice(&openSt) != temp.device || openSt.Ino != temp.inode ||
		openSt.Mode&unix.S_IFMT != unix.S_IFREG || openSt.Mode&0o777 != 0o600 ||
		openSt.Uid != currentEUID() || openSt.Nlink != 1 {
		return failure("openclaw_apply_unavailable", nil)
	}
	var dirSt unix.Stat_t
	if err := unix.Fstatat(temp.dirFD, temp.name, &dirSt, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return failure("openclaw_apply_unavailable", err)
	}
	if statDevice(&dirSt) != temp.device || dirSt.Ino != temp.inode ||
		dirSt.Mode&unix.S_IFMT != unix.S_IFREG || dirSt.Mode&0o777 != 0o600 ||
		dirSt.Uid != currentEUID() || dirSt.Nlink != 1 {
		return failure("openclaw_apply_unavailable", nil)
	}
	return nil
}

func currentEUID() uint32 {
	return uint32(os.Geteuid()) //nolint:gosec // The supported OS effective UID is nonnegative and fits the native uint32 UID.
}

func statDevice(st *unix.Stat_t) uint64 {
	return uint64(st.Dev) //nolint:gosec,nolintlint // Darwin signed device IDs preserve their bits; Linux uint64 IDs need no G115 suppression.
}

func openPinnedDirectory(directory string, expected filesystemIdentity) (*pinnedDirectory, error) {
	fd, err := unix.Open(directory, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	dev := statDevice(&st)
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Mode&0o777 != 0o700 ||
		st.Uid != currentEUID() || dev != expected.device || st.Ino != expected.inode {
		_ = unix.Close(fd)
		return nil, errConfigInvalid
	}
	return &pinnedDirectory{fd: fd, device: dev, inode: st.Ino}, nil
}

func verifyPinnedDirectory(dir *pinnedDirectory, directory string, expected filesystemIdentity) error {
	if dir == nil || dir.fd < 0 {
		return errConfigInvalid
	}
	var st unix.Stat_t
	if err := unix.Fstat(dir.fd, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Mode&0o777 != 0o700 ||
		st.Uid != currentEUID() || statDevice(&st) != dir.device ||
		st.Ino != dir.inode || dir.device != expected.device || dir.inode != expected.inode {
		return errConfigInvalid
	}
	reopened, err := openPinnedDirectory(directory, expected)
	if err != nil {
		return err
	}
	defer reopened.close()
	if reopened.device != dir.device || reopened.inode != dir.inode {
		return errConfigInvalid
	}
	return nil
}

func openStagedTemp(dir *pinnedDirectory, directory string) (*os.File, *stagedTemp, error) {
	if dir == nil || dir.fd < 0 {
		return nil, nil, errConfigInvalid
	}
	var random [16]byte
	if _, err := io.ReadFull(rand.Reader, random[:]); err != nil {
		return nil, nil, err
	}
	name := ".w8ro-openclaw-config-" + hex.EncodeToString(random[:]) + ".tmp"
	fd, err := unix.Openat(dir.fd, name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, nil, err
	}
	file := os.NewFile(uintptr(fd), filepath.Join(directory, name))
	temp := &stagedTemp{
		dirFD:  dir.fd,
		name:   name,
		file:   file,
		device: statDevice(&st),
		inode:  st.Ino,
		hasID:  true,
	}
	return file, temp, nil
}

func (port *platformPort) commitCandidateAfterRename(
	ctx context.Context, source sourcePrecondition, candidate []byte, afterRename func(),
) error {
	if len(candidate) == 0 || len(candidate) > maxConfigBytes || ctx.Err() != nil {
		return failure("openclaw_apply_invalid", contextCause(ctx))
	}
	currentRaw, current, err := readSource(ctx, port.configPath)
	clear(currentRaw)
	if err != nil || current != source {
		return failure("openclaw_apply_stale", staleCause(err, source, current, "initial"))
	}
	directory := filepath.Dir(port.configPath)
	var (
		createdDir *createdPrivateDirectory
		pinnedDir  *pinnedDirectory
	)
	if !source.directory.present {
		var identity filesystemIdentity
		createdDir, identity, err = createPinnedPrivateDirectory(directory)
		if err != nil {
			return failure("openclaw_apply_unavailable", err)
		}
		defer createdDir.cleanup()
		if err := syncDescriptor(createdDir.parentFD); err != nil {
			return failure("openclaw_apply_unavailable", err)
		}
		source.directory = identity
		pinnedDir = createdDir.pinned
	} else {
		if err := validatePrivateDirectory(directory); err != nil {
			return failure("openclaw_apply_unavailable", err)
		}
		pinnedDir, err = openPinnedDirectory(directory, source.directory)
		if err != nil {
			return failure("openclaw_apply_unavailable", err)
		}
		defer pinnedDir.close()
	}
	if err := validateTarget(port.configPath, source); err != nil {
		return err
	}

	tempFile, temp, err := openStagedTemp(pinnedDir, directory)
	if err != nil {
		return failure("openclaw_apply_unavailable", err)
	}
	defer temp.cleanup()
	if err := validateOpenTemp(tempFile, pinnedDir.device); err != nil {
		return err
	}
	if err := writeFull(tempFile, candidate); err != nil {
		return failure("openclaw_apply_unavailable", err)
	}
	if err := tempFile.Sync(); err != nil {
		return failure("openclaw_apply_unavailable", err)
	}
	raw, immediatelyBeforeRename, err := readSource(ctx, port.configPath)
	clear(raw)
	if err != nil || immediatelyBeforeRename != source {
		return failure("openclaw_apply_stale", staleCause(err, source, immediatelyBeforeRename, "pre_rename"))
	}
	if err := validatePrivateDirectory(directory); err != nil {
		return failure("openclaw_apply_unavailable", err)
	}
	if err := validateTarget(port.configPath, source); err != nil {
		return err
	}
	if err := verifyPinnedDirectory(pinnedDir, directory, source.directory); err != nil {
		return failure("openclaw_apply_unavailable", err)
	}
	if err := temp.verify(); err != nil {
		return err
	}
	if err := unix.Renameat(pinnedDir.fd, temp.name, pinnedDir.fd, filepath.Base(port.configPath)); err != nil {
		return failure("openclaw_apply_unavailable", err)
	}
	temp.done = true
	if createdDir != nil {
		createdDir.done = true
	}
	if err := temp.closeFile(); err != nil {
		return failure("openclaw_apply_uncertain", err)
	}
	if afterRename != nil {
		afterRename()
	}
	if err := syncDescriptor(pinnedDir.fd); err != nil {
		return failure("openclaw_apply_uncertain", err)
	}
	verificationCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), postCommitVerificationTimeout)
	defer cancel()
	after, verified, err := readSource(verificationCtx, port.configPath)
	if err != nil {
		return failure("openclaw_apply_uncertain", err)
	}
	defer clear(after)
	if !bytes.Equal(after, candidate) || verified.file.mode.Perm() != 0o600 || verified.file.uid != currentEUID() || verified.file.links != 1 {
		return failure("openclaw_apply_verification_failed", nil)
	}
	return nil
}

func validateCreateDirectoryParent(path string, lstat func(string) (os.FileInfo, error)) error {
	if lstat == nil {
		lstat = os.Lstat
	}
	parentInfo, err := lstat(filepath.Dir(path))
	if err != nil || !parentInfo.IsDir() || parentInfo.Mode()&os.ModeSymlink != 0 {
		return errConfigInvalid
	}
	stat, ok := parentInfo.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) { //nolint:gosec // The supported OS effective UID is nonnegative and fits the native uint32 UID.
		return errConfigInvalid
	}
	return nil
}

func validatePrivateDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
		return errConfigInvalid
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) { //nolint:gosec // The supported OS effective UID is nonnegative and fits the native uint32 UID.
		return errConfigInvalid
	}
	return nil
}

func validateTarget(path string, source sourcePrecondition) error {
	info, err := os.Lstat(path)
	if source.presence == app.PlatformPresenceAbsent {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return failure("openclaw_apply_stale", err)
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return failure("openclaw_apply_unavailable", err)
	}
	identity, identityErr := filesystemIdentityFromInfo(info)
	if identityErr != nil || identity != source.file || identity.uid != uint32(os.Geteuid()) || identity.links != 1 { //nolint:gosec // The supported OS effective UID is nonnegative and fits the native uint32 UID.
		return failure("openclaw_apply_stale", identityErr)
	}
	return nil
}

func validateOpenTemp(file *os.File, device uint64) error {
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return failure("openclaw_apply_unavailable", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || uint64(stat.Dev) != device || stat.Nlink != 1 { //nolint:gosec // OS UID and device identities use their native uint32/uint64 bit patterns.
		return failure("openclaw_apply_unavailable", nil)
	}
	return nil
}

func writeFull(writer io.Writer, value []byte) error {
	for len(value) != 0 {
		written, err := writer.Write(value)
		if err != nil {
			return err
		}
		if written <= 0 || written > len(value) {
			return io.ErrShortWrite
		}
		value = value[written:]
	}
	return nil
}

func syncDirectory(path string) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	syncErr := syncDescriptor(fd)
	closeErr := unix.Close(fd)
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

var (
	errValidatorOutput   = errors.New("openclaw_validator_output_invalid")
	errValidatorMutation = errors.New("openclaw_validator_mutated_candidate")
)

func staleCause(err error, want, got sourcePrecondition, stage string) error {
	if err != nil {
		return err
	}
	field := "unknown"
	switch {
	case want.path != got.path:
		field = "path"
	case want.presence != got.presence:
		field = "presence"
	case want.digest != got.digest:
		field = "digest"
	case want.file != got.file:
		field = "file"
	case want.directory != got.directory:
		field = "directory_" + filesystemDifference(want.directory, got.directory)
	}
	return errors.New("openclaw_source_changed_" + stage + "_" + field)
}

func filesystemDifference(want, got filesystemIdentity) string {
	switch {
	case want.present != got.present:
		return "presence"
	case want.mode != got.mode:
		return "mode"
	case want.size != got.size:
		return "size"
	case want.mtime != got.mtime:
		return "mtime"
	case want.uid != got.uid:
		return "uid"
	case want.device != got.device:
		return "device"
	case want.inode != got.inode:
		return "inode"
	case want.links != got.links:
		return "links"
	default:
		return "unknown"
	}
}
