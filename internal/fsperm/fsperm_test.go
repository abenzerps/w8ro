package fsperm

import (
	"runtime"
	"testing"
)

func TestAdmit(t *testing.T) {
	private := Policy{Owner: 1000, Primary: 1000, Private: true}
	for _, tt := range []struct {
		name      string
		mode, gid uint32
		scope     Scope
		policy    Policy
		want      bool
	}{
		{"strict", 0755, 1000, ScopeOwned, Policy{}, true},
		{"private", 0775, 1000, ScopeOwned, private, runtime.GOOS == "linux"},
		{"private-file", 0664, 1000, ScopeOwned, private, runtime.GOOS == "linux"},
		{"private-file-group-only", 0660, 1000, ScopeOwned, private, runtime.GOOS == "linux"},
		{"shared", 0775, 1000, ScopeOwned, Policy{}, false},
		{"different-group", 0775, 1001, ScopeOwned, private, false},
		{"other-write", 0777, 1000, ScopeOwned, private, false},
		{"owned-sticky", 01777, 1000, ScopeOwned, private, false},
		{"config-ancestor-shared", 0775, 1001, ScopeAncestor, Policy{}, true},
		{"config-ancestor-other", 0777, 1001, ScopeAncestor, private, false},
		{"config-ancestor-sticky", 01777, 1001, ScopeAncestor, Policy{}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := Admit(tt.mode, tt.gid, tt.scope, tt.policy); got.Allowed != tt.want {
				t.Fatalf("decision %+v, want %v", got, tt.want)
			}
		})
	}
}
