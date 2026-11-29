package semver

import (
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/version"
)

func TestGrammar(t *testing.T) {
	for _, value := range []string{"v0.0.0", "v1.2.3", "v1.2.3-alpha.1", "v1.0.0-rc.2", "v1.0.0-a-b.00a", "v1.0.0--", "v0.0.0-dev", "v" + strings.Repeat("9", 100) + ".0.0"} {
		t.Run(value, func(t *testing.T) {
			if _, err := Parse(value); err != nil {
				t.Fatal(err)
			}
			if got := IsRelease(value); got != (value != "v0.0.0-dev") {
				t.Fatalf("IsRelease = %v", got)
			}
		})
	}
	for _, value := range []string{"", "1.0.0", "V1.0.0", "v1", "v1.0", "v1.0.0.0", "v01.0.0", "v1.00.0", "v1.0.00", "v1.0.0-", "v1.0.0-a..b", "v1.0.0-01", "v1.0.0-rc.01", "v1.0.0+meta", "v1.0.0-rc+meta", "v1.0.0-é", " v1.0.0", "v1.0.0\n", "v-1.0.0"} {
		t.Run(value, func(t *testing.T) {
			if _, err := Parse(value); err == nil || IsRelease(value) {
				t.Fatal("invalid version accepted")
			}
		})
	}
}

func TestDevelopmentVersionIsNotRelease(t *testing.T) {
	if IsRelease(version.DevelopmentVersion) {
		t.Fatal("reserved development version accepted as release")
	}
}

func TestPrecedence(t *testing.T) {
	ordered := []string{"v0.9.9", "v1.0.0-0", "v1.0.0-1", "v1.0.0-9", "v1.0.0-10", "v1.0.0-99999999999999999999", "v1.0.0-alpha", "v1.0.0-alpha.1", "v1.0.0-alpha.beta", "v1.0.0-beta", "v1.0.0-beta.2", "v1.0.0-beta.11", "v1.0.0-rc.1", "v1.0.0", "v1.0.1", "v1.1.0", "v2.0.0", "v99999999999999999999.0.0", "v100000000000000000000.0.0"}
	for i, left := range ordered {
		a, err := Parse(left)
		if err != nil {
			t.Fatal(err)
		}
		for j, right := range ordered {
			b, err := Parse(right)
			if err != nil {
				t.Fatal(err)
			}
			want := 0
			if i < j {
				want = -1
			}
			if i > j {
				want = 1
			}
			if got := Compare(a, b); got != want {
				t.Fatalf("Compare(%s,%s)=%d, want %d", left, right, got, want)
			}
		}
	}
}
