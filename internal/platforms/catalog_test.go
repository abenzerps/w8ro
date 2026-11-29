package platforms

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/platforms/hermes"
	"github.com/abenzerps/w8ro/internal/platforms/openclaw"
	"github.com/abenzerps/w8ro/internal/platforms/opencode"
)

func TestCompileTimeCatalogContainsRegisteredPlatformsAndReturnsFreshRegistrations(t *testing.T) {
	t.Parallel()

	first := Registrations("")
	if len(first) != 3 || first[0].Descriptor.ID != hermes.PlatformID ||
		first[0].Factory == nil || first[1].Descriptor.ID != openclaw.PlatformID ||
		first[1].Factory == nil || first[2].Descriptor.ID != opencode.PlatformID || first[2].Factory == nil {
		t.Fatalf("registrations = %+v", first)
	}
	first[0].Descriptor.Capabilities[0] = "mutated"
	second := Registrations("")
	if len(second) != 3 ||
		second[0].Descriptor.Capabilities[0] != app.PlatformCapabilityInspect {
		t.Fatalf("catalog retained caller mutation: %+v", second)
	}

	registry, err := NewRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	descriptors := registry.Descriptors()
	if len(descriptors) != 3 || descriptors[0].ID != hermes.PlatformID ||
		descriptors[1].ID != openclaw.PlatformID || descriptors[2].ID != opencode.PlatformID {
		t.Fatalf("descriptors = %+v", descriptors)
	}
}

type mockModelResolver struct {
	snapshot ModelSnapshot
	err      error
}

func TestOpenCodeResolverAdapterPreservesBothLimitsAndSnapshotIsolation(t *testing.T) {
	contextLimit, _ := NewTokenLimit(200000)
	outputLimit, _ := models.NewTokenLimit(32000)
	overflow, _ := models.NewTokenLimit(MaxSafeTokens + 1)
	source := ModelSnapshot{Available: true, ModelSyncUnavailable: true, Models: []ModelDescriptor{
		{ID: "SENTINEL_FIRST", Name: "First", ContextWindow: contextLimit, OutputTokenLimit: outputLimit},
		{ID: "SENTINEL_SECOND", Name: "Second"},
	}}
	adapter := opencodeResolverAdapter{resolver: mockModelResolver{snapshot: source}}
	got, err := adapter.ResolveOpenCodeSnapshot(context.Background())
	if err != nil || !got.Available || !got.ModelSyncUnavailable || len(got.Models) != 2 {
		t.Fatal("snapshot projection failed")
	}
	contextValue, contextPresent := got.Models[0].ContextWindow.Value()
	outputValue, outputPresent := got.Models[0].OutputTokenLimit.Value()
	_, absentContext := got.Models[1].ContextWindow.Value()
	_, absentOutput := got.Models[1].OutputTokenLimit.Value()
	if contextValue != 200000 || !contextPresent || outputValue != 32000 || !outputPresent || absentContext || absentOutput {
		t.Fatal("token limit projection lost presence/value")
	}
	got.Models[0].Name = "changed"
	if source.Models[0].Name != "First" {
		t.Fatal("adapter retained mutable source slice")
	}
	overflowSource := ModelSnapshot{Available: true, Models: []ModelDescriptor{
		{ID: "SENTINEL_OVERFLOW", Name: "Overflow", ContextWindow: contextLimit, OutputTokenLimit: overflow},
	}}
	overflowAdapter := opencodeResolverAdapter{resolver: mockModelResolver{snapshot: overflowSource}}
	if _, err := overflowAdapter.ResolveOpenCodeSnapshot(context.Background()); !errors.Is(err, opencode.ErrTokenLimitOverflow) || !errors.Is(err, ErrTokenLimitOverflow) {
		t.Fatalf("overflow output token limit error = %v, want both opencode.ErrTokenLimitOverflow and ErrTokenLimitOverflow", err)
	}
	for _, test := range []struct {
		limit TokenLimit
		want  []error
	}{
		{TokenLimit{present: true}, []error{opencode.ErrTokenLimitInvalid, ErrTokenLimitInvalid}},
		{TokenLimit{value: 1}, []error{opencode.ErrTokenLimitInvalid, ErrTokenLimitInvalid}},
		{TokenLimit{present: true, value: MaxSafeTokens + 1}, []error{opencode.ErrTokenLimitOverflow, ErrTokenLimitOverflow}},
	} {
		model := ModelDescriptor{ID: "SENTINEL_MODEL", ContextWindow: test.limit}
		a := opencodeResolverAdapter{resolver: mockModelResolver{snapshot: ModelSnapshot{Available: true, Models: []ModelDescriptor{model}}}}
		_, err := a.ResolveOpenCodeSnapshot(context.Background())
		for _, want := range test.want {
			if !errors.Is(err, want) {
				t.Fatalf("context limit error = %v, want %v", err, want)
			}
		}
	}
}

