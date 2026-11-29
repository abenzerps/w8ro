package googlegemini

import (
	"strings"
	"testing"
)

// TestGoogleCloudProjectIDGrammar freezes the exact provider-internal Google Cloud
// project identifier grammar that Personal discovery and Personal execution rely
// on when validating the project value returned by the upstream response.
func TestGoogleCloudProjectIDGrammar(t *testing.T) {
	for _, valid := range []string{"a12345", "project-byte-exact", "a" + strings.Repeat("1", 29)} {
		if !validGoogleCloudProjectID(valid) {
			t.Fatalf("valid project ID rejected: %q", valid)
		}
	}
	for _, invalid := range []string{
		"", "a1234", "a" + strings.Repeat("1", 30), "Project-id", "1project",
		"project_id", "project.id", "project-", "-project", "projec t",
	} {
		if validGoogleCloudProjectID(invalid) {
			t.Fatalf("invalid project ID accepted: %q", invalid)
		}
	}
}
