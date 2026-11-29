// Package semver parses the product's v-prefixed SemVer grammar without build metadata.
package semver

import (
	"errors"
	"strings"

	"github.com/abenzerps/w8ro/internal/version"
)

// Version is a parsed version. Its zero value is not a parsed version.
type Version struct {
	core       [3]string
	prerelease []string
}

// Parse accepts v-prefixed SemVer without build metadata, including development versions.
func Parse(value string) (Version, error) {
	invalid := errors.New("invalid semantic version")
	if len(value) < 2 || value[0] != 'v' {
		return Version{}, invalid
	}
	core, pre, hasPre := strings.Cut(value[1:], "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return Version{}, invalid
	}
	var version Version
	for i, part := range parts {
		if !numeric(part) {
			return Version{}, invalid
		}
		version.core[i] = part
	}
	if hasPre {
		version.prerelease = strings.Split(pre, ".")
		for _, part := range version.prerelease {
			if part == "" {
				return Version{}, invalid
			}
			digits := true
			for i := range len(part) {
				c := part[i]
				if c >= '0' && c <= '9' {
					continue
				}
				digits = false
				if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '-' {
					return Version{}, invalid
				}
			}
			if digits && !numeric(part) {
				return Version{}, invalid
			}
		}
	}
	return version, nil
}

// IsRelease excludes the reserved source-build version from the accepted grammar.
func IsRelease(value string) bool {
	if value == version.DevelopmentVersion {
		return false
	}
	_, err := Parse(value)
	return err == nil
}

func numeric(value string) bool {
	if value == "" || (len(value) > 1 && value[0] == '0') {
		return false
	}
	for i := range len(value) {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

func compareNumeric(a, b string) int {
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return strings.Compare(a, b)
}

// Compare returns -1, 0, or 1 according to SemVer precedence. Both arguments must be parsed.
func Compare(a, b Version) int {
	for i := range a.core {
		if cmp := compareNumeric(a.core[i], b.core[i]); cmp != 0 {
			return cmp
		}
	}
	if len(a.prerelease) == 0 && len(b.prerelease) == 0 {
		return 0
	}
	if len(a.prerelease) == 0 {
		return 1
	}
	if len(b.prerelease) == 0 {
		return -1
	}
	for i := 0; i < len(a.prerelease) && i < len(b.prerelease); i++ {
		left, right := a.prerelease[i], b.prerelease[i]
		ln, rn := numeric(left), numeric(right)
		if ln && !rn {
			return -1
		}
		if !ln && rn {
			return 1
		}
		cmp := strings.Compare(left, right)
		if ln && rn {
			cmp = compareNumeric(left, right)
		}
		if cmp != 0 {
			return cmp
		}
	}
	if len(a.prerelease) < len(b.prerelease) {
		return -1
	}
	if len(a.prerelease) > len(b.prerelease) {
		return 1
	}
	return 0
}