func (m mockModelResolver) ResolveModelSnapshot(ctx context.Context) (ModelSnapshot, error) {
	if m.err != nil {
		return ModelSnapshot{}, m.err
	}
	return m.snapshot, nil
}

func TestModelResolverAdapterContextTokenLimitPropagation(t *testing.T) {
	t.Parallel()

	limitA, err := NewTokenLimit(128000)
	if err != nil {
		t.Fatal(err)
	}
	limitB, err := NewTokenLimit(1000000)
	if err != nil {
		t.Fatal(err)
	}
	limitAbsent := AbsentTokenLimit()

	resolver := mockModelResolver{
		snapshot: ModelSnapshot{
			Available: true,
			Models: []ModelDescriptor{
				{ID: "model-a", Name: "Model A", ContextWindow: limitA},
				{ID: "model-b", Name: "Model B", ContextWindow: limitB},
				{ID: "model-c", Name: "Model C", ContextWindow: limitAbsent},
			},
		},
	}

	adapter := openclawResolverAdapter{resolver: resolver}
	snapshot, err := adapter.ResolveOpenClawSnapshot(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !snapshot.Available {
		t.Fatal("expected Available to be true")
	}
	if len(snapshot.Models) != 3 {
		t.Fatalf("len(models) = %d, want 3", len(snapshot.Models))
	}

	// Model A (present limit 128k)
	if snapshot.Models[0].ID != "model-a" || snapshot.Models[0].Name != "Model A" {
		t.Fatalf("model A mismatch: %+v", snapshot.Models[0])
	}
	valA, okA := snapshot.Models[0].ContextWindow.Value()
	if !okA || valA != 128000 {
		t.Fatalf("model A ContextWindow = (%d, %v), want (128000, true)", valA, okA)
	}

	// Model B (present limit 1M)
	if snapshot.Models[1].ID != "model-b" || snapshot.Models[1].Name != "Model B" {
		t.Fatalf("model B mismatch: %+v", snapshot.Models[1])
	}
	valB, okB := snapshot.Models[1].ContextWindow.Value()
	if !okB || valB != 1000000 {
		t.Fatalf("model B ContextWindow = (%d, %v), want (1000000, true)", valB, okB)
	}

	// Model C (absent limit)
	if snapshot.Models[2].ID != "model-c" || snapshot.Models[2].Name != "Model C" {
		t.Fatalf("model C mismatch: %+v", snapshot.Models[2])
	}
	valC, okC := snapshot.Models[2].ContextWindow.Value()
	if okC || valC != 0 {
		t.Fatalf("model C ContextWindow = (%d, %v), want (0, false)", valC, okC)
	}

	// Nil resolver on adapter returns empty snapshot without error
	nilAdapter := openclawResolverAdapter{resolver: nil}
	nilSnapshot, err := nilAdapter.ResolveOpenClawSnapshot(context.Background())
	if err != nil {
		t.Fatalf("nil resolver error = %v", err)
	}
	if nilSnapshot.Available || len(nilSnapshot.Models) != 0 {
		t.Fatalf("nil resolver snapshot = %+v, want empty unavailable", nilSnapshot)
	}

	// Adapter passes through resolver error
	errResolver := mockModelResolver{err: ErrTokenLimitOverflow}
	_, err = openclawResolverAdapter{resolver: errResolver}.ResolveOpenClawSnapshot(context.Background())
	if !errors.Is(err, ErrTokenLimitOverflow) {
		t.Fatalf("expected ErrTokenLimitOverflow, got: %v", err)
	}
}

func TestOpenClawModelSyncAvailabilityPropagation(t *testing.T) {
	for _, unavailable := range []bool{false, true} {
		source := ModelSnapshot{Available: true, ModelSyncUnavailable: unavailable, Models: []ModelDescriptor{{ID: "sentinel", Name: "Sentinel"}}}
		copy := source.DeepCopy()
		adapter := openclawResolverAdapter{resolver: mockModelResolver{snapshot: copy}}
		got, err := adapter.ResolveOpenClawSnapshot(context.Background())
		if err != nil || !got.Available || got.ModelSyncUnavailable != unavailable || len(got.Models) != 1 {
			t.Fatalf("forwarded snapshot=%+v error=%v", got, err)
		}
	}
}

func TestTokenLimitSafeIntegerBounds(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value uint64
		want  error
	}{
		{"zero", 0, ErrTokenLimitInvalid},
		{"one", 1, nil},
		{"max_safe", MaxSafeTokens, nil},
		{"overflow", MaxSafeTokens + 1, ErrTokenLimitOverflow},
		{"max_uint64", ^uint64(0), ErrTokenLimitOverflow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limit, err := NewTokenLimit(tc.value)
			if !errors.Is(err, tc.want) {
				t.Fatalf("NewTokenLimit(%d) error=%v want %v", tc.value, err, tc.want)
			}
			if err == nil {
				value, present := limit.Value()
				if !present || value != tc.value || limit.Validate() != nil {
					t.Fatalf("limit=%+v", limit)
				}
			}
		})
	}
	for _, limit := range []TokenLimit{{value: 1}, {present: true}} {
		if !errors.Is(limit.Validate(), ErrTokenLimitInvalid) {
			t.Fatalf("inconsistent limit accepted: %+v", limit)
		}
	}
	if err := (TokenLimit{value: MaxSafeTokens + 1, present: true}).Validate(); !errors.Is(err, ErrTokenLimitOverflow) {
		t.Fatalf("overflow error=%v", err)
	}
	if value, present := AbsentTokenLimit().Value(); value != 0 || present || AbsentTokenLimit().Validate() != nil {
		t.Fatal("absent limit invalid")
	}
}

