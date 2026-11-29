package quota

import "github.com/abenzerps/w8ro/internal/localfs"

// loadFailure keeps the public quota_unavailable surface while distinguishing
// integrity failures from retryable read failures inside this package.
type loadFailure struct{ permanent bool }

func (loadFailure) Error() string        { return ErrQuotaUnavailable.Error() }
func (loadFailure) Is(target error) bool { return target == ErrQuotaUnavailable }

func quotaReadFailure(code localfs.Code) error {
	switch code {
	case localfs.CodeParentUnsafe, localfs.CodeRootUnsafe, localfs.CodeTargetUnsafe,
		localfs.CodeLockUnsafe, localfs.CodeTemporaryUnsafe,
		localfs.CodeInvalidArgument:
		return loadFailure{permanent: true}
	default:
		return loadFailure{}
	}
}
