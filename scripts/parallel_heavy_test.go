//go:build heavy

package scripts

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"
)

// A hung-harness guard, never an installer/launcher latency assertion.

var scriptsHeavySlots, scriptsHeavySlotsError = newScriptsHeavySlots()

func newScriptsHeavySlots() (chan struct{}, error) {
	cpus := runtime.NumCPU()
	slots := min(4, cpus)
	if value := os.Getenv("W8RO_SCRIPTS_HEAVY_SLOTS"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 || parsed > cpus {
			return nil, fmt.Errorf("W8RO_SCRIPTS_HEAVY_SLOTS=%q: want an integer in 1..%d", value, cpus)
		}
		slots = parsed
	}
	return make(chan struct{}, slots), nil
}

// parallelScriptTest owns one slot for a fixture and all its cleanup. Call it
// before creating the fixture. Subtests sharing that fixture stay sequential;
// parents of independent parallel subtests call only t.Parallel and own no slot.
func parallelScriptTest(t *testing.T) {
	t.Helper()
	t.Parallel()
	acquireScriptHeavySlot(t)
}

// Group parents own no slot; each independent child owns its complete fixture.
func acquireScriptHeavySlot(t *testing.T) {
	t.Helper()
	if scriptsHeavySlotsError != nil {
		t.Fatal(scriptsHeavySlotsError)
	}
	scriptsHeavySlots <- struct{}{}
	started := time.Now()
	t.Cleanup(func() {
		ended := time.Now()
		t.Logf("SCRIPTS_SLOT test=%q start_ns=%d end_ns=%d duration_ns=%d", t.Name(), started.UnixNano(), ended.UnixNano(), ended.Sub(started).Nanoseconds())
		<-scriptsHeavySlots
	})
}