func TestModelResolverLimitErrorsReachOpenClawInspect(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cause     error
		portCause error
		context   *TokenLimit
		output    uint64
	}{
		{"invalid", ErrTokenLimitInvalid, openclaw.ErrContextLimitInvalid, nil, 0},
		{"overflow", ErrTokenLimitOverflow, openclaw.ErrContextLimitOverflow, nil, 0},
		{"model_present_zero", ErrTokenLimitInvalid, openclaw.ErrContextLimitInvalid, &TokenLimit{present: true}, 0},
		{"model_absent_nonzero", ErrTokenLimitInvalid, openclaw.ErrContextLimitInvalid, &TokenLimit{value: 1}, 0},
		{"model_overflow", ErrTokenLimitOverflow, openclaw.ErrContextLimitOverflow, &TokenLimit{present: true, value: MaxSafeTokens + 1}, 0},
		{"output_overflow", openclaw.ErrContextLimitOverflow, openclaw.ErrContextLimitOverflow, nil, MaxSafeTokens + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newOpenClawConformanceFixture(t)
			fixture.SeedUnrelatedConfig(t)
			resolver := mockModelResolver{err: fmt.Errorf("sentinel resolver: %w", tc.cause)}
			if tc.context != nil {
				resolver = mockModelResolver{snapshot: ModelSnapshot{Available: true, Models: []ModelDescriptor{
					{ID: "SENTINEL_MODEL", Name: "Sentinel", ContextWindow: *tc.context},
				}}}
			}
			if tc.output != 0 {
				output, err := models.NewTokenLimit(tc.output)
				if err != nil {
					t.Fatal(err)
				}
				resolver = mockModelResolver{snapshot: ModelSnapshot{Available: true, Models: []ModelDescriptor{
					{ID: "SENTINEL_MODEL", Name: "Sentinel", OutputTokenLimit: output},
				}}}
			}
			for _, registration := range RegistrationsWithModelResolver(filepath.Dir(fixture.Root()), resolver) {
				if registration.Descriptor.ID != openclaw.PlatformID {
					continue
				}
				port, err := registration.Factory()
				if err != nil {
					t.Fatal(err)
				}
				_, err = port.Inspect(context.Background())
				var failure *app.PlatformError
				if !errors.As(err, &failure) || failure.Code() != "openclaw_inspect_invalid" || !errors.Is(err, tc.portCause) || !errors.Is(err, tc.cause) {
					t.Fatalf("Inspect error=%v; expected inspect_invalid and preserved limit identities", err)
				}
				return
			}
			t.Fatal("OpenClaw registration missing")
		})
	}
}

