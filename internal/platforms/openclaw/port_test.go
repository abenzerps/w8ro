package openclaw

import (
	"github.com/abenzerps/w8ro/internal/app"
)

func NewPlatformPort(home string) (app.PlatformPort, error) {
	return NewPlatformPortWithResolver(home, nil)
}
