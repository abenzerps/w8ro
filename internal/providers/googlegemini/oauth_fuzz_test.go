package googlegemini

import "testing"

func FuzzOAuthCallbackParser(f *testing.F) {
	state := []byte("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	for _, seed := range [][]byte{
		[]byte("SENTINEL_AUTHORIZATION_CODE"),
		append([]byte(redirectURI+"?code=SENTINEL_AUTHORIZATION_CODE&state="), state...),
		append([]byte(redirectURI+"?code=x&code=y&state="), state...),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input []byte) {
		if len(input) > maxAuthorizationInput+1 {
			return
		}
		code, _ := parseCallback(input, state)
		clear(code)
		_ = validRawAuthorizationCode(input)
	})
}

func FuzzProviderResponseParsers(f *testing.F) {
	f.Add(byte(0), []byte(`{"access_token":"SENTINEL_ACCESS_TOKEN","refresh_token":"SENTINEL_REFRESH_TOKEN","token_type":"Bearer"}`))
	f.Add(byte(1), []byte(`{"sub":"sentinel-subject","email":"sentinel@example.test","email_verified":true}`))
	f.Add(byte(0), []byte(`{"access_token":"\ud800","refresh_token":null,"token_type":1}`))
	f.Fuzz(func(t *testing.T, parserKind byte, input []byte) {
		if len(input) > maxProviderResponseBytes+1 {
			return
		}
		if parserKind&1 == 0 {
			token, _ := parseTokenResponse(input)
			token.Dispose()
			return
		}
		_, _ = parseUserInfoResponse(input)
	})
}
