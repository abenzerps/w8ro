package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/platforms/hermes"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

func TestSetupAccountTargetsResolvesDeterministicAddTargets(t *testing.T) {
	declaration := func(id, display string, kinds ...app.ProviderKindDescriptor) app.ProviderDescriptor {
		provider, err := accounts.ParseProviderID(id)
		if err != nil {
			t.Fatal(err)
		}
		return app.ProviderDescriptor{ProviderID: provider, DisplayName: display, AccountKinds: kinds}
	}
	kindA, _ := accounts.ParseAccountKind("kind-a")
	kindB, _ := accounts.ParseAccountKind("kind-b")
	addA := app.ProviderKindDescriptor{Kind: kindA, Capabilities: []app.ProviderCapability{app.ProviderCapabilityAdd}}
	addB := app.ProviderKindDescriptor{Kind: kindB, Capabilities: []app.ProviderCapability{app.ProviderCapabilityAdd}}
	readOnly := app.ProviderKindDescriptor{Kind: kindB, Capabilities: []app.ProviderCapability{app.ProviderCapabilityModelDiscovery}}
	dupCap := app.ProviderKindDescriptor{Kind: kindA, Capabilities: []app.ProviderCapability{app.ProviderCapabilityAdd, app.ProviderCapabilityAdd}}
	for _, test := range []struct {
		name        string
		descriptors []app.ProviderDescriptor
		wantPairs   []string
	}{
		{"none", nil, nil},
		{"no add", []app.ProviderDescriptor{declaration("provider-a", "Provider A", readOnly)}, nil},
		{"unbound runtime descriptor", []app.ProviderDescriptor{declaration("provider-a", "Provider A", app.ProviderKindDescriptor{Kind: kindA})}, nil},
		{"blank display name", []app.ProviderDescriptor{declaration("provider-a", "   ", addA)}, nil},
		{"newline display name", []app.ProviderDescriptor{declaration("provider-a", "A\nB", addA)}, nil},
		{"empty account kinds", []app.ProviderDescriptor{declaration("provider-a", "Provider A")}, nil},
		{"duplicate provider", []app.ProviderDescriptor{declaration("provider-a", "Provider A", addA), declaration("provider-a", "Provider A", addB)}, nil},
		{"duplicate kind", []app.ProviderDescriptor{declaration("provider-a", "Provider A", addA, addA)}, nil},
		{"duplicate capability", []app.ProviderDescriptor{declaration("provider-a", "Provider A", dupCap)}, nil},
		{"one", []app.ProviderDescriptor{declaration("provider-a", "Provider A", addA)}, []string{"provider-a/kind-a"}},
		{"one with unrelated provider", []app.ProviderDescriptor{declaration("provider-b", "Provider B", readOnly), declaration("provider-a", "Provider A", addA)}, []string{"provider-a/kind-a"}},
		{"two providers sorted", []app.ProviderDescriptor{declaration("provider-b", "Provider B", addB), declaration("provider-a", "Provider A", addA)}, []string{"provider-a/kind-a", "provider-b/kind-b"}},
		{"two kinds sorted", []app.ProviderDescriptor{declaration("provider-a", "Provider A", addB, addA)}, []string{"provider-a/kind-a", "provider-a/kind-b"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			targets, err := setupAccountTargets(test.descriptors)
			if len(test.wantPairs) > 0 {
				if err != nil || len(targets) != len(test.wantPairs) {
					t.Fatalf("targets=%+v err=%v, want %v", targets, err, test.wantPairs)
				}
				for index, want := range test.wantPairs {
					got := targets[index].ProviderID.String() + "/" + targets[index].Kind.String()
					if got != want {
						t.Fatalf("target[%d] = %q, want %q", index, got, want)
					}
				}
			} else if !errors.Is(err, errSetupComposition) || len(targets) != 0 {
				t.Fatalf("invalid/empty targets did not fail closed: targets=%+v err=%v", targets, err)
			}
		})
	}
}

