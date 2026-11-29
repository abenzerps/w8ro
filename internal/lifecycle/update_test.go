package lifecycle

import (
	"bytes"
	"strings"
	"testing"

	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

func TestValidateUpdateTransaction(t *testing.T) {
	for _, platform := range []string{"darwin/arm64", "linux/amd64"} {
		t.Run(platform, func(t *testing.T) {
			record := transaction{Schema: 1, Prior: transactionPrior{Lifecycle: w8runtime.StatusNotInstalled}, From: installedRecord{strings.Repeat("a", 64), "v1.0.0", "SENTINEL_FROM", false}, To: binaryRecord{strings.Repeat("b", 64), "v1.1.0", "SENTINEL_TO"}, Stage: ".w8ro.stage.0123456789abcdef0123456789abcdef", StartedAt: "2026-01-01T00:00:00Z"}
			if platform == "linux/amd64" {
				record.Prior.Enablement = w8runtime.EnablementDisabled
			}
			raw := encodeTransaction(record)
			if err := ValidateUpdateTransaction(raw, platform); err != nil {
				t.Fatal("valid record rejected", err)
			}
			for _, bad := range [][]byte{[]byte("{bad"), append(bytes.Clone(raw), '\n'), bytes.Replace(raw, []byte(`"schema":1`), []byte(`"schema":2`), 1), bytes.Replace(raw, []byte(`"schema":1`), []byte(`"schema":1,"unknown":1`), 1), bytes.Replace(raw, []byte("SENTINEL_FROM"), nil, 1)} {
				if ErrorCode(ValidateUpdateTransaction(bad, platform)) != "recovery_required" {
					t.Fatal("invalid record accepted")
				}
			}
			other := "linux/amd64"
			if platform == other {
				other = "darwin/arm64"
			}
			if ErrorCode(ValidateUpdateTransaction(raw, other)) != "recovery_required" {
				t.Fatal("other platform policy accepted")
			}
		})
	}
}
