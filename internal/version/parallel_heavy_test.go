//go:build heavy

package version

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"testing"
)

var versionHeavySlots, versionHeavySlotsError = newVersionHeavySlots()

func newVersionHeavySlots() (chan struct{}, error) {
	cpus := runtime.NumCPU()
	slots := 1
	if runtime.GOOS == "darwin" {
		slots = min(2, cpus)
	}
	if value := os.Getenv("W8RO_VERSION_HEAVY_SLOTS"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 || parsed > cpus {
			return nil, fmt.Errorf("W8RO_VERSION_HEAVY_SLOTS=%q: want an integer in 1..%d", value, cpus)
		}
		slots = parsed
	}
	return make(chan struct{}, slots), nil
}

// parallelVersionTest owns one slot for a fixture and all its cleanup. Register
// release before creating the fixture; shared-fixture children stay sequential.
// A helper subprocess belongs to its parent's slot and never acquires another.
func parallelVersionTest(t *testing.T) {
	t.Helper()
	if versionHeavySlotsError != nil {
		t.Fatal(versionHeavySlotsError)
	}
	t.Parallel()
	versionHeavySlots <- struct{}{}
	t.Cleanup(func() { <-versionHeavySlots })
}
