package version

import "testing"

func TestProductDefaultsToDevelopmentVersion(t *testing.T) {
	if got := Product(); got != "v0.0.0-dev" {
		t.Fatalf("Product() = %q, want v0.0.0-dev", got)
	}
}

func TestRevisionDefault(t *testing.T) {
	if got := Revision(); got != "dev" {
		t.Fatalf("Revision() = %q, want dev", got)
	}
}

func TestNormalize(t *testing.T) {
	tests := []struct {
		name     string
		revision string
		want     string
	}{
		{name: "empty fallback", revision: "", want: "dev"},
		{name: "whitespace fallback", revision: " \t\n", want: "dev"},
		{name: "trim whitespace", revision: "  53c9069f175f373fcaa32b2814508c0e569252b2 \t", want: "53c9069f175f373fcaa32b2814508c0e569252b2"},
		{name: "injected value", revision: "custom-rev-1", want: "custom-rev-1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalize(tt.revision); got != tt.want {
				t.Fatalf("normalize(%q) = %q, want %q", tt.revision, got, tt.want)
			}
		})
	}
}
