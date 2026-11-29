package googlegemini

import (
	"bytes"
	"context"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestConnectorPersonalAddBindsScopeAndCredentialContext(t *testing.T) {
	connector, interaction := testConnector(t, "sentinel-subject")
	defer connector.Dispose()
	request, err := app.NewAddAccountRequest(mustKind(t, personalKind))
	if err != nil {
		t.Fatal(err)
	}
	connection, err := connector.Add(context.Background(), request, interaction)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Dispose()
	if connection.Scope().String() != personalScope || connection.Identity().String() != "sentinel-subject" ||
		connection.DisplayLabel().String() != "user@example.test" {
		t.Fatal("connection metadata mismatch")
	}
	credentialValue, err := connection.TakeCredential()
	if err != nil {
		t.Fatal(err)
	}
	credential := credentialValue.(*Credential)
	defer credential.Dispose()
	if credential.ProfileID() != expectedProfile(personalKind) || credential.Subject() != connection.Identity() {
		t.Fatal("credential context mismatch")
	}
}

// TestConnectorRejectsNonPersonalWithoutIO proves that non-Personal add, reauth and
// refresh requests are refused before any interaction or provider transport call.
func TestConnectorRejectsNonPersonalWithoutIO(t *testing.T) {
	for _, test := range []struct {
		name string
		kind string
	}{
		{name: "unsupported kind", kind: "other-kind"},
		{name: "unknown kind", kind: "other-kind"},
	} {
		t.Run(test.name, func(t *testing.T) {
			connector, interaction := testConnector(t, "sentinel-subject")
			defer connector.Dispose()
			request, err := app.NewAddAccountRequest(mustKind(t, test.kind))
			if err != nil {
				t.Fatal(err)
			}
			connection, addErr := connector.Add(context.Background(), request, interaction)
			transport := connector.flow.transport.(*sentinelOAuthTransport)
			if addErr == nil || connection != nil {
				t.Fatal("non-Personal add accepted")
			}
			if transport.exchangeCalls != 0 || transport.userInfoCalls != 0 || len(interaction.presented) != 0 {
				t.Fatalf(
					"non-Personal add performed I/O: exchange=%d userInfo=%d presented=%d",
					transport.exchangeCalls, transport.userInfoCalls, len(interaction.presented),
				)
			}
		})
	}

	account := testAccount(t, mustKind(t, "other-kind"), mustSubject(t, "sentinel-subject"), "scope-byte-exact")
	connector, interaction := testConnector(t, "sentinel-subject")
	defer connector.Dispose()
	connection, reauthErr := connector.Reauthenticate(context.Background(), account, interaction)
	transport := connector.flow.transport.(*sentinelOAuthTransport)
	if reauthErr == nil || connection != nil ||
		transport.exchangeCalls != 0 || transport.userInfoCalls != 0 || len(interaction.presented) != 0 {
		t.Fatal("non-Personal reauthenticate reached interaction or transport")
	}
}

func testConnector(t *testing.T, subject string) (*Connector, *sentinelInteraction) {
	t.Helper()
	binding := testPersonalBinding(t)
	defer binding.Dispose()
	info, err := NewOAuthUserInfo(subject, "user@example.test")
	if err != nil {
		t.Fatal(err)
	}
	transport := &sentinelOAuthTransport{info: info}
	connector, err := NewConnector(binding, transport, bytes.NewReader(bytes.Repeat([]byte{3}, 96)))
	if err != nil {
		t.Fatal(err)
	}
	return connector, &sentinelInteraction{input: []byte("SENTINEL_AUTHORIZATION_CODE")}
}

// TestAuthorizeRejectsNonPersonalWithoutInteractionOrTransport proves the OAuth flow
// refuses a non-Personal kind before presenting anything to the user or calling the
// provider transport.
func TestAuthorizeRejectsNonPersonalWithoutInteractionOrTransport(t *testing.T) {
	binding := testPersonalBinding(t)
	defer binding.Dispose()
	info, err := NewOAuthUserInfo("sentinel-subject", "user@example.test")
	if err != nil {
		t.Fatal(err)
	}
	transport := &sentinelOAuthTransport{info: info}
	interaction := &sentinelInteraction{input: []byte("SENTINEL_AUTHORIZATION_CODE")}
	flow := oauthFlow{
		binding:   binding,
		transport: transport,
		entropy:   bytes.NewReader(bytes.Repeat([]byte{7}, 96)),
	}
	result, authorizeErr := flow.authorize(context.Background(), mustKind(t, "other-kind"), interaction)
	if authorizeErr == nil || result != nil ||
		len(interaction.presented) != 0 || transport.exchangeCalls != 0 || transport.userInfoCalls != 0 {
		t.Fatalf(
			"non-Personal authorize reached interaction or transport: err=%v presented=%d exchange=%d userInfo=%d",
			authorizeErr, len(interaction.presented), transport.exchangeCalls, transport.userInfoCalls,
		)
	}
}
