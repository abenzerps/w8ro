//go:build linux

package fsperm

func Admit(mode, gid uint32, scope Scope, p Policy) Decision {
	if scope == ScopeAncestor {
		return Decision{Allowed: mode&0o002 == 0 || mode&0o1000 != 0, GroupWrite: true}
	}
	if mode&0o002 != 0 {
		return Decision{}
	}
	private := p.Private && gid == p.Primary
	return Decision{Allowed: mode&0o020 == 0 || private, GroupWrite: private}
}
