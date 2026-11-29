package openclaw

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"os"
	"path/filepath"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/localfs"
)

var _ app.PlatformConnectionInspector = (*platformPort)(nil)

func (port *platformPort) InspectConnection(ctx context.Context, coordinator app.PlatformCredentialCoordinator) (app.PlatformInspection, error) {
	return port.InspectModelList(ctx, coordinator)
}

// Admission runs before opening any config or borrowing its state key.
func (port *platformPort) connectionAdmission(ctx context.Context) (bool, error) {
	if _, err := localfs.ResolveConfigParents(ctx, filepath.Dir(port.configPath)); err != nil {
		var classified *localfs.Error
		if errors.As(err, &classified) && (classified.Code() == localfs.CodeParentUnsafe || classified.Code() == localfs.CodeRaced) {
			return false, failure("openclaw_directory_unsafe", nil)
		}
		return false, err
	}
	dir, err := os.Lstat(filepath.Dir(port.configPath))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err == nil && (dir == nil || validatePrivateDirectory(filepath.Dir(port.configPath)) != nil) {
		return false, nil //nolint:nilerr // Unsafe metadata is reported as a typed health issue, without borrowing a key.
	}
	lstat := port.configLstat
	if lstat == nil {
		lstat = os.Lstat
	}
	info, err := lstat(port.configPath)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	id, err := filesystemIdentityFromInfo(info)
	return err == nil && id.mode.IsRegular() && id.uid == uint32(os.Geteuid()) && id.links == 1, nil //nolint:gosec // The supported OS effective UID is nonnegative and fits the native uint32 UID.
}

func unsafeConnectionInspection() inspection {
	return inspection{unsafeCode: "openclaw_apply_unavailable", view: app.PlatformInspectionView{PlatformID: PlatformID, Presence: app.PlatformPresencePresent, EndpointVisibility: app.PlatformEndpointMisconfigured, ConnectionIssue: app.PlatformIssueConfigUnsafe, ModelList: app.PlatformModelListBlocked}}
}

func connectionKeysEqual(left, right []byte) bool {
	a, b := sha256.Sum256(left), sha256.Sum256(right)
	defer clear(a[:])
	defer clear(b[:])
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

// Validate the retained structure independently of an absent or different key.
// Normalization is memory-only; every temporary config copy is cleared.
func (port *platformPort) connectionStructure(raw []byte, root *json5Node) (bool, bool) {
	owned, found, err := ownedMember(root)
	if err != nil || !found || owned.value.kind != json5Object {
		return false, false
	}
	member, present, err := findUniqueMember(owned.value, "apiKey")
	if err != nil {
		return false, false
	}
	missing := !present
	var normalized []byte
	if present {
		key, ok := decodeNodeString(raw, member.value)
		missing = ok && len(key) == 0
		placeholder := bytes.Contains(key, []byte("{env:")) || bytes.Contains(key, []byte("{file:"))
		clear(key)
		if placeholder {
			return false, false
		}
		if !ok {
			return false, false
		}
		normalized = spliceReplace(raw, member.value.start, member.value.end, []byte(`"health-placeholder"`))
	} else {
		normalized, err = insertObjectMember(raw, owned.value.object, []byte(`"apiKey":"health-placeholder"`), "      ")
		if err != nil {
			return false, missing
		}
	}
	defer clear(normalized)
	parsed, err := parseJSON5(normalized)
	return err == nil && port.modelSyncHealthy(normalized, parsed, []byte("health-placeholder")), missing
}
