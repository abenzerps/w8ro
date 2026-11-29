package quota

import (
	"context"
	"errors"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/localfs"
)

type sequenceQuotaReader struct {
	failures []error
	snapshot app.QuotaSnapshot
	loads    int
}

func (reader *sequenceQuotaReader) Load(context.Context) (app.QuotaSnapshot, error) {
	index := reader.loads
	reader.loads++
	if index < len(reader.failures) {
		return app.QuotaSnapshot{}, reader.failures[index]
	}
	return reader.snapshot, nil
}
func (*sequenceQuotaReader) Commit(context.Context, app.QuotaCommitRequest) (app.QuotaCommitResult, error) {
	return app.QuotaCommitResult{}, ErrQuotaUnavailable
}

func TestQuotaReadFailureClassificationKeepsPublicSurface(t *testing.T) {
	for _, test := range []struct {
		code      localfs.Code
		permanent bool
	}{
		{localfs.CodeRaced, false}, {localfs.CodeIOUnavailable, false}, {localfs.CodeCanceled, false},
		{localfs.CodeParentUnsafe, true}, {localfs.CodeRootUnsafe, true}, {localfs.CodeTargetUnsafe, true},
		{localfs.CodeLockUnsafe, true}, {localfs.CodeTemporaryUnsafe, true},
	} {
		err := quotaReadFailure(test.code)
		var classified loadFailure
		if !errors.As(err, &classified) || classified.permanent != test.permanent || !errors.Is(err, ErrQuotaUnavailable) || err.Error() != "quota_unavailable" {
			t.Fatal("read classification/public surface mismatch")
		}
	}
}

func TestServingQuotaTransientReadDoesNotLatchAndNextLoadRecovers(t *testing.T) {
	for _, code := range []localfs.Code{localfs.CodeRaced, localfs.CodeIOUnavailable} {
		reader := &sequenceQuotaReader{failures: []error{quotaReadFailure(code), quotaReadFailure(code)}, snapshot: app.QuotaSnapshot{Revision: 9, Owners: []app.QuotaOwnerEnvelope{}}}
		serving := NewServingRepository(reader)
		for index := 0; index < 2; index++ {
			snapshot, err := serving.Load(t.Context())
			if err != nil || snapshot.Revision != 0 || snapshot.Validate() != nil || serving.FallbackActive() {
				t.Fatal("transient read latched fallback")
			}
		}
		snapshot, err := serving.Load(t.Context())
		if err != nil || snapshot.Revision != 9 || reader.loads != 3 || serving.FallbackActive() {
			t.Fatal("next load did not return real snapshot")
		}
		counts := serving.ExecutionObservations().Counts
		if len(counts) != 1 || counts[0].Count != 2 {
			t.Fatal("transient failures not counted once each")
		}
	}
}

func TestServingQuotaPermanentFailureAndInvalidSnapshotLatchOnce(t *testing.T) {
	for _, failure := range []error{loadFailure{permanent: true}, quotaReadFailure(localfs.CodeTargetUnsafe), nil} {
		reader := &sequenceQuotaReader{snapshot: app.QuotaSnapshot{}}
		if failure != nil {
			reader.failures = []error{failure}
		}
		serving := NewServingRepository(reader)
		for index := 0; index < 8; index++ {
			snapshot, err := serving.Load(t.Context())
			if err != nil || snapshot.Validate() != nil || !serving.FallbackActive() {
				t.Fatal("persistent failure did not latch")
			}
		}
		counts := serving.ExecutionObservations().Counts
		if reader.loads != 1 || len(counts) != 1 || counts[0].Count != 1 {
			t.Fatal("latched fallback was reread or recounted")
		}
	}
}
