package lifecycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCandidateIdentityHasItsOwnBudget(t *testing.T) {
	f := newFixture(t)
	parent, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	f.installer.Run = func(ctx context.Context, _ string, _ []string) ([]byte, int, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("candidate query is unbounded")
		}
		remaining := time.Until(deadline)
		// Model three seconds of startup work without sleeping: the foreign
		// process allowance cannot admit it, but the candidate allowance can.
		work := 3 * time.Second
		if remaining < 25*time.Second || remaining > 30*time.Second {
			t.Fatalf("candidate deadline: %s", remaining)
		}
		if remaining < work {
			return nil, 1, errProcessBound
		}
		return []byte(`{"schema_version":1,"version":"v0.0.0-dev","revision":"dev"}`), 0, nil
	}
	if err := f.installer.Install(parent); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.target()); err != nil {
		t.Fatal("candidate was not published", err)
	}
	if parent.Err() != nil {
		t.Fatal("query consumed the operation deadline")
	}
}

func TestIdentityQueryBudgetsRespectTheirParent(t *testing.T) {
	for _, candidate := range []bool{false, true} {
		t.Run(map[bool]string{false: "installed", true: "candidate"}[candidate], func(t *testing.T) {
			parent, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			want, _ := parent.Deadline()
			run := func(ctx context.Context, _ string, _ []string) ([]byte, int, error) {
				got, _ := ctx.Deadline()
				if !got.Equal(want) {
					t.Fatal("query extended parent deadline")
				}
				cancel()
				return nil, 1, ctx.Err()
			}
			var err error
			if candidate {
				_, err = inspectCandidateIdentity(parent, "unused", run)
			} else {
				_, _, err = inspectIdentity(parent, "unused", true, run)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation lost: %v", err)
			}
		})
	}
}

func TestInstalledIdentityKeepsItsTotalBudget(t *testing.T) {
	calls := 0
	var first time.Time
	_, legacy, err := inspectIdentity(context.Background(), "unused", true, func(ctx context.Context, _ string, args []string) ([]byte, int, error) {
		calls++
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("installed query is unbounded")
		}
		if calls == 1 {
			first = deadline
			remaining := time.Until(deadline)
			if remaining < 3*time.Second || remaining > 4*time.Second {
				t.Fatalf("installed total deadline: %s", remaining)
			}
			return nil, 2, nil
		}
		if !deadline.Equal(first) || len(args) != 1 {
			t.Fatal("legacy fallback renewed budget")
		}
		return []byte("w8ro v1.0.0\nrevision sentinel\n"), 0, nil
	})
	if err != nil || !legacy || calls != 2 {
		t.Fatalf("legacy query %d %v %v", calls, legacy, err)
	}
}

func TestCandidateIdentityExpiryDoesNotPublish(t *testing.T) {
	f := newFixture(t)
	child := filepath.Join(t.TempDir(), "identity")
	if err := os.WriteFile(child, []byte("#!/bin/sh\nexec /bin/sleep 600\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Exercise the same bounded process implementation with an injected short
	// budget; production candidates use thirty seconds, not a long test sleep.
	f.installer.Run = func(ctx context.Context, _ string, _ []string) ([]byte, int, error) {
		return runIdentity(ctx, child, nil, 10*time.Millisecond)
	}
	if code := ErrorCode(f.installer.Install(context.Background())); code != "candidate_invalid" {
		t.Fatalf("expiry: %s", code)
	}
	if _, err := os.Lstat(f.target()); !os.IsNotExist(err) {
		t.Fatal("expired candidate published")
	}
	if len(f.service.calls) != 0 {
		t.Fatal("expired candidate reached service")
	}
	f.noStages()
}
