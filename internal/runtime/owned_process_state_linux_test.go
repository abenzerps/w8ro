//go:build linux

package runtime

import (
	"fmt"
	"os"
	"strings"
)

// ownedProcessIsZombie reports whether the PID exists as a zombie. A
// re-parented descendant may stay unreaped by its new owner for a moment;
// that is no longer a running process and it is not a reap guarantee of the
// owned cleanup.
func ownedProcessIsZombie(pid int) bool {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	text := string(raw)
	end := strings.LastIndex(text, ")")
	if end < 0 || end+2 >= len(text) {
		return false
	}
	return text[end+2] == 'Z'
}