func TestModelResolverOtherErrorsLeaveOpenClawSnapshotUnavailable(t *testing.T) {
	fixture := newOpenClawConformanceFixture(t)
	fixture.SeedUnrelatedConfig(t)
	resolver := mockModelResolver{err: errors.New("SENTINEL_RESOLVER_UNAVAILABLE")}
	for _, registration := range RegistrationsWithModelResolver(filepath.Dir(fixture.Root()), resolver) {
		if registration.Descriptor.ID != openclaw.PlatformID {
			continue
		}
		port, err := registration.Factory()
		if err != nil {
			t.Fatal(err)
		}
		inspection, err := port.Inspect(context.Background())
		if err != nil || inspection == nil {
			t.Fatalf("Inspect=%v error=%v", inspection, err)
		}
		_, err = port.Plan(inspection, app.PlatformDesiredConnected)
		var failure *app.PlatformError
		if !errors.As(err, &failure) || failure.Code() != "openclaw_plan_invalid" {
			t.Fatalf("unavailable snapshot Plan error=%v", err)
		}
		return
	}
	t.Fatal("OpenClaw registration missing")
}

func TestOpenClawResolverAdapterPreservesOutputLimits(t *testing.T) {
	contextLimit, err := NewTokenLimit(128000)
	if err != nil {
		t.Fatal(err)
	}
	source := ModelSnapshot{Available: true, Models: []ModelDescriptor{{ID: "sentinel", Name: "Sentinel", ContextWindow: contextLimit}}}
	for _, value := range []uint64{0, 1, MaxSafeTokens} {
		var output models.TokenLimit
		if value != 0 {
			output, err = models.NewTokenLimit(value)
			if err != nil {
				t.Fatal(err)
			}
		}
		snapshot := source.DeepCopy()
		snapshot.Models[0].OutputTokenLimit = output
		got, err := (openclawResolverAdapter{resolver: mockModelResolver{snapshot: snapshot}}).ResolveOpenClawSnapshot(context.Background())
		if err != nil || !got.Available || len(got.Models) != 1 {
			t.Fatalf("output=%d snapshot=%+v error=%v", value, got, err)
		}
		if gotValue, present := got.Models[0].OutputTokenLimit.Value(); gotValue != value || present != (value != 0) {
			t.Fatalf("output=(%d,%t), want (%d,%t)", gotValue, present, value, value != 0)
		}
		if gotValue, present := got.Models[0].ContextWindow.Value(); gotValue != 128000 || !present {
			t.Fatal("output changed the context window")
		}
	}
	if _, present := source.Models[0].OutputTokenLimit.Value(); present {
		t.Fatal("DeepCopy retained caller mutation")
	}
}

// Registrations is the explicit compile-time platform catalog. It returns a
// fresh slice on every call; registration never relies on init or reflection.
func Registrations(home string) []app.PlatformRegistration {
	return RegistrationsWithModelResolver(home, nil)
}

func AbsentTokenLimit() TokenLimit { return TokenLimit{} }
