package main

import "testing"

func runPackageTests(m *testing.M) func() int { return m.Run }

func runEarlyTestHelper([]string) (bool, int) { return false, 0 }
