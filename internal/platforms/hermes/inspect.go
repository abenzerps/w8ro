package hermes

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"

	"github.com/abenzerps/w8ro/internal/localfs"
)

const (
	maxConfigBytes     = 8 << 20
	maxProjectionBytes = 2 << 20
	maxProviderCount   = 128
	maxIDBytes         = 256
	maxTypeBytes       = 256
	maxURLBytes        = 4096
	maxModelBytes      = 4096
)

type Adapter struct {
	home                string
	entropy             io.Reader
	applyMu             sync.Mutex
	beforePrevalidation func()
	beforeRename        func()
	intermediateCheck   func()
	beforeReadBack      func()
	afterMutatedVerify  func()
	rename              func(string, string) error
	syncFile            func(*os.File) error
	syncDir             func(string) error
	lstatFn             func(string) (os.FileInfo, error)
}

func (adapter *Adapter) lstat(path string) (os.FileInfo, error) {
	if adapter != nil && adapter.lstatFn != nil {
		return adapter.lstatFn(path)
	}
	return os.Lstat(path)
}

func New() (*Adapter, error) {
	home, err := os.UserHomeDir()
	if err != nil || !validHome(home) || !filepath.IsAbs(home) {
		return nil, inspectError(CodeUnavailable)
	}
	return newAdapter(home)
}

func newAdapter(home string) (*Adapter, error) {
	if !validHome(home) || !filepath.IsAbs(home) {
		return nil, inspectError(CodeInvalid)
	}
	return &Adapter{
		home:    filepath.Clean(home),
		entropy: rand.Reader,
	}, nil
}

func (adapter *Adapter) Descriptor() Descriptor {
	return PlatformDescriptor()
}

func (adapter *Adapter) Inspect(ctx context.Context) (InspectResult, error) {
	return adapter.inspectWithPolicy(ctx, false)
}

func (adapter *Adapter) inspectWithPolicy(ctx context.Context, allowDefectiveOwned bool) (InspectResult, error) {
	if adapter == nil || ctx == nil {
		return InspectResult{}, inspectError(CodeInvalid)
	}
	if err := adapter.checkConfigParents(ctx); err != nil {
		return InspectResult{}, err
	}
	before, err := adapter.configIdentities()
	if err != nil {
		return InspectResult{}, err
	}
	result, err := adapter.inspectConfig(ctx, allowDefectiveOwned)
	if err != nil {
		return InspectResult{}, err
	}
	after, err := adapter.configIdentities()
	if err != nil {
		return InspectResult{}, err
	}
	if before != after {
		return InspectResult{}, inspectError(CodeUnavailable)
	}
	result.files = after
	return result, nil
}

func (adapter *Adapter) inspectConfig(ctx context.Context, allowDefectiveOwned bool) (InspectResult, error) {
	if adapter == nil || !validHome(adapter.home) || ctx == nil {
		return InspectResult{}, inspectError(CodeInvalid)
	}
	if err := ctx.Err(); err != nil {
		return InspectResult{}, err
	}

	if err := adapter.checkConfigParents(ctx); err != nil {
		return InspectResult{}, err
	}

	discovery, err := adapter.discover()
	if err != nil {
		return InspectResult{}, err
	}
	if discovery.absent {
		return absentResult(), nil
	}

	configDir := filepath.Join(adapter.home, ".hermes")
	yamlPath := filepath.Join(configDir, "config.yaml")
	jsonPath := filepath.Join(configDir, "config.json")

	if discovery.hasYAML && !discovery.hasJSON {
		return inspectSingleConfig(ctx, yamlPath, ProviderSourceYAML, allowDefectiveOwned)
	}

	if !discovery.hasYAML && discovery.hasJSON {
		return inspectSingleConfig(ctx, jsonPath, ProviderSourceJSON, allowDefectiveOwned)
	}
	return inspectDualConfig(ctx, yamlPath, jsonPath)
}