func TestSetupUnboundProfilesFailBeforePromptAndWrapSentinel(t *testing.T) {
	home := t.TempDir()
	state := &servingParityStateRepository{}
	entropy := bytes.NewReader([]byte("SENTINEL_UNREAD_ENTROPY"))
	adder := &productionSetupAccountAdder{
		home: home, entropy: entropy, clock: time.Now,
		roundTripper: activationRoundTripperFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("unbound setup performed provider I/O")
			return nil, errors.New("SENTINEL_OFFLINE")
		}),
	}
	runtime := &productionSetupRuntime{
		state:        state,
		accountAdder: adder,
	}
	var stdout, stderr bytes.Buffer
	interaction := &setupCLIFakeInteraction{output: &stdout, responses: [][]byte{[]byte("yes")}}
	code := runSetupCommand(nil, strings.NewReader(""), &stdout, &stderr, &setupCLIFakeComposer{
		service: runtime, interaction: interaction, interactive: true,
	})
	wantStderr := "w8ro: setup_unavailable: " + buildProfilesUnboundGuidance + "\n"
	if code != 1 || stdout.String() != "" || stderr.String() != wantStderr || len(interaction.modes) != 0 {
		t.Fatalf("unbound setup output changed: code=%d stdout=%q stderr=%q prompts=%d", code, stdout.String(), stderr.String(), len(interaction.modes))
	}
	if state.loads.Load() != 1 || state.commits.Load() != 0 || entropy.Len() != len("SENTINEL_UNREAD_ENTROPY") {
		t.Fatal("unbound setup advanced beyond its early rejection point")
	}
	entries, err := os.ReadDir(home)
	if err != nil || len(entries) != 0 {
		t.Fatal("unbound setup changed the filesystem")
	}
	facts, genericKeys, err := runtime.ReadSetupState(context.Background())
	if err != nil || len(facts) != 0 || genericKeys != 0 || app.EvaluateSetupCompletion(app.SetupCompletionInput{Accounts: facts}).AccountReady {
		t.Fatal("static target selection required a bound profile")
	}
	providerID, _ := accounts.ParseProviderID("google-gemini")
	kind, _ := accounts.ParseAccountKind("personal")
	_, addErr := adder.Add(context.Background(), providerID, kind, interaction)
	if !errors.Is(addErr, errSetupComposition) || !isBuildProfilesUnbound(addErr) || addErr.Error() != errSetupComposition.Error() {
		t.Fatalf("defensive adder.Add unbound err = %T (%v), want unboundCompositionError wrapping errSetupComposition", addErr, addErr)
	}
}

