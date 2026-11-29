package opencode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"os"
	"path/filepath"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/fsperm"
)

var _ app.PlatformConnectionInspector = (*platformPort)(nil)

func (port *platformPort) InspectConnection(ctx context.Context, coordinator app.PlatformCredentialCoordinator) (app.PlatformInspection, error) {
	return port.InspectModelList(ctx, coordinator)
}

func (port *platformPort) connectionAdmission(ctx context.Context) (bool, error) {
	ctx, policy := fsperm.ForOperation(ctx, uint32(os.Geteuid())) //nolint:gosec // The supported OS effective UID is nonnegative and fits the native uint32 UID.
	chain, unsafe, err := directoryChain(ctx, port.directory, port.directoryLstat)
	if err != nil {
		var classified *app.PlatformError
		if errors.As(err, &classified) && classified.Code() == "opencode_directory_unsafe" {
			return false, failure("opencode_directory_unsafe", err)
		}
		return false, err
	}
	if unsafe {
		return false, nil
	}
	last := chain[len(chain)-1]
	admitted, err := port.admitConfigDirectory(ctx, last.path, last.identity, policy)
	if err != nil || !admitted {
		return admitted, err
	}
	lstat := port.configLstat
	if lstat == nil {
		lstat = os.Lstat
	}
	for _, name := range configNames {
		info, err := lstat(filepath.Join(port.directory, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		id, err := identity(info, false)
		if err != nil || !id.mode.IsRegular() || id.uid != uint32(os.Geteuid()) || id.links != 1 { //nolint:gosec // The supported OS effective UID is nonnegative and fits the native uint32 UID.
			return false, nil //nolint:nilerr // Unsafe metadata is reported as a typed health issue, without borrowing a key.
		}
	}
	return true, nil
}

func unsafeConnectionInspection() inspection {
	return inspection{unsafeCode: "opencode_apply_unavailable", view: app.PlatformInspectionView{PlatformID: PlatformID, Presence: app.PlatformPresencePresent, EndpointVisibility: app.PlatformEndpointMisconfigured, ConnectionIssue: app.PlatformIssueConfigUnsafe, ModelList: app.PlatformModelListBlocked}}
}

func connectionKeysEqual(left, right []byte) bool {
	a, b := sha256.Sum256(left), sha256.Sum256(right)
	defer clear(a[:])
	defer clear(b[:])
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

func (port *platformPort) connectionStructure(raw []byte, root *jsoncNode) (bool, bool) {
	owned, found, err := ownedMember(root)
	if err != nil || !found {
		return false, false
	}
	settings, found, err := findUniqueMember(owned.value, "settings")
	if err != nil || !found || settings.value.kind != jsoncObject {
		return false, false
	}
	member, present, err := findUniqueMember(settings.value, "apiKey")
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
		normalized = insertMember(raw, settings.value.object, []byte(`"apiKey":"health-placeholder"`))
	}
	defer clear(normalized)
	parsed, err := parseJSONC(normalized)
	if err != nil {
		return false, missing
	}
	entry, _, err := ownedMember(parsed)
	if err != nil {
		return false, missing
	}
	key, ok := port.retainedProviderKey(normalized, entry.value)
	clear(key)
	return ok, missing
}