func inspectSingleConfig(ctx context.Context, path string, source ProviderSource, allowDefectiveOwned bool) (InspectResult, error) {
	raw, err := readBounded(ctx, path)
	if err != nil {
		return InspectResult{}, err
	}
	defer clear(raw)

	var root *configNode
	if source == ProviderSourceYAML {
		root, err = parseYAML(raw)
	} else {
		root, err = parseJSON(raw)
	}
	if err != nil {
		return InspectResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return InspectResult{}, err
	}

	projection, err := projectConfig(root, source, allowDefectiveOwned)
	if err != nil {
		return InspectResult{}, err
	}
	vis := canonicalEndpointVisibility(projection.providers)
	if projection.ownedDefective {
		vis = EndpointMisconfigured
	}
	snapshot := Snapshot{
		ConfigPath:         path,
		Providers:          projection.providers,
		EndpointVisibility: vis,
		HostFallback:       hostFallbackStatus(root),
		RawSHA256:          sha256.Sum256(raw),
	}
	result := snapshotResult(snapshot)
	result.unsupportedConfig = legacyOwnedEndpoint(root)
	return result, nil
}

func inspectDualConfig(ctx context.Context, yamlPath, jsonPath string) (InspectResult, error) {
	rawYAML, err := readBounded(ctx, yamlPath)
	if err != nil {
		return InspectResult{}, err
	}
	defer clear(rawYAML)

	rawJSON, err := readBounded(ctx, jsonPath)
	if err != nil {
		return InspectResult{}, err
	}
	defer clear(rawJSON)

	yamlRoot, err := parseYAML(rawYAML)
	if err != nil {
		return InspectResult{}, err
	}
	jsonRoot, err := parseJSON(rawJSON)
	if err != nil {
		return InspectResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return InspectResult{}, err
	}

	yamlProj, err := projectConfig(yamlRoot, ProviderSourceYAML, true)
	if err != nil {
		return InspectResult{}, err
	}
	jsonProj, err := projectConfig(jsonRoot, ProviderSourceJSON, true)
	if err != nil {
		return InspectResult{}, err
	}

	hasYAMLOwned := hasOwnedKey(yamlRoot) || yamlProj.ownedPresent
	hasJSONOwned := hasOwnedKey(jsonRoot) || jsonProj.ownedPresent

	// Credential parity extraction
	yamlKey, yamlState := extractYAMLKeyMutable(findOwnedKeyNode(yamlRoot), maxCredentialBytes)
	jsonKey, jsonState := scanJSONKeyMutable(rawJSON, maxCredentialBytes)
	defer clear(yamlKey)
	defer clear(jsonKey)
	parityMatch := compareKeysParity(yamlKey, yamlState, jsonKey, jsonState)

	var visibility EndpointVisibility
	if !hasYAMLOwned && !hasJSONOwned {
		visibility = EndpointAbsent
	} else if hasYAMLOwned != hasJSONOwned || yamlProj.ownedDefective || jsonProj.ownedDefective {
		visibility = EndpointMisconfigured
	} else {
		yamlVis := canonicalEndpointVisibility(yamlProj.providers)
		jsonVis := canonicalEndpointVisibility(jsonProj.providers)
		if yamlVis == EndpointVisible && jsonVis == EndpointVisible && parityMatch {
			visibility = EndpointVisible
		} else {
			visibility = EndpointMisconfigured
		}
	}

	combinedProviders := combineDualProviders(yamlProj.providers, jsonProj.providers)
	combinedFallback := aggregateHostFallback(hostFallbackStatus(yamlRoot), hostFallbackStatus(jsonRoot))

	snapshot := Snapshot{
		ConfigPath:          yamlPath,
		RawSHA256:           sha256.Sum256(rawYAML),
		SecondaryConfigPath: jsonPath,
		SecondaryRawSHA256:  sha256.Sum256(rawJSON),
		Dual:                true,
		Providers:           combinedProviders,
		EndpointVisibility:  visibility,
		HostFallback:        combinedFallback,
	}
	result := snapshotResult(snapshot)
	result.unsupportedConfig = legacyOwnedEndpoint(yamlRoot) || legacyOwnedEndpoint(jsonRoot)
	return result, nil
}

type configDiscovery struct {
	hasYAML bool
	hasJSON bool
	absent  bool
}

