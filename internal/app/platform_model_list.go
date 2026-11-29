package app

import (
	"context"
	"errors"
	"time"
)

const (
	PlatformCodeModelSyncUnavailable   PlatformErrorCode = "platform_model_sync_unavailable"
	PlatformModelSyncStatusUnavailable PlatformErrorCode = "platform_model_sync_status_unavailable"
)

// PlatformSyncCodeAllowlist restricts automatic model-sync failure codes to
// the four core codes plus the validated codes declared by one static-list
// platform. The zero value permits only the four core codes.
type PlatformSyncCodeAllowlist struct {
	platformID string
	codes      map[PlatformErrorCode]struct{}
}

// NewPlatformSyncCodeAllowlist validates descriptor and builds an immutable
// allowlist bound to that static-list platform.
func NewPlatformSyncCodeAllowlist(descriptor PlatformDescriptor) (PlatformSyncCodeAllowlist, error) {
	if descriptor.Validate() != nil || !descriptor.Supports(PlatformCapabilityStaticModelList) {
		return PlatformSyncCodeAllowlist{}, platformFailure(PlatformCodeRegistryInvalid, nil)
	}
	codes := make(map[PlatformErrorCode]struct{}, len(descriptor.ModelSyncErrorCodes))
	for _, code := range descriptor.ModelSyncErrorCodes {
		codes[code] = struct{}{}
	}
	return PlatformSyncCodeAllowlist{
		platformID: descriptor.ID,
		codes:      codes,
	}, nil
}

// SyncCodeAllowlist returns the immutable model-sync failure code allowlist
// declared by this static-list platform descriptor.
func (descriptor PlatformDescriptor) SyncCodeAllowlist() (PlatformSyncCodeAllowlist, error) {
	return NewPlatformSyncCodeAllowlist(descriptor)
}

// PlatformID returns the platform ID bound to this allowlist, or empty for
// the zero-value core-only allowlist.
func (allowlist PlatformSyncCodeAllowlist) PlatformID() string {
	return allowlist.platformID
}

// Permits reports whether code is one of the four core model-sync codes or a
// declared adapter code in this allowlist.
func (allowlist PlatformSyncCodeAllowlist) Permits(code PlatformErrorCode) bool {
	if isCorePlatformModelSyncCode(code) {
		return true
	}
	_, ok := allowlist.codes[code]
	return ok
}

// PlatformModelSyncStatus contains only closed, public facts about one automatic
// attempt. It is ephemeral; it never carries the error or its private cause.
type PlatformModelSyncStatus struct {
	Result      string                  `json:"result"`
	Models      PlatformModelListStatus `json:"models,omitempty"`
	Code        PlatformErrorCode       `json:"code,omitempty"`
	CompletedAt string                  `json:"completed_at,omitempty"`
}

func (status PlatformModelSyncStatus) Validate() error {
	return status.ValidateWithAllowlist(PlatformSyncCodeAllowlist{})
}

func (status PlatformModelSyncStatus) ValidateForPlatform(platformID string, allowlist PlatformSyncCodeAllowlist) error {
	if _, err := ParsePlatformID(platformID); err != nil {
		return platformFailure(PlatformCodeInspectionInvalid, err)
	}
	if allowlist.platformID != "" && allowlist.platformID != platformID {
		return platformFailure(PlatformCodeInspectionInvalid, nil)
	}
	return status.ValidateWithAllowlist(allowlist)
}