func TestProductionSetupReadSetupStateAppliesAccountReadinessAndGenericKeys(t *testing.T) {
	providerID, _ := accounts.ParseProviderID("google-gemini")
	kind, _ := accounts.ParseAccountKind("personal")
	scope, _ := accounts.ParseScopeKey("personal")
	ts, _ := accounts.ParseTimestamp("2026-08-01T00:00:00Z")
	gen, _ := accounts.NewGeneration(1)

	makeAccount := func(idVal string, inactive bool, auth accounts.AuthenticationState, setup accounts.SetupState, reason accounts.SetupReason, usable bool) app.StateAccount {
		id, _ := accounts.ParseAccountID(idVal)
		label, _ := accounts.ParseDisplayLabel(idVal + "@example.invalid")
		return app.StateAccount{
			Account: accounts.Account{
				ID: id, ProviderID: providerID, Kind: kind, ScopeKey: scope, DisplayLabel: label,
				ManualInactive: inactive, AuthenticationState: auth, SetupState: setup, SetupReason: reason,
				CredentialGeneration: gen, CreatedAt: ts, UpdatedAt: ts,
			},
			Credential: &setupCompositionTestCredential{usable: usable},
		}
	}

	keyID, _ := app.ParseGenericAPIKeyID("key-one")
	keyName, _ := accounts.ParseDisplayLabel("CLI Key")
	keyVerifier, err := app.NewGenericAPIKeyVerifierFromRaw([]byte("w8k_sentinel_generic_key_material_01"))
	if err != nil {
		t.Fatal(err)
	}
	mgmt, err := app.NewManagementCredential([]byte("w8k_sentinel_management_key_material_01"))
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name             string
		snapshot         app.StateSnapshot
		wantAccountReady bool
		wantGenericKeys  int
	}{
		{
			name: "disabled account is not ready",
			snapshot: app.StateSnapshot{
				SchemaVersion: 1, Revision: 1,
				Accounts:            []app.StateAccount{makeAccount("acc-dis", true, accounts.AuthenticationReady, accounts.SetupReady, "", true)},
				PlatformCredentials: []app.PlatformCredential{},
			},
			wantAccountReady: false,
			wantGenericKeys:  0,
		},
		{
			name: "auth action required is not ready",
			snapshot: app.StateSnapshot{
				SchemaVersion: 1, Revision: 1,
				Accounts:            []app.StateAccount{makeAccount("acc-auth", false, accounts.AuthenticationReauthRequired, accounts.SetupReady, "", true)},
				PlatformCredentials: []app.PlatformCredential{},
			},
			wantAccountReady: false,
			wantGenericKeys:  0,
		},
		{
			name: "unusable credential is not ready",
			snapshot: app.StateSnapshot{
				SchemaVersion: 1, Revision: 1,
				Accounts:            []app.StateAccount{makeAccount("acc-cred", false, accounts.AuthenticationReady, accounts.SetupReady, "", false)},
				PlatformCredentials: []app.PlatformCredential{},
			},
			wantAccountReady: false,
			wantGenericKeys:  0,
		},
		{
			name: "setup action required is not ready",
			snapshot: app.StateSnapshot{
				SchemaVersion: 1, Revision: 1,
				Accounts:            []app.StateAccount{makeAccount("acc-setup", false, accounts.AuthenticationReady, accounts.SetupIncomplete, accounts.SetupReasonScopeUnavailable, true)},
				PlatformCredentials: []app.PlatformCredential{},
			},
			wantAccountReady: false,
			wantGenericKeys:  0,
		},
		{
			name: "ready account with generic api key",
			snapshot: app.StateSnapshot{
				SchemaVersion:        2,
				Revision:             2,
				Accounts:             []app.StateAccount{makeAccount("acc-ok", false, accounts.AuthenticationReady, accounts.SetupReady, "", true)},
				PlatformCredentials:  []app.PlatformCredential{},
				ManagementCredential: mgmt,
				GenericAPIKeys:       []app.GenericAPIKey{{ID: keyID, Name: keyName, CreatedAt: ts, Verifier: keyVerifier}},
			},
			wantAccountReady: true,
			wantGenericKeys:  1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			repo := &servingParityStateRepository{snapshot: test.snapshot}
			rt := &productionSetupRuntime{state: repo}
			facts, keys, err := rt.ReadSetupState(context.Background())
			if err != nil {
				t.Fatalf("ReadSetupState err = %v", err)
			}
			gotReady := app.EvaluateSetupCompletion(app.SetupCompletionInput{Accounts: facts}).AccountReady
			if gotReady != test.wantAccountReady || keys != test.wantGenericKeys {
				t.Fatalf("got ready=%v keys=%d, want ready=%v keys=%d", gotReady, keys, test.wantAccountReady, test.wantGenericKeys)
			}
			if repo.loads.Load() != 1 || repo.commits.Load() != 0 {
				t.Fatalf("state repo loads=%d commits=%d, want 1/0", repo.loads.Load(), repo.commits.Load())
			}
		})
	}
}

type setupCompositionTestCredential struct{ usable bool }

func (*setupCompositionTestCredential) String() string   { return "[REDACTED]" }
func (*setupCompositionTestCredential) GoString() string { return "[REDACTED]" }
func (*setupCompositionTestCredential) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[REDACTED]")
}
func (*setupCompositionTestCredential) MarshalJSON() ([]byte, error) {
	return nil, errors.New("redacted")
}
func (*setupCompositionTestCredential) Dispose()       {}
func (c *setupCompositionTestCredential) Usable() bool { return c.usable }

func TestProductionSetupRuntimeRejectsMissingDependencies(t *testing.T) {
	for _, test := range []struct {
		name    string
		runtime *productionSetupRuntime
	}{
		{"nil runtime", nil},
		{"missing dependencies", &productionSetupRuntime{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			setup := test.runtime
			ctx := t.Context()
			if facts, keys, err := setup.ReadSetupState(ctx); facts != nil || keys != 0 || !errors.Is(err, errSetupComposition) {
				t.Errorf("ReadSetupState returned facts, keys or unexpected error: %v", err)
			}
			if outcome, err := setup.AddAccount(ctx, accounts.ProviderID{}, accounts.AccountKind{}, nil); outcome != (app.AccountLifecycleOutcome{}) || !errors.Is(err, errSetupComposition) {
				t.Errorf("AddAccount returned an outcome or unexpected error: %v", err)
			}
			if inspection, err := setup.InspectPlatform(ctx, "sentinel-platform"); inspection != nil || !errors.Is(err, errSetupComposition) {
				t.Errorf("InspectPlatform returned an inspection or unexpected error: %v", err)
			}
			if plan, err := setup.PlanPlatform("sentinel-platform", nil); plan != nil || !errors.Is(err, errSetupComposition) {
				t.Errorf("PlanPlatform returned a plan or unexpected error: %v", err)
			}
			if result, err := setup.ApplyPlatform(ctx, "sentinel-platform", nil); result != (app.PlatformApplyResult{}) || !errors.Is(err, errSetupComposition) {
				t.Errorf("ApplyPlatform returned a result or unexpected error: %v", err)
			}
			if status, err := setup.ServiceStatus(ctx); status != "" || !errors.Is(err, errSetupComposition) {
				t.Errorf("ServiceStatus returned a status or unexpected error: %v", err)
			}
			if result, err := setup.InstallService(ctx); result != (w8runtime.Result{}) || !errors.Is(err, errSetupComposition) {
				t.Errorf("InstallService returned a result or unexpected error: %v", err)
			}
			if result, err := setup.StartService(ctx); result != (w8runtime.Result{}) || !errors.Is(err, errSetupComposition) {
				t.Errorf("StartService returned a result or unexpected error: %v", err)
			}
		})
	}
}

