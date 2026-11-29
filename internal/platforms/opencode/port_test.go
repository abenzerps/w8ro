package opencode

import (
	"errors"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func NewPlatformPort(home string) (app.PlatformPort, error) {
	return NewPlatformPortWithResolver(home, nil)
}

func TestFailureIsFailClosedForInvalidCode(t *testing.T) {
	for _, code := range []string{"", "INVALID CODE!", "opencode invalid"} {
		err := failure(code, nil)
		if err == nil {
			t.Fatalf("failure(%q, nil) returned nil", code)
		}
		var typed *app.PlatformError
		if !errors.As(err, &typed) || typed.Code() != app.PlatformCodeUnavailable {
			t.Fatalf("failure(%q, nil) = %v, want %q", code, err, app.PlatformCodeUnavailable)
		}
	}
}
