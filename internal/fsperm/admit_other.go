//go:build !linux

package fsperm

func Load(euid uint32) Policy { return Policy{Owner: euid} }
func Admit(mode, _ uint32, scope Scope, _ Policy) Decision {
	if scope == ScopeAncestor {
		return Decision{Allowed: mode&0o002 == 0 || mode&0o1000 != 0, GroupWrite: true}
	}
	return Decision{Allowed: mode&0o022 == 0}
}