func TestProductionSetupRuntimeCopiesPlatformDescriptors(t *testing.T) {
	var missing *productionSetupRuntime
	if got := missing.PlatformDescriptors(); got != nil {
		t.Fatal("nil runtime returned descriptors")
	}
	const id, name = "sentinel-platform", "Sentinel Platform"
	desc := setupCLITestDescriptor(id, name)
	desc.Capabilities = append(desc.Capabilities, app.PlatformCapabilityStaticModelList)
	desc.ModelSyncErrorCodes = []app.PlatformErrorCode{"sentinel_platform_apply_stale"}
	setup := &productionSetupRuntime{descriptors: []app.PlatformDescriptor{desc}}
	wantDesc := setupCLITestDescriptor(id, name)
	wantDesc.Capabilities = append(wantDesc.Capabilities, app.PlatformCapabilityStaticModelList)
	wantDesc.ModelSyncErrorCodes = []app.PlatformErrorCode{"sentinel_platform_apply_stale"}
	want := []app.PlatformDescriptor{wantDesc}
	first := setup.PlatformDescriptors()
	if !reflect.DeepEqual(first, want) {
		t.Fatal("PlatformDescriptors did not return the complete descriptor")
	}
	first[0].ID = "changed-platform"
	first[0].Capabilities[0] = app.PlatformCapabilityApply
	first[0].ModelSyncErrorCodes[0] = "sentinel_platform_mutated"
	if second := setup.PlatformDescriptors(); !reflect.DeepEqual(second, want) {
		t.Fatal("caller changes escaped into the stored descriptors")
	}
}

func TestProductionSetupUsesStableDescriptorsWithoutImplicitFirstPlatform(
	t *testing.T,
) {
	const sentinelID = "aardvark"
	factoryCalls := 0
	registry, err := app.NewPlatformRegistry([]app.PlatformRegistration{
		{
			Descriptor: setupCLITestDescriptor(sentinelID, "Sentinel Platform"),
			Factory: func() (app.PlatformPort, error) {
				factoryCalls++
				return nil, errors.New("sentinel factory must remain inert")
			},
		},
		hermes.PlatformRegistration(),
	})
	if err != nil {
		t.Fatal(err)
	}
	descriptors, err := setupPlatformDescriptors(registry)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, len(descriptors))
	for index, descriptor := range descriptors {
		ids[index] = descriptor.ID
	}
	if !reflect.DeepEqual(ids, []string{sentinelID, hermes.PlatformID}) {
		t.Fatalf("stable descriptor IDs = %v", ids)
	}
	if factoryCalls != 0 {
		t.Fatalf("descriptor iteration constructed sentinel %d times", factoryCalls)
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		ast.PreorderStack(file, nil, func(node ast.Node, parents []ast.Node) bool {
			index, ok := node.(*ast.IndexExpr)
			if !ok {
				return true
			}
			collection, _ := ast.Unparen(index.X).(*ast.Ident)
			offset, _ := ast.Unparen(index.Index).(*ast.BasicLit)
			if collection == nil || collection.Name != "descriptors" || offset == nil ||
				offset.Kind != token.INT || constant.Sign(constant.MakeFromLiteral(offset.Value, token.INT, 0)) != 0 {
				return true
			}
			// PollFd.Revents reads OS events, independently of platform descriptors.
			if parent, ok := parents[len(parents)-1].(*ast.SelectorExpr); ok && parent.Sel.Name == "Revents" {
				return true
			}
			t.Errorf("%v: implicit first-platform selection", fset.Position(index.Pos()))
			return true
		})
	}
}
