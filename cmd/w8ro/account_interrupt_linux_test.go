//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

type blockingAccountService struct {
	entered   chan struct{}
	cancelled chan error
}

func (service *blockingAccountService) Add(
	ctx context.Context,
	_ accounts.ProviderID,
	_ app.AddAccountRequest,
) (app.AccountLifecycleOutcome, error) {
	return service.block(ctx)
}

func (service *blockingAccountService) Reauthenticate(
	ctx context.Context,
	_ accounts.AccountID,
) (app.AccountLifecycleOutcome, error) {
	return service.block(ctx)
}

func (service *blockingAccountService) block(
	ctx context.Context,
) (app.AccountLifecycleOutcome, error) {
	close(service.entered)
	<-ctx.Done()
	service.cancelled <- ctx.Err()
	return app.AccountLifecycleOutcome{}, ctx.Err()
}

func (service *blockingAccountService) List(context.Context) ([]app.AccountFact, error) {
	return nil, nil
}

func (service *blockingAccountService) Readiness(context.Context) ([]app.AccountReadinessFact, error) {
	return nil, nil
}

func (service *blockingAccountService) Delete(context.Context, accounts.AccountID) error {
	return nil
}

func (service *blockingAccountService) Enable(context.Context, accounts.AccountID) error {
	return nil
}

func (service *blockingAccountService) Disable(context.Context, accounts.AccountID) error {
	return nil
}

func (service *blockingAccountService) Activate(context.Context, accounts.AccountID) error {
	return nil
}

type blockingAccountComposer struct{ service *blockingAccountService }

func (composer *blockingAccountComposer) Compose(
	context.Context,
	accountInvocation,
	io.Reader,
	io.Writer,
) (accountCommandService, accountServiceCleanup, error) {
	return composer.service, func() {}, nil
}

type composedAccountCommandService struct {
	service accountCommandService
	cleanup accountServiceCleanup
}

func (composer *composedAccountCommandService) Compose(
	context.Context,
	accountInvocation,
	io.Reader,
	io.Writer,
) (accountCommandService, accountServiceCleanup, error) {
	return composer.service, composer.cleanup, nil
}

// compositionSignalComposer blocks inside Compose until the caller context is
// cancelled, proving the interactive bound and signal cancellation own the
// composition phase as well as the service call.
type compositionSignalComposer struct {
	entered   chan struct{}
	cancelled chan error
}

func (composer *compositionSignalComposer) Compose(
	ctx context.Context,
	_ accountInvocation,
	_ io.Reader,
	_ io.Writer,
) (accountCommandService, accountServiceCleanup, error) {
	close(composer.entered)
	<-ctx.Done()
	composer.cancelled <- ctx.Err()
	return nil, nil, ctx.Err()
}

// signalOwnProcess delivers a signal to the test process through a pidfd so a
// recycled PID can never be addressed.
func signalOwnProcess(t *testing.T, signal unix.Signal) {
	t.Helper()
	pidfd, err := unix.PidfdOpen(os.Getpid(), 0)
	if err != nil {
		t.Fatalf("pidfd open: %v", err)
	}
	defer unix.Close(pidfd)
	if err := unix.PidfdSendSignal(pidfd, signal, nil, 0); err != nil {
		t.Fatalf("pidfd signal: %v", err)
	}
}

