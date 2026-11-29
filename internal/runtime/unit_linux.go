//go:build linux

package runtime

import (
	"bytes"
	"strings"

	"github.com/abenzerps/w8ro/internal/config"
)

const (
	unitHeader = "[Unit]\n" +
		"StartLimitIntervalSec=30s\n" +
		"StartLimitBurst=3\n" +
		"\n" +
		"[Service]\n"
	unitMiddle = "Restart=always\n" +
		"RestartSec=2s\n" +
		"TimeoutStopSec=15s\n" +
		"UMask=0077\n" +
		"\n" +
		"[Install]\n" +
		"WantedBy=default.target\n"
	unitExecPrefix  = "ExecStart="
	wantsLinkTarget = "../" + UnitName

	maxExecStartPathBytes = 4096
)

// validExecStartPath accepts only the accepted conservative path byte set:
// ASCII letters, digits, '/', '.', '_', '-', '+' and '~'. Any byte that systemd
// could treat as word splitting, quoting or specifier expansion is rejected
// before any mutation.
func validExecStartPath(path string) bool {
	if path == "" || len(path) > maxExecStartPathBytes {
		return false
	}
	for index := 0; index < len(path); index++ {
		character := path[index]
		switch {
		case character >= 'a' && character <= 'z',
			character >= 'A' && character <= 'Z',
			character >= '0' && character <= '9',
			character == '/', character == '.', character == '_',
			character == '-', character == '+', character == '~':
		default:
			return false
		}
	}
	return true
}

func buildUnitFile(home, binaryPath string) ([]byte, error) {
	if !validHomePath(home) || !validExecStartPath(home) {
		return nil, runtimeError(CodeInvalid)
	}
	if !validAbsolutePath(binaryPath) || !validExecStartPath(binaryPath) ||
		!strings.HasPrefix(binaryPath, home+"/") {
		return nil, runtimeError(CodeInvalid)
	}
	if strings.Contains(binaryPath, "/"+config.StateDirName) {
		return nil, runtimeError(CodeInvalid)
	}
	var buffer bytes.Buffer
	buffer.Grow(maxUnitBytes)
	buffer.WriteString(unitHeader)
	buffer.WriteString(unitExecPrefix)
	buffer.WriteString(binaryPath)
	buffer.WriteString(" gateway serve --managed\n")
	buffer.WriteString(unitMiddle)
	value := buffer.Bytes()
	if len(value) == 0 || len(value) > maxUnitBytes {
		clear(value)
		return nil, runtimeError(CodeInvalid)
	}
	if strings.ContainsAny(string(value), "\x00\r") {
		clear(value)
		return nil, runtimeError(CodeInvalid)
	}
	return value, nil
}
