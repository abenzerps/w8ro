package gateway

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestCapacityRetryAfterUsesTypedHorizonWithoutQuotaGrace(t *testing.T) {
	now := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	for _, delay := range []time.Duration{0, 1500 * time.Millisecond, 30 * time.Second, 24 * time.Hour} {
		failure, err := app.NewRecoverableExecutionFailure(app.ExecutionRecoveryCapacity, &delay, now)
		if err != nil {
			t.Fatal(err)
		}
		server := &Server{now: func() time.Time { return now }}
		recorder := httptest.NewRecorder()
		server.writePreResponseChatFailure(recorder, failure)
		want := ""
		switch delay {
		case 1500 * time.Millisecond:
			want = "2"
		case 30 * time.Second:
			want = "30"
		case 24 * time.Hour:
			want = "86400"
		}
		if recorder.Code != 503 || recorder.Header().Get("Retry-After") != want || !strings.Contains(recorder.Body.String(), "definitive_pre_execution_unavailable") {
			t.Fatal("capacity header/envelope mismatch")
		}
		server.now = func() time.Time { return now.Add(delay) }
		expired := httptest.NewRecorder()
		server.writePreResponseChatFailure(expired, failure)
		if expired.Header().Get("Retry-After") != "" {
			t.Fatal("expired capacity horizon emitted")
		}
	}
}
