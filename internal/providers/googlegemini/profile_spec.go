package googlegemini

import "github.com/abenzerps/w8ro/internal/app"

// The guidance belongs to the same compile-time declaration as the profile.
func personalConnectionInfo() (app.ConnectionInfo, error) {
	return app.NewConnectionInfo("About this connection", []string{
		"Sign in to Antigravity with your Google account.",
		"Enter the authorization code or link here.",
		"Credentials are stored on this computer and sent only to Google.",
	}, []string{
		"Using w8ro may violate your provider's terms and put your account at risk of suspension.",
	})
}

// ProfileValueSpec declares one required private build value, without its value.
type ProfileValueSpec struct {
	Name     string
	MinBytes int
	MaxBytes int
}

// ProfileSpec describes the provider-owned compatibility profile contract.
// Endpoints, redirect URIs and scopes remain in provider code.
type ProfileSpec struct {
	Provider       string
	ProfileID      string
	ProfileVersion string
	Values         []ProfileValueSpec
}

// CompatibilityProfileSpec returns a fresh, secret-free build specification.
func CompatibilityProfileSpec() ProfileSpec {
	return ProfileSpec{
		Provider: providerIDValue, ProfileID: personalProfile, ProfileVersion: profileVersion,
		Values: []ProfileValueSpec{
			{Name: "client_id", MinBytes: 1, MaxBytes: maxOAuthClientValueBytes},
			{Name: "client_secret", MinBytes: 1, MaxBytes: maxOAuthClientValueBytes},
		},
	}
}