func TestLinuxAccountCompositionSignalCancellation(t *testing.T) {
	for _, signal := range []unix.Signal{unix.SIGINT, unix.SIGTERM} {
		t.Run(signal.String(), func(t *testing.T) {
			composer := &compositionSignalComposer{
				entered:   make(chan struct{}),
				cancelled: make(chan error, 1),
			}
			var stdout, stderr bytes.Buffer
			result := make(chan int, 1)
			go func() {
				result <- runAccountCommand(
					[]string{"add", "google-gemini", "--kind", "personal"},
					strings.NewReader(""),
					&stdout,
					&stderr,
					composer,
				)
			}()
			select {
			case <-composer.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("composition did not start")
			}
			signalOwnProcess(t, signal)
			select {
			case cancelErr := <-composer.cancelled:
				if !errors.Is(cancelErr, context.Canceled) {
					t.Fatalf("composition context error = %v", cancelErr)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("signal cancellation did not reach the composition")
			}
			select {
			case code := <-result:
				if code != 1 {
					t.Fatalf("cancelled composition exit = %d, want 1", code)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("cancelled composition command did not finish")
			}
			if stdout.Len() != 0 {
				t.Fatalf("cancelled composition stdout = %q, want empty", stdout.String())
			}
			if stderr.String() != "w8ro: "+codeAccountUnavailable+"\n" {
				t.Fatalf("cancelled composition stderr = %q", stderr.String())
			}
		})
	}
}

// TestLinuxAccountInteractiveSignalKeepsPresentationAndFailsClosed drives the
// production signal wiring through the real OAuth composition: the presented
// authorization URL stays on the surface, the final line is the exact
// interruption error and no durable mutation or upstream call happens.
func TestLinuxAccountInteractiveSignalKeepsPresentationAndFailsClosed(t *testing.T) {
	for _, signal := range []unix.Signal{unix.SIGINT, unix.SIGTERM} {
		t.Run(signal.String(), func(t *testing.T) {
			profiles := accountCLITestProfiles(t)
			defer profiles.Dispose()
			transport := &googleOAuthRoundTripper{}
			var stderr bytes.Buffer
			interaction := &interruptingCompositionInteraction{
				output:  &stderr,
				blocked: make(chan struct{}),
			}
			home := accountCLITestHome(t)
			service, cleanup, err := composeOAuthAccountService(
				context.Background(),
				home,
				profiles,
				transport,
				bytes.NewReader(bytes.Repeat([]byte{7}, 192)),
				interaction,
			)
			if err != nil {
				t.Fatal(err)
			}
			// runAccountCommand owns the cleanup of the composed service.

			var stdout bytes.Buffer
			result := make(chan int, 1)
			go func() {
				result <- runAccountCommand(
					[]string{"add", "google-gemini", "--kind", "personal"},
					strings.NewReader(""),
					&stdout,
					&stderr,
					&composedAccountCommandService{
						service: service,
						cleanup: cleanup,
					},
				)
			}()
			select {
			case <-interaction.blocked:
			case <-time.After(5 * time.Second):
				t.Fatal("interactive authorization read did not start")
			}
			signalOwnProcess(t, signal)
			select {
			case code := <-result:
				if code != 1 {
					t.Fatalf("interrupted exit = %d, want 1", code)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("interrupted invocation did not finish")
			}
			if stdout.Len() != 0 {
				t.Fatalf("interrupted stdout = %q, want empty", stdout.String())
			}
			presentation, errorLine, found := strings.Cut(stderr.String(), "\n")
			if !found || !strings.HasPrefix(presentation, "https://") {
				t.Fatalf("interrupted stderr = %q, want kept presentation", stderr.String())
			}
			if errorLine != "w8ro: "+codeAccountUnavailable+"\n" {
				t.Fatalf("interrupted final line = %q", errorLine)
			}
			facts, listErr := service.List(context.Background())
			if listErr != nil || len(facts) != 0 {
				t.Fatalf("interrupted mutation = %v/%d", listErr, len(facts))
			}
			transport.mu.Lock()
			tokenCalls, userInfoCalls := transport.token, transport.userInfo
			transport.mu.Unlock()
			if tokenCalls != 0 || userInfoCalls != 0 {
				t.Fatalf(
					"interrupted upstream calls = token:%d userinfo:%d",
					tokenCalls,
					userInfoCalls,
				)
			}
		})
	}
}

// TestLinuxAccountReauthSignalCancellationContract pins the reauth branch of
// the interactive bound: the same signal cancellation and exact error surface
// apply without any durable mutation path being entered.
func TestLinuxAccountReauthSignalCancellationContract(t *testing.T) {
	service := &blockingAccountService{
		entered:   make(chan struct{}),
		cancelled: make(chan error, 1),
	}
	var stdout, stderr bytes.Buffer
	result := make(chan int, 1)
	go func() {
		result <- runAccountCommand(
			[]string{"reauth", "acct_sentinel_reauth"},
			strings.NewReader(""),
			&stdout,
			&stderr,
			&blockingAccountComposer{service: service},
		)
	}()
	select {
	case <-service.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("interactive reauth did not start")
	}
	signalOwnProcess(t, unix.SIGINT)
	select {
	case cancelErr := <-service.cancelled:
		if !errors.Is(cancelErr, context.Canceled) {
			t.Fatalf("delivered context error = %v", cancelErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("signal cancellation was not delivered")
	}
	select {
	case code := <-result:
		if code != 1 {
			t.Fatalf("interrupted reauth exit = %d, want 1", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("interrupted reauth did not finish")
	}
	if stdout.Len() != 0 {
		t.Fatalf("interrupted reauth stdout = %q, want empty", stdout.String())
	}
	if stderr.String() != "w8ro: "+codeAccountUnavailable+"\n" {
		t.Fatalf("interrupted reauth stderr = %q", stderr.String())
	}
}