func (adapter *Adapter) discover() (configDiscovery, error) {
	configDir := filepath.Join(adapter.home, ".hermes")
	yamlPath := filepath.Join(configDir, "config.yaml")
	jsonPath := filepath.Join(configDir, "config.json")

	yamlInfo, yamlErr := adapter.lstat(yamlPath)
	if yamlErr == nil {
		if yamlInfo.Mode()&os.ModeSymlink != 0 || !yamlInfo.Mode().IsRegular() {
			return configDiscovery{}, inspectError(CodeUnavailable)
		}
	} else if !errors.Is(yamlErr, os.ErrNotExist) {
		return configDiscovery{}, inspectError(CodeUnavailable)
	}

	jsonInfo, jsonErr := adapter.lstat(jsonPath)
	if jsonErr == nil {
		if jsonInfo.Mode()&os.ModeSymlink != 0 || !jsonInfo.Mode().IsRegular() {
			return configDiscovery{}, inspectError(CodeUnavailable)
		}
	} else if !errors.Is(jsonErr, os.ErrNotExist) {
		return configDiscovery{}, inspectError(CodeUnavailable)
	}

	hasYAML := yamlErr == nil
	hasJSON := jsonErr == nil
	if !hasYAML && !hasJSON {
		return configDiscovery{absent: true}, nil
	}
	return configDiscovery{
		hasYAML: hasYAML,
		hasJSON: hasJSON,
	}, nil
}

func combineDualProviders(yamlProviders, jsonProviders []ProviderSnapshot) []ProviderSnapshot {
	var combined []ProviderSnapshot
	jsonByID := make(map[string]ProviderSnapshot, len(jsonProviders))
	for _, p := range jsonProviders {
		jsonByID[p.ID] = p
	}
	yamlByID := make(map[string]ProviderSnapshot, len(yamlProviders))
	for _, p := range yamlProviders {
		yamlByID[p.ID] = p
	}

	for _, yp := range yamlProviders {
		if jp, exists := jsonByID[yp.ID]; exists {
			if yp.Type == jp.Type && yp.BaseURL == jp.BaseURL && yp.DefaultModel == jp.DefaultModel {
				combined = append(combined, ProviderSnapshot{
					ID:           yp.ID,
					Type:         yp.Type,
					BaseURL:      yp.BaseURL,
					DefaultModel: yp.DefaultModel,
					Source:       ProviderSourceBoth,
				})
			} else {
				combined = append(combined, yp, jp)
			}
		} else {
			combined = append(combined, yp)
		}
	}

	for _, jp := range jsonProviders {
		if _, exists := yamlByID[jp.ID]; !exists {
			combined = append(combined, jp)
		}
	}

	sort.Slice(combined, func(i, j int) bool {
		if combined[i].ID != combined[j].ID {
			return combined[i].ID < combined[j].ID
		}
		return combined[i].Source < combined[j].Source
	})
	return combined
}

func readBounded(ctx context.Context, path string) ([]byte, error) {
	lstatInfo, err := os.Lstat(path)
	if err != nil {
		return nil, inspectError(CodeUnavailable)
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return nil, inspectError(CodeUnavailable)
	}

	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, inspectError(CodeUnavailable)
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(lstatInfo, info) {
		return nil, inspectError(CodeUnavailable)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 { //nolint:gosec // The supported OS effective UID is nonnegative and fits the native uint32 UID.
		return nil, inspectError(CodeUnavailable)
	}
	if info.Size() > maxConfigBytes {
		return nil, inspectError(CodeTooLarge)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return readBoundedContent(ctx, file, info.Size())
}

func readBoundedContent(ctx context.Context, reader io.Reader, declaredSize int64) ([]byte, error) {
	if reader == nil || declaredSize < 0 {
		return nil, inspectError(CodeInvalid)
	}
	if declaredSize > maxConfigBytes {
		return nil, inspectError(CodeTooLarge)
	}
	raw, err := io.ReadAll(io.LimitReader(reader, maxConfigBytes+1))
	if err != nil {
		clear(raw)
		return nil, inspectError(CodeUnavailable)
	}
	if len(raw) > maxConfigBytes {
		clear(raw)
		return nil, inspectError(CodeTooLarge)
	}
	if err := ctx.Err(); err != nil {
		clear(raw)
		return nil, err
	}
	return raw, nil
}

func (adapter *Adapter) checkConfigParents(ctx context.Context) error {
	_, err := localfs.ResolveConfigParents(ctx, filepath.Join(adapter.home, ".hermes"))
	if err != nil {
		var classified *localfs.Error
		if errors.As(err, &classified) && (classified.Code() == localfs.CodeParentUnsafe || classified.Code() == localfs.CodeRaced) {
			return inspectError(CodeDirectoryUnsafe)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return inspectError(CodeUnavailable)
	}
	return nil
}
