package hermes

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/abenzerps/w8ro/internal/app"
)

var _ app.PlatformConnectionInspector = (*platformPort)(nil)

type configFileIdentity struct {
	mode   os.FileMode
	uid    uint32
	device uint64
	inode  uint64
	links  uint64
	size   int64
	mtime  int64
}

func (id configFileIdentity) isUnsafePresent() bool {
	return id != (configFileIdentity{}) && (!id.mode.IsRegular() || id.uid != currentEUID() || id.links != 1)
}

func configIdentity(info os.FileInfo) (configFileIdentity, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return configFileIdentity{}, inspectError(CodeUnavailable)
	}
	return configFileIdentity{mode: info.Mode(), uid: stat.Uid, device: uint64(stat.Dev), inode: stat.Ino, links: uint64(stat.Nlink), size: info.Size(), mtime: info.ModTime().UnixNano()}, nil //nolint:gosec,nolintlint // Darwin signed device IDs preserve their bits; Linux uint64 IDs need no G115 suppression.
}

func (adapter *Adapter) configIdentities() ([2]configFileIdentity, error) {
	var result [2]configFileIdentity
	for i, name := range []string{"config.yaml", "config.json"} {
		info, err := adapter.lstat(filepath.Join(adapter.home, ".hermes", name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return result, inspectError(CodeUnavailable)
		}
		result[i], err = configIdentity(info)
		if err != nil {
			return result, err
		}
	}
	return result, nil
}

func (port *platformPort) InspectConnection(ctx context.Context, coordinator app.PlatformCredentialCoordinator) (app.PlatformInspection, error) {
	result, _, err := port.inspectModelList(ctx, coordinator)
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (port *platformPort) inspectConnection(ctx context.Context, coordinator app.PlatformCredentialCoordinator) (InspectResult, error) {
	if port == nil || port.adapter == nil || ctx == nil || ctx.Err() != nil {
		return InspectResult{}, translatePlatformError(inspectError(CodeUnavailable))
	}
	adapter := port.adapter
	unsafeCode, err := adapter.inspectConnectionSafety(ctx)
	if err != nil {
		return InspectResult{}, translatePlatformError(err)
	}
	if unsafeCode != "" {
		return InspectResult{presence: PresencePresent, issue: app.PlatformIssueConfigUnsafe, unsafeCode: unsafeCode, snapshot: Snapshot{EndpointVisibility: EndpointMisconfigured, HostFallback: HostFallbackUnknown}}, nil
	}
	result, err := adapter.inspectWithPolicy(ctx, true)
	if err != nil {
		return InspectResult{}, translatePlatformError(err)
	}
	if result.presence == PresenceAbsent || result.snapshot.EndpointVisibility == EndpointAbsent {
		return result, nil
	}
	if err := result.inspectConnectionCredentials(ctx, coordinator); err != nil {
		return InspectResult{}, err
	}
	return result, nil
}

func (adapter *Adapter) inspectConnectionSafety(ctx context.Context) (Code, error) {
	if err := adapter.checkConfigParents(ctx); err != nil {
		if isCode(err, CodeDirectoryUnsafe) {
			return CodeDirectoryUnsafe, nil
		}
		return "", err
	}
	dir := filepath.Join(adapter.home, ".hermes")
	if _, err := adapter.lstat(dir); err == nil {
		if _, err := validateApplyDirectory(ctx, dir, adapter.lstat); err != nil {
			if ctx.Err() != nil || isValidationIO(err) {
				return "", inspectError(CodeUnavailable)
			}
			return CodeHomeUnsafe, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", inspectError(CodeUnavailable)
	}
	files, err := adapter.configIdentities()
	if err != nil {
		return "", err
	}
	for _, id := range files {
		if id.isUnsafePresent() {
			return CodeApplyUnavailable, nil
		}
	}
	return "", nil
}

func (result *InspectResult) inspectConnectionCredentials(ctx context.Context, coordinator app.PlatformCredentialCoordinator) error {
	paths := []string{result.snapshot.ConfigPath}
	digests := [][32]byte{result.snapshot.RawSHA256}
	if result.snapshot.Dual {
		paths = append(paths, result.snapshot.SecondaryConfigPath)
		digests = append(digests, result.snapshot.SecondaryRawSHA256)
	}
	var keys [][]byte
	defer func() {
		for _, key := range keys {
			clear(key)
		}
	}()
	structureOK, missing := true, false
	for i, path := range paths {
		raw, err := readBounded(ctx, path)
		if err != nil {
			return translatePlatformError(err)
		}
		if sha256.Sum256(raw) != digests[i] {
			clear(raw)
			return translatePlatformError(inspectError(CodeApplyStale))
		}
		var root *configNode
		var key []byte
		var state scalarState
		source := ProviderSourceJSON
		format := formatForPath(path)
		if format == configYAML {
			root, err = parseYAML(raw)
			source = ProviderSourceYAML
		} else {
			root, err = parseJSON(raw)
		}
		if err != nil {
			clear(raw)
			return translatePlatformError(err)
		}
		projection, err := projectConfig(root, source, true)
		structureOK = structureOK && err == nil && !projection.ownedDefective && canonicalEndpointVisibility(projection.providers) == EndpointVisible
		result.ownedModels = append(result.ownedModels, inspectOwnedModels(root, raw, format))
		if source == ProviderSourceYAML {
			key, state = extractYAMLKeyMutable(findOwnedKeyNode(root), maxCredentialBytes)
		} else {
			key, state = scanJSONKeyMutable(raw, maxCredentialBytes)
		}
		clear(raw)
		keys = append(keys, key)
		missing = missing || state == scalarMissing || state == scalarEmpty || state == scalarNull
		if state != scalarValid && state != scalarMissing && state != scalarEmpty && state != scalarNull {
			structureOK = false
		}
	}
	result.issue = app.PlatformIssueConfigInvalid
	if !structureOK {
		return nil
	}
	result.issue = app.PlatformIssueKeyMissing
	if missing || coordinator == nil {
		return nil
	}
	return result.checkConnectionKeyParity(ctx, coordinator, keys)
}

func (result *InspectResult) checkConnectionKeyParity(ctx context.Context, coordinator app.PlatformCredentialCoordinator, keys [][]byte) error {
	_, keyErr := coordinator.WithGatewayKey(ctx, PlatformID,
		func(key *app.PlatformGatewayKey) error { return key.Validate() },
		func() (*app.PlatformGatewayKey, error) { return nil, inspectError(CodeUnavailable) },
		func(key *app.PlatformGatewayKey, action app.PlatformCredentialAction) error {
			if action != app.PlatformCredentialReused {
				return inspectError(CodeUnavailable)
			}
			return key.UseBytes(func(expected []byte) error {
				for _, actual := range keys {
					a, b := sha256.Sum256(actual), sha256.Sum256(expected)
					equal := subtle.ConstantTimeCompare(a[:], b[:]) == 1
					clear(a[:])
					clear(b[:])
					if !equal {
						result.issue = app.PlatformIssueKeyMismatch
						return nil
					}
				}
				result.issue = ""
				for _, id := range result.files {
					if id != (configFileIdentity{}) && id.mode.Perm() != 0o600 {
						result.issue = app.PlatformIssueConfigPermissions
					}
				}
				return nil
			})
		})
	if ctx.Err() != nil {
		return translatePlatformError(inspectError(CodeUnavailable))
	}
	if keyErr != nil {
		result.issue = app.PlatformIssueKeyMissing
	}
	return nil
}
