package main

import (
	"os"
	"testing"

	"github.com/abenzerps/w8ro/internal/testhome"
)

func TestMain(m *testing.M) {
	if handled, code := runEarlyTestHelper(os.Args); handled {
		os.Exit(code)
	}
	testhome.Main(func() int {
		initSharedBinaryTempRoot()
		defer cleanupSharedBinary()
		return runPackageTests(m)()
	})
}
func TestRealHomeAccessGuard(t *testing.T) { testhome.Verify(t) }
