package googlegemini

import (
	"testing"

	"github.com/abenzerps/w8ro/internal/testhome"
)

func TestMain(m *testing.M)                { testhome.Main(m.Run) }
func TestRealHomeAccessGuard(t *testing.T) { testhome.Verify(t) }
