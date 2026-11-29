package gateway

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func FuzzGatewayAuthorization_TokenParse(f *testing.F) {
	seeds := []string{
		"Bearer " + "valid_platform_key_1234567890",
		"Bearer " + "generic_raw_key_12345678901234567890",
		"Bearer ",
		"Bearer",
		"bearer token",
		"Basic abc",
		"Bearer invalid_base64!",
		"Bearer " + "token\nnewline",
		"Bearer " + "token\x00null",
		"Bearer " + string([]byte{0xff, 0xfe}),
		"",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	counting := &countingSuite{}
	platformKey := []byte("valid_platform_key_1234567890")
	genericRaw := []byte("generic_raw_key_12345678901234567890")
	v, _ := app.NewGenericAPIKeyVerifierFromRaw(genericRaw)
	mgmtKey := []byte("management_secret_key_1234567890") // 33b

	provider := &dynamicCredentialProvider{slots: 1}
	provider.setGen(1, func() (GatewayCredentials, error) {
		return NewGatewayCredentials([][]byte{platformKey}, []app.GenericAPIKeyVerifier{v}, mgmtKey)
	})

	server, err := NewServer(provider, &counting.acc, &counting.act, &counting.hostModel, &counting.modelList, &counting.chat, net.Listen)
	if err != nil {
		f.Fatal(err)
	}

	f.Fuzz(func(t *testing.T, authHeader string) {
		req := httptest.NewRequest(http.MethodGet, "http://"+Address+modelsPath, nil)
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		res := server.authorize(req)
		if strings.HasPrefix(authHeader, "Bearer ") {
			if res.comparisons != 128 {
				t.Fatalf("expected 128 comparisons for client, got %d", res.comparisons)
			}
		} else {
			if res.comparisons != 0 {
				t.Fatalf("expected 0 comparisons for non-Bearer, got %d", res.comparisons)
			}
			if res.authorized {
				t.Fatalf("expected unauthorized for non-Bearer")
			}
		}

		reqInternal := httptest.NewRequest(http.MethodGet, "http://"+Address+internalExecutionObservationsPath, nil)
		if authHeader != "" {
			reqInternal.Header.Set("Authorization", authHeader)
		}
		resInternal := server.authorize(reqInternal)
		if strings.HasPrefix(authHeader, "Bearer ") {
			if resInternal.comparisons != 1 {
				t.Fatalf("expected 1 comparison for internal v2, got %d", resInternal.comparisons)
			}
		} else {
			if resInternal.comparisons != 0 {
				t.Fatalf("expected 0 comparisons for non-Bearer internal, got %d", resInternal.comparisons)
			}
			if resInternal.authorized {
				t.Fatalf("expected unauthorized for non-Bearer internal")
			}
		}
	})
}
