//go:build darwin

package localfs

func lifecycleLingerName(string) bool       { return false }
func lifecycleLingerRemovalNames() []string { return nil }
