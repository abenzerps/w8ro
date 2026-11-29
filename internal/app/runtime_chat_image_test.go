package app

import (
	"testing"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

func variantWithImageInput(t *testing.T, variant models.ServingVariant) models.ServingVariant {
	t.Helper()
	result, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID: variant.HostModelID(), ProviderModelID: variant.ProviderModelID(),
		UpstreamExecutionModelID: variant.UpstreamExecutionModelID(), FamilyID: variant.FamilyID(),
		DisplayName: variant.DisplayName(), Capabilities: append(variant.Capabilities(), models.CapabilityImageInput),
		ContextTokenLimit: variant.ContextTokenLimit(), OutputTokenLimit: variant.OutputTokenLimit(),
		Freshness: variant.Freshness(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func runtimeImageRequest(t *testing.T, base ExecutionRequest, location string, exact *accounts.AccountID) ExecutionRequest {
	t.Helper()
	image, err := ParseExecutionImage("data:image/png;base64,QUJD")
	if err != nil {
		t.Fatal(err)
	}
	messages := base.Messages()
	switch location {
	case "user", "history":
		content, err := NewImageExecutionContent(image)
		if err != nil {
			t.Fatal(err)
		}
		user, err := NewExecutionMessage(ExecutionRoleUser, []ExecutionContent{content})
		if err != nil {
			t.Fatal(err)
		}
		if location == "history" {
			messages = append([]ExecutionMessage{user}, messages...)
		} else {
			messages = []ExecutionMessage{user}
		}
	case "tool":
		part, err := NewToolResultImagePart(image)
		if err != nil {
			t.Fatal(err)
		}
		name, _ := ParseToolName("weather")
		result, err := NewImageToolResult("call-1", name, []ToolResultPart{part})
		if err != nil {
			t.Fatal(err)
		}
		content, err := NewToolResultExecutionContent(result)
		if err != nil {
			t.Fatal(err)
		}
		tool, err := NewExecutionMessage(ExecutionRoleTool, []ExecutionContent{content})
		if err != nil {
			t.Fatal(err)
		}
		messages = append(messages, tool)
	}
	request, err := NewExecutionRequest(ExecutionRequestInput{
		Model: base.Model(), Messages: messages, Tools: base.Tools(),
		Generation: base.Generation(), Stream: base.Stream(), ExactAccount: exact,
	})
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func TestChatExecutionImageRequirementAndContinuation(t *testing.T) {
	for _, tt := range []struct {
		name, location string
		capableB       bool
		preferredA     bool
		exactA         bool
		wantE1         bool
	}{
		{name: "current user", location: "user", capableB: true},
		{name: "history only", location: "history", capableB: true},
		{name: "tool result only", location: "tool", capableB: true},
		{name: "required source lacks image input", location: "tool", capableB: true, exactA: true, wantE1: true},
		{name: "preferred source lacks image input", location: "tool", capableB: true, preferredA: true},
		{name: "no supporting variant", location: "history", wantE1: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newRuntimeChatFixture(t, nil)
			if tt.capableB {
				f.accessor.byAccount[f.accountB.ID] = runtimeServingVariants(t, variantWithImageInput(t, f.variantB))
			}
			var exact *accounts.AccountID
			if tt.exactA {
				exact = &f.accountA.ID
			}
			request := runtimeImageRequest(t, f.request, tt.location, exact)
			executor := &preferredRuntimeExecutor{
				runtimeChatExecutor: &runtimeChatExecutor{steps: []runtimeChatStep{{
					accountID: f.accountB.ID, events: []ExecutionEvent{runtimeContentEvent(t, "ok"), runtimeFinishEvent(t)},
				}}},
				preferred: f.accountA.ID, present: tt.preferredA,
			}
			useCase := runtimeChatUseCase(t, f.routing, executor)
			failure := useCase.Execute(t.Context(), request, f.available, f.accessor, func(ExecutionEvent) error { return nil })
			if tt.wantE1 {
				resolution, present := failure.RoutingResolution()
				if !present || failure.Validate() != nil || resolution.Kind != corerouter.ResolutionImageInputUnsupported || len(executor.calls) != 0 {
					t.Fatal("E1 did not terminate before the executor")
				}
				offering, err := corerouter.NewOfferingKey(request.Model().ProviderID(), f.variantA.ProviderModelID())
				if err != nil {
					t.Fatal(err)
				}
				text, err := f.routing.ResolveCandidates(offering, f.available, f.accessor, true)
				if err != nil || len(text) != 2 || text[0].Account().ID != f.accountA.ID {
					t.Fatalf("E1 changed the eligible text candidates: %v", err)
				}
			} else {
				if _, failed := failure.Fact(); failed {
					t.Fatal("image-capable candidate failed")
				}
				assertRuntimeCalls(t, executor.runtimeChatExecutor, f.accountB.ID)
				if !executor.requests[0].RequiresImageInput() {
					t.Fatal("candidate request dropped image content")
				}
			}
			if tt.exactA && executor.queries != 0 || tt.preferredA && executor.queries != 1 {
				t.Fatalf("unexpected continuation hint query count %d", executor.queries)
			}
		})
	}
}

func TestChatExecutionImageTerminalFailuresDoNotFailOver(t *testing.T) {
	for _, code := range []string{"invalid_image", "image_url_unsupported", "exact account"} {
		t.Run(code, func(t *testing.T) {
			f := newRuntimeChatFixture(t, nil)
			f.accessor.byAccount[f.accountA.ID] = runtimeServingVariants(t, variantWithImageInput(t, f.variantA))
			f.accessor.byAccount[f.accountB.ID] = runtimeServingVariants(t, variantWithImageInput(t, f.variantB))
			result := executionFailure(ExecutionFailureDefinitivePreExecutionUnavailable)
			var account *accounts.AccountID
			if code == "exact account" {
				account = &f.accountA.ID
			} else {
				var err error
				result, err = NewPublicCodeExecutionFailure(ExecutionFailureInvalidRequest, code)
				if err != nil {
					t.Fatal(err)
				}
			}
			executor := &runtimeChatExecutor{steps: []runtimeChatStep{{accountID: f.accountA.ID, failure: result}}}
			request := runtimeImageRequest(t, f.request, "tool", account)
			useCase := runtimeChatUseCase(t, f.routing, executor)
			failure := useCase.Execute(t.Context(), request, f.available, f.accessor, func(ExecutionEvent) error { return nil })
			if fact, _ := failure.Fact(); fact != result.fact || failure.publicCode != result.publicCode {
				t.Fatal("terminal failure was reclassified")
			}
			assertRuntimeCalls(t, executor, f.accountA.ID)
			key, err := executionOfferingKey(request)
			if err != nil {
				t.Fatal(err)
			}
			open, err := f.routing.ResolveCandidates(key, f.available, f.accessor, true)
			if err != nil || len(open) != 2 || open[0].Probe() || open[1].Probe() {
				t.Fatalf("terminal failure locked or excluded an image candidate: %v", err)
			}
		})
	}
}

func TestChatServingProjectionKeepsPerAccountImageFacts(t *testing.T) {
	text := modelServingVariant(t, "image-test-host", "image-test-model")
	image := variantWithImageInput(t, text)
	snapshots := []corecatalog.Snapshot{
		modelReadSnapshot(t, "provider-a", "account-text", "personal", "personal", 1, models.FreshnessFresh, []models.ServingVariant{text}),
		modelReadSnapshot(t, "provider-a", "account-image", "personal", "personal", 1, models.FreshnessFresh, []models.ServingVariant{image}),
	}
	for _, tt := range []struct {
		name                        string
		textInactive, imageInactive bool
		imageAttention              bool
		wantHost, wantImageStatus   ModelHostDisposition
		wantExecutions              int
	}{
		{"both ready", false, false, false, ModelHostServing, ModelHostUnknown, 2},
		{"image needs auth", false, false, true, ModelHostServing, ModelHostAccountActionRequired, 1},
		{"image inactive", false, true, false, ModelHostServing, ModelHostNoAccount, 1},
		{"both inactive", true, true, false, ModelHostNoAccount, ModelHostNoAccount, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			specs := []modelReadAccountSpec{
				{provider: "provider-a", account: "account-text", kind: "personal", scope: "personal", generation: 1, manualInactive: tt.textInactive},
				{provider: "provider-a", account: "account-image", kind: "personal", scope: "personal", generation: 1, manualInactive: tt.imageInactive, authenticationNotReady: tt.imageAttention},
			}
			useCase, err := NewModelServingProjectionUseCase(
				&modelReadCatalogRepository{snapshot: modelReadCatalogSnapshot(t, snapshots)},
				&modelReadStateRepository{snapshot: modelReadStateSnapshot(t, specs)},
				&modelReadSemanticResolver{},
			)
			if err != nil {
				t.Fatal(err)
			}
			projection, err := useCase.ExecuteForChat(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			host := text.HostModelID()
			if got := projection.ChatHostDisposition(host); got != tt.wantHost {
				t.Fatalf("host disposition = %d, want %d", got, tt.wantHost)
			}
			if got := projection.ChatUnavailableImageDisposition(host); got != tt.wantImageStatus {
				t.Fatalf("unavailable image disposition = %d, want %d", got, tt.wantImageStatus)
			}
			executions := 0
			for _, offering := range projection.Variants() {
				for _, execution := range offering.Executions() {
					executions++
					if execution.Variant().HasCapability(models.CapabilityImageInput) != (execution.Account().ID.String() == "account-image") {
						t.Fatal("execution inherited a different account's image support")
					}
				}
			}
			if executions != tt.wantExecutions {
				t.Fatalf("execution count = %d, want %d", executions, tt.wantExecutions)
			}
		})
	}
}
