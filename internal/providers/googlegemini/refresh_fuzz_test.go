package googlegemini

import "testing"

func FuzzRefresh(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{"access_token":"access","token_type":"Bearer"}`),
		[]byte(`{"access_token":"access","token_type":"Bearer","refresh_token":"refresh","expires_in":3600}`),
		[]byte(`{"error":"invalid_grant"}`),
		[]byte(`{"access_token":"\ud800","token_type":"Bearer"}`),
		[]byte(`{"access_token":"access","token_type":"Bearer","expires_in":18446744073709551616}`),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input []byte) {
		result, err := parseRefreshSuccess(input)
		if err == nil && result == nil {
			t.Fatal("successful parse returned nil result")
		}
		result.Dispose()
		_ = parseOAuthTokenError(input)
	})
}
