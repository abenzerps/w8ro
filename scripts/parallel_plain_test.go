//go:build !heavy

package scripts

import "testing"

// Common script tests also run outside heavy; Go owns their parallel budget.
func parallelScriptTest(t *testing.T) {
	t.Helper()
	t.Parallel()
}
