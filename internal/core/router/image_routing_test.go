package router

import (
	"errors"
	"maps"
	"reflect"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

func TestRoutingImageInputRequirements(t *testing.T) {
	for _, tt := range []struct {
		name              string
		needsImage        bool
		imageA, imageB    bool
		preferA           bool
		limitB, inactiveB bool
		failover          bool
		wantAccounts      []string
		wantFailure       ResolutionKind
	}{
		{name: "text baseline", imageB: true, failover: true, wantAccounts: []string{"acct-a", "acct-b"}},
		{name: "mixed accounts", needsImage: true, imageB: true, failover: true, wantAccounts: []string{"acct-b"}},
		{name: "text-only preference is ignored", needsImage: true, imageB: true, preferA: true, failover: true, wantAccounts: []string{"acct-b"}},
		{name: "locked image account", needsImage: true, imageB: true, limitB: true, failover: true, wantFailure: ResolutionAllLimited},
		{name: "inactive image account", needsImage: true, imageB: true, inactiveB: true, failover: true, wantFailure: ResolutionNoAccount},
		{name: "no image variants", needsImage: true, failover: true, wantFailure: ResolutionImageInputUnsupported},
		{name: "no failover", needsImage: true, imageA: true, imageB: true, wantAccounts: []string{"acct-a"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newModelFixture(t)
			for index, hasImage := range []bool{tt.imageA, tt.imageB} {
				if hasImage {
					account := f.accounts[index]
					variant := testVariant(t, f.accessor.host, f.offering.ProviderModelID(), f.candidates[index].Variant().FamilyID(), models.CapabilityImageInput)
					values, err := models.NewServingVariants([]models.ServingVariant{variant})
					if err != nil {
						t.Fatal(err)
					}
					f.accessor.byAccount[account.ID] = values
				}
			}
			if tt.limitB {
				reset := f.clock.Now().Add(10 * time.Minute)
				f.limit(t, 1, &reset)
			}
			f.accounts[1].ManualInactive = tt.inactiveB
			key := f.offering.WithRequirements(RequestRequirements{ImageInput: tt.needsImage})
			if tt.preferA {
				key = key.WithPreferredAccount(f.accounts[0].ProviderID, f.accounts[0].ID)
			}
			candidates, err := f.router.ResolveCandidates(key, f.accounts, f.accessor, tt.failover)
			if tt.wantFailure != "" {
				var failure *ResolutionError
				if !errors.As(err, &failure) || failure.Kind != tt.wantFailure || len(candidates) != 0 {
					t.Fatalf("routing result = %v, want %s", err, tt.wantFailure)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			assertCandidateOrder(t, candidates, tt.wantAccounts...)
		})
	}
}

func TestRoutingImageAndTextShareAccountModelLock(t *testing.T) {
	for _, tt := range []struct {
		name                     string
		limitImage, resolveImage bool
	}{
		{"text lock applies to image input", false, true},
		{"image lock applies to text input", true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newModelFixture(t)
			account := f.accounts[0]
			variant := testVariant(t, f.accessor.host, f.offering.ProviderModelID(), f.candidates[0].Variant().FamilyID(), models.CapabilityImageInput)
			accessor := testAccessor(t, f.accessor.host, map[accounts.AccountID][]models.ServingVariant{account.ID: {variant}})
			limitKey := f.offering.WithRequirements(RequestRequirements{ImageInput: tt.limitImage})
			limitCandidates, err := f.router.ResolveCandidates(limitKey, f.accounts[:1], accessor, false)
			if err != nil || len(limitCandidates) != 1 {
				t.Fatalf("initial routing failed: %v", err)
			}
			reset := f.clock.Now().Add(10 * time.Minute)
			_, _, until := f.router.ApplyFailureWithEffective(limitCandidates[0], ExecutionFailureRateLimited, &reset, false, []accounts.AccountID{account.ID})
			resolveKey := f.offering.WithRequirements(RequestRequirements{ImageInput: tt.resolveImage})
			_, err = f.router.ResolveCandidates(resolveKey, f.accounts[:1], accessor, false)
			var failure *ResolutionError
			if until == nil || !errors.As(err, &failure) || failure.Kind != ResolutionAllLimited || !failure.EarliestEligibleUTC.Equal(*until) || len(f.router.locks) != 1 {
				t.Fatalf("opposite request did not see the shared lock: %v", err)
			}
		})
	}
}

func TestRoutingImageInputUnsupportedDoesNotReserveProbe(t *testing.T) {
	f := newModelFixture(t)
	reset := f.clock.Now().Add(3 * time.Hour)
	f.limit(t, 0, &reset)
	f.clock.Advance(2 * time.Hour)
	before := maps.Clone(f.router.locks)
	key := f.offering.WithRequirements(RequestRequirements{ImageInput: true})
	_, err := f.router.ResolveCandidates(key, f.accounts[:1], f.accessor, true)
	var failure *ResolutionError
	if !errors.As(err, &failure) || failure.Kind != ResolutionImageInputUnsupported {
		t.Fatalf("routing error = %v, want image input unsupported", err)
	}
	if !reflect.DeepEqual(f.router.locks, before) || len(f.router.excluded) != 0 {
		t.Fatal("image rejection changed locks, exclusions or probe reservation")
	}
	candidates, err := f.router.ResolveCandidates(f.offering, f.accounts[:1], f.accessor, true)
	if err != nil || len(candidates) != 1 || !candidates[0].Probe() {
		t.Fatalf("image rejection consumed the eligible text probe: %v", err)
	}
}
