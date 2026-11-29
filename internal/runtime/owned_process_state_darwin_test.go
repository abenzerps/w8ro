//go:build darwin

package runtime

// ownedProcessIsZombie has no portable Darwin probe; the tests rely on the
// ESRCH probe, and no reap guarantee is claimed for a re-parented descendant.
func ownedProcessIsZombie(int) bool {
	return false
}
