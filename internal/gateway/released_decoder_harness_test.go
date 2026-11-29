package gateway

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
)

type releasedUpstreamProbe struct{ calls int }

func (probe *releasedUpstreamProbe) invoke() { probe.calls++ }

type releasedExecutorProbe struct {
	failure  app.ExecutionFailure
	calls    int
	requests []app.ExecutionRequest
	upstream *releasedUpstreamProbe
}

func (probe *releasedExecutorProbe) Execute(
	_ context.Context,
	_ accounts.Account,
	request app.ExecutionRequest,
	_ app.ExecutionEventConsumer,
) app.ExecutionFailure {
	probe.calls++
	probe.requests = append(probe.requests, request)
	if _, present := probe.failure.Fact(); present {
		return probe.failure
	}
	probe.upstream.invoke()
	return chatFailure(app.ExecutionFailureAmbiguousTransport)
}

type releasedExecutionBoundaryProbe struct {
	calls    int
	delegate *app.ChatExecutionUseCase
}

func (probe *releasedExecutionBoundaryProbe) Execute(
	ctx context.Context,
	request app.ExecutionRequest,
	available []accounts.Account,
	variants corerouter.VariantAccessor,
	consumer app.ExecutionEventConsumer,
) app.ExecutionFailure {
	probe.calls++
	return probe.delegate.Execute(ctx, request, available, variants, consumer)
}

type releasedDecoderHarness struct {
	server    *Server
	resolver  *chatResolverFake
	execution *releasedExecutionBoundaryProbe
	executor  *releasedExecutorProbe
	upstream  *releasedUpstreamProbe
}

func newReleasedDecoderHarness(t *testing.T) releasedDecoderHarness {
	t.Helper()
	fixture := newChatFixture(t)
	resolver := &chatResolverFake{resolution: fixture.resolution, found: true}
	upstream := &releasedUpstreamProbe{}
	executor := &releasedExecutorProbe{upstream: upstream}
	routing, err := corerouter.NewRouter(func() time.Time { return controlTestTime() })
	if err != nil {
		t.Fatal(err)
	}
	if err := routing.ApplyActivation(
		fixture.account,
	); err != nil {
		t.Fatal(err)
	}
	useCase, err := app.NewChatExecutionUseCase(routing, executor)
	if err != nil {
		t.Fatal(err)
	}
	execution := &releasedExecutionBoundaryProbe{delegate: useCase}
	server, err := NewServer(
		&controlKeyProvider{key: []byte(controlTestKey)},
		&foundationAccountAccessor{},
		&foundationAccountActivator{},
		resolver,
		&foundationModelListResolver{},
		execution,
		net.Listen,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.MarkReady(); err != nil {
		t.Fatal(err)
	}
	return releasedDecoderHarness{
		server: server, resolver: resolver, execution: execution,
		executor: executor, upstream: upstream,
	}
}

func m2ToolSchemaChatRequest(parameters, functionPrefix string) string {
	return `{"model":"chat-host-model","messages":[{"role":"user","content":"x"}],` +
		`"tools":[{"type":"function","function":{` + functionPrefix +
		`"name":"lookup","parameters":` + parameters + `}}]}`
}
