//go:build heavy

package main

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"testing"
)

var binderHeavySlots, binderHeavySlotsError = newBinderHeavySlots()

func newBinderHeavySlots() (chan struct{}, error) {
	cpus := runtime.NumCPU()
	slots := 1
	if runtime.GOOS == "darwin" {
		slots = min(2, cpus)
	}
	if value := os.Getenv("W8RO_BINDER_HEAVY_SLOTS"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 || parsed > cpus {
			return nil, fmt.Errorf("W8RO_BINDER_HEAVY_SLOTS=%q: want an integer in 1..%d", value, cpus)
		}
		slots = parsed
	}
	return make(chan struct{}, slots), nil
}

// parallelBinderTest owns one slot for a fixture and all its cleanup. Register
// release before creating the fixture; shared-fixture children stay sequential.
// A helper subprocess belongs to its parent's slot and never acquires another.
func parallelBinderTest(t *testing.T) {
	t.Helper()
	if binderHeavySlotsError != nil {
		t.Fatal(binderHeavySlotsError)
	}
	t.Parallel()
	binderHeavySlots <- struct{}{}
	t.Cleanup(func() { <-binderHeavySlots })
}
