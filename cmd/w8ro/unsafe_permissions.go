package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/abenzerps/w8ro/internal/fsperm"
)

func unsafePermissionText(home string, err error) (string, bool) {
	var violation *fsperm.Violation
	if !errors.As(err, &violation) || violation == nil || violation.Scope != fsperm.ScopeOwned {
		return "", false
	}
	path := violation.Path
	if !filepath.IsAbs(home) || filepath.Clean(home) != home || home == "/" || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", false
	}
	for _, value := range []string{home, path} {
		for _, c := range value {
			if unicode.IsControl(c) {
				return "", false
			}
		}
	}
	if path != home && !strings.HasPrefix(path, home+string(filepath.Separator)) {
		return "", false
	}
	display := "~" + strings.TrimPrefix(path, home)
	// Keep both the display and suggested command unambiguous in the shell.
	for _, c := range display {
		if !unicode.IsLetter(c) && !unicode.IsDigit(c) && !strings.ContainsRune("~/._-", c) {
			return "", false
		}
	}
	return display + " is writable by group or others. Run 'chmod go-w " + display + "' and try again. (permission_denied)", true
}

func currentUnsafePermissionText(err error) (string, bool) {
	home, homeErr := os.UserHomeDir()
	if homeErr != nil {
		return "", false
	}
	return unsafePermissionText(home, err)
}

func namedACLPermissionText(home string, err error) (string, bool) {
	var violation *fsperm.NamedACLViolation
	if !errors.As(err, &violation) || violation == nil || violation.Scope != fsperm.ScopeOwned {
		return "", false
	}
	fallback := "A named user or group ACL entry prevents this operation. Review the ACL permissions, then retry. (permission_denied)"
	path := violation.Path
	if !filepath.IsAbs(home) || filepath.Clean(home) != home || home == "/" ||
		!filepath.IsAbs(path) || filepath.Clean(path) != path ||
		(path != home && !strings.HasPrefix(path, home+string(filepath.Separator))) {
		return fallback, true
	}
	for _, value := range []string{home, path} {
		for _, c := range value {
			if unicode.IsControl(c) {
				return fallback, true
			}
		}
	}
	display := "~" + strings.TrimPrefix(path, home)
	for _, c := range display {
		if !unicode.IsLetter(c) && !unicode.IsDigit(c) && !strings.ContainsRune("~/._-", c) {
			return fallback, true
		}
	}
	return "Named user or group ACL entries on " + display + " prevent this operation. Review the ACL permissions, then retry. (permission_denied)", true
}

func currentNamedACLPermissionText(err error) (string, bool) {
	home, _ := os.UserHomeDir()
	return namedACLPermissionText(home, err)
}