func (status PlatformModelSyncStatus) ValidateWithAllowlist(allowlist PlatformSyncCodeAllowlist) error {
	invalid := platformFailure(PlatformCodeInspectionInvalid, nil)
	switch status.Result {
	case "not_attempted":
		if status.Models != "" || status.Code != "" || status.CompletedAt != "" {
			return invalid
		}
		return nil
	case "unavailable":
		if status.Models != "" || status.Code != PlatformModelSyncStatusUnavailable || status.CompletedAt != "" {
			return invalid
		}
		return nil
	case "success":
		if status.Models != PlatformModelListCurrent || status.Code != "" {
			return invalid
		}
	case "skipped":
		if status.Models == PlatformModelListCurrent || status.Code != "" {
			return invalid
		}
	case "failed":
		if !allowlist.Permits(status.Code) {
			return invalid
		}
	default:
		return invalid
	}
	completed, err := time.Parse(time.RFC3339, status.CompletedAt)
	if status.Models.Validate() != nil || err != nil || completed.IsZero() || completed.UTC().Format(time.RFC3339) != status.CompletedAt {
		return invalid
	}
	return nil
}

func NewPlatformModelSyncStatus(models PlatformModelListStatus, err error, completed time.Time, allowlist PlatformSyncCodeAllowlist) PlatformModelSyncStatus {
	status := PlatformModelSyncStatus{Result: "skipped", Models: models, CompletedAt: completed.UTC().Format(time.RFC3339)}
	if err != nil {
		status.Result = "failed"
		status.Code = PlatformCodeModelSyncUnavailable
		var typed *PlatformError
		if errors.As(err, &typed) && allowlist.Permits(typed.Code()) {
			status.Code = typed.Code()
		}
	} else if models == PlatformModelListCurrent {
		status.Result = "success"
	}
	return status
}

func isCorePlatformModelSyncCode(code PlatformErrorCode) bool {
	switch code {
	case PlatformCodeModelSyncUnavailable, PlatformCodeRegistryInvalid, PlatformCodeUnavailable, PlatformCodeInspectionInvalid:
		return true
	default:
		return false
	}
}

// PlatformModelListStatus is a current, secret-free observation, not a persisted
// last-attempt record. Empty is reserved for platforms with dynamic discovery.
type PlatformModelListStatus string

const (
	PlatformModelListCurrent        PlatformModelListStatus = "current"
	PlatformModelListPending        PlatformModelListStatus = "pending"
	PlatformModelListBlocked        PlatformModelListStatus = "blocked"
	PlatformModelListUnavailable    PlatformModelListStatus = "unavailable"
	PlatformModelListNotConnected   PlatformModelListStatus = "not_connected"
	PlatformModelListActionRequired PlatformModelListStatus = "action_required"
)

func (status PlatformModelListStatus) Validate() error {
	switch status {
	case PlatformModelListCurrent, PlatformModelListPending, PlatformModelListBlocked, PlatformModelListUnavailable, PlatformModelListNotConnected, PlatformModelListActionRequired:
		return nil
	default:
		return platformFailure(PlatformCodeInspectionInvalid, nil)
	}
}

// PlatformModelListSynchronizer is implemented only by static-list adapters.
// Inspection cannot create credentials or write config. Synchronization cannot
// create connections or credentials; all parsing and health decisions stay in
// the adapter. Both operations borrow the existing credential coordinator.
type PlatformModelListSynchronizer interface {
	InspectModelList(context.Context, PlatformCredentialCoordinator) (PlatformInspection, error)
	SynchronizeModelList(context.Context, PlatformCredentialCoordinator) (PlatformModelListStatus, error)
}

func (service *PlatformService) SynchronizeModelList(ctx context.Context, platformID string) (PlatformModelListStatus, error) {
	port, err := service.resolve(ctx, platformID)
	if err != nil {
		return PlatformModelListUnavailable, err
	}
	if !port.Descriptor().Supports(PlatformCapabilityStaticModelList) {
		return PlatformModelListUnavailable, platformFailure(PlatformCodeUnavailable, nil)
	}
	syncer, ok := port.(PlatformModelListSynchronizer)
	if !ok {
		return PlatformModelListUnavailable, platformFailure(PlatformCodeRegistryInvalid, nil)
	}
	status, err := syncer.SynchronizeModelList(ctx, service.coordinator)
	if status.Validate() != nil {
		return PlatformModelListUnavailable, platformFailure(PlatformCodeInspectionInvalid, nil)
	}
	return status, err
}
